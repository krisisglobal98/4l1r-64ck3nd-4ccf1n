package ledger

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"alir.local/acct-service/internal/money"
	"alir.local/acct-service/internal/platform/access"
	"alir.local/acct-service/internal/platform/apperr"
	"alir.local/acct-service/internal/pm"
)

// Rekonsiliasi Bank (Phase 2 stage 2D): statement rows against the posted journal lines of the account's Kas & Bank
// account (one account per bank account, decision P2). Amounts are in the account's currency; + is money in.
// Matching (decision P6): automatic (1) same amount and direction, dates within 3 days, the journal's number, source
// document or cash reference written in the row; (2) same amount and direction within 3 days, each the only candidate
// of the other. Manual: rows and journals whose sums are equal. A closed reconciliation of a period freezes its matches.

const matchDays = 3

// BookItem is a posted journal's movement on the account (its lines on the account summed).
type BookItem struct {
	JournalID   string      `json:"journalId"`
	Number      string      `json:"number"`
	Date        string      `json:"date"`
	Description string      `json:"description"`
	Reference   *string     `json:"reference"`
	SourceDocNo *string     `json:"sourceDocNo"`
	Amount      money.Cents `json:"amount"` // + money in
	MatchID     *string     `json:"matchId,omitempty"`
	lineIDs     []string
}

// bookItems are the posted movements of an account's GL account in a book (open only, or all matched/unmatched).
func (s *Service) bookItems(ctx context.Context, bookID, glAccountID, currency, to string, openOnly bool) ([]BookItem, error) {
	q := `SELECT j.id, j.number, to_char(j.accounting_date, 'YYYY-MM-DD'), j.description, coalesce(j.cash_reference, max(l.reference)), j.source_doc_no,
		(sum(CASE WHEN l.debit > 0 THEN l.amount_tx ELSE -l.amount_tx END) * 100)::bigint, array_agg(l.id::text ORDER BY l.line_no), min(m.match_id::text)
		FROM acct.journal_line l JOIN acct.journal j ON j.id = l.journal_id LEFT JOIN acct.recon_match_line m ON m.journal_line_id = l.id
		WHERE j.book_id = $1 AND l.account_id = $2 AND j.status = 'posted' AND l.currency = $3 AND ($4 = '' OR j.accounting_date <= $4::date)
		GROUP BY j.id`
	if openOnly {
		q += ` HAVING count(m.match_id) = 0`
	}
	rows, err := s.DB.Q(ctx).Query(ctx, q+` ORDER BY j.accounting_date, j.number`, bookID, glAccountID, currency, to)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (BookItem, error) {
		var x BookItem
		var amt int64
		err := r.Scan(&x.JournalID, &x.Number, &x.Date, &x.Description, &x.Reference, &x.SourceDocNo, &amt, &x.lineIDs, &x.MatchID)
		x.Amount = money.Cents(amt)
		return x, err
	})
	if out == nil {
		out = []BookItem{}
	}
	return out, err
}

type openRow struct {
	id, date, text string
	amount         money.Cents
}

func (s *Service) openRows(ctx context.Context, account string) ([]openRow, error) {
	rows, err := s.DB.Q(ctx).Query(ctx, `SELECT id, to_char(tx_date, 'YYYY-MM-DD'), upper(description || ' ' || coalesce(reference, '')),
		((credit - debit) * 100)::bigint FROM acct.statement_line WHERE bank_account = $1 AND status = 'open' ORDER BY tx_date, line_no`, account)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (openRow, error) {
		var x openRow
		var a int64
		err := r.Scan(&x.id, &x.date, &x.text, &a)
		x.amount = money.Cents(a)
		return x, err
	})
}

func daysApart(a, b string) int {
	ta, _ := ParseDay(a)
	tb, _ := ParseDay(b)
	d := int(ta.Sub(tb).Hours() / 24)
	if d < 0 {
		d = -d
	}
	return d
}

var alnumRe = regexp.MustCompile(`[^A-Z0-9]`)

// mentions says whether a statement row's text names a journal (its number, source document, cash reference).
func mentions(text string, it BookItem) bool {
	flat := alnumRe.ReplaceAllString(text, "")
	for _, p := range []*string{&it.Number, it.SourceDocNo, it.Reference} {
		if p == nil {
			continue
		}
		k := alnumRe.ReplaceAllString(strings.ToUpper(*p), "")
		if len(k) >= 4 && strings.Contains(flat, k) {
			return true
		}
	}
	return false
}

// recAccount reads the bank account of a reconciliation with its GL account.
func (s *Service) recAccount(ctx context.Context, tid, code string) (pm.BankAccount, pm.Account, error) {
	var probs []apperr.Problem
	acc, gl, ok, err := s.cashAccount(ctx, tid, code, "account", &probs)
	if err != nil {
		return acc, gl, err
	}
	if !ok {
		return acc, gl, apperr.Validation(probs)
	}
	return acc, gl, nil
}

// AutoMatch matches what the rules find for an account (after an import, or asked); the number of matches made.
func (s *Service) AutoMatch(ctx context.Context, b Book, account string) (int, error) {
	u, err := signedIn(ctx)
	if err != nil {
		return 0, err
	}
	if !access.Can(u, "acct.reconciliation", "update") && !access.Can(u, "acct.bankStatement", "upload") {
		return 0, apperr.Forbidden()
	}
	acc, gl, err := s.recAccount(ctx, u.TenantID, account)
	if err != nil {
		return 0, err
	}
	made := 0
	err = s.DB.InTx(ctx, func(ctx context.Context) error {
		if _, err := s.DB.Q(ctx).Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('acct.recon.' || $1, 0))`, acc.Code); err != nil {
			return err
		}
		rows, err := s.openRows(ctx, acc.Code)
		if err != nil {
			return err
		}
		items, err := s.bookItems(ctx, b.ID, gl.ID, acc.CurrencyISO, "", true)
		if err != nil {
			return err
		}
		used := map[int]bool{}
		match := func(r openRow, i int, rule string) error {
			used[i] = true
			made++
			_, err := s.saveMatch(ctx, u, b, acc.Code, "auto", rule, r.amount, []string{r.id}, items[i].lineIDs)
			return err
		}
		near := func(r openRow) []int {
			var c []int
			for i, it := range items {
				if !used[i] && it.Amount == r.amount && daysApart(it.Date, r.date) <= matchDays {
					c = append(c, i)
				}
			}
			return c
		}
		var left []openRow
		for _, r := range rows { // rule 1: the row names the journal
			done := false
			for _, i := range near(r) {
				if mentions(r.text, items[i]) {
					if err := match(r, i, "reference"); err != nil {
						return err
					}
					done = true
					break
				}
			}
			if !done {
				left = append(left, r)
			}
		}
		for _, r := range left { // rule 2: the only candidate of each other
			c := near(r)
			if len(c) != 1 {
				continue
			}
			rivals := 0
			for _, o := range left {
				if o.amount == r.amount && daysApart(o.date, items[c[0]].Date) <= matchDays {
					rivals++
				}
			}
			if rivals == 1 {
				if err := match(r, c[0], "amount_date"); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return made, err
}

// saveMatch stores a match of statement rows and journal lines.
func (s *Service) saveMatch(ctx context.Context, u access.User, b Book, account, kind, rule string, amount money.Cents, rowIDs, lineIDs []string) (string, error) {
	var id string
	if err := s.DB.Q(ctx).QueryRow(ctx, `INSERT INTO acct.recon_match (book_id, bank_account, kind, rule, amount, created_by) VALUES ($1, $2, $3, $4, $5::numeric / 100, $6) RETURNING id`,
		b.ID, account, kind, nullIf(rule), int64(amount), u.ID).Scan(&id); err != nil {
		return "", err
	}
	for _, l := range lineIDs {
		if _, err := s.DB.Q(ctx).Exec(ctx, `INSERT INTO acct.recon_match_line (match_id, journal_line_id) VALUES ($1, $2)`, id, l); err != nil {
			return "", translateDB(err)
		}
	}
	tag, err := s.DB.Q(ctx).Exec(ctx, `UPDATE acct.statement_line SET status = 'matched', match_id = $1 WHERE id = ANY($2) AND status = 'open' AND bank_account = $3`, id, rowIDs, account)
	if err != nil {
		return "", err
	}
	if int(tag.RowsAffected()) != len(rowIDs) {
		return "", apperr.Conflict("RECON_STALE", "Sebagian baris mutasi sudah dicocokkan atau diabaikan orang lain; muat ulang.")
	}
	return id, nil
}

// MatchInput is a manual match.
type MatchInput struct {
	Book           string   `json:"book"`
	Account        string   `json:"account"`
	StatementLines []string `json:"statementLines"`
	Journals       []string `json:"journals"`
}

// Match matches statement rows with journals by hand: their sums must be equal.
func (s *Service) Match(ctx context.Context, in MatchInput) error {
	u, err := access.Require(ctx, "acct.reconciliation", "update")
	if err != nil {
		return err
	}
	ctx = pm.WithMemo(ctx)
	b, err := s.book(ctx, u, strings.TrimSpace(in.Book))
	if err != nil {
		return err
	}
	acc, gl, err := s.recAccount(ctx, u.TenantID, in.Account)
	if err != nil {
		return err
	}
	if len(in.StatementLines) == 0 || len(in.Journals) == 0 || len(in.StatementLines) > 200 || len(in.Journals) > 200 {
		return apperr.Validation([]apperr.Problem{{Field: "statementLines", Message: "Pilih baris mutasi dan jurnal yang dicocokkan."}})
	}
	for _, x := range append(append([]string{}, in.StatementLines...), in.Journals...) {
		if !uuidRe.MatchString(x) {
			return apperr.NotFound()
		}
	}
	return s.DB.InTx(ctx, func(ctx context.Context) error {
		if _, err := s.DB.Q(ctx).Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('acct.recon.' || $1, 0))`, acc.Code); err != nil {
			return err
		}
		var bank int64
		var n int
		var maxDate *string
		if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT count(*), coalesce(sum((credit - debit) * 100), 0)::bigint, max(to_char(tx_date, 'YYYY-MM-DD'))
			FROM acct.statement_line WHERE id = ANY($1) AND bank_account = $2 AND status = 'open'`, in.StatementLines, acc.Code).Scan(&n, &bank, &maxDate); err != nil {
			return err
		}
		if n != len(in.StatementLines) {
			return apperr.Conflict("RECON_STALE", "Sebagian baris mutasi tidak ada, bukan milik rekening ini, atau sudah dicocokkan.")
		}
		items, err := s.bookItems(ctx, b.ID, gl.ID, acc.CurrencyISO, "", true)
		if err != nil {
			return err
		}
		want := map[string]bool{}
		for _, j := range in.Journals {
			want[j] = true
		}
		var book money.Cents
		var lines []string
		found := 0
		for _, it := range items {
			if want[it.JournalID] {
				found++
				book += it.Amount
				lines = append(lines, it.lineIDs...)
			}
		}
		if found != len(want) {
			return apperr.Conflict("RECON_STALE", "Sebagian jurnal tidak bergerak di rekening ini atau sudah dicocokkan.")
		}
		if money.Cents(bank) != book {
			return apperr.Validation([]apperr.Problem{{Field: "journals", Message: fmt.Sprintf("Jumlah tidak sama: mutasi %s, jurnal %s (selisih %s %s).", money.Cents(bank), book, money.Cents(bank)-book, acc.CurrencyISO)}})
		}
		if maxDate != nil {
			if err := s.notFrozen(ctx, b, acc.Code, *maxDate); err != nil {
				return err
			}
		}
		mid, err := s.saveMatch(ctx, u, b, acc.Code, "manual", "", book, in.StatementLines, lines)
		if err != nil {
			return err
		}
		return s.audit(ctx, u, "recon.matched", "recon_match", mid, b.ID, fmt.Sprintf("%s: %d mutasi dicocokkan dengan %d jurnal (%s)", acc.Name, n, found, book), nil)
	})
}

// notFrozen refuses a change dated in a period whose reconciliation is closed.
func (s *Service) notFrozen(ctx context.Context, b Book, account, date string) error {
	var label string
	err := s.DB.Q(ctx).QueryRow(ctx, `SELECT to_char(p.start_date, 'MM/YYYY') FROM acct.recon_period r JOIN acct.period p ON p.id = r.period_id
		WHERE r.bank_account = $1 AND r.book_id = $2 AND $3::date BETWEEN p.start_date AND p.end_date`, account, b.ID, date).Scan(&label)
	if err == nil {
		return apperr.Conflict("RECON_CLOSED", fmt.Sprintf("Rekonsiliasi %s periode %s sudah ditutup; buka dulu untuk mengubahnya.", account, label))
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

// Unmatch removes a match: its rows are open again.
func (s *Service) Unmatch(ctx context.Context, matchID string) error {
	u, err := access.Require(ctx, "acct.reconciliation", "update")
	if err != nil {
		return err
	}
	if !uuidRe.MatchString(matchID) {
		return apperr.NotFound()
	}
	return s.DB.InTx(ctx, func(ctx context.Context) error {
		var bookID, account string
		var maxDate *string
		err := s.DB.Q(ctx).QueryRow(ctx, `SELECT m.book_id, m.bank_account, (SELECT max(to_char(tx_date, 'YYYY-MM-DD')) FROM acct.statement_line WHERE match_id = m.id)
			FROM acct.recon_match m WHERE m.id = $1 FOR UPDATE`, matchID).Scan(&bookID, &account, &maxDate)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound()
		}
		if err != nil {
			return err
		}
		b, err := s.bookByID(ctx, u, bookID)
		if err != nil {
			return apperr.NotFound()
		}
		if maxDate != nil {
			if err := s.notFrozen(ctx, b, account, *maxDate); err != nil {
				return err
			}
		}
		if _, err := s.DB.Q(ctx).Exec(ctx, `UPDATE acct.statement_line SET status = 'open', match_id = NULL WHERE match_id = $1`, matchID); err != nil {
			return err
		}
		if _, err := s.DB.Q(ctx).Exec(ctx, `DELETE FROM acct.recon_match WHERE id = $1`, matchID); err != nil {
			return err
		}
		return s.audit(ctx, u, "recon.unmatched", "recon_match", matchID, bookID, fmt.Sprintf("Pencocokan %s dibatalkan", account), nil)
	})
}

// IgnoreLine sets a statement row aside (a reversal the bank made and undid the same day, …) or takes it back.
func (s *Service) IgnoreLine(ctx context.Context, id, reason string, ignore bool) error {
	u, err := access.Require(ctx, "acct.reconciliation", "update")
	if err != nil {
		return err
	}
	if !uuidRe.MatchString(id) {
		return apperr.NotFound()
	}
	r := strings.TrimSpace(reason)
	if ignore && (len([]rune(r)) < 5 || len(r) > 300) {
		return apperr.Validation([]apperr.Problem{{Field: "reason", Message: "Alasan wajib diisi (5–300 karakter)."}})
	}
	return s.DB.InTx(ctx, func(ctx context.Context) error {
		var bookID, account, date, status string
		err := s.DB.Q(ctx).QueryRow(ctx, `SELECT s.book_id, l.bank_account, to_char(l.tx_date, 'YYYY-MM-DD'), l.status FROM acct.statement_line l
			JOIN acct.statement s ON s.id = l.statement_id WHERE l.id = $1 FOR UPDATE OF l`, id).Scan(&bookID, &account, &date, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound()
		}
		if err != nil {
			return err
		}
		b, err := s.bookByID(ctx, u, bookID)
		if err != nil {
			return apperr.NotFound()
		}
		if err := s.notFrozen(ctx, b, account, date); err != nil {
			return err
		}
		if ignore && status != "open" || !ignore && status != "ignored" {
			return apperr.Conflict("RECON_STALE", "Baris ini tidak dalam keadaan yang bisa diubah; muat ulang.")
		}
		next, note := "ignored", any(r)
		if !ignore {
			next, note = "open", nil
		}
		if _, err := s.DB.Q(ctx).Exec(ctx, `UPDATE acct.statement_line SET status = $2, ignore_reason = $3 WHERE id = $1`, id, next, note); err != nil {
			return err
		}
		return s.audit(ctx, u, "recon."+map[bool]string{true: "ignored", false: "restored"}[ignore], "statement_line", id, bookID,
			fmt.Sprintf("Mutasi %s %s %s", account, date, map[bool]string{true: "diabaikan: " + r, false: "dikembalikan"}[ignore]), nil)
	})
}

// Reconciliation is an account's reconciliation as of a period's end.
type Reconciliation struct {
	Account          pm.BankAccount `json:"account"`
	Currency         string         `json:"currency"`
	PeriodID         string         `json:"periodId"`
	PeriodLabel      string         `json:"periodLabel"`
	AsOf             string         `json:"asOf"`
	StatementBalance *money.Cents   `json:"statementBalance"` // the last known bank balance up to AsOf
	StatementDate    *string        `json:"statementDate"`
	BookBalance      money.Cents    `json:"bookBalance"`
	OpenBank         []StatementRow `json:"openBank"` // in the bank, not in the books
	OpenBook         []BookItem     `json:"openBook"` // in the books, not in the bank
	Matched          []MatchView    `json:"matched"`
	Ignored          []StatementRow `json:"ignored"`
	// Bank + book-only items = book + bank-only items; the difference must be zero to close.
	OpenBankNet money.Cents  `json:"openBankNet"`
	OpenBookNet money.Cents  `json:"openBookNet"`
	Difference  *money.Cents `json:"difference"`
	Closed      *ReconClose  `json:"closed"`
	CanClose    bool         `json:"canClose"`
	Blocker     string       `json:"blocker,omitempty"`
}

// MatchView is a match with its rows and journals.
type MatchView struct {
	ID       string         `json:"id"`
	Kind     string         `json:"kind"`
	Rule     *string        `json:"rule"`
	Amount   money.Cents    `json:"amount"`
	Rows     []StatementRow `json:"rows"`
	Journals []BookItem     `json:"journals"`
}

// ReconClose is a closed reconciliation.
type ReconClose struct {
	ClosedAt   time.Time `json:"closedAt"`
	ClosedBy   string    `json:"closedBy"`
	ClosedName *string   `json:"closedByName"`
	Note       *string   `json:"note"`
}

// periodOfMonth finds the period of a book for "YYYY-MM" (or the period containing today).
func (s *Service) periodOfMonth(ctx context.Context, tid string, b Book, month string) (Period, error) {
	d := Today(s.now())
	if strings.TrimSpace(month) != "" {
		t, err := time.Parse("2006-01", strings.TrimSpace(month))
		if err != nil {
			return Period{}, apperr.Validation([]apperr.Problem{{Field: "period", Message: "Periode berformat YYYY-MM."}})
		}
		d = t
	}
	p, err := s.periodOn(ctx, b, d, s.softDays(ctx, tid))
	if errors.Is(err, errBeforeStart) {
		return p, apperr.Validation([]apperr.Problem{{Field: "period", Message: fmt.Sprintf("Sebelum buku dimulai (%s).", b.BookStartDate)}})
	}
	return p, err
}

// Reconcile is an account's reconciliation for a period.
func (s *Service) Reconcile(ctx context.Context, bookKey, account, month string) (Reconciliation, error) {
	u, err := access.Require(ctx, "acct.reconciliation", "read")
	if err != nil {
		return Reconciliation{}, err
	}
	ctx = pm.WithMemo(ctx)
	b, err := s.book(ctx, u, strings.TrimSpace(bookKey))
	if err != nil {
		return Reconciliation{}, err
	}
	acc, gl, err := s.recAccount(ctx, u.TenantID, account)
	if err != nil {
		return Reconciliation{}, err
	}
	p, err := s.periodOfMonth(ctx, u.TenantID, b, month)
	if err != nil {
		return Reconciliation{}, err
	}
	return s.reconcile(ctx, b, acc, gl, p)
}

func (s *Service) reconcile(ctx context.Context, b Book, acc pm.BankAccount, gl pm.Account, p Period) (Reconciliation, error) {
	r := Reconciliation{Account: acc, Currency: acc.CurrencyISO, PeriodID: p.ID, PeriodLabel: p.Label(), AsOf: p.End}
	var bal *int64
	var date *string
	err := s.DB.Q(ctx).QueryRow(ctx, `SELECT (balance * 100)::bigint, to_char(tx_date, 'YYYY-MM-DD') FROM acct.statement_line
		WHERE bank_account = $1 AND tx_date <= $2::date AND balance IS NOT NULL ORDER BY tx_date DESC, line_no DESC LIMIT 1`, acc.Code, p.End).Scan(&bal, &date)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return r, err
	}
	if bal == nil { // a statement without a balance column: its closing balance
		err = s.DB.Q(ctx).QueryRow(ctx, `SELECT (closing_balance * 100)::bigint, to_char(date_to, 'YYYY-MM-DD') FROM acct.statement WHERE bank_account = $1 AND book_id = $2
			AND date_to <= $3::date AND closing_balance IS NOT NULL ORDER BY date_to DESC LIMIT 1`, acc.Code, b.ID, p.End).Scan(&bal, &date)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return r, err
		}
	}
	if bal != nil {
		c := money.Cents(*bal)
		r.StatementBalance, r.StatementDate = &c, date
	}
	var book int64
	if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT coalesce(sum(CASE WHEN l.debit > 0 THEN l.amount_tx ELSE -l.amount_tx END) * 100, 0)::bigint
		FROM acct.journal_line l JOIN acct.journal j ON j.id = l.journal_id WHERE j.book_id = $1 AND l.account_id = $2 AND j.status = 'posted'
		AND l.currency = $3 AND j.accounting_date <= $4::date`, b.ID, gl.ID, acc.CurrencyISO, p.End).Scan(&book); err != nil {
		return r, err
	}
	r.BookBalance = money.Cents(book)
	if r.OpenBank, err = s.statementRows(ctx, `l.bank_account = $1 AND l.status = 'open' AND l.tx_date <= $2::date`, acc.Code, p.End); err != nil {
		return r, err
	}
	if r.Ignored, err = s.statementRows(ctx, `l.bank_account = $1 AND l.status = 'ignored' AND l.tx_date BETWEEN $2::date AND $3::date`, acc.Code, p.Start, p.End); err != nil {
		return r, err
	}
	if r.OpenBook, err = s.bookItems(ctx, b.ID, gl.ID, acc.CurrencyISO, p.End, true); err != nil {
		return r, err
	}
	for _, x := range r.OpenBank {
		r.OpenBankNet += x.Credit - x.Debit
	}
	for _, x := range r.OpenBook {
		r.OpenBookNet += x.Amount
	}
	// matched in the period: by the rows' dates
	all, err := s.bookItems(ctx, b.ID, gl.ID, acc.CurrencyISO, "", false)
	if err != nil {
		return r, err
	}
	byMatch := map[string][]BookItem{}
	for _, it := range all {
		if it.MatchID != nil {
			byMatch[*it.MatchID] = append(byMatch[*it.MatchID], it)
		}
	}
	rows, err := s.DB.Q(ctx).Query(ctx, `SELECT m.id, m.kind, m.rule, (m.amount * 100)::bigint FROM acct.recon_match m
		WHERE m.bank_account = $1 AND m.book_id = $2 AND EXISTS (SELECT 1 FROM acct.statement_line l WHERE l.match_id = m.id AND l.tx_date BETWEEN $3::date AND $4::date)
		ORDER BY m.created_at`, acc.Code, b.ID, p.Start, p.End)
	if err != nil {
		return r, err
	}
	r.Matched, err = pgx.CollectRows(rows, func(x pgx.CollectableRow) (MatchView, error) {
		var m MatchView
		var a int64
		err := x.Scan(&m.ID, &m.Kind, &m.Rule, &a)
		m.Amount = money.Cents(a)
		return m, err
	})
	if err != nil {
		return r, err
	}
	for i := range r.Matched {
		if r.Matched[i].Rows, err = s.statementRows(ctx, `l.match_id = $1`, r.Matched[i].ID); err != nil {
			return r, err
		}
		r.Matched[i].Journals = byMatch[r.Matched[i].ID]
		if r.Matched[i].Journals == nil {
			r.Matched[i].Journals = []BookItem{}
		}
	}
	if r.Matched == nil {
		r.Matched = []MatchView{}
	}
	if r.StatementBalance != nil {
		d := (*r.StatementBalance + r.OpenBookNet) - (r.BookBalance + r.OpenBankNet)
		r.Difference = &d
	}
	var c ReconClose
	switch err := s.DB.Q(ctx).QueryRow(ctx, `SELECT r.closed_at, r.closed_by, a.name, r.note FROM acct.recon_period r LEFT JOIN acct.actor a ON a.user_id = r.closed_by
		WHERE r.bank_account = $1 AND r.period_id = $2`, acc.Code, p.ID).Scan(&c.ClosedAt, &c.ClosedBy, &c.ClosedName, &c.Note); {
	case err == nil:
		r.Closed = &c
	case !errors.Is(err, pgx.ErrNoRows):
		return r, err
	}
	switch {
	case r.Closed != nil:
		r.Blocker = "Sudah ditutup."
	case r.StatementDate == nil || *r.StatementDate < p.End && !s.statementCovers(ctx, acc.Code, p.End):
		r.Blocker = fmt.Sprintf("Mutasi sampai %s belum diimpor.", p.end().Format("02/01/2006"))
	case r.Difference == nil || *r.Difference != 0:
		r.Blocker = "Masih ada selisih; cocokkan, abaikan, atau buat Kas Masuk/Keluar untuk mutasi yang belum dicatat."
	default:
		r.CanClose = true
	}
	return r, nil
}

// statementCovers: a statement of the account runs to the date (its last row may be earlier: no movement after).
func (s *Service) statementCovers(ctx context.Context, account, date string) bool {
	var ok bool
	_ = s.DB.Q(ctx).QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM acct.statement WHERE bank_account = $1 AND date_to >= $2::date)`, account, date).Scan(&ok)
	return ok
}

// CloseReconciliation closes (or reopens) an account's reconciliation of a period.
func (s *Service) CloseReconciliation(ctx context.Context, bookKey, account, month, note string, reopen bool) (Reconciliation, error) {
	u, err := access.Require(ctx, "acct.reconciliation", "approve")
	if err != nil {
		return Reconciliation{}, err
	}
	ctx = pm.WithMemo(ctx)
	b, err := s.book(ctx, u, strings.TrimSpace(bookKey))
	if err != nil {
		return Reconciliation{}, err
	}
	acc, gl, err := s.recAccount(ctx, u.TenantID, account)
	if err != nil {
		return Reconciliation{}, err
	}
	p, err := s.periodOfMonth(ctx, u.TenantID, b, month)
	if err != nil {
		return Reconciliation{}, err
	}
	err = s.DB.InTx(ctx, func(ctx context.Context) error {
		if _, err := s.DB.Q(ctx).Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('acct.recon.' || $1, 0))`, acc.Code); err != nil {
			return err
		}
		if reopen {
			if p.GL == Closed {
				return apperr.Conflict("PERIOD_CLOSED", fmt.Sprintf("%s sudah ditutup; buka ulang periodenya dulu.", p.Label()))
			}
			tag, err := s.DB.Q(ctx).Exec(ctx, `DELETE FROM acct.recon_period WHERE bank_account = $1 AND period_id = $2`, acc.Code, p.ID)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return apperr.Conflict("RECON_OPEN", "Rekonsiliasi periode ini belum ditutup.")
			}
			return s.audit(ctx, u, "recon.reopened", "recon_period", p.ID, b.ID, fmt.Sprintf("Rekonsiliasi %s %s dibuka kembali", acc.Name, p.Label()), nil)
		}
		r, err := s.reconcile(ctx, b, acc, gl, p)
		if err != nil {
			return err
		}
		if !r.CanClose {
			return apperr.Conflict("RECON_NOT_READY", r.Blocker)
		}
		if _, err := s.DB.Q(ctx).Exec(ctx, `INSERT INTO acct.recon_period (book_id, bank_account, period_id, statement_balance, book_balance, open_bank, open_book,
			closed_by, note) VALUES ($1, $2, $3, $4::numeric / 100, $5::numeric / 100, $6, $7, $8, $9)`, b.ID, acc.Code, p.ID, int64(*r.StatementBalance),
			int64(r.BookBalance), len(r.OpenBank), len(r.OpenBook), u.ID, nullIf(note)); err != nil {
			return err
		}
		return s.audit(ctx, u, "recon.closed", "recon_period", p.ID, b.ID, fmt.Sprintf("Rekonsiliasi %s %s ditutup: bank %s, buku %s", acc.Name, p.Label(), *r.StatementBalance, r.BookBalance), nil)
	})
	if err != nil {
		return Reconciliation{}, err
	}
	return s.reconcile(ctx, b, acc, gl, p)
}

// CashPosition is an account's position.
type CashPosition struct {
	Code          string       `json:"code"`
	Name          string       `json:"name"`
	Kind          string       `json:"kind"`
	Currency      string       `json:"currency"`
	GLAccountNo   *string      `json:"glAccountNo"`
	BookBalance   money.Cents  `json:"bookBalance"`     // in the account's currency
	BookBalanceFn money.Cents  `json:"bookBalanceBase"` // in the book's currency
	BankBalance   *money.Cents `json:"bankBalance"`
	BankDate      *string      `json:"bankDate"`
	OpenBank      int          `json:"openBank"`
	OpenBook      int          `json:"openBook"`
	Ceiling       *float64     `json:"cashCeiling"`
	Warning       string       `json:"warning,omitempty"`
}

// Positions are the bank accounts and cash boxes of a book with their balances.
func (s *Service) Positions(ctx context.Context, bookKey string) ([]CashPosition, error) {
	u, err := signedIn(ctx)
	if err != nil {
		return nil, err
	}
	if !access.Can(u, "acct.cash", "read") && !access.Can(u, "acct.reconciliation", "read") && !access.Can(u, "acct.report", "read") {
		return nil, apperr.Forbidden()
	}
	ctx = pm.WithMemo(ctx)
	b, err := s.book(ctx, u, strings.TrimSpace(bookKey))
	if err != nil {
		return nil, err
	}
	accs, err := s.PM.BankAccounts(ctx, u.TenantID)
	if err != nil {
		return nil, err
	}
	out := []CashPosition{}
	for _, a := range accs {
		if !a.Active || a.GLAccountCode == nil {
			continue
		}
		gl, err := s.PM.Account(ctx, u.TenantID, *a.GLAccountCode)
		if errors.Is(err, pm.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		cur := a.CurrencyISO
		if cur == "" {
			cur = "IDR"
		}
		x := CashPosition{Code: a.Code, Name: a.Name, Kind: a.Kind, Currency: cur, GLAccountNo: a.GLAccountNo, Ceiling: a.CashCeiling}
		var tx, base int64
		if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT coalesce(sum(CASE WHEN currency = $3 THEN debit_tx - credit_tx ELSE 0 END) * 100, 0)::bigint,
			coalesce(sum(debit - credit) * 100, 0)::bigint FROM acct.balance WHERE book_id = $1 AND account_id = $2`, b.ID, gl.ID, cur).Scan(&tx, &base); err != nil {
			return nil, err
		}
		x.BookBalance, x.BookBalanceFn = money.Cents(tx), money.Cents(base)
		var bal *int64
		_ = s.DB.Q(ctx).QueryRow(ctx, `SELECT (balance * 100)::bigint, to_char(tx_date, 'YYYY-MM-DD') FROM acct.statement_line WHERE bank_account = $1 AND balance IS NOT NULL
			ORDER BY tx_date DESC, line_no DESC LIMIT 1`, a.Code).Scan(&bal, &x.BankDate)
		if bal != nil {
			c := money.Cents(*bal)
			x.BankBalance = &c
		}
		if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT count(*) FROM acct.statement_line WHERE bank_account = $1 AND status = 'open'`, a.Code).Scan(&x.OpenBank); err != nil {
			return nil, err
		}
		items, err := s.bookItems(ctx, b.ID, gl.ID, cur, "", true)
		if err != nil {
			return nil, err
		}
		x.OpenBook = len(items)
		if a.Kind == "cash" && a.CashCeiling != nil && float64(x.BookBalance)/100 > *a.CashCeiling {
			x.Warning = fmt.Sprintf("Saldo melebihi plafon kas kecil %s.", money.Cents(int64(*a.CashCeiling*100)))
		}
		out = append(out, x)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
	return out, nil
}

// reconChecklist is the closing checklist's bank reconciliation item of a period: blocking for the accounts whose
// statements are imported (reconciliation in use); an account that moved but never had a statement is a warning.
func (s *Service) reconChecklist(ctx context.Context, tid string, p Period) ([]CheckItem, error) {
	accs, err := s.PM.BankAccounts(ctx, tid)
	if err != nil {
		return nil, nil // Portal Master unreachable: the item is left out rather than blocking the checklist
	}
	var missing, unstarted []string
	for _, a := range accs {
		if !a.Active || a.Kind == "cash" || a.GLAccountCode == nil {
			continue
		}
		gl, err := s.PM.Account(ctx, tid, *a.GLAccountCode)
		if err != nil {
			continue
		}
		var moved, imported, closed bool
		if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM acct.journal_line l JOIN acct.journal j ON j.id = l.journal_id
			WHERE j.book_id = $1 AND l.account_id = $2 AND j.status = 'posted' AND j.accounting_date <= $3::date),
			EXISTS (SELECT 1 FROM acct.statement WHERE bank_account = $4 AND book_id = $1),
			EXISTS (SELECT 1 FROM acct.recon_period WHERE bank_account = $4 AND period_id = $5)`, p.BookID, gl.ID, p.End, a.Code, p.ID).Scan(&moved, &imported, &closed); err != nil {
			return nil, err
		}
		switch {
		case closed || !moved:
		case imported:
			missing = append(missing, a.Name)
		default:
			unstarted = append(unstarted, a.Name)
		}
	}
	out := []CheckItem{{"bank_recon", "Rekonsiliasi bank periode ini ditutup", len(missing) == 0, strings.Join(missing, ", "), true}}
	if len(missing) == 0 {
		out[0].Detail = "Semua rekening dengan mutasi terimpor sudah direkonsiliasi"
	}
	if len(unstarted) > 0 {
		out = append(out, CheckItem{"bank_recon_unstarted", "Rekening tanpa mutasi bank terimpor", false, strings.Join(unstarted, ", "), false})
	}
	return out, nil
}
