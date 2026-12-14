package ledger

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"alir.local/acct-service/internal/platform/access"
	"alir.local/acct-service/internal/platform/apperr"
	"alir.local/acct-service/internal/platform/outbox"
	"alir.local/acct-service/internal/pm"
)

// Period is a period of a book with the effective status of each area.
type Period struct {
	ID          string     `json:"id"`
	BookID      string     `json:"bookId"`
	FiscalYear  int        `json:"fiscalYear"`
	No          int        `json:"periodNo"`
	Start       string     `json:"startDate"`
	End         string     `json:"endDate"`
	Source      string     `json:"source"`
	GL          string     `json:"gl"`
	ReopenUntil *time.Time `json:"reopenUntil"`
	areas       map[string]AreaState
}

func (p Period) start() time.Time { t, _ := ParseDay(p.Start); return t }
func (p Period) end() time.Time   { t, _ := ParseDay(p.End); return t }

// Label is how people name the period: "Januari 2027", "Saldo awal", "Periode 13 (2027)".
func (p Period) Label() string {
	switch p.No {
	case 0:
		return "Saldo awal"
	case 13:
		return fmt.Sprintf("Periode 13 (tahun fiskal %d)", p.FiscalYear)
	}
	return monthNames[p.start().Month()-1] + " " + strconv.Itoa(p.start().Year())
}

var monthNames = []string{"Januari", "Februari", "Maret", "April", "Mei", "Juni", "Juli", "Agustus", "September", "Oktober", "November", "Desember"}

const periodSel = `SELECT p.id, p.book_id, p.fiscal_year, p.period_no, to_char(p.start_date, 'YYYY-MM-DD'), to_char(p.end_date, 'YYYY-MM-DD'),
	s.status, s.reopen_until, g.status, g.reopen_until
	FROM acct.period p JOIN acct.period_area s ON s.period_id = p.id AND s.area = 'source' JOIN acct.period_area g ON g.period_id = p.id AND g.area = 'gl'`

func scanPeriod(row pgx.Row) (Period, error) {
	var p Period
	var ss, gs string
	var sr, gr *time.Time
	if err := row.Scan(&p.ID, &p.BookID, &p.FiscalYear, &p.No, &p.Start, &p.End, &ss, &sr, &gs, &gr); err != nil {
		return p, err
	}
	p.areas = map[string]AreaState{"source": {"source", ss, sr}, "gl": {"gl", gs, gr}}
	return p, nil
}

// softDays is the company's ACCT_SOFT_CLOSE_DAYS (default 5).
func (s *Service) softDays(ctx context.Context, tid string) int {
	v, err := s.PM.Parameter(ctx, tid, "ACCT_SOFT_CLOSE_DAYS")
	if n, e := strconv.Atoi(v); err == nil && e == nil && n >= 0 && n <= 20 {
		return n
	}
	return 5
}

// settle works out the effective status of both areas and stores a change (a month that began, a source area past
// its soft-close days, a reopened period whose time ran out), so what is stored follows what applies.
func (s *Service) settle(ctx context.Context, p *Period, soft int) error {
	now := s.now()
	for _, area := range []string{"source", "gl"} {
		a := p.areas[area]
		eff := Effective(a, p.No, p.start(), p.end(), now, soft)
		if eff != a.Status {
			clear := a.ReopenUntil != nil && eff == Closed
			if _, err := s.DB.Q(ctx).Exec(ctx, `UPDATE acct.period_area SET status = $3, reopen_until = CASE WHEN $4 THEN NULL ELSE reopen_until END,
				changed_at = now() WHERE period_id = $1 AND area = $2 AND status = $5`, p.ID, area, eff, clear, a.Status); err != nil {
				return err
			}
			if clear {
				a.ReopenUntil = nil
			}
			a.Status = eff
			p.areas[area] = a
		}
	}
	p.Source, p.GL = p.areas["source"].Status, p.areas["gl"].Status
	p.ReopenUntil = p.areas["gl"].ReopenUntil
	if p.ReopenUntil == nil {
		p.ReopenUntil = p.areas["source"].ReopenUntil
	}
	return nil
}

func (s *Service) periodByID(ctx context.Context, id string, soft int) (Period, error) {
	p, err := scanPeriod(s.DB.Q(ctx).QueryRow(ctx, periodSel+` WHERE p.id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return p, apperr.NotFound()
	}
	if err != nil {
		return p, err
	}
	return p, s.settle(ctx, &p, soft)
}

var errBeforeStart = errors.New("before the book start")

// periodOn is the month period (1–12) of the book holding date d; it makes the fiscal year's periods when d is in a
// year not made yet (at most the year after the current one).
func (s *Service) periodOn(ctx context.Context, b Book, d time.Time, soft int) (Period, error) {
	if d.Before(b.start()) {
		return Period{}, errBeforeStart
	}
	fy := FiscalYear(d, b.FiscalYearStartMonth)
	if fy > FiscalYear(Today(s.now()), b.FiscalYearStartMonth)+1 {
		return Period{}, apperr.Validation([]apperr.Problem{{Field: "accountingDate", Message: fmt.Sprintf("Tanggal %s terlalu jauh di depan (tahun fiskal %d).", d.Format(day), fy)}})
	}
	if err := s.ensureYear(ctx, b, fy); err != nil {
		return Period{}, err
	}
	p, err := scanPeriod(s.DB.Q(ctx).QueryRow(ctx, periodSel+` WHERE p.book_id = $1 AND p.period_no BETWEEN 1 AND 12 AND $2::date BETWEEN p.start_date AND p.end_date`,
		b.ID, d.Format(day)))
	if err != nil {
		return p, err
	}
	return p, s.settle(ctx, &p, soft)
}

// period13 is period 13 of the fiscal year ending on d's fiscal year.
func (s *Service) special(ctx context.Context, b Book, fy, no, soft int) (Period, error) {
	p, err := scanPeriod(s.DB.Q(ctx).QueryRow(ctx, periodSel+` WHERE p.book_id = $1 AND p.fiscal_year = $2 AND p.period_no = $3`, b.ID, fy, no))
	if errors.Is(err, pgx.ErrNoRows) {
		return p, apperr.NotFound()
	}
	if err != nil {
		return p, err
	}
	return p, s.settle(ctx, &p, soft)
}

// Periods lists the periods of a book's fiscal year (default: the current one).
func (s *Service) Periods(ctx context.Context, bookKey string, year int) ([]Period, error) {
	u, err := anyRead(ctx)
	if err != nil {
		return nil, err
	}
	ctx = pm.WithMemo(ctx)
	b, err := s.book(ctx, u, bookKey)
	if err != nil {
		return nil, err
	}
	if year == 0 {
		year = FiscalYear(Today(s.now()), b.FiscalYearStartMonth)
		if first := FiscalYear(b.start(), b.FiscalYearStartMonth); year < first {
			year = first
		}
	}
	soft := s.softDays(ctx, u.TenantID)
	var out []Period
	err = s.DB.InTx(ctx, func(ctx context.Context) error {
		if err := s.ensureYear(ctx, b, year); err != nil {
			return err
		}
		rows, err := s.DB.Q(ctx).Query(ctx, periodSel+` WHERE p.book_id = $1 AND p.fiscal_year = $2 ORDER BY p.period_no`, b.ID, year)
		if err != nil {
			return err
		}
		list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Period, error) { return scanPeriod(r) })
		if err != nil {
			return err
		}
		for i := range list {
			if err := s.settle(ctx, &list[i], soft); err != nil {
				return err
			}
		}
		out = list
		return nil
	})
	return out, err
}

// CheckItem is one line of the closing checklist.
type CheckItem struct {
	Key     string `json:"key"`
	Label   string `json:"label"`
	OK      bool   `json:"ok"`
	Detail  string `json:"detail"`
	Blocker bool   `json:"blocker"`
}

// Checklist is the closing checklist of a period (K10): what must be done before its general ledger closes.
func (s *Service) Checklist(ctx context.Context, periodID string) ([]CheckItem, error) {
	u, err := anyRead(ctx)
	if err != nil {
		return nil, err
	}
	ctx = pm.WithMemo(ctx)
	p, err := s.periodByID(ctx, periodID, s.softDays(ctx, u.TenantID))
	if err != nil {
		return nil, err
	}
	if _, err := s.bookByID(ctx, u, p.BookID); err != nil {
		return nil, err
	}
	return s.checklist(ctx, p)
}

func (s *Service) checklist(ctx context.Context, p Period) ([]CheckItem, error) {
	var out []CheckItem
	var unposted int
	if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT count(*) FROM acct.journal WHERE period_id = $1 AND status IN ('draft', 'submitted', 'approved')`, p.ID).Scan(&unposted); err != nil {
		return nil, err
	}
	out = append(out, CheckItem{"unposted", "Tidak ada jurnal draft atau menunggu persetujuan", unposted == 0, fmt.Sprintf("%d jurnal belum diposting", unposted), true})
	var queued int
	if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT count(*) FROM acct.event e JOIN acct.book b ON lower(b.legal_entity_code) = lower(coalesce(e.legal_entity, b.legal_entity_code))
		WHERE e.status = 'exception' AND b.id = $1 AND e.accounting_date BETWEEN $2::date AND $3::date`, p.BookID, p.Start, p.End).Scan(&queued); err != nil {
		return nil, err
	}
	out = append(out, CheckItem{"queue", "Antrean integrasi periode ini kosong", queued == 0, fmt.Sprintf("%d peristiwa modul belum terjurnal", queued), true})
	if p.No >= 2 && p.No <= 12 {
		var open int
		if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT count(*) FROM acct.period x JOIN acct.period_area g ON g.period_id = x.id AND g.area = 'gl'
			WHERE x.book_id = $1 AND x.fiscal_year = $2 AND x.period_no BETWEEN 1 AND $3 - 1 AND g.status <> 'closed'`, p.BookID, p.FiscalYear, p.No).Scan(&open); err != nil {
			return nil, err
		}
		out = append(out, CheckItem{"order", "Periode sebelumnya sudah ditutup", open == 0, fmt.Sprintf("%d periode sebelumnya masih terbuka", open), true})
	}
	if p.No == 13 {
		var open int
		if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT count(*) FROM acct.period x JOIN acct.period_area g ON g.period_id = x.id AND g.area = 'gl'
			WHERE x.book_id = $1 AND x.fiscal_year = $2 AND x.period_no BETWEEN 1 AND 12 AND g.status <> 'closed'`, p.BookID, p.FiscalYear).Scan(&open); err != nil {
			return nil, err
		}
		out = append(out, CheckItem{"order", "Periode 1–12 sudah ditutup", open == 0, fmt.Sprintf("%d periode masih terbuka", open), true})
	}
	var complete, rows int
	if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT count(*) FILTER (WHERE source_count = acct_count AND source_total = acct_total), count(*) FROM acct.completeness
		WHERE day BETWEEN $1::date AND $2::date`, p.Start, p.End).Scan(&complete, &rows); err != nil {
		return nil, err
	}
	out = append(out, CheckItem{"completeness", "Kontrol kelengkapan modul vs buku cocok", complete == rows, fmt.Sprintf("%d dari %d hari/dokumen cocok", complete, rows), false})
	var recurringDue int
	if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT count(*) FROM acct.recurring WHERE book_id = $1 AND is_active AND next_run IS NOT NULL AND next_run <= $2::date`, p.BookID, p.End).Scan(&recurringDue); err != nil {
		return nil, err
	}
	out = append(out, CheckItem{"recurring", "Jurnal berulang periode ini sudah dibuat", recurringDue == 0, fmt.Sprintf("%d jurnal berulang belum dibuat", recurringDue), false})
	if u, ok := access.UserFrom(ctx); ok && p.No >= 1 && p.No <= 12 {
		rec, err := s.reconChecklist(ctx, u.TenantID, p)
		if err != nil {
			return nil, err
		}
		out = append(out, rec...)
	}
	out = append(out, CheckItem{"review", "Laporan periode sudah direview", false, "Diperiksa oleh controller sebelum menutup", false})
	return out, nil
}

func (s *Service) bookByID(ctx context.Context, u access.User, id string) (Book, error) {
	return s.book(ctx, u, id)
}

// PeriodAction changes an area of a period: soft-close (source), close (source or gl; closing gl closes source too),
// reopen (closed → open until ACCT_REOPEN_HOURS later, with a reason).
func (s *Service) PeriodAction(ctx context.Context, periodID, area, action, reason string) (Period, error) {
	act := "update"
	if action == "reopen" {
		act = "approve"
	}
	u, err := access.Require(ctx, "acct.period", act)
	if err != nil {
		return Period{}, err
	}
	if area != "source" && area != "gl" {
		return Period{}, apperr.NotFound()
	}
	ctx = pm.WithMemo(ctx)
	soft := s.softDays(ctx, u.TenantID)
	var out Period
	err = s.DB.InTx(ctx, func(ctx context.Context) error {
		if _, err := s.DB.Q(ctx).Exec(ctx, `SELECT 1 FROM acct.period WHERE id = $1 FOR UPDATE`, periodID); err != nil {
			return err
		}
		p, err := s.periodByID(ctx, periodID, soft)
		if err != nil {
			return err
		}
		b, err := s.bookByID(ctx, u, p.BookID)
		if err != nil {
			return err
		}
		cur := p.areas[area].Status
		set := func(a, status string, until *time.Time, why *string) error {
			_, err := s.DB.Q(ctx).Exec(ctx, `UPDATE acct.period_area SET status = $3, reopen_until = $4, reopen_reason = coalesce($5, reopen_reason), changed_at = now(), changed_by = $6
				WHERE period_id = $1 AND area = $2`, p.ID, a, status, until, why, u.ID)
			return err
		}
		label := p.Label()
		switch action {
		case "soft-close":
			if area != "source" || cur != Open {
				return apperr.Conflict("PERIOD_STATE", fmt.Sprintf("%s: hanya area modul yang terbuka yang dapat di-soft close.", label))
			}
			if err := set("source", SoftClosed, nil, nil); err != nil {
				return err
			}
		case "close":
			if cur == Closed {
				return apperr.Conflict("PERIOD_STATE", fmt.Sprintf("%s sudah ditutup.", label))
			}
			if cur == Future {
				return apperr.Conflict("PERIOD_STATE", fmt.Sprintf("%s belum dimulai; tidak dapat ditutup.", label))
			}
			if area == "gl" {
				items, err := s.checklist(ctx, p)
				if err != nil {
					return err
				}
				var blocks []string
				for _, it := range items {
					if it.Blocker && !it.OK {
						blocks = append(blocks, it.Label+": "+it.Detail)
					}
				}
				if len(blocks) > 0 {
					return apperr.Conflict("CHECKLIST", fmt.Sprintf("%s belum dapat ditutup. %s.", label, strings.Join(blocks, "; ")))
				}
				if err := set("source", Closed, nil, nil); err != nil {
					return err
				}
			}
			if err := set(area, Closed, nil, nil); err != nil {
				return err
			}
			if area == "gl" && p.No == 1 {
				// the opening balances close with the first month
				if _, err := s.DB.Q(ctx).Exec(ctx, `UPDATE acct.period_area a SET status = 'closed', changed_at = now(), changed_by = $3 FROM acct.period x
					WHERE a.period_id = x.id AND x.book_id = $1 AND x.fiscal_year = $2 AND x.period_no = 0 AND a.area = 'gl'`, b.ID, p.FiscalYear, u.ID); err != nil {
					return err
				}
			}
			if area == "gl" && p.No == 12 {
				// the audit adjustments of the year may start
				if _, err := s.DB.Q(ctx).Exec(ctx, `UPDATE acct.period_area a SET status = 'open', changed_at = now(), changed_by = $3 FROM acct.period x
					WHERE a.period_id = x.id AND x.book_id = $1 AND x.fiscal_year = $2 AND x.period_no = 13 AND a.area = 'gl' AND a.status = 'future'`, b.ID, p.FiscalYear, u.ID); err != nil {
					return err
				}
			}
			if area == "gl" && p.No == 13 {
				if err := s.closeYear(ctx, u, b, p); err != nil {
					return err
				}
			}
		case "reopen":
			r := strings.TrimSpace(reason)
			if len([]rune(r)) < 5 {
				return apperr.Validation([]apperr.Problem{{Field: "reason", Message: "Alasan membuka ulang wajib diisi (minimal 5 karakter)."}})
			}
			if cur != Closed {
				return apperr.Conflict("PERIOD_STATE", fmt.Sprintf("%s tidak sedang ditutup.", label))
			}
			hours := 24
			if v, err := s.PM.Parameter(ctx, u.TenantID, "ACCT_REOPEN_HOURS"); err == nil {
				if n, e := strconv.Atoi(v); e == nil && n >= 1 && n <= 168 {
					hours = n
				}
			}
			until := s.now().Add(time.Duration(hours) * time.Hour)
			if err := set(area, Open, &until, &r); err != nil {
				return err
			}
			if area == "gl" && p.No == 13 {
				if err := s.reopenYear(ctx, u, b, p, r); err != nil {
					return err
				}
			}
		default:
			return apperr.NotFound()
		}
		if err := s.audit(ctx, u, "period."+action, "period", p.ID, b.ID, fmt.Sprintf("%s %s: %s", b.Abbreviation, label, actionLabel(action, area)), map[string]any{"area": area, "reason": reason}); err != nil {
			return err
		}
		if err := (outbox.Writer{DB: s.DB}).Write(ctx, outbox.Event{AggregateType: "period", AggregateID: p.ID, AggregateCode: b.Abbreviation,
			Type: "acct.period." + strings.ReplaceAll(action, "-", "_"), Payload: map[string]any{"area": area, "periodNo": p.No, "fiscalYear": p.FiscalYear}, ActorID: u.ID}); err != nil {
			return err
		}
		out, err = s.periodByID(ctx, p.ID, soft)
		return err
	})
	return out, err
}

func actionLabel(action, area string) string {
	what := map[string]string{"source": "area modul", "gl": "buku besar"}[area]
	switch action {
	case "soft-close":
		return "soft close " + what
	case "close":
		return "tutup " + what
	case "reopen":
		return "buka ulang " + what
	}
	return action
}
