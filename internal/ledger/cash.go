package ledger

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"alir.local/acct-service/internal/money"
	"alir.local/acct-service/internal/platform/access"
	"alir.local/acct-service/internal/platform/apperr"
	"alir.local/acct-service/internal/pm"
)

// Kas & Bank (Phase 2, spec section 12): Kas Masuk, Kas Keluar and Transfer are journals of kind cash with a cash
// header. The user writes the other side (accounts, amounts, dimensions); the bank or cash-box lines come from the
// Rekening Bank Perusahaan and its Kas & Bank account. They follow the manual journal's flow (draft → submitted →
// approved → posted, the maker never approves or posts) with the rights of acct.cash, and are numbered CR / CP / CT.
// Receivables and payables are not settled here (decision P1: FF until Phase 3), so the other side takes no control
// account; a cash box never goes below zero.

var cashDocTypes = map[string]string{"in": "ACCT.CR", "out": "ACCT.CP", "transfer": "ACCT.CT"}

// CashLineInput is one line of the other side of a Kas Masuk / Kas Keluar.
type CashLineInput struct {
	Account     string            `json:"account"`
	Amount      string            `json:"amount"`
	Dims        map[string]string `json:"dims"`
	Partner     string            `json:"partner"`
	Reference   string            `json:"reference"`
	Description string            `json:"description"`
}

// CashInput is a cash document as the form sends it.
type CashInput struct {
	Book           string `json:"book"`
	Kind           string `json:"kind"` // in | out | transfer
	AccountingDate string `json:"accountingDate"`
	DocumentDate   string `json:"documentDate"`
	Account        string `json:"account"`   // Rekening Bank Perusahaan (transfer: from)
	ToAccount      string `json:"toAccount"` // transfer: to
	Rate           string `json:"rate"`      // the account's currency to the book's; empty = Kurs of the day
	Amount         string `json:"amount"`    // transfer: taken from the account
	ToAmount       string `json:"toAmount"`  // transfer: put in the other account (another currency); empty = Amount
	ToRate         string `json:"toRate"`
	Fee            string `json:"fee"` // transfer: bank fee taken from the account
	Party          string `json:"party"`
	Reference      string `json:"reference"`
	Description    string `json:"description"`
	// Lines are the other side of Kas Masuk / Kas Keluar (the bank line is made from Account).
	Lines   []CashLineInput `json:"lines"`
	Version int             `json:"version"`
}

type cashHeader struct {
	kind, account, accountTo, party, reference string
}

// cashAccount reads a Rekening Bank Perusahaan with its Kas & Bank account.
func (s *Service) cashAccount(ctx context.Context, tid, code, field string, probs *[]apperr.Problem) (pm.BankAccount, pm.Account, bool, error) {
	add := func(msg string) { *probs = append(*probs, apperr.Problem{Field: field, Message: msg}) }
	code = strings.TrimSpace(code)
	if code == "" {
		add("Pilih rekening atau kas.")
		return pm.BankAccount{}, pm.Account{}, false, nil
	}
	a, err := s.PM.BankAccount(ctx, tid, code)
	if errors.Is(err, pm.ErrNotFound) {
		add(fmt.Sprintf("Rekening %s tidak ditemukan di Rekening Bank Perusahaan.", code))
		return a, pm.Account{}, false, nil
	}
	if err != nil {
		return a, pm.Account{}, false, err
	}
	if !a.Active {
		add(fmt.Sprintf("Rekening %s nonaktif.", a.Name))
		return a, pm.Account{}, false, nil
	}
	if a.GLAccountCode == nil || *a.GLAccountCode == "" {
		add(fmt.Sprintf("Rekening %s belum punya akun buku besar (Portal Master → Rekening Bank Perusahaan).", a.Name))
		return a, pm.Account{}, false, nil
	}
	gl, err := s.PM.Account(ctx, tid, *a.GLAccountCode)
	if errors.Is(err, pm.ErrNotFound) {
		add(fmt.Sprintf("Akun buku besar rekening %s tidak ditemukan.", a.Name))
		return a, gl, false, nil
	}
	if err != nil {
		return a, gl, false, err
	}
	if a.CurrencyISO == "" {
		a.CurrencyISO = "IDR"
	}
	return a, gl, true, nil
}

// dayRate is the Kurs of a day from Portal Master (System Parameter ACCT_FX_RATE_TYPE, default bi_middle).
func (s *Service) dayRate(ctx context.Context, tid string, b Book, cur, date string) (string, error) {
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
		return "", apperr.Validation([]apperr.Problem{{Field: "rate", Message: fmt.Sprintf("Kurs %s ke %s (%s) tanggal %s belum ada di master Kurs; isi kurs dokumen.", cur, b.Currency, typ, date)}})
	}
	return trimRate(r), nil
}

// rateFor is the rate of a currency on a document: the one written, else the day's Kurs; 1 for the book's currency.
func (s *Service) rateFor(ctx context.Context, tid string, b Book, cur, written, date, field string, probs *[]apperr.Problem) (money.Rate, string, error) {
	if cur == b.Currency {
		return money.One(), "", nil
	}
	if strings.TrimSpace(written) != "" {
		r, err := money.ParseRate(written)
		if err != nil {
			*probs = append(*probs, apperr.Problem{Field: field, Message: "Kurs berupa angka positif, paling banyak 8 desimal."})
			return money.One(), "", nil
		}
		return r, r.String(), nil
	}
	text, err := s.dayRate(ctx, tid, b, cur, date)
	if err != nil {
		return money.One(), "", err
	}
	r, err := money.ParseRate(text)
	if err != nil {
		return money.One(), "", err
	}
	return r, r.String(), nil
}

// buildCash turns a cash document into journal lines (validated like any journal).
func (s *Service) buildCash(ctx context.Context, tid string, b Book, in CashInput) (manualHeader, cashHeader, []built, money.Cents, error) {
	var ch cashHeader
	h, probs := s.parseHeader(JournalInput{AccountingDate: in.AccountingDate, DocumentDate: in.DocumentDate, Description: in.Description})
	ch.kind = strings.TrimSpace(in.Kind)
	if _, ok := cashDocTypes[ch.kind]; !ok {
		probs = append(probs, apperr.Problem{Field: "kind", Message: "Jenis: in (Kas Masuk), out (Kas Keluar), atau transfer."})
	}
	ch.party, ch.reference = strings.TrimSpace(in.Party), strings.TrimSpace(in.Reference)
	if len(ch.party) > 150 || len(ch.reference) > 100 {
		probs = append(probs, apperr.Problem{Field: "party", Message: "Pihak paling banyak 150 karakter, referensi 100."})
	}
	if len(probs) > 0 {
		return h, ch, nil, 0, apperr.Validation(probs)
	}
	date := h.date.Format(day)
	acc, gl, ok, err := s.cashAccount(ctx, tid, in.Account, "account", &probs)
	if err != nil {
		return h, ch, nil, 0, err
	}
	ch.account = acc.Code
	var lines []LineInput
	paired := false
	switch ch.kind {
	case "in", "out":
		if len(in.Lines) == 0 {
			probs = append(probs, apperr.Problem{Field: "lines", Message: "Isi minimal satu baris akun lawan."})
		}
		if len(in.Lines) > 200 {
			probs = append(probs, apperr.Problem{Field: "lines", Message: "Paling banyak 200 baris."})
		}
		if !ok || len(probs) > 0 {
			return h, ch, nil, 0, apperr.Validation(probs)
		}
		cur := acc.CurrencyISO
		_, rateText, err := s.rateFor(ctx, tid, b, cur, in.Rate, date, "rate", &probs)
		if err != nil {
			return h, ch, nil, 0, err
		}
		bankSide, otherSide := "debit", "credit"
		if ch.kind == "out" {
			bankSide, otherSide = "credit", "debit"
		}
		set := func(l *LineInput, side string, amt money.Cents) {
			if side == "debit" {
				l.Debit = amt.String()
			} else {
				l.Credit = amt.String()
			}
		}
		var sum money.Cents
		var others []LineInput
		for i, x := range in.Lines {
			amt, err := money.Parse(x.Amount)
			if err != nil || amt <= 0 {
				probs = append(probs, apperr.Problem{Field: fmt.Sprintf("lines.%d.amount", i), Message: "Nilai lebih dari nol, paling banyak 2 desimal."})
				continue
			}
			if code := strings.TrimSpace(x.Account); code != "" {
				a, err := s.PM.Account(ctx, tid, code)
				if err == nil && a.ControlKind != "" && a.ControlKind != "none" {
					msg := fmt.Sprintf("Akun %s %s adalah akun kontrol (%s); pelunasan piutang/utang tetap di modulnya, transfer antar rekening lewat Transfer.", a.AccountNo, a.Name, controlName(a.ControlKind))
					probs = append(probs, apperr.Problem{Field: fmt.Sprintf("lines.%d.account", i), Message: msg})
					continue
				} else if err != nil && !errors.Is(err, pm.ErrNotFound) {
					return h, ch, nil, 0, err
				}
			}
			l := LineInput{Account: x.Account, Currency: cur, Rate: rateText, Dims: x.Dims, Partner: x.Partner, Reference: x.Reference, Description: x.Description}
			set(&l, otherSide, amt)
			others = append(others, l)
			sum += amt
		}
		if len(probs) > 0 {
			return h, ch, nil, 0, apperr.Validation(probs)
		}
		bank := func(amt money.Cents, desc string) LineInput {
			l := LineInput{Account: gl.Code, Currency: cur, Rate: rateText, Role: "BANK", Reference: ch.reference, Description: desc}
			set(&l, bankSide, amt)
			return l
		}
		if cur == b.Currency {
			lines = append(lines, bank(sum, ch.party))
			lines = append(lines, others...)
		} else {
			paired = true
			// one bank line per line of the other side: each converts with the same rate, so the journal balances
			for _, o := range others {
				a, _ := money.Parse(o.Debit + o.Credit)
				lines = append(lines, bank(a, firstNonEmpty(&o.Description, ch.party)), o)
			}
		}
	case "transfer":
		to, toGL, okTo, err := s.cashAccount(ctx, tid, in.ToAccount, "toAccount", &probs)
		if err != nil {
			return h, ch, nil, 0, err
		}
		ch.accountTo = to.Code
		if ok && okTo && (acc.Code == to.Code || gl.ID == toGL.ID) {
			probs = append(probs, apperr.Problem{Field: "toAccount", Message: "Rekening tujuan harus berbeda dari rekening asal."})
		}
		amt, err := money.Parse(in.Amount)
		if err != nil || amt <= 0 {
			probs = append(probs, apperr.Problem{Field: "amount", Message: "Nilai transfer lebih dari nol, paling banyak 2 desimal."})
		}
		var fee money.Cents
		if strings.TrimSpace(in.Fee) != "" {
			if fee, err = money.Parse(in.Fee); err != nil || fee < 0 {
				probs = append(probs, apperr.Problem{Field: "fee", Message: "Biaya transfer berupa angka, paling banyak 2 desimal."})
			}
		}
		if !ok || !okTo || len(probs) > 0 {
			return h, ch, nil, 0, apperr.Validation(probs)
		}
		toAmt := amt
		if acc.CurrencyISO != to.CurrencyISO {
			if toAmt, err = money.Parse(in.ToAmount); err != nil || toAmt <= 0 {
				return h, ch, nil, 0, apperr.Validation([]apperr.Problem{{Field: "toAmount", Message: fmt.Sprintf("Nilai yang diterima dalam %s wajib diisi.", to.CurrencyISO)}})
			}
		} else if strings.TrimSpace(in.ToAmount) != "" {
			if x, err := money.Parse(in.ToAmount); err != nil || x != amt {
				return h, ch, nil, 0, apperr.Validation([]apperr.Problem{{Field: "toAmount", Message: "Mata uang sama: nilai diterima sama dengan nilai transfer."}})
			}
		}
		fromRate, fromText, err := s.rateFor(ctx, tid, b, acc.CurrencyISO, in.Rate, date, "rate", &probs)
		if err != nil {
			return h, ch, nil, 0, err
		}
		toWritten := in.ToRate
		if toWritten == "" && to.CurrencyISO == acc.CurrencyISO {
			toWritten = in.Rate
		}
		toRate, toText, err := s.rateFor(ctx, tid, b, to.CurrencyISO, toWritten, date, "toRate", &probs)
		if err != nil {
			return h, ch, nil, 0, err
		}
		if len(probs) > 0 {
			return h, ch, nil, 0, apperr.Validation(probs)
		}
		lines = append(lines,
			LineInput{Account: toGL.Code, Debit: toAmt.String(), Currency: to.CurrencyISO, Rate: toText, Role: "BANK", Reference: ch.reference, Description: "Dari " + acc.Name},
			LineInput{Account: gl.Code, Credit: amt.String(), Currency: acc.CurrencyISO, Rate: fromText, Role: "BANK", Reference: ch.reference, Description: "Ke " + to.Name})
		// a transfer between currencies: the difference of the two sides in the book's currency is an exchange result
		if diff := fromRate.Convert(amt) - toRate.Convert(toAmt); diff != 0 {
			role := "FX_LOSS"
			if diff < 0 {
				role = "FX_GAIN"
			}
			code, err := s.resolveAccount(ctx, tid, b, date, lookup{source: "acct", docType: "cash_transfer", currency: acc.CurrencyISO, role: role})
			if err != nil {
				return h, ch, nil, 0, err
			}
			if code == "" {
				return h, ch, nil, 0, apperr.Validation([]apperr.Problem{{Field: "toAmount", Message: fmt.Sprintf("Penentuan Akun untuk %s belum ada (Portal Master).", role)}})
			}
			l := LineInput{Account: code, Currency: b.Currency, Role: role, Description: "Selisih kurs transfer"}
			if diff > 0 {
				l.Debit = diff.String()
			} else {
				l.Credit = money.Cents(-diff).String()
			}
			lines = append(lines, l)
		}
		if fee > 0 {
			code, err := s.resolveAccount(ctx, tid, b, date, lookup{source: "acct", docType: "cash_transfer", currency: acc.CurrencyISO, role: "BANK_FEE"})
			if err != nil {
				return h, ch, nil, 0, err
			}
			if code == "" {
				return h, ch, nil, 0, apperr.Validation([]apperr.Problem{{Field: "fee", Message: "Penentuan Akun untuk BANK_FEE (biaya administrasi bank) belum ada (Portal Master)."}})
			}
			lines = append(lines,
				LineInput{Account: code, Debit: fee.String(), Currency: acc.CurrencyISO, Rate: fromText, Role: "BANK_FEE", Description: "Biaya transfer"},
				LineInput{Account: gl.Code, Credit: fee.String(), Currency: acc.CurrencyISO, Rate: fromText, Role: "BANK", Reference: ch.reference, Description: "Biaya transfer"})
		}
	}
	out, total, lp, err := s.buildLines(ctx, tid, b, h.date, lines, lineRules{allowControl: true})
	if err != nil {
		return h, ch, nil, 0, err
	}
	if len(lp) > 0 {
		return h, ch, nil, 0, apperr.Validation(mapCashProblems(ch.kind, paired, len(in.Lines), lp))
	}
	return h, ch, out, total, nil
}

// mapCashProblems points the problems of generated lines back at the form: for Kas Masuk / Kas Keluar in the book's
// currency line 0 is the bank and line i+1 the form's line i; in another currency the lines come in pairs (bank, other).
// A transfer's problems go to its account.
func mapCashProblems(kind string, paired bool, n int, probs []apperr.Problem) []apperr.Problem {
	out := make([]apperr.Problem, 0, len(probs))
	for _, p := range probs {
		var i int
		var field string
		if _, err := fmt.Sscanf(strings.Replace(p.Field, ".", " ", 2), "lines %d %s", &i, &field); err != nil || kind == "transfer" {
			if kind == "transfer" || strings.HasPrefix(p.Field, "lines.") {
				p.Field = "account"
			}
			out = append(out, p)
			continue
		}
		other, bank := i-1, i == 0
		if paired {
			other, bank = i/2, i%2 == 0
		}
		if bank || other < 0 || other >= n {
			p.Field = "account"
		} else {
			p.Field = fmt.Sprintf("lines.%d.%s", other, field)
		}
		out = append(out, p)
	}
	return out
}

// CreateCash saves a Kas Masuk / Kas Keluar / Transfer as a draft.
func (s *Service) CreateCash(ctx context.Context, in CashInput) (Journal, error) {
	u, err := access.Require(ctx, "acct.cash", "create")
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
		h, ch, lines, total, err := s.buildCash(ctx, u.TenantID, b, in)
		if err != nil {
			return err
		}
		p, err := s.periodForManual(ctx, u.TenantID, b, h)
		if err != nil {
			return err
		}
		if err := glOpen(p); err != nil {
			return err
		}
		if err := s.DB.Q(ctx).QueryRow(ctx, `INSERT INTO acct.journal (book_id, period_id, kind, status, accounting_date, document_date, description, total,
			created_by, cash_kind, cash_account, cash_account_to, cash_party, cash_reference)
			VALUES ($1, $2, 'cash', 'draft', $3::date, $4::date, $5, $6::numeric / 100, $7, $8, $9, $10, $11, $12) RETURNING id`,
			b.ID, p.ID, h.date.Format(day), h.docDate.Format(day), h.desc, int64(total), u.ID, ch.kind, ch.account, nullIf(ch.accountTo),
			nullIf(ch.party), nullIf(ch.reference)).Scan(&id); err != nil {
			return err
		}
		return s.storeLines(ctx, id, lines)
	})
	if err != nil {
		return Journal{}, err
	}
	return s.journalFor(ctx, u, id)
}

// UpdateCash changes a draft or rejected cash document; the form sends the whole document.
func (s *Service) UpdateCash(ctx context.Context, id string, in CashInput) (Journal, error) {
	u, err := access.Require(ctx, "acct.cash", "update")
	if err != nil {
		return Journal{}, err
	}
	ctx = pm.WithMemo(ctx)
	err = s.DB.InTx(ctx, func(ctx context.Context) error {
		j, b, err := s.lockJournal(ctx, u, id, in.Version)
		if err != nil {
			return err
		}
		if j.Kind != "cash" {
			return apperr.NotFound()
		}
		if j.Status != "draft" && j.Status != "rejected" {
			return apperr.Conflict("JOURNAL_STATE", "Hanya dokumen draft atau ditolak yang dapat diubah.")
		}
		if in.Kind == "" {
			in.Kind = *j.CashKind
		}
		if in.Kind != *j.CashKind {
			return apperr.Validation([]apperr.Problem{{Field: "kind", Message: "Jenis dokumen kas tidak dapat diubah; buat dokumen baru."}})
		}
		h, ch, lines, total, err := s.buildCash(ctx, u.TenantID, b, in)
		if err != nil {
			return err
		}
		p, err := s.periodForManual(ctx, u.TenantID, b, h)
		if err != nil {
			return err
		}
		if err := glOpen(p); err != nil {
			return err
		}
		if _, err := s.DB.Q(ctx).Exec(ctx, `UPDATE acct.journal SET period_id = $2, accounting_date = $3::date, document_date = $4::date, description = $5,
			total = $6::numeric / 100, cash_account = $7, cash_account_to = $8, cash_party = $9, cash_reference = $10, status = 'draft', remark = NULL,
			updated_at = now(), updated_by = $11, version = version + 1 WHERE id = $1`,
			j.ID, p.ID, h.date.Format(day), h.docDate.Format(day), h.desc, int64(total), ch.account, nullIf(ch.accountTo), nullIf(ch.party),
			nullIf(ch.reference), u.ID); err != nil {
			return err
		}
		return s.storeLines(ctx, j.ID, lines)
	})
	if err != nil {
		return Journal{}, err
	}
	return s.journalFor(ctx, u, id)
}

// cashBoxesStayPositive refuses a posting that takes a cash box (kind cash) below zero.
func (s *Service) cashBoxesStayPositive(ctx context.Context, tid string, b Book, journalID string) error {
	rows, err := s.DB.Q(ctx).Query(ctx, `SELECT l.account_id::text, l.account_no, l.account_name, sum(l.credit - l.debit)::text FROM acct.journal_line l
		WHERE l.journal_id = $1 AND l.account_role = 'BANK' GROUP BY 1, 2, 3 HAVING sum(l.credit - l.debit) > 0`, journalID)
	if err != nil {
		return err
	}
	type out struct{ id, no, name, amount string }
	var outs []out
	for rows.Next() {
		var x out
		if err := rows.Scan(&x.id, &x.no, &x.name, &x.amount); err != nil {
			rows.Close()
			return err
		}
		outs = append(outs, x)
	}
	rows.Close()
	if len(outs) == 0 {
		return nil
	}
	boxes, err := s.PM.BankAccounts(ctx, tid)
	if err != nil {
		return err
	}
	for _, o := range outs {
		for _, a := range boxes {
			if a.Kind != "cash" || a.GLAccountNo == nil || *a.GLAccountNo != o.no {
				continue
			}
			var after string
			if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT (coalesce(sum(debit - credit), 0) - $3::numeric)::text FROM acct.balance WHERE book_id = $1 AND account_id = $2`,
				b.ID, o.id, o.amount).Scan(&after); err != nil {
				return err
			}
			if strings.HasPrefix(after, "-") {
				return apperr.Conflict("CASH_NEGATIVE", fmt.Sprintf("Saldo %s tidak cukup: setelah dokumen ini menjadi %s. Isi kembali kas lewat Transfer dulu.", a.Name, after))
			}
		}
	}
	return nil
}
