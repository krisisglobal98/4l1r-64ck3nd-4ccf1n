// Package ledger is the general ledger of the Accounting module (Accounting & Finance concept v3): the books of each
// legal entity, their periods per area, journals (manual, recurring, accrual, reversal, opening, closing, automatic from
// the modules' accounting events), the posting engine that keeps them balanced and immutable, balances and reports.
package ledger

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"alir.local/acct-service/internal/platform/access"
	"alir.local/acct-service/internal/platform/apperr"
	"alir.local/acct-service/internal/platform/database"
	"alir.local/acct-service/internal/platform/outbox"
	"alir.local/acct-service/internal/pm"
)

// Service holds the ledger's dependencies.
type Service struct {
	DB  *database.DB
	PM  pm.Client
	Now func() time.Time // tests; default the wall clock
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now().Round(0)
}

// Book is a legal entity's books.
type Book struct {
	ID                   string    `json:"id"`
	LegalEntityID        string    `json:"legalEntityId"`
	LegalEntityCode      string    `json:"legalEntityCode"`
	Abbreviation         string    `json:"abbreviation"`
	Name                 string    `json:"name"`
	OrgUnitCode          string    `json:"orgUnitCode"`
	ScopeCodes           []string  `json:"-"`
	Currency             string    `json:"currency"`
	FiscalYearStartMonth int       `json:"fiscalYearStartMonth"`
	BookStartDate        string    `json:"bookStartDate"`
	ReportingStandard    string    `json:"reportingStandard"`
	Active               bool      `json:"active"`
	CreatedAt            time.Time `json:"createdAt"`
}

const bookCols = `id, legal_entity_id, legal_entity_code, abbreviation, name, org_unit_code, scope_codes, currency, fiscal_year_start_month,
	to_char(book_start_date, 'YYYY-MM-DD'), reporting_standard, is_active, created_at`

func scanBook(row pgx.Row) (Book, error) {
	var b Book
	err := row.Scan(&b.ID, &b.LegalEntityID, &b.LegalEntityCode, &b.Abbreviation, &b.Name, &b.OrgUnitCode, &b.ScopeCodes, &b.Currency,
		&b.FiscalYearStartMonth, &b.BookStartDate, &b.ReportingStandard, &b.Active, &b.CreatedAt)
	return b, err
}

func (b Book) start() time.Time { t, _ := ParseDay(b.BookStartDate); return t }

// visible reports whether u may see the book: a user without a unit scope sees every book of the company; one scoped
// to the book's company unit or a unit above it sees it; one scoped to a unit inside that company sees it too.
func (s *Service) visible(ctx context.Context, u access.User, b Book) (bool, error) {
	if u.Full || u.OrgScope == "" {
		return true, nil
	}
	for _, c := range b.ScopeCodes {
		if strings.EqualFold(c, u.OrgScope) {
			return true, nil
		}
	}
	up, err := s.PM.Ancestors(ctx, u.TenantID, u.OrgScope)
	if err != nil && !errors.Is(err, pm.ErrNotFound) {
		return false, err
	}
	for _, c := range up {
		if strings.EqualFold(c, b.OrgUnitCode) {
			return true, nil
		}
	}
	return false, nil
}

// Books lists the books the caller may see.
func (s *Service) Books(ctx context.Context) ([]Book, error) {
	u, err := anyRead(ctx)
	if err != nil {
		return nil, err
	}
	ctx = pm.WithMemo(ctx)
	rows, err := s.DB.Q(ctx).Query(ctx, `SELECT `+bookCols+` FROM acct.book ORDER BY legal_entity_code`)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Book, error) { return scanBook(r) })
	if err != nil {
		return nil, err
	}
	out := []Book{}
	for _, b := range list {
		ok, err := s.visible(ctx, u, b)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, b)
		}
	}
	return out, nil
}

// anyRead is a signed-in user with read on any menu of the module.
func anyRead(ctx context.Context) (access.User, error) {
	u, ok := access.UserFrom(ctx)
	if !ok {
		return u, &apperr.Error{Status: http.StatusUnauthorized, Code: "SIGNED_OUT", Message: "Sesi tidak ditemukan. Silakan masuk kembali."}
	}
	for _, m := range []string{"acct.journal", "acct.report", "acct.period", "acct.openingBalance", "acct.exception", "acct.audit",
		"acct.cash", "acct.bankStatement", "acct.reconciliation"} {
		if access.Can(u, m, "read") {
			return u, nil
		}
	}
	return u, apperr.Forbidden()
}

// signedIn is the caller (a journal's own menu is checked once it is read).
func signedIn(ctx context.Context) (access.User, error) {
	u, ok := access.UserFrom(ctx)
	if !ok {
		return u, &apperr.Error{Status: http.StatusUnauthorized, Code: "SIGNED_OUT", Message: "Sesi tidak ditemukan. Silakan masuk kembali."}
	}
	return u, nil
}

// book finds a book by its legal entity code, abbreviation or id, and checks the caller may see it.
func (s *Service) book(ctx context.Context, u access.User, key string) (Book, error) {
	b, err := scanBook(s.DB.Q(ctx).QueryRow(ctx, `SELECT `+bookCols+` FROM acct.book
		WHERE lower(legal_entity_code) = lower($1) OR lower(abbreviation) = lower($1) OR id::text = $1 LIMIT 1`, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return b, &apperr.Error{Status: http.StatusNotFound, Code: "NO_BOOK", Message: fmt.Sprintf("Buku %s belum dibuka di modul Akunting.", key)}
	}
	if err != nil {
		return b, err
	}
	ok, err := s.visible(ctx, u, b)
	if err != nil {
		return b, err
	}
	if !ok {
		return b, &apperr.Error{Status: http.StatusNotFound, Code: "NO_BOOK", Message: fmt.Sprintf("Buku %s belum dibuka di modul Akunting.", key)}
	}
	return b, nil
}

// OpenBook opens the books of a legal entity from its book start date (the first day of a month): the periods of that
// fiscal year (with period 0 for the opening balances and 13 for audit adjustments), then Portal Master marks the
// legal entity's books as open, which fixes its start date, currency and fiscal year there.
func (s *Service) OpenBook(ctx context.Context, legalEntityCode string) (Book, error) {
	u, err := access.Require(ctx, "acct.period", "update")
	if err != nil {
		return Book{}, err
	}
	ctx = pm.WithMemo(ctx)
	le, err := s.PM.LegalEntity(ctx, u.TenantID, strings.TrimSpace(legalEntityCode))
	if errors.Is(err, pm.ErrNotFound) {
		return Book{}, apperr.Validation([]apperr.Problem{{Field: "legalEntityCode", Message: fmt.Sprintf("Badan hukum %s tidak ditemukan di Portal Master.", legalEntityCode)}})
	}
	if err != nil {
		return Book{}, err
	}
	var p []apperr.Problem
	if !le.Active {
		p = append(p, apperr.Problem{Field: "legalEntityCode", Message: fmt.Sprintf("Badan hukum %s nonaktif.", le.Name)})
	}
	var start time.Time
	if le.BookStartDate == nil {
		p = append(p, apperr.Problem{Field: "legalEntityCode", Message: fmt.Sprintf("Badan hukum %s belum punya Tanggal mulai buku; isi dulu di Portal Master.", le.Name)})
	} else if start, err = ParseDay(*le.BookStartDate); err != nil || start.Day() != 1 {
		p = append(p, apperr.Problem{Field: "legalEntityCode", Message: "Tanggal mulai buku harus tanggal 1 sebuah bulan (awal periode)."})
	}
	if len(p) > 0 {
		return Book{}, apperr.Validation(p)
	}
	scope, err := s.PM.Ancestors(ctx, u.TenantID, le.UnitCode)
	if err != nil {
		return Book{}, err
	}
	var b Book
	err = s.DB.InTx(ctx, func(ctx context.Context) error {
		var exists bool
		if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM acct.book WHERE legal_entity_id = $1)`, le.ID).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return apperr.Conflict("BOOK_OPEN", fmt.Sprintf("Buku %s sudah dibuka.", le.Name))
		}
		var id string
		if err := s.DB.Q(ctx).QueryRow(ctx, `INSERT INTO acct.book (legal_entity_id, legal_entity_code, abbreviation, name, org_unit_id, org_unit_code,
			scope_codes, currency, fiscal_year_start_month, book_start_date, reporting_standard, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::date, $11, $12) RETURNING id`,
			le.ID, le.Code, le.Abbreviation, le.Name, le.UnitID, le.UnitCode, scope, le.CurrencyISO, le.FiscalYearStartMonth, start.Format(day),
			le.ReportingStandard, u.ID).Scan(&id); err != nil {
			return err
		}
		b, err = scanBook(s.DB.Q(ctx).QueryRow(ctx, `SELECT `+bookCols+` FROM acct.book WHERE id = $1`, id))
		if err != nil {
			return err
		}
		if err := s.ensureYear(ctx, b, FiscalYear(start, b.FiscalYearStartMonth)); err != nil {
			return err
		}
		if err := s.audit(ctx, u, "book.opened", "book", b.ID, b.ID, fmt.Sprintf("Buku %s dibuka mulai %s", b.Name, b.BookStartDate), nil); err != nil {
			return err
		}
		if err := (outbox.Writer{DB: s.DB}).Write(ctx, outbox.Event{AggregateType: "book", AggregateID: b.ID, AggregateCode: b.LegalEntityCode,
			Type: "acct.book.opened", Payload: b, ActorID: u.ID}); err != nil {
			return err
		}
		return s.PM.BooksOpen(ctx, u.TenantID, le.Code)
	})
	return b, err
}

// ensureYear makes the periods of fiscal year fy of the book (none before the book start): 1–12 per month, 13 dated
// the year's last day, and in the first year period 0 dated the day before the start. Areas start future or open.
func (s *Service) ensureYear(ctx context.Context, b Book, fy int) error {
	var n int
	if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT count(*) FROM acct.period WHERE book_id = $1 AND fiscal_year = $2`, b.ID, fy).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	start := b.start()
	if fy < FiscalYear(start, b.FiscalYearStartMonth) {
		return nil
	}
	today := Today(s.now())
	add := func(no int, from, to time.Time, src, gl string) error {
		var id string
		if err := s.DB.Q(ctx).QueryRow(ctx, `INSERT INTO acct.period (book_id, fiscal_year, period_no, start_date, end_date) VALUES ($1, $2, $3, $4::date, $5::date)
			ON CONFLICT (book_id, fiscal_year, period_no) DO NOTHING RETURNING id`, b.ID, fy, no, from.Format(day), to.Format(day)).Scan(&id); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		_, err := s.DB.Q(ctx).Exec(ctx, `INSERT INTO acct.period_area (period_id, area, status) VALUES ($1, 'source', $2), ($1, 'gl', $3)`, id, src, gl)
		return err
	}
	if fy == FiscalYear(start, b.FiscalYearStartMonth) {
		eve := start.AddDate(0, 0, -1)
		if err := add(0, eve, eve, Closed, Open); err != nil {
			return err
		}
	}
	for no := 1; no <= 12; no++ {
		from, to := MonthBounds(fy, no, b.FiscalYearStartMonth)
		if to.Before(start) {
			continue
		}
		st := Open
		if from.After(today) {
			st = Future
		}
		if err := add(no, from, to, st, st); err != nil {
			return err
		}
	}
	end := YearEnd(fy, b.FiscalYearStartMonth)
	return add(13, end, end, Closed, Future)
}

// audit records what an accounting person did.
func (s *Service) audit(ctx context.Context, u access.User, action, entity, entityID, bookID, summary string, detail any) error {
	var bid any
	if bookID != "" {
		bid = bookID
	}
	var eid any
	if entityID != "" {
		eid = entityID
	}
	if len(summary) > 500 {
		summary = summary[:500]
	}
	_, err := s.DB.Q(ctx).Exec(ctx, `INSERT INTO acct.audit (actor_id, action, entity, entity_id, book_id, summary, detail) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		u.ID, action, entity, eid, bid, summary, detail)
	return err
}

func contains(list []string, s string) bool { return slices.Contains(list, s) }
