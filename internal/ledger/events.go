package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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

// EventInput is an accounting event of a module (contract v1, K1/K9): the module names each line's role and the master
// it points to; Accounting chooses the account.
type EventInput struct {
	Source          string            `json:"source"`
	DocType         string            `json:"docType"`
	DocID           string            `json:"docId"`
	DocNo           string            `json:"docNo"`
	Revision        int               `json:"revision"`
	Action          string            `json:"action"` // post | reverse
	LegalEntity     string            `json:"legalEntity"`
	TaxRegistration string            `json:"taxRegistration"`
	AccountingDate  string            `json:"accountingDate"`
	DocumentDate    string            `json:"documentDate"`
	External        bool              `json:"external"` // a document from outside (a vendor's bill): late ones post to the next open period
	Currency        string            `json:"currency"`
	Rate            string            `json:"rate"`
	RateType        string            `json:"rateType"`
	Partner         string            `json:"partner"`
	Link            string            `json:"link"`
	Description     string            `json:"description"`
	Dims            map[string]string `json:"dims"`
	Lines           []EventLine       `json:"lines"`
}

// EventLine is a line of an event: a role, a side, an amount in the event's currency (or its own currency and rate).
type EventLine struct {
	Role        string            `json:"role"`
	Side        string            `json:"side"` // D | C
	Amount      string            `json:"amount"`
	Currency    string            `json:"currency,omitempty"`
	Rate        string            `json:"rate,omitempty"`
	Hint        Hint              `json:"hint"`
	Dims        map[string]string `json:"dims,omitempty"`
	Partner     string            `json:"partner,omitempty"`
	Ref         string            `json:"ref,omitempty"`
	Description string            `json:"description,omitempty"`
}

// EventResult is what the module gets back.
type EventResult struct {
	EventID       string  `json:"eventId"`
	Status        string  `json:"status"` // posted | skipped | exception
	JournalID     *string `json:"journalId"`
	JournalNumber *string `json:"journalNumber"`
	Reason        *string `json:"reason"`
	Duplicate     bool    `json:"duplicate"`
}

var (
	codeRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)
	docRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,63}$`)
	roles  = map[string]bool{"RECEIVABLE": true, "PAYABLE": true, "REVENUE": true, "COST": true, "EXPENSE": true, "OUTPUT_VAT": true, "INPUT_VAT": true,
		"WHT_PAYABLE": true, "WHT_PREPAID": true, "BANK": true, "BANK_FEE": true, "CUSTOMER_DEPOSIT": true, "VENDOR_ADVANCE": true, "PASS_THROUGH": true,
		"FX_GAIN": true, "FX_LOSS": true, "ROUNDING": true, "SALARY_PAYABLE": true, "INVENTORY": true, "GRNI": true}
)

// checkEvent refuses an event the module made wrongly (422; nothing is stored): the module must fix it.
func checkEvent(in *EventInput) ([]apperr.Problem, money.Cents) {
	var p []apperr.Problem
	add := func(f, m string) { p = append(p, apperr.Problem{Field: f, Message: m}) }
	in.Source, in.DocType, in.Action = strings.ToLower(strings.TrimSpace(in.Source)), strings.ToLower(strings.TrimSpace(in.DocType)), strings.ToLower(strings.TrimSpace(in.Action))
	if !codeRe.MatchString(in.Source) {
		add("source", "Modul sumber berupa kode huruf kecil, mis. ff.")
	}
	if !codeRe.MatchString(in.DocType) {
		add("docType", "Jenis dokumen berupa kode huruf kecil, mis. invoice.")
	}
	if !docRe.MatchString(strings.TrimSpace(in.DocID)) {
		add("docId", "Id dokumen wajib diisi (maks. 64 karakter).")
	}
	if in.Revision < 1 {
		add("revision", "Revisi dimulai dari 1.")
	}
	if in.Action != "post" && in.Action != "reverse" {
		add("action", "Aksi: post atau reverse.")
	}
	if _, err := ParseDay(in.AccountingDate); err != nil {
		add("accountingDate", "Tanggal akuntansi berformat YYYY-MM-DD.")
	}
	if in.DocumentDate == "" {
		in.DocumentDate = in.AccountingDate
	} else if _, err := ParseDay(in.DocumentDate); err != nil {
		add("documentDate", "Tanggal dokumen berformat YYYY-MM-DD.")
	}
	if len(in.DocNo) > 60 || len(in.Link) > 300 || len(in.Description) > 400 || len(in.Partner) > 40 {
		add("docNo", "Nomor dokumen maks. 60, tautan 300, keterangan 400 karakter.")
	}
	in.Currency = strings.ToUpper(strings.TrimSpace(in.Currency))
	var dr, cr money.Cents
	if in.Action == "post" {
		if !regexp.MustCompile(`^[A-Z]{3}$`).MatchString(in.Currency) {
			add("currency", "Mata uang dokumen berupa kode ISO, mis. IDR.")
		}
		if len(in.Lines) < 2 || len(in.Lines) > 500 {
			add("lines", "Peristiwa post berisi 2–500 baris.")
		}
		same := true
		for i, l := range in.Lines {
			f := func(x string) string { return fmt.Sprintf("lines.%d.%s", i, x) }
			if !roles[strings.ToUpper(strings.TrimSpace(l.Role))] {
				add(f("role"), fmt.Sprintf("Peran %q tidak dikenal.", l.Role))
			}
			amt, err := money.Parse(l.Amount)
			if err != nil || amt <= 0 {
				add(f("amount"), "Nilai berupa angka positif dengan paling banyak 2 desimal.")
			}
			switch strings.ToUpper(strings.TrimSpace(l.Side)) {
			case "D":
				dr += amt
			case "C":
				cr += amt
			default:
				add(f("side"), "Sisi: D atau C.")
			}
			if l.Currency != "" && !strings.EqualFold(l.Currency, in.Currency) {
				same = false
			}
		}
		if len(p) == 0 && same && dr != cr {
			add("lines", fmt.Sprintf("Peristiwa tidak seimbang: D %s, C %s %s.", dr, cr, in.Currency))
		}
	}
	return p, dr
}

func eventKeyLock(tid string, in EventInput) string {
	return tid + "|" + in.Source + "|" + in.DocID
}

// Receive takes an accounting event (POST /acct/events). The same key again answers what happened the first time;
// an event that failed is tried again.
func (s *Service) Receive(ctx context.Context, in EventInput) (EventResult, int, error) {
	u, err := access.Require(ctx, "acct.event", "create")
	if err != nil {
		return EventResult{}, 0, err
	}
	probs, total := checkEvent(&in)
	if len(probs) > 0 {
		return EventResult{}, 0, apperr.Validation(probs)
	}
	ctx = pm.WithMemo(ctx)
	var res EventResult
	err = s.DB.InTx(ctx, func(ctx context.Context) error {
		// one document at a time: a reverse never overtakes its post
		if _, err := s.DB.Q(ctx).Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, eventKeyLock(u.TenantID, in)); err != nil {
			return err
		}
		var id, status string
		var jid *string
		err := s.DB.Q(ctx).QueryRow(ctx, `SELECT id, status, journal_id FROM acct.event WHERE source = $1 AND doc_type = $2 AND doc_id = $3 AND revision = $4 AND action = $5`,
			in.Source, in.DocType, in.DocID, in.Revision, in.Action).Scan(&id, &status, &jid)
		switch {
		case err == nil && status != "exception":
			res, err = s.result(ctx, id)
			res.Duplicate = true
			return err
		case err == nil:
			raw, _ := json.Marshal(in)
			if _, err := s.DB.Q(ctx).Exec(ctx, `UPDATE acct.event SET payload = $2, attempts = attempts + 1, accounting_date = $3::date, total = $4::numeric / 100
				WHERE id = $1`, id, raw, in.AccountingDate, int64(total)); err != nil {
				return err
			}
		case errors.Is(err, pgx.ErrNoRows):
			raw, _ := json.Marshal(in)
			if err := s.DB.Q(ctx).QueryRow(ctx, `INSERT INTO acct.event (source, doc_type, doc_id, doc_no, revision, action, accounting_date, legal_entity, total,
				payload, status, received_by) VALUES ($1, $2, $3, $4, $5, $6, $7::date, $8, $9::numeric / 100, $10, 'exception', $11) RETURNING id`,
				in.Source, in.DocType, in.DocID, nullIf(in.DocNo), in.Revision, in.Action, in.AccountingDate, nullIf(in.LegalEntity), int64(total), raw, u.ID).Scan(&id); err != nil {
				return err
			}
		default:
			return err
		}
		if err := s.process(ctx, u, id, in); err != nil {
			return err
		}
		res, err = s.result(ctx, id)
		return err
	})
	if err != nil {
		return res, 0, err
	}
	code := http.StatusOK
	if res.Status == "exception" {
		code = http.StatusAccepted
	}
	return res, code, nil
}

func (s *Service) result(ctx context.Context, id string) (EventResult, error) {
	var r EventResult
	err := s.DB.Q(ctx).QueryRow(ctx, `SELECT e.id, e.status, e.journal_id, j.number, e.reason FROM acct.event e LEFT JOIN acct.journal j ON j.id = e.journal_id WHERE e.id = $1`, id).
		Scan(&r.EventID, &r.Status, &r.JournalID, &r.JournalNumber, &r.Reason)
	return r, err
}

// outcome of processing one event
type outcome struct {
	status, reason string
	journal        string
}

func (s *Service) settleEvent(ctx context.Context, id string, o outcome) error {
	var jid any
	if o.journal != "" {
		jid = o.journal
	}
	reason := o.reason
	if len(reason) > 1000 {
		reason = reason[:1000]
	}
	_, err := s.DB.Q(ctx).Exec(ctx, `UPDATE acct.event SET status = $2, reason = $3, journal_id = coalesce($4, journal_id), processed_at = now() WHERE id = $1`,
		id, o.status, nullIf(reason), jid)
	return err
}

// process books an event (inside the caller's transaction) and records what happened to it.
func (s *Service) process(ctx context.Context, u access.User, id string, in EventInput) error {
	// a failure half-way (a journal drafted, then refused) leaves nothing behind but the reason
	if _, err := s.DB.Q(ctx).Exec(ctx, `SAVEPOINT acct_event`); err != nil {
		return err
	}
	o, err := s.book1(ctx, u, id, in)
	if err == nil {
		if _, err := s.DB.Q(ctx).Exec(ctx, `RELEASE SAVEPOINT acct_event`); err != nil {
			return err
		}
	} else {
		var ae *apperr.Error
		if !errors.As(err, &ae) {
			return err
		}
		if _, err := s.DB.Q(ctx).Exec(ctx, `ROLLBACK TO SAVEPOINT acct_event`); err != nil {
			return err
		}
		o = outcome{status: "exception", reason: ae.Message}
		if d, ok := ae.Details.(map[string]any); ok {
			if ps, ok := d["problems"].([]apperr.Problem); ok {
				var msgs []string
				for _, p := range ps {
					msgs = append(msgs, p.Message)
				}
				o.reason = strings.Join(msgs, " ")
			}
		}
	}
	if err := s.settleEvent(ctx, id, o); err != nil {
		return err
	}
	// a reverse that arrived before its post waits; the post now lets it through
	if o.status == "posted" && in.Action == "post" {
		var rid string
		var raw []byte
		err := s.DB.Q(ctx).QueryRow(ctx, `SELECT id, payload FROM acct.event WHERE source = $1 AND doc_type = $2 AND doc_id = $3 AND revision = $4 AND action = 'reverse'
			AND status = 'exception'`, in.Source, in.DocType, in.DocID, in.Revision).Scan(&rid, &raw)
		if err == nil {
			var rin EventInput
			if json.Unmarshal(raw, &rin) == nil {
				return s.process(ctx, u, rid, rin)
			}
		}
	}
	return nil
}

// book1 turns one event into its journal (or a reason why not).
func (s *Service) book1(ctx context.Context, u access.User, eventID string, in EventInput) (outcome, error) {
	b, err := s.eventBook(ctx, u, in)
	if err != nil {
		return outcome{}, err
	}
	date, _ := ParseDay(in.AccountingDate)
	if date.Before(b.start()) {
		return outcome{status: "skipped", reason: fmt.Sprintf("Sebelum tanggal mulai buku %s %s; saldonya masuk lewat saldo awal.", b.Abbreviation, b.BookStartDate)}, nil
	}
	soft := s.softDays(ctx, u.TenantID)
	p, late, err := s.sourcePeriod(ctx, b, date, in.External, soft)
	if err != nil {
		return outcome{}, err
	}
	if in.Action == "reverse" {
		return s.reverseEvent(ctx, u, b, p, late, eventID, in)
	}
	lines, err := s.eventLines(ctx, u.TenantID, b, in)
	if err != nil {
		return outcome{}, err
	}
	built, total, probs, err := s.buildLines(ctx, u.TenantID, b, date, lines, lineRules{allowControl: true})
	if err != nil {
		return outcome{}, err
	}
	if len(probs) > 0 {
		return outcome{}, apperr.Validation(probs)
	}
	desc := strings.TrimSpace(in.Description)
	if desc == "" {
		desc = strings.TrimSpace(strings.ToUpper(in.Source) + " " + in.DocType + " " + in.DocNo)
	}
	acctDate := date
	if late {
		acctDate = p.start()
	}
	var jid string
	if err := s.DB.Q(ctx).QueryRow(ctx, `INSERT INTO acct.journal (book_id, period_id, kind, status, accounting_date, document_date, late, description, total,
		source_module, source_doc_type, source_doc_id, source_doc_no, source_link, event_id, created_by)
		VALUES ($1, $2, 'auto', 'draft', $3::date, $4::date, $5, $6, $7::numeric / 100, $8, $9, $10, $11, $12, $13, $14) RETURNING id`,
		b.ID, p.ID, acctDate.Format(day), in.DocumentDate, late, desc, int64(total), in.Source, in.DocType, in.DocID, nullIf(in.DocNo), nullIf(in.Link), eventID, u.ID).Scan(&jid); err != nil {
		return outcome{}, err
	}
	if err := s.storeLines(ctx, jid, built); err != nil {
		return outcome{}, err
	}
	if err := s.post(ctx, u, b, jid); err != nil {
		return outcome{}, err
	}
	return outcome{status: "posted", journal: jid}, nil
}

// eventBook is the book an event goes to: its legal entity, else the company's ACCT_DEFAULT_LEGAL_ENTITY.
func (s *Service) eventBook(ctx context.Context, u access.User, in EventInput) (Book, error) {
	key := strings.TrimSpace(in.LegalEntity)
	if key == "" {
		v, err := s.PM.Parameter(ctx, u.TenantID, "ACCT_DEFAULT_LEGAL_ENTITY")
		if err != nil {
			return Book{}, err
		}
		key = v
	}
	if key == "" {
		var only []string
		rows, err := s.DB.Q(ctx).Query(ctx, `SELECT legal_entity_code FROM acct.book WHERE is_active LIMIT 2`)
		if err != nil {
			return Book{}, err
		}
		only, err = pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return Book{}, err
		}
		if len(only) != 1 {
			return Book{}, apperr.Conflict("NO_LEGAL_ENTITY", "Peristiwa tidak menyebut badan hukum dan System Parameter ACCT_DEFAULT_LEGAL_ENTITY belum diisi.")
		}
		key = only[0]
	}
	sys := access.User{Full: true, TenantID: u.TenantID, ID: u.ID}
	b, err := s.book(ctx, sys, key)
	if err != nil {
		return b, apperr.Conflict("NO_BOOK", fmt.Sprintf("Buku badan hukum %s belum dibuka di modul Akunting.", key))
	}
	return b, nil
}

// sourcePeriod is the period a module's document posts to (K10): the month of its date while the modules' area is
// open; a document from outside (external) that came late goes to the first period open to the modules after it,
// marked late; the company's own documents into a closed period wait in the queue.
func (s *Service) sourcePeriod(ctx context.Context, b Book, date time.Time, external bool, soft int) (Period, bool, error) {
	p, err := s.periodOn(ctx, b, date, soft)
	if err != nil {
		return p, false, err
	}
	if p.Source == Open {
		return p, false, nil
	}
	if p.Source == Future {
		return p, false, apperr.Conflict("PERIOD_FUTURE", fmt.Sprintf("%s belum dimulai.", p.Label()))
	}
	if !external {
		return p, false, apperr.Conflict("PERIOD_CLOSED", fmt.Sprintf("%s sudah ditutup untuk dokumen modul; dokumen bertanggal di periode tertutup menunggu keputusan akuntansi.", p.Label()))
	}
	next := p.end().AddDate(0, 0, 1)
	for i := 0; i < 24; i++ {
		q, err := s.periodOn(ctx, b, next, soft)
		if err != nil {
			return q, false, err
		}
		if q.Source == Open {
			return q, true, nil
		}
		next = q.end().AddDate(0, 0, 1)
	}
	return p, false, apperr.Conflict("NO_OPEN_PERIOD", "Tidak ada periode terbuka untuk dokumen modul setelah tanggal dokumen.")
}

// eventLines resolves the accounts of an event's lines; a role without an account is a problem naming it. A line in a
// foreign currency without a rate takes the Kurs master's rate of the day (System Parameter ACCT_FX_RATE_TYPE); a line
// settling a document takes that document's rate, and the difference goes to exchange gain or loss. Cents of rounding
// go to the rounding account.
func (s *Service) eventLines(ctx context.Context, tid string, b Book, in EventInput) ([]LineInput, error) {
	var out []LineInput
	var missing []string
	date := in.AccountingDate
	var dr, cr money.Cents
	settles := false
	dayRate := map[string]string{}
	rateOf := func(cur string) (string, error) {
		if r, ok := dayRate[cur]; ok {
			return r, nil
		}
		typ, err := s.PM.Parameter(ctx, tid, "ACCT_FX_RATE_TYPE")
		if err != nil {
			return "", err
		}
		if typ == "" {
			typ = "bi_middle"
		}
		r, err := s.PM.Rate(ctx, tid, cur, b.Currency, typ, date)
		if err != nil {
			return "", err
		}
		if r == "" {
			return "", apperr.Conflict("NO_RATE", fmt.Sprintf("Kurs %s ke %s (%s) tanggal %s belum ada di master Kurs Portal Master.", cur, b.Currency, typ, date))
		}
		if x, err := money.ParseRate(trimRateText(r)); err == nil {
			r = x.String()
		}
		dayRate[cur] = r
		return r, nil
	}
	for _, l := range in.Lines {
		role := strings.ToUpper(strings.TrimSpace(l.Role))
		cur, rate := strings.ToUpper(l.Currency), l.Rate
		if cur == "" {
			cur, rate = in.Currency, firstOf(l.Rate, in.Rate)
		}
		if cur == b.Currency {
			rate = ""
		} else if l.Hint.Settles != "" {
			hr, err := s.historicalRate(ctx, in.Source, l.Hint.Settles, cur)
			if err != nil {
				return nil, err
			}
			if hr != "" {
				rate, settles = hr, true
			}
		}
		if cur != b.Currency && strings.TrimSpace(rate) == "" {
			r, err := rateOf(cur)
			if err != nil {
				return nil, err
			}
			rate = r
		}
		group := s.chargeGroup(ctx, tid, l.Hint.ChargeCode)
		code, err := s.resolveAccount(ctx, tid, b, date, lookup{source: in.Source, docType: in.DocType, currency: cur, chargeGroup: group, role: role, hint: l.Hint})
		if err != nil {
			return nil, err
		}
		if code == "" {
			what := roleName(role)
			switch {
			case l.Hint.ChargeCode != "":
				what += " (kode biaya " + l.Hint.ChargeCode + ")"
			case l.Hint.TaxType != "":
				what += " (jenis pajak " + l.Hint.TaxType + ")"
			case l.Hint.BankAccount != "":
				what += " (rekening " + l.Hint.BankAccount + ")"
			}
			missing = append(missing, what)
			continue
		}
		dims := map[string]string{}
		for k, v := range in.Dims {
			dims[k] = v
		}
		for k, v := range l.Dims {
			dims[k] = v
		}
		li := LineInput{Account: code, Currency: cur, Rate: rate, Dims: dims, Partner: firstOf(l.Partner, in.Partner), TaxRegistration: in.TaxRegistration,
			Reference: l.Ref, Description: l.Description, Role: role}
		amt, _ := money.Parse(l.Amount)
		r := money.One()
		if cur != b.Currency {
			if x, err := money.ParseRate(rate); err == nil {
				r = x
			}
		}
		if strings.EqualFold(l.Side, "D") {
			li.Debit = l.Amount
			dr += r.Convert(amt)
		} else {
			li.Credit = l.Amount
			cr += r.Convert(amt)
		}
		out = append(out, li)
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, apperr.Conflict("NO_ACCOUNT", "Akun belum ditentukan untuk: "+strings.Join(dedupe(missing), ", ")+". Atur di Portal Master (Penentuan Akun, atau akun di master terkait), lalu proses ulang.")
	}
	diff := dr - cr
	if diff == 0 {
		return out, nil
	}
	role, desc := "", ""
	switch {
	case settles && diff > 0:
		role, desc = "FX_GAIN", "Laba selisih kurs pelunasan"
	case settles:
		role, desc = "FX_LOSS", "Rugi selisih kurs pelunasan"
	case abs(diff) <= money.Cents(len(in.Lines)):
		role, desc = "ROUNDING", "Selisih pembulatan kurs"
	default:
		return out, nil // a real imbalance: buildLines names it
	}
	code, err := s.resolveAccount(ctx, tid, b, date, lookup{source: in.Source, docType: in.DocType, currency: b.Currency, role: role})
	if err != nil {
		return nil, err
	}
	if code == "" {
		return nil, apperr.Conflict("NO_ACCOUNT", "Akun belum ditentukan untuk: "+roleName(role)+". Atur di Portal Master (Penentuan Akun), lalu proses ulang.")
	}
	li := LineInput{Account: code, Currency: b.Currency, Role: role, Description: desc}
	if diff > 0 {
		li.Credit = money.Cents(diff).String()
	} else {
		li.Debit = money.Cents(-diff).String()
	}
	return append(out, li), nil
}

// historicalRate is the rate a module's document was booked at (its receivable or payable lines in currency cur),
// with 8 decimals; "" when it is not in the books.
func (s *Service) historicalRate(ctx context.Context, source, docID, cur string) (string, error) {
	var r *string
	err := s.DB.Q(ctx).QueryRow(ctx, `SELECT round(sum(l.debit + l.credit) / nullif(sum(l.amount_tx), 0), 8)::text FROM acct.journal_line l JOIN acct.journal j ON j.id = l.journal_id
		WHERE j.source_module = $1 AND j.source_doc_id = $2 AND j.kind = 'auto' AND j.status = 'posted' AND j.reversed_by_id IS NULL
		AND l.account_role IN ('RECEIVABLE', 'PAYABLE') AND l.currency = $3`, source, docID, cur).Scan(&r)
	if err != nil || r == nil {
		return "", err
	}
	return trimRateText(*r), nil
}

func trimRateText(s string) string { return trimRate(s) }

func abs(c money.Cents) money.Cents {
	if c < 0 {
		return -c
	}
	return c
}

func firstOf(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func dedupe(list []string) []string {
	var out []string
	for i, x := range list {
		if i == 0 || x != list[i-1] {
			out = append(out, x)
		}
	}
	return out
}

func roleName(r string) string {
	n := map[string]string{"RECEIVABLE": "piutang usaha", "PAYABLE": "utang usaha", "REVENUE": "pendapatan", "COST": "biaya langsung", "EXPENSE": "beban",
		"OUTPUT_VAT": "PPN Keluaran", "INPUT_VAT": "PPN Masukan", "WHT_PAYABLE": "utang PPh", "WHT_PREPAID": "PPh dibayar dimuka", "BANK": "kas/bank",
		"BANK_FEE": "biaya administrasi bank", "CUSTOMER_DEPOSIT": "deposit pelanggan", "VENDOR_ADVANCE": "uang muka pemasok", "PASS_THROUGH": "talangan",
		"FX_GAIN": "laba selisih kurs", "FX_LOSS": "rugi selisih kurs", "ROUNDING": "selisih pembulatan", "SALARY_PAYABLE": "utang gaji",
		"INVENTORY": "persediaan", "GRNI": "barang diterima belum ditagih", "RETAINED_EARNINGS": "laba ditahan"}[r]
	if n == "" {
		return r
	}
	return n
}

// reverseEvent posts the reversal of the journal a document's earlier revision made (its void, unapprove or
// replacement). A document voided before it ever reached the books leaves nothing to reverse.
func (s *Service) reverseEvent(ctx context.Context, u access.User, b Book, p Period, late bool, eventID string, in EventInput) (outcome, error) {
	var jid string
	err := s.DB.Q(ctx).QueryRow(ctx, `SELECT j.id FROM acct.journal j JOIN acct.event e ON e.id = j.event_id
		WHERE j.source_module = $1 AND j.source_doc_type = $2 AND j.source_doc_id = $3 AND j.kind = 'auto' AND j.status = 'posted' AND j.reversed_by_id IS NULL
		AND e.revision <= $4 ORDER BY e.revision DESC LIMIT 1`, in.Source, in.DocType, in.DocID, in.Revision).Scan(&jid)
	if errors.Is(err, pgx.ErrNoRows) {
		var postStatus string
		err := s.DB.Q(ctx).QueryRow(ctx, `SELECT status FROM acct.event WHERE source = $1 AND doc_type = $2 AND doc_id = $3 AND revision = $4 AND action = 'post'`,
			in.Source, in.DocType, in.DocID, in.Revision).Scan(&postStatus)
		switch {
		case err == nil && (postStatus == "exception" || postStatus == "skipped"):
			// never journaled: the void closes the queued post too
			if _, err := s.DB.Q(ctx).Exec(ctx, `UPDATE acct.event SET status = 'skipped', reason = 'Dokumen dibatalkan sebelum terjurnal.', processed_at = now()
				WHERE source = $1 AND doc_type = $2 AND doc_id = $3 AND revision = $4 AND action = 'post' AND status = 'exception'`, in.Source, in.DocType, in.DocID, in.Revision); err != nil {
				return outcome{}, err
			}
			return outcome{status: "skipped", reason: "Dokumen belum pernah terjurnal; tidak ada yang dibalik."}, nil
		case errors.Is(err, pgx.ErrNoRows):
			return outcome{}, apperr.Conflict("WAITING_POST", "Menunggu peristiwa post dokumen ini; dibalik otomatis begitu jurnalnya ada.")
		case err != nil:
			return outcome{}, err
		}
		return outcome{status: "skipped", reason: "Jurnal dokumen ini sudah dibalik."}, nil
	}
	if err != nil {
		return outcome{}, err
	}
	desc := strings.TrimSpace("Balik " + strings.ToUpper(in.Source) + " " + in.DocType + " " + in.DocNo + " " + in.Description)
	var rid string
	date := in.AccountingDate
	if late {
		date = p.Start
	}
	if err := s.DB.Q(ctx).QueryRow(ctx, `INSERT INTO acct.journal (book_id, period_id, kind, status, accounting_date, document_date, late, description, total,
		reverses_id, source_module, source_doc_type, source_doc_id, source_doc_no, source_link, event_id, created_by)
		SELECT book_id, $2, 'reversal', 'draft', $3::date, $4::date, $5, $6, total, id, source_module, source_doc_type, source_doc_id, coalesce($7, source_doc_no),
			source_link, $8, $9 FROM acct.journal WHERE id = $1 RETURNING id`, jid, p.ID, date, in.DocumentDate, late, trim500(desc), nullIf(in.DocNo), eventID, u.ID).Scan(&rid); err != nil {
		return outcome{}, err
	}
	if _, err := s.DB.Q(ctx).Exec(ctx, `INSERT INTO acct.journal_line (journal_id, line_no, account_id, account_code, account_no, account_name, account_type,
		debit, credit, currency, amount_tx, rate, dim_set_id, partner_code, tax_registration_code, account_role, reference, description)
		SELECT $2, line_no, account_id, account_code, account_no, account_name, account_type, credit, debit, currency, amount_tx, rate, dim_set_id,
			partner_code, tax_registration_code, account_role, reference, description FROM acct.journal_line WHERE journal_id = $1`, jid, rid); err != nil {
		return outcome{}, err
	}
	if err := s.post(ctx, u, b, rid); err != nil {
		return outcome{}, err
	}
	return outcome{status: "posted", journal: rid}, nil
}

func trim500(s string) string {
	if len(s) > 500 {
		return s[:500]
	}
	return s
}

/* ---------------- Queue ---------------- */

// Event is a stored event as the queue page shows it.
type Event struct {
	ID             string     `json:"id"`
	Source         string     `json:"source"`
	DocType        string     `json:"docType"`
	DocID          string     `json:"docId"`
	DocNo          *string    `json:"docNo"`
	Revision       int        `json:"revision"`
	Action         string     `json:"action"`
	AccountingDate string     `json:"accountingDate"`
	LegalEntity    *string    `json:"legalEntity"`
	Total          string     `json:"total"`
	Status         string     `json:"status"`
	Reason         *string    `json:"reason"`
	JournalID      *string    `json:"journalId"`
	JournalNumber  *string    `json:"journalNumber"`
	Attempts       int        `json:"attempts"`
	ReceivedAt     time.Time  `json:"receivedAt"`
	ProcessedAt    *time.Time `json:"processedAt"`
	Link           string     `json:"link"`
}

type EventPage struct {
	Items  []Event        `json:"items"`
	Total  int            `json:"total"`
	Page   int            `json:"page"`
	Size   int            `json:"size"`
	Counts map[string]int `json:"counts"`
}

// Events lists events (the integration queue: status=exception), newest first.
func (s *Service) Events(ctx context.Context, status, source, docID, q string, page, size int) (EventPage, error) {
	if _, err := access.Require(ctx, "acct.exception", "read"); err != nil {
		if _, err2 := access.Require(ctx, "acct.journal", "read"); err2 != nil {
			return EventPage{}, err
		}
	}
	if size <= 0 || size > 200 {
		size = 25
	}
	if page <= 0 {
		page = 1
	}
	where := []string{"true"}
	var args []any
	arg := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	if status != "" {
		where = append(where, "e.status = "+arg(status))
	}
	if source != "" {
		where = append(where, "e.source = "+arg(strings.ToLower(source)))
	}
	if docID != "" {
		where = append(where, "e.doc_id = "+arg(docID))
	}
	if t := strings.TrimSpace(q); t != "" {
		a := arg("%" + strings.ToLower(t) + "%")
		where = append(where, "(lower(coalesce(e.doc_no, '')) LIKE "+a+" OR lower(coalesce(e.reason, '')) LIKE "+a+")")
	}
	cond := strings.Join(where, " AND ")
	out := EventPage{Page: page, Size: size, Counts: map[string]int{}}
	if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT count(*) FROM acct.event e WHERE `+cond, args...).Scan(&out.Total); err != nil {
		return out, err
	}
	rows, err := s.DB.Q(ctx).Query(ctx, `SELECT e.id, e.source, e.doc_type, e.doc_id, e.doc_no, e.revision, e.action, to_char(e.accounting_date, 'YYYY-MM-DD'),
		e.legal_entity, e.total::text, e.status, e.reason, e.journal_id, j.number, e.attempts, e.received_at, e.processed_at, coalesce(e.payload->>'link', '')
		FROM acct.event e LEFT JOIN acct.journal j ON j.id = e.journal_id WHERE `+cond+fmt.Sprintf(` ORDER BY e.received_at DESC LIMIT %d OFFSET %d`, size, (page-1)*size), args...)
	if err != nil {
		return out, err
	}
	out.Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Event, error) {
		var e Event
		err := r.Scan(&e.ID, &e.Source, &e.DocType, &e.DocID, &e.DocNo, &e.Revision, &e.Action, &e.AccountingDate, &e.LegalEntity, &e.Total, &e.Status,
			&e.Reason, &e.JournalID, &e.JournalNumber, &e.Attempts, &e.ReceivedAt, &e.ProcessedAt, &e.Link)
		return e, err
	})
	if err != nil {
		return out, err
	}
	if out.Items == nil {
		out.Items = []Event{}
	}
	rows, err = s.DB.Q(ctx).Query(ctx, `SELECT status, count(*) FROM acct.event GROUP BY status`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return out, err
		}
		out.Counts[st] = n
	}
	return out, rows.Err()
}

// Retry processes a queued event again (after its masters or periods were fixed).
func (s *Service) Retry(ctx context.Context, id string) (EventResult, error) {
	u, err := access.Require(ctx, "acct.exception", "update")
	if err != nil {
		return EventResult{}, err
	}
	if !uuidRe.MatchString(id) {
		return EventResult{}, apperr.NotFound()
	}
	ctx = pm.WithMemo(ctx)
	var res EventResult
	err = s.DB.InTx(ctx, func(ctx context.Context) error {
		var raw []byte
		var status string
		err := s.DB.Q(ctx).QueryRow(ctx, `SELECT payload, status FROM acct.event WHERE id = $1 FOR UPDATE`, id).Scan(&raw, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.NotFound()
		}
		if err != nil {
			return err
		}
		if status != "exception" {
			return apperr.Conflict("EVENT_DONE", "Peristiwa ini sudah selesai diproses.")
		}
		var in EventInput
		if err := json.Unmarshal(raw, &in); err != nil {
			return err
		}
		if _, err := s.DB.Q(ctx).Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, eventKeyLock(u.TenantID, in)); err != nil {
			return err
		}
		if _, err := s.DB.Q(ctx).Exec(ctx, `UPDATE acct.event SET attempts = attempts + 1 WHERE id = $1`, id); err != nil {
			return err
		}
		if err := s.process(ctx, u, id, in); err != nil {
			return err
		}
		res, err = s.result(ctx, id)
		if err != nil {
			return err
		}
		bookID := ""
		if res.JournalID != nil {
			_ = s.DB.Q(ctx).QueryRow(ctx, `SELECT book_id::text FROM acct.journal WHERE id = $1`, *res.JournalID).Scan(&bookID)
		}
		return s.audit(ctx, u, "event.retried", "event", id, bookID, fmt.Sprintf("Peristiwa %s %s %s diproses ulang: %s", in.Source, in.DocType, in.DocNo, res.Status), nil)
	})
	return res, err
}

/* ---------------- Completeness ---------------- */

// CompletenessRow compares what a module made final on a day with what reached the books.
type CompletenessRow struct {
	Source      string `json:"source"`
	Day         string `json:"day"`
	DocType     string `json:"docType"`
	SourceCount int    `json:"sourceCount"`
	SourceTotal string `json:"sourceTotal"`
	AcctCount   int    `json:"acctCount"`
	AcctTotal   string `json:"acctTotal"`
	OK          bool   `json:"ok"`
}

// SourceSummary is a module's own count and total (Σ debit in the document currency) of the post events of a day.
type SourceSummary struct {
	DocType string `json:"docType"`
	Count   int    `json:"count"`
	Total   string `json:"total"`
}

// SummaryReader asks a module for its summary of a day (Freight Forwarding: GET /ff/accounting/summary).
type SummaryReader interface {
	Summary(ctx context.Context, tid, source, day string) ([]SourceSummary, error)
}

// CheckCompleteness compares a module's summary with the accepted events, day by day (at most 62 days), and keeps the
// result for the closing checklist.
func (s *Service) CheckCompleteness(ctx context.Context, sr SummaryReader, source, from, to string) ([]CompletenessRow, error) {
	u, err := access.Require(ctx, "acct.exception", "read")
	if err != nil {
		return nil, err
	}
	return s.checkCompleteness(ctx, u.TenantID, sr, source, from, to)
}

func (s *Service) checkCompleteness(ctx context.Context, tid string, sr SummaryReader, source, from, to string) ([]CompletenessRow, error) {
	source = strings.ToLower(strings.TrimSpace(source))
	if source == "" {
		source = "ff"
	}
	f, err1 := ParseDay(from)
	t, err2 := ParseDay(to)
	if err1 != nil || err2 != nil || t.Before(f) || t.Sub(f) > 62*24*time.Hour {
		return nil, apperr.Validation([]apperr.Problem{{Field: "from", Message: "Rentang tanggal YYYY-MM-DD, paling panjang 62 hari."}})
	}
	var out []CompletenessRow
	for d := f; !d.After(t); d = d.AddDate(0, 0, 1) {
		ds := d.Format(day)
		sum, err := sr.Summary(ctx, tid, source, ds)
		if err != nil {
			return nil, err
		}
		got := map[string]SourceSummary{}
		for _, x := range sum {
			got[x.DocType] = x
		}
		rows, err := s.DB.Q(ctx).Query(ctx, `SELECT doc_type, count(*), sum(total)::text FROM acct.event WHERE source = $1 AND accounting_date = $2::date AND action = 'post'
			AND status IN ('posted', 'skipped') GROUP BY doc_type`, source, ds)
		if err != nil {
			return nil, err
		}
		mine := map[string][2]string{}
		counts := map[string]int{}
		for rows.Next() {
			var dt, tot string
			var n int
			if err := rows.Scan(&dt, &n, &tot); err != nil {
				rows.Close()
				return nil, err
			}
			counts[dt], mine[dt] = n, [2]string{tot, ""}
		}
		rows.Close()
		types := map[string]bool{}
		for k := range got {
			types[k] = true
		}
		for k := range mine {
			types[k] = true
		}
		for dt := range types {
			st, _ := money.Parse(orZero(got[dt].Total))
			at, _ := money.Parse(orZero(normalizeNum(mine[dt][0])))
			r := CompletenessRow{Source: source, Day: ds, DocType: dt, SourceCount: got[dt].Count, SourceTotal: st.String(), AcctCount: counts[dt], AcctTotal: at.String()}
			r.OK = r.SourceCount == r.AcctCount && st == at
			if _, err := s.DB.Q(ctx).Exec(ctx, `INSERT INTO acct.completeness (source, day, doc_type, source_count, source_total, acct_count, acct_total)
				VALUES ($1, $2::date, $3, $4, $5::numeric / 100, $6, $7::numeric / 100) ON CONFLICT (tenant_id, source, day, doc_type) DO UPDATE SET
				source_count = EXCLUDED.source_count, source_total = EXCLUDED.source_total, acct_count = EXCLUDED.acct_count, acct_total = EXCLUDED.acct_total, checked_at = now()`,
				source, ds, dt, r.SourceCount, int64(st), r.AcctCount, int64(at)); err != nil {
				return nil, err
			}
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Day != out[j].Day {
			return out[i].Day < out[j].Day
		}
		return out[i].DocType < out[j].DocType
	})
	if out == nil {
		out = []CompletenessRow{}
	}
	return out, nil
}

func orZero(s string) string {
	if strings.TrimSpace(s) == "" {
		return "0"
	}
	return s
}

// normalizeNum keeps two decimals of a numeric's text ("1011.0000" → "1011.00").
func normalizeNum(s string) string {
	if i := strings.Index(s, "."); i >= 0 && len(s) > i+3 {
		return s[:i+3]
	}
	return s
}

// CompletenessFor is the completeness check of background work (no caller).
func (s *Service) CompletenessFor(ctx context.Context, tid string, sr SummaryReader, source, from, to string) ([]CompletenessRow, error) {
	return s.checkCompleteness(ctx, tid, sr, source, from, to)
}

// RetryAll processes every queued event again (at most 500, oldest first): after a book was opened or a master fixed.
func (s *Service) RetryAll(ctx context.Context) (map[string]int, error) {
	if _, err := access.Require(ctx, "acct.exception", "update"); err != nil {
		return nil, err
	}
	rows, err := s.DB.Q(ctx).Query(ctx, `SELECT id::text FROM acct.event WHERE status = 'exception' ORDER BY received_at LIMIT 500`)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := map[string]int{"posted": 0, "skipped": 0, "exception": 0}
	for _, id := range ids {
		res, err := s.Retry(ctx, id)
		if err != nil {
			var ae *apperr.Error
			if errors.As(err, &ae) && ae.Code == "EVENT_DONE" {
				continue // done meanwhile (a post that let its waiting reverse through)
			}
			return out, err
		}
		out[res.Status]++
	}
	return out, nil
}
