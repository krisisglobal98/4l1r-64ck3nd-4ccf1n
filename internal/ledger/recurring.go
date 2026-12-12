package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"alir.local/acct-service/internal/platform/access"
	"alir.local/acct-service/internal/platform/apperr"
	"alir.local/acct-service/internal/pm"
)

// RecurringInput is a recurring journal template: every month on a day, from a date until another (or forever).
type RecurringInput struct {
	Book        string      `json:"book"`
	Name        string      `json:"name"`
	Description string      `json:"description"`
	DayOfMonth  int         `json:"dayOfMonth"` // 1–28, or 31 = the month's last day
	StartDate   string      `json:"startDate"`
	EndDate     string      `json:"endDate"`
	AutoReverse bool        `json:"autoReverse"` // an accrual: reversed on the first day of the next month
	Active      *bool       `json:"active"`
	Lines       []LineInput `json:"lines"`
	Version     int         `json:"version"`
}

// Recurring is a stored template.
type Recurring struct {
	ID          string      `json:"id"`
	BookID      string      `json:"bookId"`
	Book        string      `json:"book"`
	Name        string      `json:"name"`
	Description *string     `json:"description"`
	DayOfMonth  int         `json:"dayOfMonth"`
	StartDate   string      `json:"startDate"`
	EndDate     *string     `json:"endDate"`
	NextRun     *string     `json:"nextRun"`
	AutoReverse bool        `json:"autoReverse"`
	Active      bool        `json:"active"`
	Lines       []LineInput `json:"lines"`
	CreatedBy   string      `json:"createdBy"`
	Version     int         `json:"version"`
}

const recurringSel = `SELECT r.id, r.book_id, b.abbreviation, r.name, r.description, r.day_of_month, to_char(r.start_date, 'YYYY-MM-DD'), to_char(r.end_date, 'YYYY-MM-DD'),
	to_char(r.next_run, 'YYYY-MM-DD'), r.auto_reverse, r.is_active, r.lines, r.created_by, r.version FROM acct.recurring r JOIN acct.book b ON b.id = r.book_id`

func scanRecurring(row pgx.Row) (Recurring, error) {
	var r Recurring
	var lines []byte
	err := row.Scan(&r.ID, &r.BookID, &r.Book, &r.Name, &r.Description, &r.DayOfMonth, &r.StartDate, &r.EndDate, &r.NextRun, &r.AutoReverse, &r.Active, &lines, &r.CreatedBy, &r.Version)
	_ = json.Unmarshal(lines, &r.Lines)
	return r, err
}

// runDate is the day a template runs in the month of d.
func runDate(d time.Time, dom int) time.Time {
	first := time.Date(d.Year(), d.Month(), 1, 0, 0, 0, 0, time.UTC)
	if dom == 31 {
		return first.AddDate(0, 1, -1)
	}
	return first.AddDate(0, 0, dom-1)
}

// firstRun is the first run on or after start.
func firstRun(start time.Time, dom int) time.Time {
	r := runDate(start, dom)
	if r.Before(start) {
		r = runDate(start.AddDate(0, 1, 0), dom)
	}
	return r
}

// SaveRecurring creates (id "") or changes a template; its lines are checked like a journal's.
func (s *Service) SaveRecurring(ctx context.Context, id string, in RecurringInput) (Recurring, error) {
	act := "create"
	if id != "" {
		act = "update"
	}
	u, err := access.Require(ctx, "acct.journal", act)
	if err != nil {
		return Recurring{}, err
	}
	ctx = pm.WithMemo(ctx)
	var b Book
	var stored *Recurring
	if id != "" {
		if !uuidRe.MatchString(id) {
			return Recurring{}, apperr.NotFound()
		}
		r, err := scanRecurring(s.DB.Q(ctx).QueryRow(ctx, recurringSel+` WHERE r.id = $1`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return Recurring{}, apperr.NotFound()
		}
		if err != nil {
			return Recurring{}, err
		}
		if in.Version > 0 && in.Version != r.Version {
			return Recurring{}, apperr.Conflict("STALE", "Template ini sudah diubah orang lain; muat ulang lalu coba lagi.")
		}
		stored = &r
		if in.Book == "" {
			in.Book = r.BookID
		}
		if in.Name == "" {
			in.Name = r.Name
		}
		if in.DayOfMonth == 0 {
			in.DayOfMonth = r.DayOfMonth
		}
		if in.StartDate == "" {
			in.StartDate = r.StartDate
		}
		if in.Lines == nil {
			in.Lines = r.Lines
		}
	}
	b, err = s.book(ctx, u, strings.TrimSpace(in.Book))
	if err != nil {
		return Recurring{}, err
	}
	var p []apperr.Problem
	name := strings.TrimSpace(in.Name)
	if len([]rune(name)) < 3 || len(name) > 150 {
		p = append(p, apperr.Problem{Field: "name", Message: "Nama template wajib diisi (3–150 karakter)."})
	}
	if !(in.DayOfMonth >= 1 && in.DayOfMonth <= 28) && in.DayOfMonth != 31 {
		p = append(p, apperr.Problem{Field: "dayOfMonth", Message: "Tanggal setiap bulan 1–28, atau 31 untuk hari terakhir bulan."})
	}
	start, err := ParseDay(in.StartDate)
	if err != nil {
		p = append(p, apperr.Problem{Field: "startDate", Message: "Tanggal mulai berformat YYYY-MM-DD."})
	}
	var end *time.Time
	if strings.TrimSpace(in.EndDate) != "" {
		t, err := ParseDay(in.EndDate)
		if err != nil || t.Before(start) {
			p = append(p, apperr.Problem{Field: "endDate", Message: "Tanggal akhir berformat YYYY-MM-DD, tidak sebelum tanggal mulai."})
		} else {
			end = &t
		}
	}
	if len(p) > 0 {
		return Recurring{}, apperr.Validation(p)
	}
	if start.Before(b.start()) {
		return Recurring{}, apperr.Validation([]apperr.Problem{{Field: "startDate", Message: fmt.Sprintf("Tanggal mulai tidak sebelum buku dimulai (%s).", b.BookStartDate)}})
	}
	_, _, probs, err := s.buildLines(ctx, u.TenantID, b, start, in.Lines, lineRules{})
	if err != nil {
		return Recurring{}, err
	}
	if len(probs) > 0 {
		return Recurring{}, apperr.Validation(probs)
	}
	active := true
	if in.Active != nil {
		active = *in.Active
	} else if stored != nil {
		active = stored.Active
	}
	next := firstRun(start, in.DayOfMonth)
	if stored != nil && stored.NextRun != nil {
		if t, err := ParseDay(*stored.NextRun); err == nil && t.After(next) {
			next = runDate(t, in.DayOfMonth)
			if next.Before(t) {
				next = runDate(t.AddDate(0, 1, 0), in.DayOfMonth)
			}
		}
	}
	var nextRun any = next.Format(day)
	if end != nil && next.After(*end) {
		nextRun = nil
	}
	lines, _ := json.Marshal(in.Lines)
	desc := strings.TrimSpace(in.Description)
	err = s.DB.InTx(ctx, func(ctx context.Context) error {
		if stored == nil {
			if err := s.DB.Q(ctx).QueryRow(ctx, `INSERT INTO acct.recurring (book_id, name, description, day_of_month, start_date, end_date, next_run, auto_reverse,
				lines, is_active, created_by) VALUES ($1, $2, $3, $4, $5::date, $6::date, $7::date, $8, $9, $10, $11) RETURNING id`,
				b.ID, name, nullIf(desc), in.DayOfMonth, start.Format(day), dayPtr(end), nextRun, in.AutoReverse, lines, active, u.ID).Scan(&id); err != nil {
				return err
			}
		} else if _, err := s.DB.Q(ctx).Exec(ctx, `UPDATE acct.recurring SET name = $2, description = $3, day_of_month = $4, start_date = $5::date, end_date = $6::date,
			next_run = $7::date, auto_reverse = $8, lines = $9, is_active = $10, updated_at = now(), updated_by = $11, version = version + 1 WHERE id = $1`,
			id, name, nullIf(desc), in.DayOfMonth, start.Format(day), dayPtr(end), nextRun, in.AutoReverse, lines, active, u.ID); err != nil {
			return err
		}
		return s.audit(ctx, u, "recurring.saved", "recurring", id, b.ID, fmt.Sprintf("Template jurnal berulang %s disimpan", name), nil)
	})
	if err != nil {
		return Recurring{}, err
	}
	return scanRecurring(s.DB.Q(ctx).QueryRow(ctx, recurringSel+` WHERE r.id = $1`, id))
}

// Recurrings lists the templates of the books the caller sees.
func (s *Service) Recurrings(ctx context.Context, bookKey string) ([]Recurring, error) {
	u, err := access.Require(ctx, "acct.journal", "read")
	if err != nil {
		return nil, err
	}
	ctx = pm.WithMemo(ctx)
	books, err := s.Books(ctx)
	if err != nil {
		return nil, err
	}
	_ = u
	var ids []string
	for _, b := range books {
		if bookKey == "" || strings.EqualFold(bookKey, b.LegalEntityCode) || strings.EqualFold(bookKey, b.Abbreviation) {
			ids = append(ids, b.ID)
		}
	}
	rows, err := s.DB.Q(ctx).Query(ctx, recurringSel+` WHERE r.book_id = ANY($1) ORDER BY r.name`, ids)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Recurring, error) { return scanRecurring(r) })
	if out == nil {
		out = []Recurring{}
	}
	return out, err
}

// RunDue does the background work of one company: the recurring journals whose day came (submitted, waiting for
// approval, as their maker), and the reversals of accruals whose reversal day came (posted at once). It runs as the
// template's maker or the accrual's approver, so the trail names a person.
func (s *Service) RunDue(ctx context.Context, tid string) error {
	ctx = pm.WithMemo(ctx)
	today := Today(s.now())
	rows, err := s.DB.Q(ctx).Query(ctx, recurringSel+` WHERE r.is_active AND r.next_run IS NOT NULL AND r.next_run <= $1::date ORDER BY r.next_run LIMIT 200`, today.Format(day))
	if err != nil {
		return err
	}
	due, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Recurring, error) { return scanRecurring(r) })
	if err != nil {
		return err
	}
	for _, r := range due {
		if err := s.runRecurring(ctx, tid, r, today); err != nil {
			slog.Warn("recurring journal", "template", r.Name, "err", err)
		}
	}
	rows, err = s.DB.Q(ctx).Query(ctx, `SELECT j.id, j.book_id, coalesce(j.approved_by, j.posted_by, j.created_by) FROM acct.journal j
		WHERE j.status = 'posted' AND j.auto_reverse_on IS NOT NULL AND j.auto_reverse_on <= $1::date AND j.reversed_by_id IS NULL LIMIT 200`, today.Format(day))
	if err != nil {
		return err
	}
	type item struct{ id, book, actor string }
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (item, error) {
		var x item
		return x, r.Scan(&x.id, &x.book, &x.actor)
	})
	if err != nil {
		return err
	}
	for _, x := range items {
		if err := s.autoReverse(ctx, tid, x.id, x.book, x.actor); err != nil {
			slog.Warn("auto reversal", "journal", x.id, "err", err)
		}
	}
	return nil
}

func (s *Service) runRecurring(ctx context.Context, tid string, r Recurring, today time.Time) error {
	u := access.User{ID: r.CreatedBy, TenantID: tid, Full: true}
	return s.DB.InTx(ctx, func(ctx context.Context) error {
		b, err := s.book(ctx, u, r.BookID)
		if err != nil {
			return err
		}
		next, _ := ParseDay(*r.NextRun)
		h := manualHeader{date: next, docDate: next, desc: r.Name}
		if r.Description != nil && *r.Description != "" {
			h.desc = r.Name + " — " + *r.Description
		}
		h.desc = trim500(h.desc)
		if r.AutoReverse {
			t := time.Date(next.Year(), next.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 1, 0)
			h.autoReverse = &t
		}
		p, err := s.periodForManual(ctx, tid, b, h)
		if err != nil {
			return err
		}
		if err := glOpen(p); err != nil {
			return err
		}
		lines, total, probs, err := s.buildLines(ctx, tid, b, next, r.Lines, lineRules{})
		if err != nil {
			return err
		}
		if len(probs) > 0 {
			return fmt.Errorf("lines: %s", probs[0].Message)
		}
		var id string
		if err := s.DB.Q(ctx).QueryRow(ctx, `INSERT INTO acct.journal (book_id, period_id, kind, status, accounting_date, document_date, description, total,
			auto_reverse_on, recurring_id, created_by, submitted_at, submitted_by) VALUES ($1, $2, 'recurring', 'submitted', $3::date, $3::date, $4, $5::numeric / 100,
			$6::date, $7, $8, now(), $8) RETURNING id`, b.ID, p.ID, next.Format(day), h.desc, int64(total), dayPtr(h.autoReverse), r.ID, r.CreatedBy).Scan(&id); err != nil {
			return err
		}
		if err := s.storeLines(ctx, id, lines); err != nil {
			return err
		}
		following := runDate(next.AddDate(0, 1, 0), r.DayOfMonth)
		var nextRun any = following.Format(day)
		if r.EndDate != nil {
			if e, _ := ParseDay(*r.EndDate); following.After(e) {
				nextRun = nil
			}
		}
		_, err = s.DB.Q(ctx).Exec(ctx, `UPDATE acct.recurring SET next_run = $2::date WHERE id = $1`, r.ID, nextRun)
		return err
	})
}

func (s *Service) autoReverse(ctx context.Context, tid, id, bookID, actor string) error {
	u := access.User{ID: actor, TenantID: tid, Full: true}
	return s.DB.InTx(ctx, func(ctx context.Context) error {
		b, err := s.book(ctx, u, bookID)
		if err != nil {
			return err
		}
		var on string
		var number *string
		if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT to_char(auto_reverse_on, 'YYYY-MM-DD'), number FROM acct.journal WHERE id = $1 AND reversed_by_id IS NULL FOR UPDATE`, id).Scan(&on, &number); err != nil {
			return err
		}
		d, _ := ParseDay(on)
		p, err := s.periodOn(ctx, b, d, s.softDays(ctx, tid))
		if err != nil {
			return err
		}
		if err := glOpen(p); err != nil {
			return err
		}
		if err := s.reverseNow(ctx, u, b, id, p, "Balik otomatis akrual "+firstNonEmpty(number, "")); err != nil {
			return err
		}
		return s.audit(ctx, u, "journal.auto_reversed", "journal", id, b.ID, fmt.Sprintf("Akrual %s dibalik otomatis per %s", firstNonEmpty(number, ""), on), nil)
	})
}
