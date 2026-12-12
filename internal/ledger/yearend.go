package ledger

import (
	"context"
	"fmt"

	"alir.local/acct-service/internal/money"
	"alir.local/acct-service/internal/platform/access"
	"alir.local/acct-service/internal/platform/apperr"
)

// incomeTypes are the account types the year-end closing brings to zero (the income statement).
var incomeTypes = []string{"revenue", "cogs", "expense", "other_income", "other_expense"}

// closeYear posts the year-end closing journal when period 13 closes (K10): every income-statement account of the
// fiscal year (per dimension set) to zero, the net result to retained earnings (Penentuan Akun role RETAINED_EARNINGS).
// Reopening period 13 reverses it; closing again makes it anew from the balances then.
func (s *Service) closeYear(ctx context.Context, u access.User, b Book, p13 Period) error {
	end := YearEnd(p13.FiscalYear, b.FiscalYearStartMonth).Format(day)
	type bal struct {
		accountID, code, no, name, typ, dimSet string
		net                                    money.Cents // debit − credit
	}
	rows, err := s.DB.Q(ctx).Query(ctx, `SELECT l.account_id, min(l.account_code), min(l.account_no), min(l.account_name), min(l.account_type), l.dim_set_id,
		((sum(l.debit) - sum(l.credit)) * 100)::bigint
		FROM acct.journal_line l JOIN acct.journal j ON j.id = l.journal_id JOIN acct.period p ON p.id = j.period_id
		WHERE j.book_id = $1 AND j.status = 'posted' AND p.fiscal_year = $2 AND p.period_no BETWEEN 1 AND 13 AND l.account_type = ANY($3)
			AND j.kind <> 'closing' AND NOT (j.kind = 'reversal' AND EXISTS (SELECT 1 FROM acct.journal c WHERE c.id = j.reverses_id AND c.kind = 'closing'))
		GROUP BY l.account_id, l.dim_set_id HAVING sum(l.debit) <> sum(l.credit) ORDER BY 3`, b.ID, p13.FiscalYear, incomeTypes)
	if err != nil {
		return err
	}
	var list []bal
	var net money.Cents
	for rows.Next() {
		var x bal
		var n int64
		if err := rows.Scan(&x.accountID, &x.code, &x.no, &x.name, &x.typ, &x.dimSet, &n); err != nil {
			rows.Close()
			return err
		}
		x.net = money.Cents(n)
		net += x.net
		list = append(list, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(list) == 0 {
		return nil
	}
	reCode, err := s.resolveAccount(ctx, u.TenantID, b, end, lookup{source: "acct", docType: "closing", role: "RETAINED_EARNINGS"})
	if err != nil {
		return err
	}
	if reCode == "" {
		return apperr.Conflict("NO_RETAINED_EARNINGS", "Akun laba ditahan belum diatur: tambahkan aturan Penentuan Akun peran Laba ditahan di Portal Master.")
	}
	re, err := s.PM.Account(ctx, u.TenantID, reCode)
	if err != nil {
		return err
	}
	empty, err := s.dimSetID(ctx, dimSet{})
	if err != nil {
		return err
	}
	var total money.Cents
	for _, x := range list {
		if x.net > 0 {
			total += x.net
		}
	}
	if net < 0 { // profit: retained earnings is credited, the debit side gains the difference
		total += -net
	}
	var id string
	if err := s.DB.Q(ctx).QueryRow(ctx, `INSERT INTO acct.journal (book_id, period_id, kind, status, accounting_date, document_date, description, total, created_by)
		VALUES ($1, $2, 'closing', 'draft', $3::date, $3::date, $4, $5::numeric / 100, $6) RETURNING id`,
		b.ID, p13.ID, end, fmt.Sprintf("Jurnal penutup tahun fiskal %d", p13.FiscalYear), int64(total), u.ID).Scan(&id); err != nil {
		return err
	}
	ins := func(no int, accountID, code, accNo, name, typ, dimSet string, debit, credit money.Cents) error {
		amt := debit + credit
		_, err := s.DB.Q(ctx).Exec(ctx, `INSERT INTO acct.journal_line (journal_id, line_no, account_id, account_code, account_no, account_name, account_type,
			debit, credit, currency, amount_tx, rate, dim_set_id, account_role) VALUES ($1, $2, $3, $4, $5, $6, $7, $8::numeric / 100, $9::numeric / 100, $10, $11::numeric / 100, 1, $12, 'CLOSING')`,
			id, no, accountID, code, accNo, name, typ, int64(debit), int64(credit), b.Currency, int64(amt), dimSet)
		return err
	}
	for i, x := range list {
		var d, c money.Cents
		if x.net > 0 {
			c = x.net
		} else {
			d = -x.net
		}
		if err := ins(i+1, x.accountID, x.code, x.no, x.name, x.typ, x.dimSet, d, c); err != nil {
			return err
		}
	}
	if net != 0 {
		var d, c money.Cents
		if net > 0 { // loss: retained earnings debited
			d = net
		} else {
			c = -net
		}
		if err := ins(len(list)+1, re.ID, re.Code, re.AccountNo, re.Name, re.AccountType, empty, d, c); err != nil {
			return err
		}
	}
	if err := s.post(ctx, u, b, id); err != nil {
		return err
	}
	return s.audit(ctx, u, "year.closed", "journal", id, b.ID, fmt.Sprintf("Jurnal penutup tahun fiskal %d %s diposting", p13.FiscalYear, b.Abbreviation), nil)
}

// reopenYear reverses the year's closing journal (reopening period 13).
func (s *Service) reopenYear(ctx context.Context, u access.User, b Book, p13 Period, reason string) error {
	var cid string
	err := s.DB.Q(ctx).QueryRow(ctx, `SELECT id FROM acct.journal WHERE period_id = $1 AND kind = 'closing' AND status = 'posted' AND reversed_by_id IS NULL`, p13.ID).Scan(&cid)
	if err != nil {
		return nil // nothing closed yet
	}
	return s.reverseNow(ctx, u, b, cid, p13, "Buka ulang periode 13: "+reason)
}

// reverseNow posts the reversal of a system journal at once (closing journals, automatic reversals), in period p
// dated the original's date when p holds it, else p's first day.
func (s *Service) reverseNow(ctx context.Context, u access.User, b Book, id string, p Period, desc string) error {
	var date string
	if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT to_char(GREATEST(accounting_date, $2::date), 'YYYY-MM-DD') FROM acct.journal WHERE id = $1`, id, p.Start).Scan(&date); err != nil {
		return err
	}
	if len(desc) > 500 {
		desc = desc[:500]
	}
	var rid string
	if err := s.DB.Q(ctx).QueryRow(ctx, `INSERT INTO acct.journal (book_id, period_id, kind, status, accounting_date, document_date, description, total,
		reverses_id, source_module, source_doc_type, source_doc_id, source_doc_no, source_link, created_by)
		SELECT book_id, $2, 'reversal', 'draft', $3::date, $3::date, $4, total, id, source_module, source_doc_type, source_doc_id, source_doc_no, source_link, $5
		FROM acct.journal WHERE id = $1 RETURNING id`, id, p.ID, date, desc, u.ID).Scan(&rid); err != nil {
		return err
	}
	if _, err := s.DB.Q(ctx).Exec(ctx, `INSERT INTO acct.journal_line (journal_id, line_no, account_id, account_code, account_no, account_name, account_type,
		debit, credit, currency, amount_tx, rate, dim_set_id, partner_code, tax_registration_code, account_role, reference, description)
		SELECT $2, line_no, account_id, account_code, account_no, account_name, account_type, credit, debit, currency, amount_tx, rate, dim_set_id,
			partner_code, tax_registration_code, account_role, reference, description FROM acct.journal_line WHERE journal_id = $1`, id, rid); err != nil {
		return err
	}
	return s.post(ctx, u, b, rid)
}
