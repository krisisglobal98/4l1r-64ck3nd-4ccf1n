//go:build e2e

// Mutasi Bank and Rekonsiliasi (Phase 2 stages 2C and 2D) on BCA Rekon (MRP006, 1-1230), which no other test uses.
package e2e

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func dmy(iso string) string { t, _ := time.Parse("2006-01-02", iso); return t.Format("02/01/2006") }

func monthEnd(iso string) string {
	t, _ := time.Parse("2006-01-02", iso)
	return time.Date(t.Year(), t.Month()+1, 0, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
}

func upload(t testing.TB, account, name, csv string, commit bool, hdr ...string) resp {
	t.Helper()
	path := fmt.Sprintf("/acct/statements/upload?book=UJI&account=%s&fileName=%s&commit=%v", account, name, commit)
	return call(t, "POST", path, []byte(csv), append(as(maker), hdr...)...)
}

func items(r resp, key string) []map[string]any {
	xs, _ := r.Obj[key].([]any)
	out := make([]map[string]any, len(xs))
	for i, x := range xs {
		out[i] = x.(map[string]any)
	}
	return out
}

func TestStatementsAndReconciliation(t *testing.T) {
	books(t)
	d := today()
	month := d[:7]
	// the books: +5,000,000 (giro GIRO778899), −1,250,000, +300,000 twice = 4,350,000
	postedCash(t, cashDoc("in", "MRP006", d, "Setoran PT ABC", map[string]any{"reference": "GIRO778899", "lines": []map[string]any{cashLine("3-1000", "5000000")}}))
	postedCash(t, cashDoc("out", "MRP006", d, "Beli ATK", map[string]any{"lines": []map[string]any{cashLine("6-1400", "1250000")}}))
	twin1 := postedCash(t, cashDoc("in", "MRP006", d, "Setoran 1", map[string]any{"lines": []map[string]any{cashLine("3-1000", "300000")}}))
	postedCash(t, cashDoc("in", "MRP006", d, "Setoran 2", map[string]any{"lines": []map[string]any{cashLine("3-1000", "300000")}}))
	file := "Rekening;BCA Rekon\nTanggal;Keterangan;Referensi;Debet;Kredit;Saldo\n;SALDO AWAL;;;;0,00\n" +
		dmy(d) + ";SETORAN PT ABC;GIRO778899;;5.000.000,00;5.000.000,00\n" +
		dmy(d) + ";PEMBAYARAN ATK;;1.250.000,00;;3.750.000,00\n" +
		dmy(d) + ";TRANSFER MASUK;;;300.000,00;4.050.000,00\n" +
		dmy(d) + ";BIAYA ADM;;6.500,00;;4.043.500,00\n;SALDO AKHIR;;;;4.043.500,00\n"
	var stmtID string

	t.Run("ST01 a preview reads the rows with the account's profile; nothing is saved", func(t *testing.T) {
		p := must(t, upload(t, "MRP006", "bca-des.csv", file, false), 200)
		if p.Obj["saved"] != false || p.Obj["new"] != 4.0 || p.str("opening") != "0.00" || p.str("closing") != "4043500.00" || p.str("profile") != "MPB001" ||
			len(items(p, "warnings")) != 0 {
			t.Errorf("preview %s", trunc(p.Raw))
		}
		if l := must(t, call(t, "GET", "/acct/statements?account=MRP006", nil), 200); len(l.List) != 0 {
			t.Errorf("saved by a preview: %d", len(l.List))
		}
	})

	t.Run("ST02 saving matches by reference and by the only candidate", func(t *testing.T) {
		p := must(t, upload(t, "MRP006", "bca-des.csv", file, true), 200)
		stmtID = p.str("statementId")
		if p.Obj["saved"] != true || stmtID == "" || p.Obj["matched"] != 2.0 {
			t.Fatalf("save %s", trunc(p.Raw))
		}
		x := must(t, call(t, "GET", "/acct/statements/"+stmtID, nil), 200)
		if x.Obj["open"] != 2.0 || x.Obj["matched"] != 2.0 || len(items(x, "rows")) != 4 {
			t.Errorf("statement %s", trunc(x.Raw))
		}
	})

	t.Run("ST03 the same file is refused; its rows in another file are skipped", func(t *testing.T) {
		if r := upload(t, "MRP006", "bca-des.csv", file, true); r.Status != 409 || r.str("code") != "STATEMENT_DUPLICATE" {
			t.Errorf("same file %d", r.Status)
		}
		p := must(t, upload(t, "MRP006", "bca-des-2.csv", file+dmy(d)+";KOREKSI;;;1,00;4.043.501,00\n", false), 200)
		if p.Obj["duplicates"] != 4.0 || p.Obj["new"] != 1.0 {
			t.Errorf("overlap %s", trunc(p.Raw))
		}
		if r := upload(t, "MRP004", "kas.csv", file, false); r.Status != 422 {
			t.Errorf("cash box statement %d", r.Status)
		}
		if r := upload(t, "MRP006", "rusak.csv", "bukan;mutasi\n1;2\n", false); r.Status != 422 || !strings.Contains(r.problem("file"), "Tanggal") {
			t.Errorf("bad file %d %s", r.Status, trunc(r.Raw))
		}
	})

	t.Run("RC01 twins are matched by hand; sums must agree", func(t *testing.T) {
		rc := must(t, call(t, "GET", "/acct/reconciliation?book=UJI&account=MRP006&period="+month, nil), 200)
		bank, book := items(rc, "openBank"), items(rc, "openBook")
		if rc.str("statementBalance") != "4043500.00" || rc.str("bookBalance") != "4350000.00" || len(bank) != 2 || len(book) != 2 || len(items(rc, "matched")) != 2 {
			t.Fatalf("view %s", trunc(rc.Raw))
		}
		var in string
		for _, b := range bank {
			if b["credit"] == "300000.00" {
				in = b["id"].(string)
			}
		}
		if r := call(t, "POST", "/acct/reconciliation/match", map[string]any{"book": "UJI", "account": "MRP006", "statementLines": []string{in},
			"journals": []string{book[0]["journalId"].(string), book[1]["journalId"].(string)}}, as(maker)...); r.Status != 422 {
			t.Errorf("unequal sums %d", r.Status)
		}
		must(t, call(t, "POST", "/acct/reconciliation/match", map[string]any{"book": "UJI", "account": "MRP006", "statementLines": []string{in},
			"journals": []string{twin1.str("id")}}, as(maker)...), 204)
	})

	t.Run("RC02 a bank fee not in the books becomes a Kas Keluar; ignoring needs a reason", func(t *testing.T) {
		rc := must(t, call(t, "GET", "/acct/reconciliation?book=UJI&account=MRP006&period="+month, nil), 200)
		fee := items(rc, "openBank")[0]
		if r := call(t, "POST", "/acct/statement-lines/"+fee["id"].(string)+"/ignore", map[string]any{"reason": "x"}, as(maker)...); r.Status != 422 {
			t.Errorf("ignore without reason %d", r.Status)
		}
		must(t, call(t, "POST", "/acct/statement-lines/"+fee["id"].(string)+"/ignore", map[string]any{"reason": "coba abaikan"}, as(maker)...), 204)
		must(t, call(t, "POST", "/acct/statement-lines/"+fee["id"].(string)+"/restore", nil, as(maker)...), 204)
		postedCash(t, cashDoc("out", "MRP006", d, "Biaya administrasi bank", map[string]any{"lines": []map[string]any{cashLine("6-9000", "6500")}}))
		if r := must(t, call(t, "POST", "/acct/reconciliation/auto-match?book=UJI&account=MRP006", nil, as(maker)...), 200); r.Obj["matched"] != 1.0 {
			t.Errorf("auto %s", trunc(r.Raw))
		}
	})

	t.Run("RC03 closing needs the statement to the period's end and no difference; a closed period freezes its matches", func(t *testing.T) {
		if r := call(t, "POST", "/acct/reconciliation/close", map[string]any{"book": "UJI", "account": "MRP006", "period": month}, as(checker)...); r.Status != 409 ||
			!strings.Contains(r.str("message"), "belum diimpor") && !strings.Contains(r.str("message"), "-") {
			t.Errorf("close before the month's end %d %s", r.Status, trunc(r.Raw))
		}
		end := monthEnd(d)
		must(t, upload(t, "MRP006", "bca-akhir.csv", "Tanggal;Keterangan;Referensi;Debet;Kredit;Saldo\n"+dmy(end)+";BUNGA;;;1.000,00;4.044.500,00\n", true), 200)
		postedCash(t, cashDoc("in", "MRP006", end, "Bunga", map[string]any{"lines": []map[string]any{cashLine("7-1200", "1000")}}))
		must(t, call(t, "POST", "/acct/reconciliation/auto-match?book=UJI&account=MRP006", nil, as(maker)...), 200)
		rc := must(t, call(t, "GET", "/acct/reconciliation?book=UJI&account=MRP006&period="+month, nil), 200)
		if rc.str("difference") != "0.00" || rc.Obj["canClose"] != true || len(items(rc, "openBook")) != 1 || len(items(rc, "openBank")) != 0 {
			t.Fatalf("ready %s", trunc(rc.Raw))
		}
		if r := call(t, "POST", "/acct/reconciliation/close", map[string]any{"book": "UJI", "account": "MRP006", "period": month}, append(as(checker), "X-Act-Grants", "acct.reconciliation=read,update")...); r.Status != 403 {
			t.Errorf("close without approve %d", r.Status)
		}
		cl := must(t, call(t, "POST", "/acct/reconciliation/close", map[string]any{"book": "UJI", "account": "MRP006", "period": month, "note": "Desember"}, as(checker)...), 200)
		if cl.Obj["closed"] == nil {
			t.Fatalf("closed %s", trunc(cl.Raw))
		}
		m := items(cl, "matched")[0]["id"].(string)
		if r := call(t, "DELETE", "/acct/reconciliation/match/"+m, nil, as(maker)...); r.Status != 409 || r.str("code") != "RECON_CLOSED" {
			t.Errorf("unmatch in a closed period %d", r.Status)
		}
		must(t, call(t, "POST", "/acct/reconciliation/reopen", map[string]any{"book": "UJI", "account": "MRP006", "period": month}, as(checker)...), 200)
		must(t, call(t, "DELETE", "/acct/reconciliation/match/"+m, nil, as(maker)...), 204)
		if r := call(t, "DELETE", "/acct/statements/"+stmtID, nil, as(maker)...); r.Status != 409 {
			t.Errorf("delete a statement in use %d", r.Status)
		}
	})

	t.Run("RC04 the cash position shows book and bank balances", func(t *testing.T) {
		ps := must(t, call(t, "GET", "/acct/cash/positions?book=UJI", nil), 200).List
		var found bool
		for _, p := range ps {
			if p["code"] == "MRP006" {
				found = true
				if p["bookBalance"] != "4344500.00" || p["bankBalance"] != "4044500.00" {
					t.Errorf("position %v", p)
				}
			}
			if p["code"] == "MRP005" {
				t.Errorf("an account without GL account listed")
			}
		}
		if !found {
			t.Errorf("positions %v", ps)
		}
		if r := call(t, "GET", "/acct/cash/positions?book=UJI", nil, "X-Act-Grants", "acct.journal=read"); r.Status != 403 {
			t.Errorf("position rights %d", r.Status)
		}
	})
}
