//go:build e2e

// Kas & Bank (Phase 2): Kas Masuk, Kas Keluar, Transfer, kas kecil.
package e2e

import (
	"strings"
	"testing"
)

func cashDoc(kind, account, date, desc string, extra map[string]any) map[string]any {
	m := map[string]any{"book": "UJI", "kind": kind, "account": account, "accountingDate": date, "description": desc}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func cashLine(account, amount string, dims ...string) map[string]any {
	l := line(account, "", "", dims...)
	delete(l, "debit")
	delete(l, "credit")
	l["amount"] = amount
	return l
}

// postedCash makes, submits, approves and posts a cash document (maker, checker, poster).
func postedCash(t testing.TB, body map[string]any) resp {
	t.Helper()
	d := must(t, call(t, "POST", "/acct/cash", body, as(maker)...), 201)
	id := d.str("id")
	must(t, call(t, "POST", "/acct/journals/"+id+"/submit", nil, as(maker)...), 200)
	must(t, call(t, "POST", "/acct/journals/"+id+"/approve", nil, as(checker)...), 200)
	return must(t, call(t, "POST", "/acct/journals/"+id+"/post", nil, as(poster)...), 200)
}

func lines(r resp) []map[string]any {
	ls, _ := r.Obj["lines"].([]any)
	out := make([]map[string]any, len(ls))
	for i, l := range ls {
		out[i] = l.(map[string]any)
	}
	return out
}

func TestCashBank(t *testing.T) {
	books(t)
	d := today()

	t.Run("CB01 Kas Masuk: the bank line comes from the account, numbered CR", func(t *testing.T) {
		p := postedCash(t, cashDoc("in", "MRP002", d, "Bunga bank", map[string]any{"party": "Bank Mandiri", "reference": "INT-12",
			"lines": []map[string]any{cashLine("7-1200", "125000.50")}}))
		if p.str("kind") != "cash" || p.str("cashKind") != "in" || p.str("cashAccount") != "MRP002" || !strings.Contains(p.str("number"), "/CR/") {
			t.Fatalf("doc %s", trunc(p.Raw))
		}
		ls := lines(p)
		if len(ls) != 2 || ls[0]["accountNo"] != "1-1210" || ls[0]["debit"] != "125000.50" || ls[0]["role"] != "BANK" || ls[0]["reference"] != "INT-12" ||
			ls[1]["accountNo"] != "7-1200" || ls[1]["credit"] != "125000.50" {
			t.Errorf("lines %v", ls)
		}
	})

	t.Run("CB02 Kas Keluar in USD: one bank line per line, each at the document's rate", func(t *testing.T) {
		p := postedCash(t, cashDoc("out", "MRP003", d, "Biaya kantor luar negeri", map[string]any{"rate": "16000",
			"lines": []map[string]any{cashLine("6-1400", "100"), cashLine("6-1100", "50.25", "CC", "MUO010")}}))
		ls := lines(p)
		if !strings.Contains(p.str("number"), "/CP/") || len(ls) != 4 || p.str("total") != "2404000.00" {
			t.Fatalf("doc %s", trunc(p.Raw))
		}
		if ls[0]["accountNo"] != "1-1220" || ls[0]["credit"] != "1600000.00" || ls[0]["currency"] != "USD" || ls[1]["debit"] != "1600000.00" ||
			ls[2]["credit"] != "804000.00" || ls[3]["accountNo"] != "6-1100" {
			t.Errorf("lines %v", ls)
		}
	})

	t.Run("CB03 Transfer bank → kas kecil with a fee; the cash box never goes below zero", func(t *testing.T) {
		p := postedCash(t, cashDoc("transfer", "MRP002", d, "Isi kas kecil", map[string]any{"toAccount": "MRP004", "amount": "2000000", "fee": "6500"}))
		ls := lines(p)
		if !strings.Contains(p.str("number"), "/CT/") || p.str("cashAccountTo") != "MRP004" || len(ls) != 4 || ls[0]["accountNo"] != "1-1150" ||
			ls[0]["debit"] != "2000000.00" || ls[1]["accountNo"] != "1-1210" || ls[2]["accountNo"] != "6-9000" || ls[2]["debit"] != "6500.00" {
			t.Fatalf("transfer %v", ls)
		}
		over := must(t, call(t, "POST", "/acct/cash", cashDoc("out", "MRP004", d, "Belanja besar", map[string]any{"lines": []map[string]any{cashLine("6-1400", "2500000")}}), as(maker)...), 201)
		id := over.str("id")
		must(t, call(t, "POST", "/acct/journals/"+id+"/submit", nil, as(maker)...), 200)
		must(t, call(t, "POST", "/acct/journals/"+id+"/approve", nil, as(checker)...), 200)
		if r := call(t, "POST", "/acct/journals/"+id+"/post", nil, as(poster)...); r.Status != 409 || r.str("code") != "CASH_NEGATIVE" {
			t.Errorf("negative cash box %d %s", r.Status, trunc(r.Raw))
		}
		postedCash(t, cashDoc("out", "MRP004", d, "ATK", map[string]any{"party": "Toko ATK", "lines": []map[string]any{cashLine("6-1400", "1500000")}}))
	})

	t.Run("CB04 Transfer USD → IDR: the difference of the two sides is an exchange result", func(t *testing.T) {
		p := postedCash(t, cashDoc("transfer", "MRP003", d, "Jual USD", map[string]any{"toAccount": "MRP002", "amount": "100", "toAmount": "1600000"}))
		ls := lines(p)
		// 100 USD at the day's 16,200 = 1,620,000 out; 1,600,000 in: 20,000 loss
		if len(ls) != 3 || ls[1]["credit"] != "1620000.00" || ls[2]["accountNo"] != "7-2100" || ls[2]["debit"] != "20000.00" {
			t.Errorf("fx transfer %v", ls)
		}
	})

	t.Run("CB05 a draft is changed and listed by kind and account; a reversal keeps the cash header", func(t *testing.T) {
		dr := must(t, call(t, "POST", "/acct/cash", cashDoc("in", "MRP001", d, "Setoran tunai", map[string]any{"lines": []map[string]any{cashLine("3-1000", "1000")}}), as(maker)...), 201)
		u := must(t, call(t, "PUT", "/acct/cash/"+dr.str("id"), cashDoc("in", "MRP001", d, "Setoran tunai modal", map[string]any{"version": dr.Obj["version"],
			"lines": []map[string]any{cashLine("3-1000", "1500")}}), as(maker)...), 200)
		if u.str("total") != "1500.00" || u.str("description") != "Setoran tunai modal" {
			t.Errorf("update %s", trunc(u.Raw))
		}
		list := must(t, call(t, "GET", "/acct/journals?cashKind=in&cashAccount=MRP001", nil), 200)
		items, _ := list.Obj["items"].([]any)
		if len(items) != 1 || items[0].(map[string]any)["id"] != dr.str("id") {
			t.Errorf("list %s", trunc(list.Raw))
		}
		p := postedCash(t, cashDoc("in", "MRP002", d, "Salah setor", map[string]any{"lines": []map[string]any{cashLine("7-1200", "700")}}))
		rv := must(t, call(t, "POST", "/acct/journals/"+p.str("id")+"/reverse", map[string]any{"reason": "salah rekening"}, as(maker)...), 201)
		if rv.str("kind") != "reversal" || rv.str("cashKind") != "in" || rv.str("cashAccount") != "MRP002" {
			t.Errorf("reversal %s", trunc(rv.Raw))
		}
	})
}

func TestCashBankNegative(t *testing.T) {
	books(t)
	d := today()

	t.Run("CBN01 receivables, payables and other banks are not the other side; a transfer needs two accounts", func(t *testing.T) {
		r := call(t, "POST", "/acct/cash", cashDoc("in", "MRP002", d, "Pelunasan", map[string]any{"lines": []map[string]any{cashLine("1-1300", "10"), cashLine("1-1220", "5")}}), as(maker)...)
		if r.Status != 422 || !strings.Contains(r.problem("lines.0.account"), "akun kontrol") || !strings.Contains(r.problem("lines.1.account"), "Transfer") {
			t.Errorf("control %d %s", r.Status, trunc(r.Raw))
		}
		r = call(t, "POST", "/acct/cash", cashDoc("transfer", "MRP002", d, "Ke diri sendiri", map[string]any{"toAccount": "MRP002", "amount": "10"}), as(maker)...)
		if r.Status != 422 || r.problem("toAccount") == "" {
			t.Errorf("same account %d %s", r.Status, trunc(r.Raw))
		}
		r = call(t, "POST", "/acct/cash", cashDoc("out", "MRP005", d, "Tanpa akun", map[string]any{"lines": []map[string]any{cashLine("6-1400", "10")}}), as(maker)...)
		if r.Status != 422 || !strings.Contains(r.problem("account"), "akun buku besar") {
			t.Errorf("no GL %d %s", r.Status, trunc(r.Raw))
		}
		r = call(t, "POST", "/acct/cash", cashDoc("pay", "MRP002", d, "Jenis salah", nil), as(maker)...)
		if r.Status != 422 || r.problem("kind") == "" {
			t.Errorf("kind %d", r.Status)
		}
		r = call(t, "POST", "/acct/cash", cashDoc("transfer", "MRP003", d, "USD tanpa nilai IDR", map[string]any{"toAccount": "MRP002", "amount": "10"}), as(maker)...)
		if r.Status != 422 || r.problem("toAmount") == "" {
			t.Errorf("toAmount %d %s", r.Status, trunc(r.Raw))
		}
	})

	t.Run("CBN02 the bank account of a manual journal stays closed; a cash document is not changed as a journal", func(t *testing.T) {
		if r := call(t, "POST", "/acct/journals", journal(d, "Manual ke bank", line("1-1210", "10", ""), line("3-1000", "", "10")), as(maker)...); r.Status != 422 {
			t.Errorf("manual to bank %d", r.Status)
		}
		dr := must(t, call(t, "POST", "/acct/cash", cashDoc("in", "MRP002", d, "Draft kas", map[string]any{"lines": []map[string]any{cashLine("7-1200", "10")}}), as(maker)...), 201)
		if r := call(t, "PUT", "/acct/journals/"+dr.str("id"), map[string]any{"description": "ubah lewat jurnal"}, as(maker)...); r.Status != 409 {
			t.Errorf("journal route %d", r.Status)
		}
	})

	t.Run("CBN03 rights: cash documents take acct.cash; a cashier sees cash documents only; the maker never approves", func(t *testing.T) {
		body := cashDoc("in", "MRP002", d, "Hak", map[string]any{"lines": []map[string]any{cashLine("7-1200", "10")}})
		if r := call(t, "POST", "/acct/cash", body, "X-Act-Grants", "acct.journal=read,create"); r.Status != 403 {
			t.Errorf("journal rights create cash %d", r.Status)
		}
		cashier := append(as(maker), "X-Act-Grants", "acct.cash=read,create,submit,approve")
		dr := must(t, call(t, "POST", "/acct/cash", body, cashier...), 201)
		must(t, call(t, "POST", "/acct/journals/"+dr.str("id")+"/submit", nil, cashier...), 200)
		if r := call(t, "POST", "/acct/journals/"+dr.str("id")+"/approve", nil, cashier...); r.Status != 409 || r.str("code") != "SEGREGATION_OF_DUTIES" {
			t.Errorf("maker approves %d", r.Status)
		}
		man := must(t, call(t, "POST", "/acct/journals", journal(d, "Jurnal biasa", line("1-1100", "10", ""), line("3-1000", "", "10")), as(maker)...), 201)
		if r := call(t, "GET", "/acct/journals/"+man.str("id"), nil, "X-Act-Grants", "acct.cash=read"); r.Status != 404 {
			t.Errorf("cashier reads a manual journal %d", r.Status)
		}
		list := must(t, call(t, "GET", "/acct/journals?size=200", nil, "X-Act-Grants", "acct.cash=read"), 200)
		for _, it := range list.Obj["items"].([]any) {
			if it.(map[string]any)["cashKind"] == nil {
				t.Fatalf("cashier lists %v", it)
			}
		}
		if r := call(t, "POST", "/acct/journals/"+dr.str("id")+"/approve", nil, "X-Act-Grants", "acct.journal=read,approve"); r.Status != 403 {
			t.Errorf("journal approver on cash %d", r.Status)
		}
	})
}
