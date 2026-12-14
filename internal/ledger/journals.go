package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"alir.local/acct-service/internal/money"
	"alir.local/acct-service/internal/platform/access"
	"alir.local/acct-service/internal/platform/apperr"
	"alir.local/acct-service/internal/platform/outbox"
	"alir.local/acct-service/internal/pm"
)

// LineInput is a journal line as a form or an event gives it. Debit or Credit is the amount in the line's currency
// (default the book's); a line in another currency needs its rate to the book's currency.
type LineInput struct {
	Account         string            `json:"account"` // code (MCA…) or number (1-1100)
	Debit           string            `json:"debit"`
	Credit          string            `json:"credit"`
	Currency        string            `json:"currency"`
	Rate            string            `json:"rate"`
	Dims            map[string]string `json:"dims"` // alias → value code
	Partner         string            `json:"partner"`
	TaxRegistration string            `json:"taxRegistration"`
	Reference       string            `json:"reference"`
	Description     string            `json:"description"`
	Role            string            `json:"role,omitempty"`
}

// JournalInput is a manual journal (draft) as the form sends it.
type JournalInput struct {
	Book           string      `json:"book"`
	AccountingDate string      `json:"accountingDate"`
	DocumentDate   string      `json:"documentDate"`
	Description    string      `json:"description"`
	AutoReverseOn  string      `json:"autoReverseOn"`
	Period13       bool        `json:"period13"`
	Lines          []LineInput `json:"lines"`
	Version        int         `json:"version"`
}

// Line is a stored journal line.
type Line struct {
	No              int               `json:"lineNo"`
	AccountID       string            `json:"accountId"`
	AccountCode     string            `json:"accountCode"`
	AccountNo       string            `json:"accountNo"`
	AccountName     string            `json:"accountName"`
	AccountType     string            `json:"accountType"`
	Debit           money.Cents       `json:"debit"`
	Credit          money.Cents       `json:"credit"`
	Currency        string            `json:"currency"`
	AmountTx        money.Cents       `json:"amountTx"`
	Rate            string            `json:"rate"`
	Dims            map[string]string `json:"dims"`
	DimNames        map[string]string `json:"dimNames"`
	Partner         *string           `json:"partner"`
	TaxRegistration *string           `json:"taxRegistration"`
	Role            *string           `json:"role"`
	Reference       *string           `json:"reference"`
	Description     *string           `json:"description"`
	dimSetID        string
}

// Journal is a journal with its lines.
type Journal struct {
	ID             string      `json:"id"`
	BookID         string      `json:"bookId"`
	Book           string      `json:"book"` // abbreviation
	PeriodID       string      `json:"periodId"`
	PeriodLabel    string      `json:"periodLabel"`
	Number         *string     `json:"number"`
	Kind           string      `json:"kind"`
	Status         string      `json:"status"`
	AccountingDate string      `json:"accountingDate"`
	DocumentDate   string      `json:"documentDate"`
	Late           bool        `json:"late"`
	Description    string      `json:"description"`
	Total          money.Cents `json:"total"`
	Currency       string      `json:"currency"`
	SourceModule   *string     `json:"sourceModule"`
	SourceDocType  *string     `json:"sourceDocType"`
	SourceDocID    *string     `json:"sourceDocId"`
	SourceDocNo    *string     `json:"sourceDocNo"`
	SourceLink     *string     `json:"sourceLink"`
	EventID        *string     `json:"eventId"`
	ReversesID     *string     `json:"reversesId"`
	ReversesNo     *string     `json:"reversesNo"`
	ReversedByID   *string     `json:"reversedById"`
	ReversedByNo   *string     `json:"reversedByNo"`
	AutoReverseOn  *string     `json:"autoReverseOn"`
	Remark         *string     `json:"remark"`
	CreatedAt      time.Time   `json:"createdAt"`
	CreatedBy      string      `json:"createdBy"`
	CreatedByName  *string     `json:"createdByName"`
	SubmittedAt    *time.Time  `json:"submittedAt"`
	SubmittedBy    *string     `json:"submittedBy"`
	ApprovedAt     *time.Time  `json:"approvedAt"`
	ApprovedBy     *string     `json:"approvedBy"`
	ApprovedByName *string     `json:"approvedByName"`
	PostedAt       *time.Time  `json:"postedAt"`
	PostedBy       *string     `json:"postedBy"`
	PostedByName   *string     `json:"postedByName"`
	Version        int         `json:"version"`
	// Kas & Bank (Phase 2): the cash header of a Kas Masuk / Kas Keluar / Transfer (kept on its reversal).
	CashKind      *string `json:"cashKind"`
	CashAccount   *string `json:"cashAccount"`
	CashAccountTo *string `json:"cashAccountTo"`
	CashParty     *string `json:"cashParty"`
	CashReference *string `json:"cashReference"`
	Lines         []Line  `json:"lines,omitempty"`
	periodNo      int
}

// menu is the menu whose rights act on a journal: Kas & Bank for cash documents and their reversals.
func (j Journal) menu() string {
	if j.CashKind != nil {
		return "acct.cash"
	}
	return "acct.journal"
}

const journalSel = `SELECT j.id, j.book_id, b.abbreviation, b.currency, j.period_id, p.period_no, p.fiscal_year, to_char(p.start_date, 'YYYY-MM-DD'),
	j.number, j.kind, j.status, to_char(j.accounting_date, 'YYYY-MM-DD'), to_char(j.document_date, 'YYYY-MM-DD'), j.late, j.description, (j.total * 100)::bigint,
	j.source_module, j.source_doc_type, j.source_doc_id, j.source_doc_no, j.source_link, j.event_id, j.reverses_id, rv.number, j.reversed_by_id, rb.number,
	to_char(j.auto_reverse_on, 'YYYY-MM-DD'), j.remark, j.created_at, j.created_by, ca.name, j.submitted_at, j.submitted_by, j.approved_at, j.approved_by, aa.name,
	j.posted_at, j.posted_by, pa.name, j.version, j.cash_kind, j.cash_account, j.cash_account_to, j.cash_party, j.cash_reference
	FROM acct.journal j JOIN acct.book b ON b.id = j.book_id JOIN acct.period p ON p.id = j.period_id
	LEFT JOIN acct.journal rv ON rv.id = j.reverses_id LEFT JOIN acct.journal rb ON rb.id = j.reversed_by_id
	LEFT JOIN acct.actor ca ON ca.user_id = j.created_by LEFT JOIN acct.actor aa ON aa.user_id = j.approved_by LEFT JOIN acct.actor pa ON pa.user_id = j.posted_by`

func scanJournal(row pgx.Row) (Journal, error) {
	var j Journal
	var fy int
	var pstart string
	var total int64
	err := row.Scan(&j.ID, &j.BookID, &j.Book, &j.Currency, &j.PeriodID, &j.periodNo, &fy, &pstart, &j.Number, &j.Kind, &j.Status, &j.AccountingDate,
		&j.DocumentDate, &j.Late, &j.Description, &total, &j.SourceModule, &j.SourceDocType, &j.SourceDocID, &j.SourceDocNo, &j.SourceLink, &j.EventID,
		&j.ReversesID, &j.ReversesNo, &j.ReversedByID, &j.ReversedByNo, &j.AutoReverseOn, &j.Remark, &j.CreatedAt, &j.CreatedBy, &j.CreatedByName,
		&j.SubmittedAt, &j.SubmittedBy, &j.ApprovedAt, &j.ApprovedBy, &j.ApprovedByName, &j.PostedAt, &j.PostedBy, &j.PostedByName, &j.Version,
		&j.CashKind, &j.CashAccount, &j.CashAccountTo, &j.CashParty, &j.CashReference)
	j.Total = money.Cents(total)
	p := Period{No: j.periodNo, FiscalYear: fy, Start: pstart}
	j.PeriodLabel = p.Label()
	return j, err
}

func (s *Service) lines(ctx context.Context, journalID string) ([]Line, error) {
	rows, err := s.DB.Q(ctx).Query(ctx, `SELECT l.line_no, l.account_id, l.account_code, l.account_no, l.account_name, l.account_type, (l.debit * 100)::bigint,
		(l.credit * 100)::bigint, l.currency, (l.amount_tx * 100)::bigint, l.rate::text, d.dims, l.partner_code, l.tax_registration_code, l.account_role,
		l.reference, l.description, l.dim_set_id FROM acct.journal_line l JOIN acct.dim_set d ON d.id = l.dim_set_id WHERE l.journal_id = $1 ORDER BY l.line_no`, journalID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Line, error) {
		var l Line
		var dr, cr, tx int64
		var dims []byte
		err := r.Scan(&l.No, &l.AccountID, &l.AccountCode, &l.AccountNo, &l.AccountName, &l.AccountType, &dr, &cr, &l.Currency, &tx, &l.Rate, &dims,
			&l.Partner, &l.TaxRegistration, &l.Role, &l.Reference, &l.Description, &l.dimSetID)
		l.Debit, l.Credit, l.AmountTx = money.Cents(dr), money.Cents(cr), money.Cents(tx)
		var set dimSet
		_ = json.Unmarshal(dims, &set)
		l.Dims, l.DimNames = map[string]string{}, map[string]string{}
		for k, v := range set {
			l.Dims[k], l.DimNames[k] = v.Code, v.Name
		}
		if r, err := money.ParseRate(trimRate(l.Rate)); err == nil {
			l.Rate = r.String()
		}
		return l, err
	})
}

func trimRate(s string) string {
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}

// Journal is one journal with its lines, when the caller may see its book.
func (s *Service) Journal(ctx context.Context, id string) (Journal, error) {
	u, err := anyRead(ctx)
	if err != nil {
		return Journal{}, err
	}
	ctx = pm.WithMemo(ctx)
	j, err := s.journalFor(ctx, u, id)
	if err == nil && j.CashKind == nil && !journalReader(u) {
		return Journal{}, apperr.NotFound()
	}
	return j, err
}

// journalReader may read every journal; a caller with only Kas & Bank rights reads cash documents.
func journalReader(u access.User) bool {
	for _, m := range []string{"acct.journal", "acct.report", "acct.period", "acct.openingBalance", "acct.exception", "acct.audit"} {
		if access.Can(u, m, "read") {
			return true
		}
	}
	return false
}

func (s *Service) journalFor(ctx context.Context, u access.User, id string) (Journal, error) {
	if !uuidRe.MatchString(id) {
		return Journal{}, apperr.NotFound()
	}
	j, err := scanJournal(s.DB.Q(ctx).QueryRow(ctx, journalSel+` WHERE j.id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return j, apperr.NotFound()
	}
	if err != nil {
		return j, err
	}
	if _, err := s.bookByID(ctx, u, j.BookID); err != nil {
		return j, apperr.NotFound()
	}
	j.Lines, err = s.lines(ctx, j.ID)
	return j, err
}

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

/* ---------------- Building lines ---------------- */

// built is a validated line ready to store.
type built struct {
	acct     pm.Account
	debit    money.Cents
	credit   money.Cents
	currency string
	amountTx money.Cents
	rate     money.Rate
	set      dimSet
	in       LineInput
}

// lineRules says what a kind of journal may do.
type lineRules struct {
	allowControl bool // control accounts (receivable, payable, …): modules' events, opening balances, reversals of those
}

// buildLines validates lines against Portal Master and the book: accounts (active, a detail account, valid on the date,
// control accounts only where allowed, a foreign-currency account only in its currency), amounts, rates, dimensions and
// their rules; debit equals credit in the book's currency. Problems are per field (lines.<i>.<field>).
func (s *Service) buildLines(ctx context.Context, tid string, b Book, date time.Time, in []LineInput, rules lineRules) ([]built, money.Cents, []apperr.Problem, error) {
	var probs []apperr.Problem
	add := func(i int, field, msg string) {
		probs = append(probs, apperr.Problem{Field: fmt.Sprintf("lines.%d.%s", i, field), Message: msg})
	}
	if len(in) < 2 {
		probs = append(probs, apperr.Problem{Field: "lines", Message: "Jurnal minimal dua baris."})
	}
	if len(in) > 500 {
		probs = append(probs, apperr.Problem{Field: "lines", Message: "Jurnal paling banyak 500 baris."})
		return nil, 0, probs, nil
	}
	var out []built
	var dr, cr money.Cents
	ds := date.Format(day)
	for i, l := range in {
		var x built
		x.in = l
		code := strings.TrimSpace(l.Account)
		if code == "" {
			add(i, "account", "Akun wajib diisi.")
		} else {
			a, err := s.PM.Account(ctx, tid, code)
			switch {
			case errors.Is(err, pm.ErrNotFound):
				add(i, "account", fmt.Sprintf("Akun %s tidak ditemukan di Bagan Akun.", code))
			case err != nil:
				return nil, 0, nil, err
			case a.Header:
				add(i, "account", fmt.Sprintf("%s %s adalah akun induk; pilih akun di bawahnya.", a.AccountNo, a.Name))
			case !a.Active:
				add(i, "account", fmt.Sprintf("Akun %s %s nonaktif.", a.AccountNo, a.Name))
			case (a.ValidFrom != nil && *a.ValidFrom > ds) || (a.ValidTo != nil && *a.ValidTo < ds):
				add(i, "account", fmt.Sprintf("Akun %s tidak berlaku pada %s.", a.AccountNo, ds))
			case a.ControlKind != "" && a.ControlKind != "none" && !rules.allowControl:
				add(i, "account", fmt.Sprintf("Akun %s %s adalah akun kontrol (%s); hanya diisi modul, tidak dari jurnal manual.", a.AccountNo, a.Name, controlName(a.ControlKind)))
			default:
				x.acct = a
			}
		}
		var amt money.Cents
		d, derr := parseAmount(l.Debit)
		c, cerr := parseAmount(l.Credit)
		switch {
		case derr != nil:
			add(i, "debit", "Debit berupa angka dengan paling banyak 2 desimal.")
		case cerr != nil:
			add(i, "credit", "Kredit berupa angka dengan paling banyak 2 desimal.")
		case d < 0 || c < 0:
			add(i, "debit", "Nilai tidak boleh negatif; pindahkan ke sisi seberangnya.")
		case (d > 0) == (c > 0):
			add(i, "debit", "Isi debit atau kredit (salah satu, lebih dari nol).")
		default:
			amt = d + c
		}
		cur := strings.ToUpper(strings.TrimSpace(l.Currency))
		if cur == "" {
			cur = b.Currency
		}
		x.currency = cur
		x.rate = money.One()
		if !regexp.MustCompile(`^[A-Z]{3}$`).MatchString(cur) {
			add(i, "currency", "Mata uang berupa kode ISO 3 huruf, mis. IDR.")
		} else if cur != b.Currency {
			r, err := money.ParseRate(l.Rate)
			if err != nil {
				add(i, "rate", fmt.Sprintf("Kurs %s ke %s wajib diisi (angka positif, paling banyak 8 desimal).", cur, b.Currency))
			} else {
				x.rate = r
			}
		} else if strings.TrimSpace(l.Rate) != "" {
			if r, err := money.ParseRate(l.Rate); err != nil || !r.IsOne() {
				add(i, "rate", fmt.Sprintf("Baris dalam %s berkurs 1.", b.Currency))
			}
		}
		set, dp, err := s.resolveDims(ctx, tid, b, l.Dims)
		if err != nil {
			return nil, 0, nil, err
		}
		for _, m := range dp {
			add(i, "dims", m)
		}
		if x.acct.ID != "" && len(dp) == 0 {
			for _, m := range checkDimRules(x.acct, set) {
				add(i, "dims", m)
			}
		}
		x.set = set
		if amt > 0 {
			x.amountTx = amt
			base := x.rate.Convert(amt)
			if base <= 0 {
				add(i, "debit", "Nilai setelah kurs menjadi nol; periksa nilai dan kurs.")
			}
			if d > 0 {
				x.debit = base
				dr += base
			} else {
				x.credit = base
				cr += base
			}
		}
		if len(l.Description) > 500 || len(l.Reference) > 100 || len(l.Partner) > 40 || len(l.TaxRegistration) > 40 {
			add(i, "description", "Keterangan paling banyak 500 karakter, referensi 100.")
		}
		out = append(out, x)
	}
	if len(probs) == 0 && dr != cr {
		probs = append(probs, apperr.Problem{Field: "lines", Message: fmt.Sprintf("Jurnal tidak seimbang: debit %s, kredit %s (selisih %s %s).", dr, cr, money.Cents(dr-cr), b.Currency)})
	}
	if len(probs) == 0 && dr <= 0 {
		probs = append(probs, apperr.Problem{Field: "lines", Message: "Total jurnal harus lebih dari nol."})
	}
	return out, dr, probs, nil
}

func parseAmount(s string) (money.Cents, error) {
	if strings.TrimSpace(s) == "" {
		return 0, nil
	}
	return money.Parse(s)
}

func controlName(k string) string {
	return map[string]string{"receivable": "piutang", "payable": "utang", "asset": "aset tetap", "inventory": "persediaan", "bank": "kas & bank"}[k]
}

// storeLines replaces the lines of a journal (not posted).
func (s *Service) storeLines(ctx context.Context, journalID string, lines []built) error {
	if _, err := s.DB.Q(ctx).Exec(ctx, `DELETE FROM acct.journal_line WHERE journal_id = $1`, journalID); err != nil {
		return err
	}
	for i, x := range lines {
		set, err := s.dimSetID(ctx, x.set)
		if err != nil {
			return err
		}
		if _, err := s.DB.Q(ctx).Exec(ctx, `INSERT INTO acct.journal_line (journal_id, line_no, account_id, account_code, account_no, account_name, account_type,
			debit, credit, currency, amount_tx, rate, dim_set_id, partner_code, tax_registration_code, account_role, reference, description)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8::numeric / 100, $9::numeric / 100, $10, $11::numeric / 100, $12::numeric, $13, $14, $15, $16, $17, $18)`,
			journalID, i+1, x.acct.ID, x.acct.Code, x.acct.AccountNo, x.acct.Name, x.acct.AccountType, int64(x.debit), int64(x.credit), x.currency,
			int64(x.amountTx), x.rate.String(), set, nullIf(x.in.Partner), nullIf(x.in.TaxRegistration), nullIf(x.in.Role), nullIf(x.in.Reference),
			nullIf(x.in.Description)); err != nil {
			return err
		}
	}
	return nil
}

func nullIf(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return strings.TrimSpace(s)
}

// inputsOf turns stored lines back into inputs (to check them again against the masters before posting).
func inputsOf(lines []Line) []LineInput {
	out := make([]LineInput, len(lines))
	for i, l := range lines {
		in := LineInput{Account: l.AccountCode, Currency: l.Currency, Rate: l.Rate, Dims: l.Dims}
		if l.Debit > 0 {
			in.Debit = l.AmountTx.String()
		} else {
			in.Credit = l.AmountTx.String()
		}
		for _, p := range []struct {
			v   *string
			dst *string
		}{{l.Partner, &in.Partner}, {l.TaxRegistration, &in.TaxRegistration}, {l.Reference, &in.Reference}, {l.Description, &in.Description}, {l.Role, &in.Role}} {
			if p.v != nil {
				*p.dst = *p.v
			}
		}
		out[i] = in
	}
	return out
}

/* ---------------- Manual journals ---------------- */

type manualHeader struct {
	date, docDate time.Time
	desc          string
	autoReverse   *time.Time
	period13      bool
}

func (s *Service) parseHeader(in JournalInput) (manualHeader, []apperr.Problem) {
	var h manualHeader
	var p []apperr.Problem
	var err error
	if h.date, err = ParseDay(strings.TrimSpace(in.AccountingDate)); err != nil {
		p = append(p, apperr.Problem{Field: "accountingDate", Message: "Tanggal jurnal berformat YYYY-MM-DD."})
	}
	h.docDate = h.date
	if strings.TrimSpace(in.DocumentDate) != "" {
		if h.docDate, err = ParseDay(strings.TrimSpace(in.DocumentDate)); err != nil {
			p = append(p, apperr.Problem{Field: "documentDate", Message: "Tanggal dokumen berformat YYYY-MM-DD."})
		}
	}
	h.desc = strings.TrimSpace(in.Description)
	if len([]rune(h.desc)) < 3 || len(h.desc) > 500 {
		p = append(p, apperr.Problem{Field: "description", Message: "Keterangan jurnal wajib diisi (3–500 karakter)."})
	}
	if strings.TrimSpace(in.AutoReverseOn) != "" {
		t, err := ParseDay(strings.TrimSpace(in.AutoReverseOn))
		if err != nil {
			p = append(p, apperr.Problem{Field: "autoReverseOn", Message: "Tanggal balik otomatis berformat YYYY-MM-DD."})
		} else if !t.After(h.date) {
			p = append(p, apperr.Problem{Field: "autoReverseOn", Message: "Tanggal balik otomatis harus setelah tanggal jurnal."})
		} else {
			h.autoReverse = &t
		}
	}
	h.period13 = in.Period13
	return h, p
}

// periodForManual is the period a manual journal goes to: the month of its date (its general ledger open), or period
// 13 of the fiscal year when asked (dated the year's last day).
func (s *Service) periodForManual(ctx context.Context, tid string, b Book, h manualHeader) (Period, error) {
	soft := s.softDays(ctx, tid)
	if h.period13 {
		fy := FiscalYear(h.date, b.FiscalYearStartMonth)
		if !h.date.Equal(YearEnd(fy, b.FiscalYearStartMonth)) {
			return Period{}, apperr.Validation([]apperr.Problem{{Field: "accountingDate", Message: fmt.Sprintf("Jurnal periode 13 bertanggal hari terakhir tahun fiskal (%s).", YearEnd(fy, b.FiscalYearStartMonth).Format(day))}})
		}
		if err := s.ensureYear(ctx, b, fy); err != nil {
			return Period{}, err
		}
		return s.special(ctx, b, fy, 13, soft)
	}
	p, err := s.periodOn(ctx, b, h.date, soft)
	if errors.Is(err, errBeforeStart) {
		return p, apperr.Validation([]apperr.Problem{{Field: "accountingDate", Message: fmt.Sprintf("Tanggal sebelum buku dimulai (%s); saldo sebelum itu masuk lewat Saldo Awal.", b.BookStartDate)}})
	}
	return p, err
}

func glOpen(p Period) error {
	switch p.GL {
	case Open:
		return nil
	case Future:
		return apperr.Conflict("PERIOD_FUTURE", fmt.Sprintf("%s belum dimulai.", p.Label()))
	}
	return apperr.Conflict("PERIOD_CLOSED", fmt.Sprintf("%s sudah ditutup; jurnal masuk ke periode terbuka, atau minta periode dibuka ulang.", p.Label()))
}

// CreateJournal saves a manual journal as a draft.
func (s *Service) CreateJournal(ctx context.Context, in JournalInput) (Journal, error) {
	u, err := access.Require(ctx, "acct.journal", "create")
	if err != nil {
		return Journal{}, err
	}
	ctx = pm.WithMemo(ctx)
	b, err := s.book(ctx, u, strings.TrimSpace(in.Book))
	if err != nil {
		if strings.TrimSpace(in.Book) == "" {
			return Journal{}, apperr.Validation([]apperr.Problem{{Field: "book", Message: "Pilih buku (badan hukum)."}})
		}
		return Journal{}, err
	}
	var id string
	err = s.DB.InTx(ctx, func(ctx context.Context) error {
		h, probs := s.parseHeader(in)
		if len(probs) > 0 {
			return apperr.Validation(probs)
		}
		p, err := s.periodForManual(ctx, u.TenantID, b, h)
		if err != nil {
			return err
		}
		if err := glOpen(p); err != nil {
			return err
		}
		lines, total, probs, err := s.buildLines(ctx, u.TenantID, b, h.date, in.Lines, lineRules{})
		if err != nil {
			return err
		}
		if len(probs) > 0 {
			return apperr.Validation(probs)
		}
		if err := s.DB.Q(ctx).QueryRow(ctx, `INSERT INTO acct.journal (book_id, period_id, kind, status, accounting_date, document_date, description, total,
			auto_reverse_on, created_by) VALUES ($1, $2, 'manual', 'draft', $3::date, $4::date, $5, $6::numeric / 100, $7::date, $8) RETURNING id`,
			b.ID, p.ID, h.date.Format(day), h.docDate.Format(day), h.desc, int64(total), dayPtr(h.autoReverse), u.ID).Scan(&id); err != nil {
			return err
		}
		return s.storeLines(ctx, id, lines)
	})
	if err != nil {
		return Journal{}, err
	}
	return s.journalFor(ctx, u, id)
}

func dayPtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.Format(day)
}

// lockJournal reads a journal for change, refusing a stale version.
func (s *Service) lockJournal(ctx context.Context, u access.User, id string, version int) (Journal, Book, error) {
	if !uuidRe.MatchString(id) {
		return Journal{}, Book{}, apperr.NotFound()
	}
	if _, err := s.DB.Q(ctx).Exec(ctx, `SELECT 1 FROM acct.journal WHERE id = $1 FOR UPDATE`, id); err != nil {
		return Journal{}, Book{}, err
	}
	j, err := s.journalFor(ctx, u, id)
	if err != nil {
		return j, Book{}, err
	}
	if version > 0 && version != j.Version {
		return j, Book{}, apperr.Conflict("STALE", "Jurnal ini sudah diubah orang lain; muat ulang lalu coba lagi.")
	}
	b, err := s.bookByID(ctx, u, j.BookID)
	return j, b, err
}

// UpdateJournal changes a draft or rejected manual journal (fields sent replace; lines sent replace all lines).
func (s *Service) UpdateJournal(ctx context.Context, id string, in JournalInput) (Journal, error) {
	u, err := access.Require(ctx, "acct.journal", "update")
	if err != nil {
		return Journal{}, err
	}
	ctx = pm.WithMemo(ctx)
	err = s.DB.InTx(ctx, func(ctx context.Context) error {
		j, b, err := s.lockJournal(ctx, u, id, in.Version)
		if err != nil {
			return err
		}
		if j.Kind == "cash" {
			return apperr.Conflict("CASH_DOCUMENT", "Dokumen kas diubah di Kas & Bank.")
		}
		if j.Kind != "manual" && j.Kind != "reversal" && j.Kind != "recurring" {
			return apperr.Conflict("NOT_MANUAL", "Jurnal otomatis tidak diubah di sini; koreksi di dokumen sumbernya.")
		}
		if j.Status != "draft" && j.Status != "rejected" {
			return apperr.Conflict("JOURNAL_STATE", "Hanya jurnal draft atau ditolak yang dapat diubah.")
		}
		if in.AccountingDate == "" {
			in.AccountingDate = j.AccountingDate
		}
		if in.DocumentDate == "" {
			in.DocumentDate = j.DocumentDate
		}
		if in.Description == "" {
			in.Description = j.Description
		}
		if in.Lines == nil {
			in.Lines = inputsOf(j.Lines)
		}
		h, probs := s.parseHeader(in)
		if len(probs) > 0 {
			return apperr.Validation(probs)
		}
		p, err := s.periodForManual(ctx, u.TenantID, b, h)
		if err != nil {
			return err
		}
		if err := glOpen(p); err != nil {
			return err
		}
		lines, total, probs, err := s.buildLines(ctx, u.TenantID, b, h.date, in.Lines, lineRules{allowControl: j.Kind == "reversal"})
		if err != nil {
			return err
		}
		if len(probs) > 0 {
			return apperr.Validation(probs)
		}
		if _, err := s.DB.Q(ctx).Exec(ctx, `UPDATE acct.journal SET period_id = $2, accounting_date = $3::date, document_date = $4::date, description = $5,
			total = $6::numeric / 100, auto_reverse_on = $7::date, status = 'draft', remark = NULL, updated_at = now(), updated_by = $8, version = version + 1 WHERE id = $1`,
			j.ID, p.ID, h.date.Format(day), h.docDate.Format(day), h.desc, int64(total), dayPtr(h.autoReverse), u.ID); err != nil {
			return err
		}
		return s.storeLines(ctx, j.ID, lines)
	})
	if err != nil {
		return Journal{}, err
	}
	return s.journalFor(ctx, u, id)
}

// DeleteJournal removes a draft or rejected manual journal (it never got a number).
func (s *Service) DeleteJournal(ctx context.Context, id string) error {
	u, err := signedIn(ctx)
	if err != nil {
		return err
	}
	ctx = pm.WithMemo(ctx)
	return s.DB.InTx(ctx, func(ctx context.Context) error {
		j, b, err := s.lockJournal(ctx, u, id, 0)
		if err != nil {
			return err
		}
		if !access.Can(u, j.menu(), "delete") {
			return apperr.Forbidden()
		}
		if j.Status != "draft" && j.Status != "rejected" {
			return apperr.Conflict("JOURNAL_STATE", "Hanya jurnal draft atau ditolak yang dapat dihapus; jurnal terposting dikoreksi dengan jurnal balik.")
		}
		if _, err := s.DB.Q(ctx).Exec(ctx, `DELETE FROM acct.journal WHERE id = $1`, j.ID); err != nil {
			return err
		}
		return s.audit(ctx, u, "journal.deleted", "journal", j.ID, b.ID, fmt.Sprintf("Draft jurnal %s dihapus", j.Description), nil)
	})
}

// sod is the segregation-of-duties refusal (K13: blocked).
func sod(msg string) error {
	return &apperr.Error{Status: http.StatusConflict, Code: "SEGREGATION_OF_DUTIES", Message: msg}
}

// JournalAction moves a manual journal along: submit, approve, reject, post. The maker never approves or posts their
// own journal, whatever rights they hold (K13).
func (s *Service) JournalAction(ctx context.Context, id, action string, version int, reason string) (Journal, error) {
	need := map[string]string{"submit": "submit", "approve": "approve", "reject": "reject", "post": "post"}[action]
	if need == "" {
		return Journal{}, apperr.NotFound()
	}
	u, err := signedIn(ctx)
	if err != nil {
		return Journal{}, err
	}
	ctx = pm.WithMemo(ctx)
	err = s.DB.InTx(ctx, func(ctx context.Context) error {
		j, b, err := s.lockJournal(ctx, u, id, version)
		if err != nil {
			return err
		}
		if !access.Can(u, j.menu(), need) {
			return apperr.Forbidden()
		}
		if j.Kind == "auto" || j.Kind == "closing" {
			return apperr.Conflict("NOT_MANUAL", "Jurnal ini dibuat sistem dan sudah diposting.")
		}
		// the opening balances are approved like a journal and posted by someone holding Saldo Awal · Posting
		if j.Kind == "opening" && action == "post" && !access.Can(u, "acct.openingBalance", "post") {
			return apperr.Forbidden()
		}
		switch action {
		case "submit":
			if j.Status != "draft" && j.Status != "rejected" {
				return apperr.Conflict("JOURNAL_STATE", "Hanya jurnal draft atau ditolak yang dapat diajukan.")
			}
			if err := s.revalidate(ctx, u.TenantID, b, j); err != nil {
				return err
			}
			if _, err := s.DB.Q(ctx).Exec(ctx, `UPDATE acct.journal SET status = 'submitted', submitted_at = now(), submitted_by = $2, remark = NULL,
				updated_at = now(), updated_by = $2, version = version + 1 WHERE id = $1`, j.ID, u.ID); err != nil {
				return err
			}
		case "approve":
			if j.Status != "submitted" {
				return apperr.Conflict("JOURNAL_STATE", "Hanya jurnal yang diajukan yang dapat disetujui.")
			}
			if j.CreatedBy == u.ID || (j.SubmittedBy != nil && *j.SubmittedBy == u.ID) {
				return sod("Pembuat atau pengaju jurnal tidak dapat menyetujui jurnalnya sendiri (pemisahan tugas).")
			}
			if err := s.revalidate(ctx, u.TenantID, b, j); err != nil {
				return err
			}
			if _, err := s.DB.Q(ctx).Exec(ctx, `UPDATE acct.journal SET status = 'approved', approved_at = now(), approved_by = $2, updated_at = now(),
				updated_by = $2, version = version + 1 WHERE id = $1`, j.ID, u.ID); err != nil {
				return err
			}
		case "reject":
			if j.Status != "submitted" && j.Status != "approved" {
				return apperr.Conflict("JOURNAL_STATE", "Hanya jurnal yang diajukan atau disetujui yang dapat ditolak.")
			}
			r := strings.TrimSpace(reason)
			if len([]rune(r)) < 5 || len(r) > 500 {
				return apperr.Validation([]apperr.Problem{{Field: "reason", Message: "Alasan penolakan wajib diisi (5–500 karakter)."}})
			}
			if _, err := s.DB.Q(ctx).Exec(ctx, `UPDATE acct.journal SET status = 'rejected', remark = $3, approved_at = NULL, approved_by = NULL,
				updated_at = now(), updated_by = $2, version = version + 1 WHERE id = $1`, j.ID, u.ID, r); err != nil {
				return err
			}
		case "post":
			if j.Status != "approved" {
				return apperr.Conflict("JOURNAL_STATE", "Jurnal harus disetujui dulu sebelum diposting.")
			}
			if j.CreatedBy == u.ID {
				return sod("Pembuat jurnal tidak dapat memosting jurnalnya sendiri (pemisahan tugas).")
			}
			if err := s.revalidate(ctx, u.TenantID, b, j); err != nil {
				return err
			}
			if err := s.post(ctx, u, b, j.ID); err != nil {
				return err
			}
		}
		label := map[string]string{"submit": "diajukan", "approve": "disetujui", "reject": "ditolak", "post": "diposting"}[action]
		return s.audit(ctx, u, "journal."+action, "journal", j.ID, b.ID, fmt.Sprintf("Jurnal %s %s", firstNonEmpty(j.Number, j.Description), label), map[string]any{"reason": reason})
	})
	if err != nil {
		return Journal{}, err
	}
	return s.journalFor(ctx, u, id)
}

func firstNonEmpty(n *string, alt string) string {
	if n != nil && *n != "" {
		return *n
	}
	return alt
}

// revalidate checks a stored journal again against the masters and its period (between saving and posting an account
// may have been deactivated or a period closed).
func (s *Service) revalidate(ctx context.Context, tid string, b Book, j Journal) error {
	date, _ := ParseDay(j.AccountingDate)
	soft := s.softDays(ctx, tid)
	p, err := s.periodByID(ctx, j.PeriodID, soft)
	if err != nil {
		return err
	}
	if err := glOpen(p); err != nil {
		return err
	}
	_, _, probs, err := s.buildLines(ctx, tid, b, date, inputsOf(j.Lines), lineRules{allowControl: j.Kind == "reversal" || j.Kind == "opening" || j.Kind == "cash"})
	if err != nil {
		return err
	}
	if len(probs) > 0 {
		return apperr.Validation(probs)
	}
	return nil
}

// post books a journal: its number, posted status (the database checks it balances), balances, the event, the
// reversed journal's link. It runs inside the caller's transaction.
func (s *Service) post(ctx context.Context, u access.User, b Book, id string) error {
	var kind, date string
	var reverses, cashKind *string
	if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT kind, to_char(accounting_date, 'YYYY-MM-DD'), reverses_id, cash_kind FROM acct.journal WHERE id = $1`, id).Scan(&kind, &date, &reverses, &cashKind); err != nil {
		return err
	}
	docType := docTypeOf(kind)
	if kind == "cash" && cashKind != nil {
		docType = cashDocTypes[*cashKind]
	}
	if cashKind != nil {
		if err := s.cashBoxesStayPositive(ctx, u.TenantID, b, id); err != nil {
			return err
		}
	}
	number, err := s.nextNumber(ctx, u.TenantID, b, docType, date)
	if err != nil {
		return err
	}
	if _, err := s.DB.Q(ctx).Exec(ctx, `UPDATE acct.journal SET status = 'posted', number = $2, posted_at = now(), posted_by = $3, updated_at = now(),
		updated_by = $3, version = version + 1 WHERE id = $1`, id, number, u.ID); err != nil {
		return translateDB(err)
	}
	if _, err := s.DB.Q(ctx).Exec(ctx, `INSERT INTO acct.balance (book_id, period_id, account_id, dim_set_id, currency, debit, credit, debit_tx, credit_tx)
		SELECT j.book_id, j.period_id, l.account_id, l.dim_set_id, l.currency, sum(l.debit), sum(l.credit),
			sum(CASE WHEN l.debit > 0 THEN l.amount_tx ELSE 0 END), sum(CASE WHEN l.credit > 0 THEN l.amount_tx ELSE 0 END)
		FROM acct.journal_line l JOIN acct.journal j ON j.id = l.journal_id WHERE j.id = $1
		GROUP BY j.book_id, j.period_id, l.account_id, l.dim_set_id, l.currency
		ON CONFLICT (book_id, period_id, account_id, dim_set_id, currency) DO UPDATE SET debit = acct.balance.debit + EXCLUDED.debit,
			credit = acct.balance.credit + EXCLUDED.credit, debit_tx = acct.balance.debit_tx + EXCLUDED.debit_tx, credit_tx = acct.balance.credit_tx + EXCLUDED.credit_tx`, id); err != nil {
		return err
	}
	if reverses != nil {
		tag, err := s.DB.Q(ctx).Exec(ctx, `UPDATE acct.journal SET reversed_by_id = $2 WHERE id = $1 AND reversed_by_id IS NULL`, *reverses, id)
		if err != nil {
			return translateDB(err)
		}
		if tag.RowsAffected() == 0 {
			return apperr.Conflict("ALREADY_REVERSED", "Jurnal asal sudah dibalik oleh jurnal lain.")
		}
	}
	return (outbox.Writer{DB: s.DB}).Write(ctx, outbox.Event{AggregateType: "journal", AggregateID: id, AggregateCode: number, Type: "acct.journal.posted",
		Payload: map[string]any{"number": number, "kind": kind, "book": b.Abbreviation, "date": date}, ActorID: u.ID})
}

func docTypeOf(kind string) string {
	switch kind {
	case "auto":
		return "ACCT.JA"
	case "reversal":
		return "ACCT.RV"
	case "opening":
		return "ACCT.OB"
	case "closing":
		return "ACCT.CL"
	}
	return "ACCT.JV"
}

// defaultPatterns are used when the company has no Format Penomoran for a journal type (seeded in Portal Master).
var defaultPatterns = map[string]pm.Numbering{
	"ACCT.JV": {Pattern: "{PT}/JV/{YY}/{SEQ:5}", Reset: "yearly", Scope: "company"},
	"ACCT.JA": {Pattern: "{PT}/JA/{YY}/{SEQ:6}", Reset: "yearly", Scope: "company"},
	"ACCT.RV": {Pattern: "{PT}/RV/{YY}/{SEQ:5}", Reset: "yearly", Scope: "company"},
	"ACCT.OB": {Pattern: "{PT}/OB/{YYYY}/{SEQ:3}", Reset: "yearly", Scope: "company"},
	"ACCT.CL": {Pattern: "{PT}/CL/{YYYY}/{SEQ:3}", Reset: "yearly", Scope: "company"},
	"ACCT.CR": {Pattern: "{PT}/CR/{YY}/{SEQ:5}", Reset: "yearly", Scope: "company"},
	"ACCT.CP": {Pattern: "{PT}/CP/{YY}/{SEQ:5}", Reset: "yearly", Scope: "company"},
	"ACCT.CT": {Pattern: "{PT}/CT/{YY}/{SEQ:5}", Reset: "yearly", Scope: "company"},
}

var tokenRe = regexp.MustCompile(`\{([A-Z]+)(?::(\d+))?\}`)

// nextNumber gives the next number of a journal type for a date: the pattern from Portal Master, the counter here
// (per reset period and per legal entity), inside the posting transaction so a number is never skipped nor repeated.
func (s *Service) nextNumber(ctx context.Context, tid string, b Book, docType, date string) (string, error) {
	p, err := s.PM.Numbering(ctx, tid, docType, date)
	if errors.Is(err, pm.ErrNotFound) {
		p = defaultPatterns[docType]
	} else if err != nil {
		return "", err
	}
	d, _ := ParseDay(date)
	period := ""
	switch p.Reset {
	case "yearly":
		period = d.Format("2006")
	case "monthly":
		period = d.Format("2006-01")
	case "daily":
		period = d.Format(day)
	}
	key := period + "@" + b.Abbreviation
	start := 1
	if p.Start >= 1 {
		start = int(p.Start)
	}
	var seq int
	if err := s.DB.Q(ctx).QueryRow(ctx, `INSERT INTO acct.doc_counter (doc_type, period, last_number) VALUES ($1, $2, $3)
		ON CONFLICT (tenant_id, doc_type, period) DO UPDATE SET last_number = acct.doc_counter.last_number + 1 RETURNING last_number`,
		docType, key, start).Scan(&seq); err != nil {
		return "", err
	}
	return tokenRe.ReplaceAllStringFunc(p.Pattern, func(t string) string {
		m := tokenRe.FindStringSubmatch(t)
		switch m[1] {
		case "PT":
			return b.Abbreviation
		case "YYYY":
			return d.Format("2006")
		case "YY":
			return d.Format("06")
		case "MM":
			return d.Format("01")
		case "DD":
			return d.Format("02")
		case "SEQ":
			n, _ := strconv.Atoi(m[2])
			return fmt.Sprintf("%0*d", n, seq)
		}
		return t
	}), nil
}

// translateDB turns the database's journal guards into answers.
func translateDB(err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "is not balanced"):
		return apperr.Conflict("UNBALANCED", "Jurnal tidak seimbang; debit harus sama dengan kredit.")
	case strings.Contains(msg, "cannot be changed"), strings.Contains(msg, "cannot be deleted"), strings.Contains(msg, "cannot change"):
		return apperr.Conflict("POSTED", "Jurnal yang sudah diposting tidak dapat diubah; koreksi dengan jurnal balik.")
	}
	return err
}

// Reverse makes the reversal of a posted journal: the same lines on the opposite side, dated date (default today; a
// date in an open period), with the reason. A manual journal's reversal waits for approval like any journal; the
// reversal of a module's journal comes from the module (its document is voided there).
func (s *Service) Reverse(ctx context.Context, id, date, reason string) (Journal, error) {
	u, err := signedIn(ctx)
	if err != nil {
		return Journal{}, err
	}
	ctx = pm.WithMemo(ctx)
	var rid string
	err = s.DB.InTx(ctx, func(ctx context.Context) error {
		j, b, err := s.lockJournal(ctx, u, id, 0)
		if err != nil {
			return err
		}
		if !access.Can(u, j.menu(), "create") {
			return apperr.Forbidden()
		}
		if j.Status != "posted" {
			return apperr.Conflict("JOURNAL_STATE", "Hanya jurnal terposting yang dibalik; draft cukup diubah atau dihapus.")
		}
		if j.Kind == "auto" {
			return apperr.Conflict("SOURCE_DOCUMENT", fmt.Sprintf("Jurnal ini dari dokumen %s; batalkan atau koreksi dokumennya di modul asal, jurnal baliknya dibuat otomatis.", firstNonEmpty(j.SourceDocNo, "sumber")))
		}
		if j.Kind == "closing" {
			return apperr.Conflict("CLOSING", "Jurnal penutup dibalik dengan membuka ulang periode 13.")
		}
		if j.ReversedByID != nil {
			return apperr.Conflict("ALREADY_REVERSED", fmt.Sprintf("Jurnal ini sudah dibalik oleh %s.", firstNonEmpty(j.ReversedByNo, "jurnal lain")))
		}
		var pending int
		if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT count(*) FROM acct.journal WHERE reverses_id = $1`, j.ID).Scan(&pending); err != nil {
			return err
		}
		if pending > 0 {
			return apperr.Conflict("REVERSAL_PENDING", "Jurnal balik untuk jurnal ini sudah dibuat dan menunggu persetujuan.")
		}
		r := strings.TrimSpace(reason)
		if len([]rune(r)) < 5 || len(r) > 500 {
			return apperr.Validation([]apperr.Problem{{Field: "reason", Message: "Alasan pembalikan wajib diisi (5–500 karakter)."}})
		}
		when := Today(s.now())
		if strings.TrimSpace(date) != "" {
			if when, err = ParseDay(strings.TrimSpace(date)); err != nil {
				return apperr.Validation([]apperr.Problem{{Field: "date", Message: "Tanggal berformat YYYY-MM-DD."}})
			}
		}
		orig, _ := ParseDay(j.AccountingDate)
		if when.Before(orig) {
			return apperr.Validation([]apperr.Problem{{Field: "date", Message: "Tanggal jurnal balik tidak boleh sebelum tanggal jurnal asal."}})
		}
		h := manualHeader{date: when, docDate: when, desc: "Balik " + firstNonEmpty(j.Number, "") + ": " + r}
		if len(h.desc) > 500 {
			h.desc = h.desc[:500]
		}
		p, err := s.periodForManual(ctx, u.TenantID, b, h)
		if err != nil {
			return err
		}
		if err := glOpen(p); err != nil {
			return err
		}
		in := inputsOf(j.Lines)
		for i := range in {
			in[i].Debit, in[i].Credit = in[i].Credit, in[i].Debit
		}
		lines, total, probs, err := s.buildLines(ctx, u.TenantID, b, when, in, lineRules{allowControl: true})
		if err != nil {
			return err
		}
		if len(probs) > 0 {
			return apperr.Validation(probs)
		}
		if err := s.DB.Q(ctx).QueryRow(ctx, `INSERT INTO acct.journal (book_id, period_id, kind, status, accounting_date, document_date, description, total,
			reverses_id, remark, created_by, submitted_at, submitted_by, cash_kind, cash_account, cash_account_to, cash_party, cash_reference)
			VALUES ($1, $2, 'reversal', 'submitted', $3::date, $3::date, $4, $5::numeric / 100, $6, $7, $8, now(), $8, $9, $10, $11, $12, $13)
			RETURNING id`, b.ID, p.ID, when.Format(day), h.desc, int64(total), j.ID, r, u.ID,
			j.CashKind, j.CashAccount, j.CashAccountTo, j.CashParty, j.CashReference).Scan(&rid); err != nil {
			return err
		}
		if err := s.storeLines(ctx, rid, lines); err != nil {
			return err
		}
		return s.audit(ctx, u, "journal.reversal_requested", "journal", rid, b.ID, fmt.Sprintf("Jurnal balik untuk %s diajukan", firstNonEmpty(j.Number, j.Description)), map[string]any{"reason": r})
	})
	if err != nil {
		return Journal{}, err
	}
	return s.journalFor(ctx, u, rid)
}

// JournalFilter narrows the journal list.
type JournalFilter struct {
	Book, Status, Kind, Q, From, To, Source, Account string
	CashKind, CashAccount                            string
	Page, Size                                       int
}

// JournalPage is one page of journals.
type JournalPage struct {
	Items []Journal `json:"items"`
	Total int       `json:"total"`
	Page  int       `json:"page"`
	Size  int       `json:"size"`
}

// Journals lists journals of the books the caller sees, newest first.
func (s *Service) Journals(ctx context.Context, f JournalFilter) (JournalPage, error) {
	u, err := anyRead(ctx)
	if err != nil {
		return JournalPage{}, err
	}
	ctx = pm.WithMemo(ctx)
	books, err := s.Books(ctx)
	if err != nil {
		return JournalPage{}, err
	}
	var ids []string
	for _, b := range books {
		if f.Book == "" || strings.EqualFold(f.Book, b.LegalEntityCode) || strings.EqualFold(f.Book, b.Abbreviation) || f.Book == b.ID {
			ids = append(ids, b.ID)
		}
	}
	if f.Size <= 0 || f.Size > 200 {
		f.Size = 25
	}
	if f.Page <= 0 {
		f.Page = 1
	}
	where := []string{"j.book_id = ANY($1)"}
	if !journalReader(u) {
		where = append(where, "j.cash_kind IS NOT NULL")
	}
	args := []any{ids}
	arg := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	if f.Status != "" {
		where = append(where, "j.status = "+arg(f.Status))
	}
	if f.Kind != "" {
		where = append(where, "j.kind = "+arg(f.Kind))
	}
	if f.Source != "" {
		where = append(where, "j.source_module = "+arg(strings.ToLower(f.Source)))
	}
	if f.CashKind != "" {
		where = append(where, "j.cash_kind = "+arg(f.CashKind))
	}
	if f.CashAccount != "" {
		a := arg(f.CashAccount)
		where = append(where, "(lower(j.cash_account) = lower("+a+") OR lower(j.cash_account_to) = lower("+a+"))")
	}
	if t, err := ParseDay(f.From); err == nil {
		where = append(where, "j.accounting_date >= "+arg(t.Format(day))+"::date")
	}
	if t, err := ParseDay(f.To); err == nil {
		where = append(where, "j.accounting_date <= "+arg(t.Format(day))+"::date")
	}
	if q := strings.TrimSpace(f.Q); q != "" {
		if len(q) > 100 {
			q = q[:100]
		}
		like := "%" + strings.ToLower(q) + "%"
		a := arg(like)
		where = append(where, "(lower(coalesce(j.number, '')) LIKE "+a+" OR lower(j.description) LIKE "+a+" OR lower(coalesce(j.source_doc_no, '')) LIKE "+a+
			" OR lower(coalesce(j.cash_party, '')) LIKE "+a+" OR lower(coalesce(j.cash_reference, '')) LIKE "+a+")")
	}
	if a := strings.TrimSpace(f.Account); a != "" {
		where = append(where, "EXISTS (SELECT 1 FROM acct.journal_line x WHERE x.journal_id = j.id AND (lower(x.account_no) = lower("+arg(a)+") OR lower(x.account_code) = lower($"+strconv.Itoa(len(args))+")))")
	}
	cond := strings.Join(where, " AND ")
	var page JournalPage
	if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT count(*) FROM acct.journal j WHERE `+cond, args...).Scan(&page.Total); err != nil {
		return page, err
	}
	rows, err := s.DB.Q(ctx).Query(ctx, journalSel+` WHERE `+cond+fmt.Sprintf(` ORDER BY j.accounting_date DESC, j.created_at DESC LIMIT %d OFFSET %d`, f.Size, (f.Page-1)*f.Size), args...)
	if err != nil {
		return page, err
	}
	page.Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Journal, error) { return scanJournal(r) })
	if page.Items == nil {
		page.Items = []Journal{}
	}
	page.Page, page.Size = f.Page, f.Size
	return page, err
}
