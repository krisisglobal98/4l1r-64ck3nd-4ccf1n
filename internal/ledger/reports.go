package ledger

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"alir.local/acct-service/internal/money"
	"alir.local/acct-service/internal/platform/access"
	"alir.local/acct-service/internal/platform/apperr"
	"alir.local/acct-service/internal/pm"
)

// ReportQuery is what every report takes: a book, dates, dimension filters (alias → value code).
type ReportQuery struct {
	Book    string
	From    string
	To      string
	Account string
	Dims    map[string]string
}

// TypeLabels name the account types (as Portal Master's Bagan Akun does).
var TypeLabels = map[string]string{
	"cash_bank": "Kas & Bank", "receivable": "Piutang Usaha", "inventory": "Persediaan", "other_current_asset": "Aset Lancar Lainnya",
	"fixed_asset": "Aset Tetap", "accumulated_depreciation": "Akumulasi Penyusutan", "other_asset": "Aset Lainnya", "payable": "Utang Usaha",
	"other_current_liability": "Utang Lancar Lainnya", "long_term_liability": "Utang Jangka Panjang", "equity": "Ekuitas", "revenue": "Pendapatan",
	"cogs": "Harga Pokok Penjualan", "expense": "Beban", "other_income": "Pendapatan Lain-lain", "other_expense": "Beban Lain-lain",
}

var typeOrder = []string{"cash_bank", "receivable", "inventory", "other_current_asset", "fixed_asset", "accumulated_depreciation", "other_asset",
	"payable", "other_current_liability", "long_term_liability", "equity", "revenue", "cogs", "expense", "other_income", "other_expense"}

func typeRank(t string) int {
	for i, x := range typeOrder {
		if x == t {
			return i
		}
	}
	return len(typeOrder)
}

// reportBook reads the book and the filters of a report the caller may run.
func (s *Service) reportBook(ctx context.Context, q ReportQuery) (access.User, Book, string, []any, error) {
	u, err := access.Require(ctx, "acct.report", "read")
	if err != nil {
		return u, Book{}, "", nil, err
	}
	if strings.TrimSpace(q.Book) == "" {
		return u, Book{}, "", nil, apperr.Validation([]apperr.Problem{{Field: "book", Message: "Pilih buku (badan hukum)."}})
	}
	b, err := s.book(ctx, u, q.Book)
	if err != nil {
		return u, b, "", nil, err
	}
	cond, args := dimFilter(q.Dims)
	return u, b, cond, args, nil
}

// dimFilter is the SQL condition (on dim_set d) of dimension filters; its arguments are numbered from $4 (every
// report passes the book, the start and the end date first).
func dimFilter(dims map[string]string) (string, []any) {
	var conds []string
	var args []any
	keys := make([]string, 0, len(dims))
	for k := range dims {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := strings.TrimSpace(dims[k])
		if v == "" {
			continue
		}
		f, _ := json.Marshal(map[string]any{strings.ToUpper(k): map[string]string{"code": v}})
		args = append(args, string(f))
		conds = append(conds, fmt.Sprintf("d.dims @> $%d::jsonb", 2+len(args)+1))
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " AND " + strings.Join(conds, " AND "), args
}

func dates(q ReportQuery, b Book, now time.Time) (time.Time, time.Time, error) {
	to := Today(now)
	if q.To != "" {
		t, err := ParseDay(q.To)
		if err != nil {
			return to, to, apperr.Validation([]apperr.Problem{{Field: "to", Message: "Tanggal berformat YYYY-MM-DD."}})
		}
		to = t
	}
	from := time.Date(FiscalYear(to, b.FiscalYearStartMonth), time.Month(b.FiscalYearStartMonth), 1, 0, 0, 0, 0, time.UTC)
	if q.From != "" {
		t, err := ParseDay(q.From)
		if err != nil {
			return from, to, apperr.Validation([]apperr.Problem{{Field: "from", Message: "Tanggal berformat YYYY-MM-DD."}})
		}
		from = t
	}
	if to.Before(from) {
		return from, to, apperr.Validation([]apperr.Problem{{Field: "to", Message: "Tanggal akhir tidak boleh sebelum tanggal awal."}})
	}
	return from, to, nil
}

// TBRow is an account of the trial balance (amounts: debit positive, credit negative for opening and closing).
type TBRow struct {
	AccountID   string      `json:"accountId"`
	AccountCode string      `json:"accountCode"`
	AccountNo   string      `json:"accountNo"`
	AccountName string      `json:"accountName"`
	AccountType string      `json:"accountType"`
	TypeLabel   string      `json:"typeLabel"`
	Opening     money.Cents `json:"opening"`
	Debit       money.Cents `json:"debit"`
	Credit      money.Cents `json:"credit"`
	Closing     money.Cents `json:"closing"`
}

// TrialBalance is the trial balance of a book between two dates.
type TrialBalance struct {
	Book     string      `json:"book"`
	BookName string      `json:"bookName"`
	Currency string      `json:"currency"`
	From     string      `json:"from"`
	To       string      `json:"to"`
	Rows     []TBRow     `json:"rows"`
	Opening  money.Cents `json:"opening"`
	Debit    money.Cents `json:"debit"`
	Credit   money.Cents `json:"credit"`
	Closing  money.Cents `json:"closing"`
}

func (s *Service) TrialBalance(ctx context.Context, q ReportQuery) (TrialBalance, error) {
	ctx = pm.WithMemo(ctx)
	_, b, cond, args, err := s.reportBook(ctx, q)
	if err != nil {
		return TrialBalance{}, err
	}
	from, to, err := dates(q, b, s.now())
	if err != nil {
		return TrialBalance{}, err
	}
	all := append([]any{b.ID, from.Format(day), to.Format(day)}, args...)
	rows, err := s.DB.Q(ctx).Query(ctx, `SELECT l.account_id, min(l.account_code), min(l.account_no), min(l.account_name), min(l.account_type),
		(coalesce(sum(l.debit - l.credit) FILTER (WHERE j.accounting_date < $2::date), 0) * 100)::bigint,
		(coalesce(sum(l.debit) FILTER (WHERE j.accounting_date BETWEEN $2::date AND $3::date), 0) * 100)::bigint,
		(coalesce(sum(l.credit) FILTER (WHERE j.accounting_date BETWEEN $2::date AND $3::date), 0) * 100)::bigint
		FROM acct.journal_line l JOIN acct.journal j ON j.id = l.journal_id JOIN acct.dim_set d ON d.id = l.dim_set_id
		WHERE j.book_id = $1 AND j.status = 'posted' AND j.accounting_date <= $3::date`+cond+`
		GROUP BY l.account_id ORDER BY 3`, all...)
	if err != nil {
		return TrialBalance{}, err
	}
	tb := TrialBalance{Book: b.Abbreviation, BookName: b.Name, Currency: b.Currency, From: from.Format(day), To: to.Format(day), Rows: []TBRow{}}
	for rows.Next() {
		var r TBRow
		var o, d, c int64
		if err := rows.Scan(&r.AccountID, &r.AccountCode, &r.AccountNo, &r.AccountName, &r.AccountType, &o, &d, &c); err != nil {
			rows.Close()
			return tb, err
		}
		r.Opening, r.Debit, r.Credit = money.Cents(o), money.Cents(d), money.Cents(c)
		r.Closing = r.Opening + r.Debit - r.Credit
		r.TypeLabel = TypeLabels[r.AccountType]
		if r.Opening == 0 && r.Debit == 0 && r.Credit == 0 {
			continue
		}
		tb.Rows = append(tb.Rows, r)
		tb.Opening += r.Opening
		tb.Debit += r.Debit
		tb.Credit += r.Credit
		tb.Closing += r.Closing
	}
	rows.Close()
	return tb, rows.Err()
}

// LedgerEntry is one line of an account's ledger.
type LedgerEntry struct {
	Date        string      `json:"date"`
	JournalID   string      `json:"journalId"`
	Number      string      `json:"number"`
	Kind        string      `json:"kind"`
	Description string      `json:"description"`
	Reference   *string     `json:"reference"`
	Dims        []string    `json:"dims"`
	Debit       money.Cents `json:"debit"`
	Credit      money.Cents `json:"credit"`
	Balance     money.Cents `json:"balance"`
	Currency    string      `json:"currency"`
	AmountTx    money.Cents `json:"amountTx"`
	SourceDocNo *string     `json:"sourceDocNo"`
	SourceLink  *string     `json:"sourceLink"`
}

// Ledger is an account's general ledger between two dates.
type Ledger struct {
	Book        string        `json:"book"`
	Currency    string        `json:"currency"`
	AccountCode string        `json:"accountCode"`
	AccountNo   string        `json:"accountNo"`
	AccountName string        `json:"accountName"`
	From        string        `json:"from"`
	To          string        `json:"to"`
	Opening     money.Cents   `json:"opening"`
	Debit       money.Cents   `json:"debit"`
	Credit      money.Cents   `json:"credit"`
	Closing     money.Cents   `json:"closing"`
	Entries     []LedgerEntry `json:"entries"`
}

func (s *Service) Ledger(ctx context.Context, q ReportQuery) (Ledger, error) {
	ctx = pm.WithMemo(ctx)
	u, b, cond, args, err := s.reportBook(ctx, q)
	if err != nil {
		return Ledger{}, err
	}
	from, to, err := dates(q, b, s.now())
	if err != nil {
		return Ledger{}, err
	}
	if strings.TrimSpace(q.Account) == "" {
		return Ledger{}, apperr.Validation([]apperr.Problem{{Field: "account", Message: "Pilih akun."}})
	}
	a, err := s.PM.Account(ctx, u.TenantID, q.Account)
	if err != nil {
		return Ledger{}, apperr.Validation([]apperr.Problem{{Field: "account", Message: fmt.Sprintf("Akun %s tidak ditemukan.", q.Account)}})
	}
	lg := Ledger{Book: b.Abbreviation, Currency: b.Currency, AccountCode: a.Code, AccountNo: a.AccountNo, AccountName: a.Name, From: from.Format(day), To: to.Format(day), Entries: []LedgerEntry{}}
	// the account filter takes the argument after the dimension filters
	all := append([]any{b.ID, from.Format(day), to.Format(day)}, args...)
	all = append(all, a.ID)
	acc := fmt.Sprintf("$%d", len(all))
	var o int64
	if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT (coalesce(sum(l.debit - l.credit), 0) * 100)::bigint FROM acct.journal_line l JOIN acct.journal j ON j.id = l.journal_id
		JOIN acct.dim_set d ON d.id = l.dim_set_id WHERE j.book_id = $1 AND j.status = 'posted' AND j.accounting_date < $2::date AND $3::date IS NOT NULL
		AND l.account_id = `+acc+cond, all...).Scan(&o); err != nil {
		return lg, err
	}
	lg.Opening = money.Cents(o)
	rows, err := s.DB.Q(ctx).Query(ctx, `SELECT to_char(j.accounting_date, 'YYYY-MM-DD'), j.id, j.number, j.kind, coalesce(l.description, j.description), l.reference, d.dims,
		(l.debit * 100)::bigint, (l.credit * 100)::bigint, l.currency, (l.amount_tx * 100)::bigint, j.source_doc_no, j.source_link
		FROM acct.journal_line l JOIN acct.journal j ON j.id = l.journal_id JOIN acct.dim_set d ON d.id = l.dim_set_id
		WHERE j.book_id = $1 AND j.status = 'posted' AND j.accounting_date BETWEEN $2::date AND $3::date AND l.account_id = `+acc+cond+`
		ORDER BY j.accounting_date, j.posted_at, l.line_no LIMIT 5001`, all...)
	if err != nil {
		return lg, err
	}
	bal := lg.Opening
	for rows.Next() {
		var e LedgerEntry
		var dims []byte
		var d, c, tx int64
		if err := rows.Scan(&e.Date, &e.JournalID, &e.Number, &e.Kind, &e.Description, &e.Reference, &dims, &d, &c, &e.Currency, &tx, &e.SourceDocNo, &e.SourceLink); err != nil {
			rows.Close()
			return lg, err
		}
		e.Debit, e.Credit, e.AmountTx = money.Cents(d), money.Cents(c), money.Cents(tx)
		bal += e.Debit - e.Credit
		e.Balance = bal
		var set dimSet
		_ = json.Unmarshal(dims, &set)
		for k, v := range set {
			e.Dims = append(e.Dims, k+": "+v.Name)
		}
		sort.Strings(e.Dims)
		lg.Debit += e.Debit
		lg.Credit += e.Credit
		lg.Entries = append(lg.Entries, e)
	}
	rows.Close()
	if len(lg.Entries) > 5000 {
		return lg, apperr.Conflict("TOO_MANY", "Lebih dari 5.000 baris; persempit tanggal atau saring dengan dimensi.")
	}
	lg.Closing = lg.Opening + lg.Debit - lg.Credit
	return lg, rows.Err()
}

// StatementLine is an account (or a computed line) of a financial statement; Amount is in the statement's natural sign
// (assets and expenses as debit balances, liabilities, equity and income as credit balances).
type StatementLine struct {
	AccountCode string      `json:"accountCode,omitempty"`
	AccountNo   string      `json:"accountNo,omitempty"`
	Name        string      `json:"name"`
	Amount      money.Cents `json:"amount"`
}

// StatementSection is a group of a statement (an account type or a computed group).
type StatementSection struct {
	Key   string          `json:"key"`
	Label string          `json:"label"`
	Lines []StatementLine `json:"lines"`
	Total money.Cents     `json:"total"`
}

// Statement is a balance sheet or a profit and loss statement.
type Statement struct {
	Kind     string                 `json:"kind"`
	Book     string                 `json:"book"`
	BookName string                 `json:"bookName"`
	Standard string                 `json:"reportingStandard"`
	Currency string                 `json:"currency"`
	From     string                 `json:"from,omitempty"`
	To       string                 `json:"to"`
	Sections []StatementSection     `json:"sections"`
	Totals   map[string]money.Cents `json:"totals"`
}

type accBal struct {
	code, no, name, typ string
	net                 money.Cents // debit − credit
	currentYear         money.Cents
}

func (s *Service) balances(ctx context.Context, b Book, from, to time.Time, cond string, args []any, excludeClosing bool, fyStart time.Time) ([]accBal, error) {
	ex := ""
	if excludeClosing {
		ex = ` AND j.kind <> 'closing' AND NOT (j.kind = 'reversal' AND EXISTS (SELECT 1 FROM acct.journal c WHERE c.id = j.reverses_id AND c.kind = 'closing'))`
	}
	all := append([]any{b.ID, from.Format(day), to.Format(day)}, args...)
	all = append(all, fyStart.Format(day))
	fy := fmt.Sprintf("$%d", len(all))
	rows, err := s.DB.Q(ctx).Query(ctx, `SELECT min(l.account_code), min(l.account_no), min(l.account_name), min(l.account_type),
		((sum(l.debit) - sum(l.credit)) * 100)::bigint,
		(coalesce(sum(l.debit - l.credit) FILTER (WHERE j.accounting_date >= `+fy+`::date), 0) * 100)::bigint
		FROM acct.journal_line l JOIN acct.journal j ON j.id = l.journal_id JOIN acct.dim_set d ON d.id = l.dim_set_id
		WHERE j.book_id = $1 AND j.status = 'posted' AND j.accounting_date BETWEEN $2::date AND $3::date`+ex+cond+`
		GROUP BY l.account_id ORDER BY 2`, all...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (accBal, error) {
		var x accBal
		var n, cy int64
		err := r.Scan(&x.code, &x.no, &x.name, &x.typ, &n, &cy)
		x.net, x.currentYear = money.Cents(n), money.Cents(cy)
		return x, err
	})
}

var debitTypes = map[string]bool{"cash_bank": true, "receivable": true, "inventory": true, "other_current_asset": true, "fixed_asset": true,
	"accumulated_depreciation": true, "other_asset": true, "cogs": true, "expense": true, "other_expense": true}

// BalanceSheet is the balance sheet of a book on a date: assets, liabilities, equity with the current year's result and
// any earlier result not yet closed to retained earnings.
func (s *Service) BalanceSheet(ctx context.Context, q ReportQuery) (Statement, error) {
	ctx = pm.WithMemo(ctx)
	_, b, cond, args, err := s.reportBook(ctx, q)
	if err != nil {
		return Statement{}, err
	}
	_, to, err := dates(q, b, s.now())
	if err != nil {
		return Statement{}, err
	}
	fyStart := time.Date(FiscalYear(to, b.FiscalYearStartMonth), time.Month(b.FiscalYearStartMonth), 1, 0, 0, 0, 0, time.UTC)
	list, err := s.balances(ctx, b, time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC), to, cond, args, false, fyStart)
	if err != nil {
		return Statement{}, err
	}
	st := Statement{Kind: "balance_sheet", Book: b.Abbreviation, BookName: b.Name, Standard: b.ReportingStandard, Currency: b.Currency, To: to.Format(day), Totals: map[string]money.Cents{}}
	secs := map[string]*StatementSection{}
	var current, earlier money.Cents
	for _, x := range list {
		if contains(incomeTypes, x.typ) {
			current += -x.currentYear
			earlier += -(x.net - x.currentYear)
			continue
		}
		// assets read as debit balances (accumulated depreciation then shows negative); liabilities and equity as credit
		amt := x.net
		if !debitTypes[x.typ] {
			amt = -x.net
		}
		sec := secs[x.typ]
		if sec == nil {
			sec = &StatementSection{Key: x.typ, Label: TypeLabels[x.typ]}
			secs[x.typ] = sec
		}
		if amt != 0 {
			sec.Lines = append(sec.Lines, StatementLine{x.code, x.no, x.name, amt})
			sec.Total += amt
		}
	}
	eq := secs["equity"]
	if eq == nil {
		eq = &StatementSection{Key: "equity", Label: TypeLabels["equity"]}
		secs["equity"] = eq
	}
	if earlier != 0 {
		eq.Lines = append(eq.Lines, StatementLine{Name: "Laba (rugi) tahun lalu belum ditutup", Amount: earlier})
		eq.Total += earlier
	}
	eq.Lines = append(eq.Lines, StatementLine{Name: "Laba (rugi) tahun berjalan", Amount: current})
	eq.Total += current
	keys := make([]string, 0, len(secs))
	for k := range secs {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return typeRank(keys[i]) < typeRank(keys[j]) })
	for _, k := range keys {
		sec := secs[k]
		if sec.Lines == nil {
			sec.Lines = []StatementLine{}
		}
		st.Sections = append(st.Sections, *sec)
		switch {
		case debitTypes[k]:
			st.Totals["assets"] += sec.Total
		case k == "equity":
			st.Totals["equity"] += sec.Total
		default:
			st.Totals["liabilities"] += sec.Total
		}
	}
	st.Totals["liabilitiesAndEquity"] = st.Totals["liabilities"] + st.Totals["equity"]
	st.Totals["difference"] = st.Totals["assets"] - st.Totals["liabilitiesAndEquity"]
	return st, nil
}

// ProfitLoss is the profit and loss statement of a book between two dates (closing journals left out).
func (s *Service) ProfitLoss(ctx context.Context, q ReportQuery) (Statement, error) {
	ctx = pm.WithMemo(ctx)
	_, b, cond, args, err := s.reportBook(ctx, q)
	if err != nil {
		return Statement{}, err
	}
	from, to, err := dates(q, b, s.now())
	if err != nil {
		return Statement{}, err
	}
	list, err := s.balances(ctx, b, from, to, cond, args, true, from)
	if err != nil {
		return Statement{}, err
	}
	st := Statement{Kind: "profit_loss", Book: b.Abbreviation, BookName: b.Name, Standard: b.ReportingStandard, Currency: b.Currency, From: from.Format(day), To: to.Format(day), Totals: map[string]money.Cents{}}
	order := []string{"revenue", "cogs", "expense", "other_income", "other_expense"}
	secs := map[string]*StatementSection{}
	for _, k := range order {
		secs[k] = &StatementSection{Key: k, Label: TypeLabels[k], Lines: []StatementLine{}}
	}
	for _, x := range list {
		sec, ok := secs[x.typ]
		if !ok || x.net == 0 {
			continue
		}
		amt := x.net
		if x.typ == "revenue" || x.typ == "other_income" {
			amt = -x.net
		}
		sec.Lines = append(sec.Lines, StatementLine{x.code, x.no, x.name, amt})
		sec.Total += amt
	}
	for _, k := range order {
		st.Sections = append(st.Sections, *secs[k])
	}
	st.Totals["grossProfit"] = secs["revenue"].Total - secs["cogs"].Total
	st.Totals["operatingProfit"] = st.Totals["grossProfit"] - secs["expense"].Total
	st.Totals["netProfit"] = st.Totals["operatingProfit"] + secs["other_income"].Total - secs["other_expense"].Total
	return st, nil
}
