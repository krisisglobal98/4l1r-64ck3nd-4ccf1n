//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"mime/multipart"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xuri/excelize/v2"
)

var bookOnce sync.Once

// books opens the books of PT Uji Satu (tenant A) once for the suite.
func books(t testing.TB) {
	t.Helper()
	bookOnce.Do(func() {
		must(t, call(t, "POST", "/acct/books", map[string]any{"legalEntityCode": "MBH001"}), 201)
	})
}

func today() string { return time.Now().In(time.FixedZone("WIB", 7*3600)).Format("2006-01-02") }

func line(account, debit, credit string, dims ...string) map[string]any {
	l := map[string]any{"account": account, "debit": debit, "credit": credit}
	if len(dims) > 0 {
		d := map[string]string{}
		for i := 0; i+1 < len(dims); i += 2 {
			d[dims[i]] = dims[i+1]
		}
		l["dims"] = d
	}
	return l
}

func journal(date, desc string, lines ...map[string]any) map[string]any {
	return map[string]any{"book": "UJI", "accountingDate": date, "description": desc, "lines": lines}
}

// posted makes, submits, approves and posts a manual journal (maker, checker, poster).
func posted(t testing.TB, body map[string]any) resp {
	t.Helper()
	d := must(t, call(t, "POST", "/acct/journals", body, as(maker)...), 201)
	id := d.str("id")
	must(t, call(t, "POST", "/acct/journals/"+id+"/submit", nil, as(maker)...), 200)
	must(t, call(t, "POST", "/acct/journals/"+id+"/approve", nil, as(checker)...), 200)
	return must(t, call(t, "POST", "/acct/journals/"+id+"/post", nil, as(poster)...), 200)
}

var docSeq atomic.Int64

func docID(prefix string) string { return fmt.Sprintf("%s-%d-%d", prefix, time.Now().UnixNano()%1e9, docSeq.Add(1)) }

// invoice is a Freight Forwarding invoice event: receivable, revenue per charge, PPN 1.1%.
func invoice(id, date string, amount, ppn string) map[string]any {
	total := addAmounts(amount, ppn)
	return map[string]any{"source": "ff", "docType": "invoice", "docId": id, "docNo": "INV/" + id, "revision": 1, "action": "post",
		"accountingDate": date, "currency": "IDR", "partner": "MMB0001", "link": "/freight-forwarding/invoice/" + id, "lines": []map[string]any{
			{"role": "RECEIVABLE", "side": "D", "amount": total},
			{"role": "REVENUE", "side": "C", "amount": amount, "hint": map[string]string{"chargeCode": "MKB001"}, "ref": "0001/12/26/JKT"},
			{"role": "OUTPUT_VAT", "side": "C", "amount": ppn, "hint": map[string]string{"taxType": "MPJ001"}},
		}}
}

func addAmounts(a, b string) string {
	var x, y float64
	fmt.Sscanf(a, "%f", &x)
	fmt.Sscanf(b, "%f", &y)
	return fmt.Sprintf("%.2f", x+y)
}

func reverseOf(ev map[string]any, date string) map[string]any {
	return map[string]any{"source": ev["source"], "docType": ev["docType"], "docId": ev["docId"], "docNo": ev["docNo"], "revision": ev["revision"],
		"action": "reverse", "accountingDate": date, "description": "void"}
}

func ffToken() []string { return []string{"X-Act-Grants", "acct.event=create"} }

var numberRe = regexp.MustCompile(`^UJI/JV/\d{2}/\d{5}$`)

func TestAccountingPositive(t *testing.T) {
	books(t)
	d := today()

	t.Run("AC01 opening the books makes the periods and tells Portal Master", func(t *testing.T) {
		list := must(t, call(t, "GET", "/acct/periods?book=UJI&year=2026", nil), 200).List
		if len(list) != 14 || list[0]["periodNo"] != 0.0 || list[0]["endDate"] != "2025-12-31" || list[13]["periodNo"] != 13.0 || list[13]["gl"] != "future" {
			t.Fatalf("periods %d: %v … %v", len(list), list[0], list[len(list)-1])
		}
		if list[12]["gl"] != "open" || list[12]["source"] != "open" { // December 2026: this month
			t.Errorf("december %v", list[12])
		}
		if list[1]["source"] != "soft_closed" || list[1]["gl"] != "open" { // January: the modules' area went to soft close
			t.Errorf("january %v", list[1])
		}
		if !fake.opened[tenantA+"|MBH001"] {
			t.Error("Portal Master not told the books are open")
		}
		if r := call(t, "POST", "/acct/books", map[string]any{"legalEntityCode": "MBH001"}); r.Status != 409 {
			t.Errorf("second open %d %s", r.Status, r.Raw)
		}
	})

	t.Run("AC02 a manual journal: draft, submit, approve, post with a number and balances", func(t *testing.T) {
		p := posted(t, journal(d, "Setoran modal awal", line("1-1100", "50000000", ""), line("MCA0013", "", "50000000")))
		if p.str("status") != "posted" || !numberRe.MatchString(p.str("number")) || p.str("total") != "50000000.00" || p.str("approvedBy") != checker || p.str("postedBy") != poster {
			t.Fatalf("posted %s", trunc(p.Raw))
		}
		var dr, cr string
		if err := owner.QueryRow(context.Background(), `SELECT sum(debit)::text, sum(credit)::text FROM acct.balance b JOIN acct.journal j ON j.period_id = b.period_id
			WHERE j.id = $1 AND b.account_id IN ($2::uuid, $3::uuid)`, p.str("id"), uid("MCA0002"), uid("MCA0013")).Scan(&dr, &cr); err != nil || dr == "" || dr != cr {
			t.Errorf("balances %s %s %v", dr, cr, err)
		}
	})

	t.Run("AC03 a block names its division and estate", func(t *testing.T) {
		p := posted(t, journal(d, "Pupuk blok C-12", line("6-1200", "1250000", "", "BLOK", "MND00003"), line("1-1100", "", "1250000")))
		ls := p.Obj["lines"].([]any)
		dims := ls[0].(map[string]any)["dims"].(map[string]any)
		names := ls[0].(map[string]any)["dimNames"].(map[string]any)
		if dims["AFD"] != "MND00002" || dims["ESTATE"] != "MND00001" || names["BLOK"] != "Blok C-12" {
			t.Errorf("dims %v %v", dims, names)
		}
		tb := must(t, call(t, "GET", "/acct/reports/trial-balance?book=UJI&dim.ESTATE=MND00001", nil), 200)
		// only the lines carrying the estate: the expense, not the cash paid
		if tb.str("debit") != "1250000.00" || tb.str("credit") != "0.00" || len(tb.Obj["rows"].([]any)) != 1 {
			t.Errorf("tb by estate %s", trunc(tb.Raw))
		}
	})

	t.Run("AC04 a reversal waits for approval, then cancels the journal", func(t *testing.T) {
		p := posted(t, journal(d, "Salah catat listrik", line("6-1100", "300000", "", "CC", "MUO010"), line("1-1100", "", "300000")))
		r := must(t, call(t, "POST", "/acct/journals/"+p.str("id")+"/reverse", map[string]any{"reason": "salah akun"}, as(maker)...), 201)
		if r.str("kind") != "reversal" || r.str("status") != "submitted" || r.str("reversesId") != p.str("id") {
			t.Fatalf("reversal %s", trunc(r.Raw))
		}
		must(t, call(t, "POST", "/acct/journals/"+r.str("id")+"/approve", nil, as(checker)...), 200)
		rp := must(t, call(t, "POST", "/acct/journals/"+r.str("id")+"/post", nil, as(poster)...), 200)
		if !strings.HasPrefix(rp.str("number"), "UJI/RV/") {
			t.Errorf("number %s", rp.str("number"))
		}
		orig := must(t, call(t, "GET", "/acct/journals/"+p.str("id"), nil), 200)
		if orig.str("reversedById") != r.str("id") {
			t.Errorf("original %s", trunc(orig.Raw))
		}
		lg := must(t, call(t, "GET", "/acct/reports/ledger?book=UJI&account=6-1100&from="+d+"&to="+d, nil), 200)
		if lg.str("closing") != "0.00" || len(lg.Obj["entries"].([]any)) < 2 {
			t.Errorf("ledger %s", trunc(lg.Raw))
		}
	})

	t.Run("AC05 the statements balance", func(t *testing.T) {
		posted(t, journal(d, "Pendapatan tunai", line("1-1100", "8000000", ""), line("4-1100", "", "8000000")))
		tb := must(t, call(t, "GET", "/acct/reports/trial-balance?book=UJI", nil), 200)
		if tb.str("debit") != tb.str("credit") || tb.str("closing") != "0.00" {
			t.Errorf("trial balance %s", trunc(tb.Raw))
		}
		bs := must(t, call(t, "GET", "/acct/reports/balance-sheet?book=UJI", nil), 200)
		tot := bs.Obj["totals"].(map[string]any)
		if tot["difference"] != "0.00" || tot["assets"] == "0.00" {
			t.Errorf("balance sheet %v", tot)
		}
		pl := must(t, call(t, "GET", "/acct/reports/profit-loss?book=UJI", nil), 200)
		if pl.Obj["totals"].(map[string]any)["netProfit"] == "0.00" {
			t.Errorf("profit and loss %s", trunc(pl.Raw))
		}
		x := call(t, "GET", "/acct/reports/trial-balance?book=UJI&format=xlsx", nil)
		if x.Status != 200 || !bytes.HasPrefix(x.Raw, []byte("PK")) {
			t.Errorf("excel %d", x.Status)
		}
	})

	t.Run("AC06 an invoice event becomes one automatic journal; its void reverses it", func(t *testing.T) {
		ev := invoice(docID("INV"), d, "20000000.00", "220000.00")
		r := must(t, call(t, "POST", "/acct/events", ev, ffToken()...), 200)
		if r.str("status") != "posted" || !strings.HasPrefix(r.str("journalNumber"), "UJI/JA/") {
			t.Fatalf("event %s", trunc(r.Raw))
		}
		j := must(t, call(t, "GET", "/acct/journals/"+r.str("journalId"), nil), 200)
		got := map[string]string{}
		for _, l := range j.Obj["lines"].([]any) {
			m := l.(map[string]any)
			got[m["accountNo"].(string)] = m["debit"].(string) + "/" + m["credit"].(string)
		}
		if got["1-1300"] != "20220000.00/0.00" || got["4-1100"] != "0.00/20000000.00" || got["2-1200"] != "0.00/220000.00" || j.str("sourceLink") == "" || j.str("kind") != "auto" {
			t.Errorf("lines %v %s", got, trunc(j.Raw))
		}
		again := must(t, call(t, "POST", "/acct/events", ev, ffToken()...), 200)
		if again.str("journalId") != r.str("journalId") || again.Obj["duplicate"] != true {
			t.Errorf("duplicate %s", trunc(again.Raw))
		}
		v := must(t, call(t, "POST", "/acct/events", reverseOf(ev, d), ffToken()...), 200)
		if v.str("status") != "posted" || !strings.HasPrefix(v.str("journalNumber"), "UJI/RV/") {
			t.Errorf("void %s", trunc(v.Raw))
		}
		if j := must(t, call(t, "GET", "/acct/journals/"+r.str("journalId"), nil), 200); j.str("reversedById") != v.str("journalId") {
			t.Errorf("not reversed %s", trunc(j.Raw))
		}
	})

	t.Run("AC07 a USD event converts at its rate; cents of rounding go to the rounding account", func(t *testing.T) {
		ev := map[string]any{"source": "ff", "docType": "invoice", "docId": docID("USD"), "docNo": "INV/USD", "revision": 1, "action": "post", "accountingDate": d,
			// 0.02 USD × 16,250.5 = 325.01, but 0.01 × 16,250.5 = 162.51 twice = 325.02: one cent of rounding
			"currency": "USD", "rate": "16250.5", "lines": []map[string]any{
				{"role": "RECEIVABLE", "side": "D", "amount": "0.02"},
				{"role": "REVENUE", "side": "C", "amount": "0.01", "hint": map[string]string{"chargeCode": "MKB001"}},
				{"role": "OUTPUT_VAT", "side": "C", "amount": "0.01", "hint": map[string]string{"taxType": "MPJ001"}},
			}}
		r := must(t, call(t, "POST", "/acct/events", ev, ffToken()...), 200)
		j := must(t, call(t, "GET", "/acct/journals/"+r.str("journalId"), nil), 200)
		var round bool
		for _, l := range j.Obj["lines"].([]any) {
			m := l.(map[string]any)
			if m["accountNo"] == "7-3100" {
				round = true
			}
			if m["accountNo"] == "7-3100" && m["debit"] != "0.01" {
				t.Errorf("rounding %v", m)
			}
			if m["accountNo"] == "1-1300" && (m["currency"] != "USD" || m["amountTx"] != "0.02" || m["debit"] != "325.01") {
				t.Errorf("receivable %v", m)
			}
		}
		if !round {
			t.Errorf("no rounding line: %s", trunc(j.Raw))
		}
	})

	t.Run("AC08 an event without an account waits; fixed in Portal Master, it is processed again", func(t *testing.T) {
		ev := invoice(docID("HDL"), d, "500000.00", "5500.00")
		ev["lines"].([]map[string]any)[1]["hint"] = map[string]string{"chargeCode": "MKB002"}
		r := must(t, call(t, "POST", "/acct/events", ev, ffToken()...), 202)
		if r.str("status") != "exception" || !strings.Contains(r.str("reason"), "MKB002") {
			t.Fatalf("queued %s", trunc(r.Raw))
		}
		q := must(t, call(t, "GET", "/acct/events?status=exception", nil), 200)
		if q.Obj["total"].(float64) < 1 {
			t.Errorf("queue %s", trunc(q.Raw))
		}
		fake.setCharge("MKB002", "MCA0015")
		defer fake.setCharge("MKB002", nil)
		x := must(t, call(t, "POST", "/acct/events/"+r.str("eventId")+"/retry", nil), 200)
		if x.str("status") != "posted" || x.str("journalId") == "" {
			t.Errorf("retry %s", trunc(x.Raw))
		}
		var n int
		_ = owner.QueryRow(context.Background(), `SELECT count(*) FROM acct.journal WHERE source_doc_id = $1`, ev["docId"]).Scan(&n)
		if n != 1 {
			t.Errorf("%d journals for the document", n)
		}
	})

	t.Run("AC09 cut-off: before the books skipped, a late vendor bill to the open month, an own document to a closed month waits", func(t *testing.T) {
		old := invoice(docID("OLD"), "2025-11-20", "100.00", "1.10")
		if r := must(t, call(t, "POST", "/acct/events", old, ffToken()...), 200); r.str("status") != "skipped" {
			t.Errorf("before start %s", trunc(r.Raw))
		}
		bill := map[string]any{"source": "ff", "docType": "vendor_bill", "docId": docID("VB"), "docNo": "VB/1", "revision": 1, "action": "post", "accountingDate": "2026-02-10",
			"external": true, "currency": "IDR", "lines": []map[string]any{
				{"role": "COST", "side": "D", "amount": "750000.00", "hint": map[string]string{"chargeCode": "MKB001"}},
				{"role": "PAYABLE", "side": "C", "amount": "750000.00"},
			}}
		r := must(t, call(t, "POST", "/acct/events", bill, ffToken()...), 200)
		j := must(t, call(t, "GET", "/acct/journals/"+r.str("journalId"), nil), 200)
		if j.Obj["late"] != true || j.str("documentDate") != "2026-02-10" || j.str("accountingDate") < d[:8]+"01" {
			t.Errorf("late bill %s", trunc(j.Raw))
		}
		own := invoice(docID("FEB"), "2026-02-10", "100.00", "1.10")
		if x := must(t, call(t, "POST", "/acct/events", own, ffToken()...), 202); !strings.Contains(x.str("reason"), "ditutup") {
			t.Errorf("own document %s", trunc(x.Raw))
		}
	})

	t.Run("AC10 a void that arrives before its post waits and follows it", func(t *testing.T) {
		ev := invoice(docID("ORD"), d, "1000.00", "11.00")
		w := must(t, call(t, "POST", "/acct/events", reverseOf(ev, d), ffToken()...), 202)
		if !strings.Contains(w.str("reason"), "Menunggu") {
			t.Errorf("waiting %s", trunc(w.Raw))
		}
		must(t, call(t, "POST", "/acct/events", ev, ffToken()...), 200)
		var st string
		_ = owner.QueryRow(context.Background(), `SELECT status FROM acct.event WHERE id = $1`, w.str("eventId")).Scan(&st)
		var n int
		_ = owner.QueryRow(context.Background(), `SELECT count(*) FROM acct.journal WHERE source_doc_id = $1 AND status = 'posted'`, ev["docId"]).Scan(&n)
		if st != "posted" || n != 2 {
			t.Errorf("reverse %s, %d journals", st, n)
		}
	})

	t.Run("AC11 opening balances from Excel: checked per row, saved, approved and posted by others", func(t *testing.T) {
		tpl := call(t, "GET", "/acct/opening-balance/template.xlsx?book=UJI", nil)
		if tpl.Status != 200 || !bytes.HasPrefix(tpl.Raw, []byte("PK")) {
			t.Fatalf("template %d", tpl.Status)
		}
		f := excelize.NewFile()
		_ = f.SetSheetRow("Sheet1", "A1", &[]any{"No. Akun*", "Nama Akun", "Debit", "Kredit", "Mata Uang", "Kurs", "Dimensi", "Mitra", "Keterangan"})
		_ = f.SetSheetRow("Sheet1", "A2", &[]any{"1-1200", "Bank", "120000000", "", "", "", "", "", ""})
		_ = f.SetSheetRow("Sheet1", "A3", &[]any{"1-1300", "Piutang", "30,000,000.00", "", "", "", "", "MMB0001", ""})
		_ = f.SetSheetRow("Sheet1", "A4", &[]any{"3-1000", "Modal", "", "150000000", "", "", "", "", ""})
		var buf bytes.Buffer
		_ = f.Write(&buf)
		up := func(commit bool) resp {
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			fw, _ := mw.CreateFormFile("file", "saldo.xlsx")
			_, _ = fw.Write(buf.Bytes())
			_ = mw.Close()
			req, _ := http.NewRequest("POST", fmt.Sprintf("%s/acct/opening-balance/upload?book=UJI&commit=%v", baseURL, commit), &body)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			for i, h := 0, as(maker); i < len(h); i += 2 {
				req.Header.Set(h[i], h[i+1])
			}
			res, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			var r resp
			r.Status = res.StatusCode
			r.Raw = make([]byte, 0)
			b := new(bytes.Buffer)
			_, _ = b.ReadFrom(res.Body)
			r.Raw = b.Bytes()
			_ = jsonUnmarshal(r.Raw, &r.Obj)
			return r
		}
		pre := must(t, up(false), 200)
		if pre.str("debit") != "150000000.00" || pre.Obj["committed"] != false {
			t.Fatalf("preview %s", trunc(pre.Raw))
		}
		c := must(t, up(true), 200)
		id := c.str("journalId")
		must(t, call(t, "POST", "/acct/journals/"+id+"/approve", nil, as(checker)...), 200)
		p := must(t, call(t, "POST", "/acct/journals/"+id+"/post", nil, as(poster)...), 200)
		if p.str("kind") != "opening" || p.str("accountingDate") != "2025-12-31" || !regexp.MustCompile(`^SA-UJI-2025-\d{2}$`).MatchString(p.str("number")) {
			t.Errorf("opening %s", trunc(p.Raw))
		}
	})

	t.Run("AC12 a recurring template makes its month's journal, submitted for approval", func(t *testing.T) {
		start := d[:8] + "01"
		r := must(t, call(t, "POST", "/acct/recurring", map[string]any{"book": "UJI", "name": "Sewa kantor", "dayOfMonth": 1, "startDate": start, "autoReverse": false,
			"lines": []map[string]any{line("6-9000", "2500000", ""), line("1-1100", "", "2500000")}}, as(maker)...), 201)
		if r.str("nextRun") != start {
			t.Fatalf("template %s", trunc(r.Raw))
		}
		must(t, call(t, "POST", "/acct/recurring/run", nil), 204)
		var n int
		_ = owner.QueryRow(context.Background(), `SELECT count(*) FROM acct.journal WHERE recurring_id = $1 AND status = 'submitted' AND created_by = $2`, r.str("id"), maker).Scan(&n)
		if n != 1 {
			t.Errorf("%d recurring journals", n)
		}
		list := must(t, call(t, "GET", "/acct/recurring?book=UJI", nil), 200).List
		for _, x := range list {
			if x["id"] == r.str("id") && x["nextRun"] == start {
				t.Errorf("next run not moved: %v", x)
			}
		}
	})

	t.Run("AC13 a closed month refuses journals until reopened with a reason", func(t *testing.T) {
		list := must(t, call(t, "GET", "/acct/periods?book=UJI&year=2026", nil), 200).List
		jan := list[1]["id"].(string)
		must(t, call(t, "POST", "/acct/periods/"+jan+"/gl/close", nil), 200)
		if r := call(t, "POST", "/acct/journals", journal("2026-01-15", "Ke Januari", line("1-1100", "10", ""), line("3-1000", "", "10")), as(maker)...); r.Status != 409 {
			t.Errorf("closed month %d %s", r.Status, r.Raw)
		}
		if r := call(t, "POST", "/acct/periods/"+jan+"/gl/reopen", map[string]any{"reason": "x"}); r.Status != 422 {
			t.Errorf("reopen without reason %d", r.Status)
		}
		o := must(t, call(t, "POST", "/acct/periods/"+jan+"/gl/reopen", map[string]any{"reason": "koreksi audit"}), 200)
		if o.str("gl") != "open" || o.str("reopenUntil") == "" {
			t.Errorf("reopened %s", trunc(o.Raw))
		}
		must(t, call(t, "POST", "/acct/journals", journal("2026-01-15", "Ke Januari", line("1-1100", "10", ""), line("3-1000", "", "10")), as(maker)...), 201)
		// a draft in the month blocks closing it
		if r := call(t, "POST", "/acct/periods/"+jan+"/gl/close", nil); r.Status != 409 || !strings.Contains(r.str("message"), "jurnal belum diposting") {
			t.Errorf("checklist %d %s", r.Status, r.Raw)
		}
	})

	t.Run("AC14 year end in its own company: closing period 13 posts the closing journal; reopening reverses it", func(t *testing.T) {
		b := []string{"X-Tenant-ID", tenantB}
		must(t, call(t, "POST", "/acct/books", map[string]any{"legalEntityCode": "MBH002"}, b...), 201)
		hb := func(u string) []string { return append(as(u), b...) }
		mk := func(date, desc string, lines ...map[string]any) {
			body := map[string]any{"book": "UJD", "accountingDate": date, "description": desc, "lines": lines}
			id := must(t, call(t, "POST", "/acct/journals", body, hb(maker)...), 201).str("id")
			must(t, call(t, "POST", "/acct/journals/"+id+"/submit", nil, hb(maker)...), 200)
			must(t, call(t, "POST", "/acct/journals/"+id+"/approve", nil, hb(checker)...), 200)
			must(t, call(t, "POST", "/acct/journals/"+id+"/post", nil, hb(poster)...), 200)
		}
		mk("2025-03-10", "Pendapatan", line("1-1100", "10000000", ""), line("4-1100", "", "10000000"))
		mk("2025-07-10", "Beban", line("6-9000", "4000000", ""), line("1-1100", "", "4000000"))
		periods := must(t, call(t, "GET", "/acct/periods?book=UJD&year=2025", nil, b...), 200).List
		for _, p := range periods[1:13] {
			must(t, call(t, "POST", "/acct/periods/"+p["id"].(string)+"/gl/close", nil, b...), 200)
		}
		p13 := periods[13]["id"].(string)
		if x := must(t, call(t, "GET", "/acct/periods?book=UJD&year=2025", nil, b...), 200).List[13]; x["gl"] != "open" {
			t.Fatalf("period 13 %v", x)
		}
		body := map[string]any{"book": "UJD", "accountingDate": "2025-12-31", "period13": true, "description": "Penyesuaian audit", "lines": []map[string]any{line("6-9000", "1000000", ""), line("2-1500", "", "1000000")}}
		id := must(t, call(t, "POST", "/acct/journals", body, hb(maker)...), 201).str("id")
		must(t, call(t, "POST", "/acct/journals/"+id+"/submit", nil, hb(maker)...), 200)
		must(t, call(t, "POST", "/acct/journals/"+id+"/approve", nil, hb(checker)...), 200)
		must(t, call(t, "POST", "/acct/journals/"+id+"/post", nil, hb(poster)...), 200)
		must(t, call(t, "POST", "/acct/periods/"+p13+"/gl/close", nil, b...), 200)
		bs := must(t, call(t, "GET", "/acct/reports/balance-sheet?book=UJD&to=2025-12-31", nil, b...), 200)
		var re, cur string
		for _, s := range bs.Obj["sections"].([]any) {
			for _, l := range s.(map[string]any)["lines"].([]any) {
				m := l.(map[string]any)
				switch m["name"] {
				case "Laba Ditahan":
					re = m["amount"].(string)
				case "Laba (rugi) tahun berjalan":
					cur = m["amount"].(string)
				}
			}
		}
		if re != "5000000.00" || cur != "0.00" || bs.Obj["totals"].(map[string]any)["difference"] != "0.00" {
			t.Errorf("after closing: retained %s current %s %s", re, cur, trunc(bs.Raw))
		}
		pl := must(t, call(t, "GET", "/acct/reports/profit-loss?book=UJD&from=2025-01-01&to=2025-12-31", nil, b...), 200)
		if pl.Obj["totals"].(map[string]any)["netProfit"] != "5000000.00" {
			t.Errorf("profit (closing left out) %s", trunc(pl.Raw))
		}
		must(t, call(t, "POST", "/acct/periods/"+p13+"/gl/reopen", map[string]any{"reason": "temuan auditor"}, b...), 200)
		var open int
		_ = owner.QueryRow(context.Background(), `SELECT count(*) FROM acct.journal WHERE kind = 'closing' AND reversed_by_id IS NULL AND tenant_id = $1`, tenantB).Scan(&open)
		if open != 0 {
			t.Errorf("closing journal not reversed")
		}
	})

	t.Run("AC15 completeness compares Freight Forwarding's summary with the books", func(t *testing.T) {
		day := "2026-12-02"
		ev := invoice(docID("CMP"), day, "300.00", "3.30")
		ev["external"] = false
		// a closed-for-modules day would queue it; post on today instead and compare today
		ev["accountingDate"] = d
		must(t, call(t, "POST", "/acct/events", ev, ffToken()...), 200)
		var n int
		var total string
		_ = owner.QueryRow(context.Background(), `SELECT count(*), sum(total)::text FROM acct.event WHERE source = 'ff' AND accounting_date = $1::date AND action = 'post'
			AND status IN ('posted', 'skipped') AND doc_type = 'invoice'`, d).Scan(&n, &total)
		fake.setSummary(d, []map[string]any{{"docType": "invoice", "count": n, "total": strings.TrimRight(strings.TrimRight(total, "0"), ".")}, {"docType": "vendor_bill", "count": 1, "total": "1"}})
		rows := must(t, call(t, "GET", "/acct/completeness?source=ff&from="+d+"&to="+d, nil), 200).List
		var inv, vb map[string]any
		for _, r := range rows {
			switch r["docType"] {
			case "invoice":
				inv = r
			case "vendor_bill":
				vb = r
			}
		}
		if inv == nil || inv["ok"] != true || vb == nil || vb["ok"] != false {
			t.Errorf("completeness %v", rows)
		}
	})

	t.Run("AC17 a USD payment takes the day's rate; the invoice's receivable clears at its own rate, the rest is exchange gain", func(t *testing.T) {
		inv := docID("USDINV")
		ev := map[string]any{"source": "ff", "docType": "invoice", "docId": inv, "docNo": "INV/FX", "revision": 1, "action": "post", "accountingDate": d,
			"currency": "USD", "rate": "16000", "lines": []map[string]any{
				{"role": "RECEIVABLE", "side": "D", "amount": "1000.00"},
				{"role": "REVENUE", "side": "C", "amount": "1000.00", "hint": map[string]string{"chargeCode": "MKB001"}},
			}}
		must(t, call(t, "POST", "/acct/events", ev, ffToken()...), 200)
		pay := map[string]any{"source": "ff", "docType": "receivable_payment", "docId": docID("RCV"), "docNo": "RCV/FX", "revision": 1, "action": "post",
			"accountingDate": d, "currency": "USD", "lines": []map[string]any{
				{"role": "BANK", "side": "D", "amount": "1000.00", "hint": map[string]string{"bankAccount": "MRP001"}},
				{"role": "RECEIVABLE", "side": "C", "amount": "1000.00", "hint": map[string]string{"settles": inv}},
			}}
		r := must(t, call(t, "POST", "/acct/events", pay, ffToken()...), 200)
		j := must(t, call(t, "GET", "/acct/journals/"+r.str("journalId"), nil), 200)
		got := map[string]string{}
		for _, l := range j.Obj["lines"].([]any) {
			m := l.(map[string]any)
			got[m["accountNo"].(string)] = m["debit"].(string) + "/" + m["credit"].(string)
		}
		if got["1-1200"] != "16200000.00/0.00" || got["1-1300"] != "0.00/16000000.00" || got["7-1100"] != "0.00/200000.00" {
			t.Errorf("payment lines %v", got)
		}
	})

	t.Run("AC16 the audit trail names what accounting did", func(t *testing.T) {
		a := must(t, call(t, "GET", "/acct/audit?book=UJI", nil), 200)
		acts := map[string]bool{}
		for _, x := range a.Obj["items"].([]any) {
			acts[x.(map[string]any)["action"].(string)] = true
		}
		for _, want := range []string{"book.opened", "journal.post", "journal.approve", "period.close", "period.reopen", "event.retried"} {
			if !acts[want] {
				t.Errorf("audit lacks %s (%v)", want, acts)
			}
		}
	})
}

func TestAccountingNegative(t *testing.T) {
	books(t)
	d := today()

	t.Run("ACN01 lines that cannot post are refused per field", func(t *testing.T) {
		cases := []struct {
			name  string
			lines []map[string]any
			field string
		}{
			{"unbalanced", []map[string]any{line("1-1100", "100", ""), line("3-1000", "", "90")}, "lines"},
			{"header account", []map[string]any{line("1-1000", "100", ""), line("3-1000", "", "100")}, "lines.0.account"},
			{"control account by hand", []map[string]any{line("1-1300", "100", ""), line("4-1100", "", "100")}, "lines.0.account"},
			{"inactive account", []map[string]any{line("6-1300", "100", ""), line("1-1100", "", "100")}, "lines.0.account"},
			{"unknown account", []map[string]any{line("9-9999", "100", ""), line("1-1100", "", "100")}, "lines.0.account"},
			{"required dimension missing", []map[string]any{line("6-1100", "100", ""), line("1-1100", "", "100")}, "lines.0.dims"},
			{"forbidden dimension", []map[string]any{line("6-1200", "100", "", "BLOK", "MND00003", "PRJ", "MND00005"), line("1-1100", "", "100")}, "lines.0.dims"},
			{"dimension of another legal entity", []map[string]any{line("1-1100", "100", "", "WIL", "MND00007"), line("3-1000", "", "100")}, "lines.0.dims"},
			{"block of another division", []map[string]any{line("6-1200", "100", "", "BLOK", "MND00003", "AFD", "MND00004"), line("1-1100", "", "100")}, "lines.0.dims"},
			{"inactive value", []map[string]any{line("6-1200", "100", "", "BLOK", "MND00006"), line("1-1100", "", "100")}, "lines.0.dims"},
			{"both sides", []map[string]any{line("1-1100", "100", "100"), line("3-1000", "", "100")}, "lines.0.debit"},
			{"three decimals", []map[string]any{line("1-1100", "100.005", ""), line("3-1000", "", "100.005")}, "lines.0.debit"},
			{"one line", []map[string]any{line("1-1100", "100", "")}, "lines"},
		}
		for _, c := range cases {
			r := call(t, "POST", "/acct/journals", journal(d, "Uji gagal", c.lines...), as(maker)...)
			if r.Status != 422 || r.problem(c.field) == "" {
				t.Errorf("%s: %d %s", c.name, r.Status, trunc(r.Raw))
			}
		}
		usd := line("1-1100", "100", "")
		usd["currency"] = "USD"
		if r := call(t, "POST", "/acct/journals", journal(d, "USD tanpa kurs", usd, line("3-1000", "", "100")), as(maker)...); r.Status != 422 || r.problem("lines.0.rate") == "" {
			t.Errorf("usd without rate %d %s", r.Status, r.Raw)
		}
		if r := call(t, "POST", "/acct/journals", journal("2025-06-01", "Sebelum buku", line("1-1100", "1", ""), line("3-1000", "", "1")), as(maker)...); r.Status != 422 || r.problem("accountingDate") == "" {
			t.Errorf("before start %d %s", r.Status, r.Raw)
		}
		if r := call(t, "POST", "/acct/journals", journal("2030-01-01", "Jauh di depan", line("1-1100", "1", ""), line("3-1000", "", "1")), as(maker)...); r.Status != 422 {
			t.Errorf("far future %d %s", r.Status, r.Raw)
		}
	})

	t.Run("ACN02 the maker never approves or posts their own journal", func(t *testing.T) {
		id := must(t, call(t, "POST", "/acct/journals", journal(d, "SoD", line("1-1100", "5", ""), line("3-1000", "", "5")), as(maker)...), 201).str("id")
		must(t, call(t, "POST", "/acct/journals/"+id+"/submit", nil, as(maker)...), 200)
		if r := call(t, "POST", "/acct/journals/"+id+"/approve", nil, as(maker)...); r.Status != 409 || r.str("code") != "SEGREGATION_OF_DUTIES" {
			t.Errorf("own approval %d %s", r.Status, r.Raw)
		}
		must(t, call(t, "POST", "/acct/journals/"+id+"/approve", nil, as(checker)...), 200)
		if r := call(t, "POST", "/acct/journals/"+id+"/post", nil, as(maker)...); r.Status != 409 || r.str("code") != "SEGREGATION_OF_DUTIES" {
			t.Errorf("own posting %d %s", r.Status, r.Raw)
		}
		if r := call(t, "POST", "/acct/journals/"+id+"/post", nil, as(checker)...); r.Status != 200 { // the checker may post
			t.Errorf("checker posts %d %s", r.Status, r.Raw)
		}
		if r := call(t, "POST", "/acct/journals/"+id+"/post", nil, as(poster)...); r.Status != 409 {
			t.Errorf("posted twice %d", r.Status)
		}
	})

	t.Run("ACN03 a posted journal never changes", func(t *testing.T) {
		p := posted(t, journal(d, "Kunci", line("1-1100", "7", ""), line("3-1000", "", "7")))
		id := p.str("id")
		if r := call(t, "PUT", "/acct/journals/"+id, map[string]any{"description": "ubah"}, as(maker)...); r.Status != 409 {
			t.Errorf("put %d", r.Status)
		}
		if r := call(t, "DELETE", "/acct/journals/"+id, nil, as(maker)...); r.Status != 409 {
			t.Errorf("delete %d", r.Status)
		}
		ctx := context.Background()
		if _, err := owner.Exec(ctx, `UPDATE acct.journal SET description = 'curang' WHERE id = $1`, id); err == nil {
			t.Error("database let a posted journal change")
		}
		if _, err := owner.Exec(ctx, `UPDATE acct.journal_line SET debit = debit + 1 WHERE journal_id = $1`, id); err == nil {
			t.Error("database let a posted line change")
		}
		if _, err := owner.Exec(ctx, `DELETE FROM acct.journal WHERE id = $1`, id); err == nil {
			t.Error("database let a posted journal go")
		}
		if r := call(t, "POST", "/acct/journals/"+id+"/reverse", map[string]any{"reason": "a"}, as(maker)...); r.Status != 422 {
			t.Errorf("reverse without reason %d", r.Status)
		}
	})

	t.Run("ACN04 rights", func(t *testing.T) {
		if r := call(t, "POST", "/acct/journals", journal(d, "Tanpa hak", line("1-1100", "1", ""), line("3-1000", "", "1")), "X-Act-Grants", "acct.journal=read"); r.Status != 403 {
			t.Errorf("create without right %d", r.Status)
		}
		if r := call(t, "POST", "/acct/events", invoice(docID("NR"), d, "1.00", "0.01"), "X-Act-Grants", "acct.journal=read,create"); r.Status != 403 {
			t.Errorf("event without acct.event %d", r.Status)
		}
		if r := call(t, "GET", "/acct/reports/trial-balance?book=UJI", nil, "X-Act-Grants", "acct.journal=read"); r.Status != 403 {
			t.Errorf("report without right %d", r.Status)
		}
		if r := call(t, "POST", "/acct/periods/x/gl/reopen", map[string]any{"reason": "abcdef"}, "X-Act-Grants", "acct.period=read,update"); r.Status != 403 {
			t.Errorf("reopen needs approve %d", r.Status)
		}
	})

	t.Run("ACN05 a malformed event is refused and not stored", func(t *testing.T) {
		bad := invoice(docID("BAD"), d, "100.00", "1.10")
		bad["lines"].([]map[string]any)[0]["amount"] = "50.00"
		if r := call(t, "POST", "/acct/events", bad, ffToken()...); r.Status != 422 || r.problem("lines") == "" {
			t.Errorf("unbalanced %d %s", r.Status, r.Raw)
		}
		bad = invoice(docID("BAD"), d, "100.00", "1.10")
		bad["lines"].([]map[string]any)[0]["role"] = "MYSTERY"
		if r := call(t, "POST", "/acct/events", bad, ffToken()...); r.Status != 422 {
			t.Errorf("role %d", r.Status)
		}
		bad = invoice("", d, "100.00", "1.10")
		if r := call(t, "POST", "/acct/events", bad, ffToken()...); r.Status != 422 || r.problem("docId") == "" {
			t.Errorf("doc id %d", r.Status)
		}
		var n int
		_ = owner.QueryRow(context.Background(), `SELECT count(*) FROM acct.event WHERE doc_id LIKE 'BAD-%'`).Scan(&n)
		if n != 0 {
			t.Errorf("%d malformed events stored", n)
		}
	})

	t.Run("ACN06 the unit scope limits the books", func(t *testing.T) {
		if r := call(t, "GET", "/acct/books", nil, "X-Org-Scope", "MUO099", "X-Act-Grants", "acct.journal=read"); r.Status != 200 || len(r.List) != 0 {
			t.Errorf("other group sees %d %s", r.Status, r.Raw)
		}
		if r := call(t, "GET", "/acct/books", nil, "X-Org-Scope", "MUO010", "X-Act-Grants", "acct.journal=read"); len(r.List) != 1 {
			t.Errorf("unit inside the company %s", r.Raw)
		}
		if r := call(t, "GET", "/acct/books", nil, "X-Org-Scope", "MUO001", "X-Act-Grants", "acct.journal=read"); len(r.List) != 1 {
			t.Errorf("group above %s", r.Raw)
		}
		if r := call(t, "GET", "/acct/reports/trial-balance?book=UJI", nil, "X-Org-Scope", "MUO003", "X-Act-Grants", "acct.report=read"); r.Status != 404 {
			t.Errorf("sister company %d", r.Status)
		}
	})

	t.Run("ACN07 another company sees nothing", func(t *testing.T) {
		p := posted(t, journal(d, "Rahasia A", line("1-1100", "3", ""), line("3-1000", "", "3")))
		if r := call(t, "GET", "/acct/journals/"+p.str("id"), nil, "X-Tenant-ID", tenantB); r.Status != 404 {
			t.Errorf("tenant B reads A %d", r.Status)
		}
		if r := call(t, "GET", "/acct/journals?book=UJI", nil, "X-Tenant-ID", tenantB); r.Obj["total"] != 0.0 {
			t.Errorf("tenant B lists A %s", trunc(r.Raw))
		}
	})

	t.Run("ACN08 books need a start date on the first day of a month", func(t *testing.T) {
		if r := call(t, "POST", "/acct/books", map[string]any{"legalEntityCode": "MBH003"}); r.Status != 422 {
			t.Errorf("no start %d %s", r.Status, r.Raw)
		}
		if r := call(t, "POST", "/acct/books", map[string]any{"legalEntityCode": "MBH004"}); r.Status != 422 {
			t.Errorf("mid-month %d %s", r.Status, r.Raw)
		}
		if r := call(t, "POST", "/acct/books", map[string]any{"legalEntityCode": "MBH999"}); r.Status != 422 {
			t.Errorf("unknown %d", r.Status)
		}
	})
}

func TestAccountingStress(t *testing.T) {
	books(t)
	d := today()

	t.Run("ACS01 the same event 50 times at once is one journal", func(t *testing.T) {
		ev := invoice(docID("RACE"), d, "1000.00", "11.00")
		parallel(50, 25, func(i int) {
			r := call(t, "POST", "/acct/events", ev, ffToken()...)
			if r.Status != 200 {
				t.Errorf("race %d: %d %s", i, r.Status, r.Raw)
			}
		})
		var n int
		_ = owner.QueryRow(context.Background(), `SELECT count(*) FROM acct.journal WHERE source_doc_id = $1`, ev["docId"]).Scan(&n)
		if n != 1 {
			t.Errorf("%d journals", n)
		}
	})

	t.Run("ACS02 100 documents at once: 100 journals, numbers without gaps", func(t *testing.T) {
		var before int
		_ = owner.QueryRow(context.Background(), `SELECT count(*) FROM acct.journal WHERE number LIKE 'UJI/JA/%'`).Scan(&before)
		parallel(100, 20, func(i int) {
			r := call(t, "POST", "/acct/events", invoice(docID("BULK"), d, "100.00", "1.10"), ffToken()...)
			if r.Status != 200 {
				t.Errorf("bulk %d: %d %s", i, r.Status, r.Raw)
			}
		})
		var n, maxSeq int
		_ = owner.QueryRow(context.Background(), `SELECT count(*), max(substring(number from '(\d+)$')::int) FROM acct.journal WHERE number LIKE 'UJI/JA/%'`).Scan(&n, &maxSeq)
		if n != before+100 || maxSeq != n {
			t.Errorf("%d journals, highest %d", n, maxSeq)
		}
	})

	t.Run("ACS03 balances equal the posted lines", func(t *testing.T) {
		var bad int
		err := owner.QueryRow(context.Background(), `SELECT count(*) FROM (
			SELECT b.book_id, b.period_id, b.account_id, b.dim_set_id, b.currency, b.debit, b.credit, coalesce(l.debit, 0) AS ld, coalesce(l.credit, 0) AS lc
			FROM acct.balance b LEFT JOIN (SELECT j.book_id, j.period_id, x.account_id, x.dim_set_id, x.currency, sum(x.debit) AS debit, sum(x.credit) AS credit
				FROM acct.journal_line x JOIN acct.journal j ON j.id = x.journal_id WHERE j.status = 'posted'
				GROUP BY 1, 2, 3, 4, 5) l USING (book_id, period_id, account_id, dim_set_id, currency)) z WHERE debit <> ld OR credit <> lc`).Scan(&bad)
		if err != nil || bad != 0 {
			t.Errorf("%d balances differ (%v)", bad, err)
		}
		var unbalanced int
		_ = owner.QueryRow(context.Background(), `SELECT count(*) FROM (SELECT j.id FROM acct.journal j JOIN acct.journal_line l ON l.journal_id = j.id
			WHERE j.status = 'posted' GROUP BY j.id HAVING sum(l.debit) <> sum(l.credit)) x`).Scan(&unbalanced)
		if unbalanced != 0 {
			t.Errorf("%d posted journals unbalanced", unbalanced)
		}
	})
}
