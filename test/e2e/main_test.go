//go:build e2e

// Black-box tests of the Accounting API: positive, negative, security and stress scenarios over HTTP against a running
// service, with the database read directly to check what was stored. Portal Master, the Authentication service's
// service token and Freight Forwarding's completeness summary are one fake started here (E2E_FAKE_PORT) with fixed
// masters. `make test-e2e` runs them.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	tenantA = "00000000-0000-7000-8000-0000000000a1"
	tenantB = "00000000-0000-7000-8000-0000000000b2"
	maker   = "00000000-0000-7000-8000-00000000aa01"
	checker = "00000000-0000-7000-8000-00000000aa02"
	poster  = "00000000-0000-7000-8000-00000000aa03"
)

var (
	baseURL string
	owner   *pgxpool.Pool
	client  = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{MaxIdleConns: 300, MaxIdleConnsPerHost: 300}}
)

func TestMain(m *testing.M) {
	baseURL = strings.TrimRight(os.Getenv("E2E_BASE_URL"), "/")
	dsn := os.Getenv("TEST_DATABASE_URL")
	port := os.Getenv("E2E_FAKE_PORT")
	if baseURL == "" || dsn == "" || port == "" {
		fmt.Println("E2E_BASE_URL, TEST_DATABASE_URL and E2E_FAKE_PORT are required")
		os.Exit(2)
	}
	if !strings.Contains(dsn, "_test") {
		fmt.Println("refusing to run: TEST_DATABASE_URL must point to a *_test database")
		os.Exit(2)
	}
	var err error
	if owner, err = pgxpool.New(context.Background(), dsn); err != nil {
		panic(err)
	}
	srv := &http.Server{Addr: ":" + port, Handler: fake}
	go func() { _ = srv.ListenAndServe() }()
	time.Sleep(200 * time.Millisecond)
	reset()
	code := m.Run()
	reset()
	_ = srv.Close()
	owner.Close()
	os.Exit(code)
}

// reset empties every table of the accounting schema (the table owner bypasses Row-Level Security).
func reset() {
	ctx := context.Background()
	if _, err := owner.Exec(ctx, `TRUNCATE acct.recon_period, acct.recon_match_line, acct.statement_line, acct.recon_match, acct.statement, acct.audit, acct.completeness, acct.event, acct.balance, acct.journal_line, acct.journal, acct.recurring,
		acct.dim_set, acct.period_area, acct.period, acct.book, acct.doc_counter, acct.actor, acct.outbox CASCADE`); err != nil {
		panic(err)
	}
	fake.reset()
}

/* ---------------- HTTP helpers ---------------- */

type resp struct {
	Status int
	Raw    []byte
	Obj    map[string]any
	List   []map[string]any
}

func (r resp) str(k string) string {
	if s, ok := r.Obj[k].(string); ok {
		return s
	}
	return ""
}

func (r resp) problem(field string) string {
	d, _ := r.Obj["details"].(map[string]any)
	ps, _ := d["problems"].([]any)
	for _, p := range ps {
		m := p.(map[string]any)
		if m["field"] == field || strings.HasPrefix(m["field"].(string), field) {
			return m["message"].(string)
		}
	}
	return ""
}

func call(t testing.TB, method, path string, body any, hdr ...string) resp {
	t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		rd = bytes.NewReader(b)
	default:
		j, _ := json.Marshal(b)
		rd = bytes.NewReader(j)
	}
	req, _ := http.NewRequest(method, baseURL+path, rd)
	if rd != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := client.Do(req)
	if err != nil {
		t.Errorf("%s %s: %v", method, path, err)
		return resp{}
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	out := resp{Status: res.StatusCode, Raw: raw}
	if len(raw) > 0 && raw[0] == '[' {
		_ = json.Unmarshal(raw, &out.List)
	} else {
		_ = json.Unmarshal(raw, &out.Obj)
	}
	return out
}

func must(t testing.TB, r resp, status int) resp {
	t.Helper()
	if r.Status != status {
		t.Fatalf("status %d, want %d: %s", r.Status, status, trunc(r.Raw))
	}
	return r
}

func trunc(b []byte) string {
	if len(b) > 800 {
		return string(b[:800]) + "…"
	}
	return string(b)
}

func as(user string) []string { return []string{"X-User-ID", user, "X-User-Name", "Uji " + user[len(user)-2:]} }

func parallel(n, workers int, fn func(i int)) {
	var wg sync.WaitGroup
	ch := make(chan int)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range ch {
				fn(i)
			}
		}()
	}
	for i := 0; i < n; i++ {
		ch <- i
	}
	close(ch)
	wg.Wait()
}

/* ---------------- The fake: Portal Master, Authentication, Freight Forwarding ---------------- */

type fakeServer struct {
	mu        sync.Mutex
	opened    map[string]bool // tenant|legal entity code
	charges   map[string]map[string]any
	summaries map[string][]map[string]any // day → FF summary
	params    map[string]string
}

var fake = &fakeServer{}

func (f *fakeServer) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opened = map[string]bool{}
	f.summaries = map[string][]map[string]any{}
	f.params = map[string]string{"ACCT_DEFAULT_LEGAL_ENTITY": "UJI"}
	f.charges = map[string]map[string]any{
		"MKB001": {"code": "MKB001", "name": "Ocean Freight", "group": "freight", "revenueAccountCode": "MCA0015", "costAccountCode": "MCA0016"},
		"MKB002": {"code": "MKB002", "name": "Handling", "group": "origin", "revenueAccountCode": nil, "costAccountCode": nil},
	}
}

func (f *fakeServer) setCharge(code string, revenue any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.charges[code]["revenueAccountCode"] = revenue
}

func (f *fakeServer) setSummary(day string, rows []map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.summaries[day] = rows
}

func acc(code, no, name, typ string, extra map[string]any) map[string]any {
	m := map[string]any{"id": uid(code), "code": code, "name": name, "active": true, "accountNo": no, "accountType": typ, "header": false,
		"controlKind": "none", "cashFlowCategory": "none", "dimensions": []any{}}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

var accounts = []map[string]any{
	acc("MCA0001", "1-1000", "Kas & Bank", "cash_bank", map[string]any{"header": true}),
	acc("MCA0002", "1-1100", "Kas", "cash_bank", nil),
	acc("MCA0003", "1-1200", "Bank BRI", "cash_bank", nil),
	acc("MCA0004", "1-1300", "Piutang Usaha", "receivable", map[string]any{"controlKind": "receivable"}),
	acc("MCA0005", "1-1400", "PPN Masukan", "other_current_asset", nil),
	acc("MCA0006", "1-1500", "PPh 23 Dibayar Dimuka", "other_current_asset", nil),
	acc("MCA0007", "1-1600", "Talangan Pelanggan", "other_current_asset", nil),
	acc("MCA0008", "2-1100", "Utang Usaha", "payable", map[string]any{"controlKind": "payable"}),
	acc("MCA0009", "2-1200", "PPN Keluaran", "other_current_liability", nil),
	acc("MCA0010", "2-1300", "Utang PPh 23", "other_current_liability", nil),
	acc("MCA0011", "2-1400", "Deposit Pelanggan", "other_current_liability", nil),
	acc("MCA0012", "2-1500", "Beban Akrual", "other_current_liability", nil),
	acc("MCA0013", "3-1000", "Modal", "equity", nil),
	acc("MCA0014", "3-2000", "Laba Ditahan", "equity", nil),
	acc("MCA0015", "4-1100", "Pendapatan Freight", "revenue", nil),
	acc("MCA0016", "5-1100", "HPP Freight", "cogs", nil),
	acc("MCA0017", "6-1100", "Beban Listrik", "expense", map[string]any{"dimensions": []any{map[string]any{"dimensionCode": "MDM001", "dimensionAlias": "CC", "rule": "required"}}}),
	acc("MCA0018", "6-1200", "Beban Pemupukan", "expense", map[string]any{"dimensions": []any{
		map[string]any{"dimensionCode": "MDM006", "dimensionAlias": "BLOK", "rule": "required"}, map[string]any{"dimensionCode": "MDM003", "dimensionAlias": "PRJ", "rule": "forbidden"}}}),
	acc("MCA0019", "7-1100", "Laba Selisih Kurs", "other_income", nil),
	acc("MCA0020", "7-2100", "Rugi Selisih Kurs", "other_expense", nil),
	acc("MCA0021", "7-3100", "Selisih Pembulatan", "other_expense", nil),
	acc("MCA0022", "6-1300", "Beban Lama", "expense", map[string]any{"active": false}),
	acc("MCA0023", "6-9000", "Beban Administrasi Bank", "expense", nil),
	acc("MCA0024", "1-1210", "Bank Mandiri IDR", "cash_bank", map[string]any{"controlKind": "bank"}),
	acc("MCA0025", "1-1220", "Bank Mandiri USD", "cash_bank", map[string]any{"controlKind": "bank"}),
	acc("MCA0026", "1-1150", "Kas Kecil Kantor", "cash_bank", map[string]any{"controlKind": "bank"}),
	acc("MCA0027", "6-1400", "Beban Kantor", "expense", nil),
	acc("MCA0028", "7-1200", "Pendapatan Bunga", "other_income", nil),
	acc("MCA0029", "1-1230", "Bank BCA Rekon", "cash_bank", map[string]any{"controlKind": "bank"}),
}

func strp(s string) *string { return &s }

// uid is a fixed UUID for a fake master record (Portal Master ids are UUIDs).
func uid(key string) string {
	var h uint64 = 1469598103934665603
	for _, c := range key {
		h = (h ^ uint64(c)) * 1099511628211
	}
	return fmt.Sprintf("00000000-0000-7000-8000-%012x", h&0xffffffffffff)
}

var legalEntities = []map[string]any{
	{"id": uid("LE1"), "code": "MBH001", "name": "PT Uji Satu", "active": true, "unitId": uid("OU2"), "unitCode": "MUO002", "abbreviation": "UJI", "currencyIso": "IDR",
		"fiscalYearStartMonth": 1, "reportingStandard": "sak_ep", "bookStartDate": "2026-01-01"},
	{"id": uid("LE2"), "code": "MBH002", "name": "PT Uji Dua", "active": true, "unitId": uid("OU3"), "unitCode": "MUO003", "abbreviation": "UJD", "currencyIso": "IDR",
		"fiscalYearStartMonth": 1, "reportingStandard": "sak_indonesia", "bookStartDate": "2025-01-01"},
	{"id": uid("LE3"), "code": "MBH003", "name": "PT Tanpa Tanggal", "active": true, "unitId": uid("OU4"), "unitCode": "MUO004", "abbreviation": "TTG", "currencyIso": "IDR",
		"fiscalYearStartMonth": 1, "reportingStandard": "sak_ep", "bookStartDate": nil},
	{"id": uid("LE4"), "code": "MBH004", "name": "PT Tengah Bulan", "active": true, "unitId": uid("OU4"), "unitCode": "MUO004", "abbreviation": "TGB", "currencyIso": "IDR",
		"fiscalYearStartMonth": 1, "reportingStandard": "sak_ep", "bookStartDate": "2026-01-15"},
}

var orgUnits = map[string]map[string]any{
	"MUO001": {"id": uid("OU1"), "code": "MUO001", "name": "Grup Uji", "active": true, "parentCode": nil, "levelCode": "group"},
	"MUO002": {"id": uid("OU2"), "code": "MUO002", "name": "PT Uji Satu", "active": true, "parentCode": "MUO001", "levelCode": "company"},
	"MUO003": {"id": uid("OU3"), "code": "MUO003", "name": "PT Uji Dua", "active": true, "parentCode": "MUO001", "levelCode": "company"},
	"MUO004": {"id": uid("OU4"), "code": "MUO004", "name": "PT Lain", "active": true, "parentCode": "MUO001", "levelCode": "company"},
	"MUO010": {"id": uid("OU10"), "code": "MUO010", "name": "Departemen Keuangan", "active": true, "parentCode": "MUO002", "levelCode": "unit"},
	"MUO099": {"id": uid("OU99"), "code": "MUO099", "name": "Grup Lain", "active": true, "parentCode": nil, "levelCode": "group"},
}

var dimensions = []map[string]any{
	{"id": uid("D1"), "code": "MDM001", "name": "Cost Center", "active": true, "alias": "CC", "kind": "core", "valueSource": "org_unit", "allEntities": true, "legalEntityCodes": []string{}},
	{"id": uid("D2"), "code": "MDM002", "name": "Profit Center", "active": true, "alias": "PC", "kind": "core", "valueSource": "list", "allEntities": true, "legalEntityCodes": []string{}},
	{"id": uid("D3"), "code": "MDM003", "name": "Proyek", "active": true, "alias": "PRJ", "kind": "core", "valueSource": "list", "allEntities": true, "legalEntityCodes": []string{}},
	{"id": uid("D4"), "code": "MDM004", "name": "Estate", "active": true, "alias": "ESTATE", "kind": "custom", "valueSource": "list", "allEntities": true, "legalEntityCodes": []string{}},
	{"id": uid("D5"), "code": "MDM005", "name": "Afdeling", "active": true, "alias": "AFD", "kind": "custom", "valueSource": "list", "parentId": uid("D4"), "parentAlias": "ESTATE", "allEntities": true, "legalEntityCodes": []string{}},
	{"id": uid("D6"), "code": "MDM006", "name": "Blok", "active": true, "alias": "BLOK", "kind": "custom", "valueSource": "list", "parentId": uid("D5"), "parentAlias": "AFD", "allEntities": true, "legalEntityCodes": []string{}},
	{"id": uid("D7"), "code": "MDM007", "name": "Wilayah Jual", "active": true, "alias": "WIL", "kind": "custom", "valueSource": "list", "allEntities": false, "legalEntityCodes": []string{"MBH002"}},
}

var dimValues = map[string]map[string]any{
	"MND00001": {"id": uid("V1"), "code": "MND00001", "name": "Sungai Bening", "active": true, "dimensionId": uid("D4"), "dimensionAlias": "ESTATE"},
	"MND00002": {"id": uid("V2"), "code": "MND00002", "name": "Afdeling III", "active": true, "dimensionId": uid("D5"), "dimensionAlias": "AFD", "parentCode": "MND00001"},
	"MND00003": {"id": uid("V3"), "code": "MND00003", "name": "Blok C-12", "active": true, "dimensionId": uid("D6"), "dimensionAlias": "BLOK", "parentCode": "MND00002", "attributes": map[string]string{"status": "TBM"}},
	"MND00004": {"id": uid("V4"), "code": "MND00004", "name": "Afdeling IV", "active": true, "dimensionId": uid("D5"), "dimensionAlias": "AFD", "parentCode": "MND00001"},
	"MND00005": {"id": uid("V5"), "code": "MND00005", "name": "Replanting 2027", "active": true, "dimensionId": uid("D3"), "dimensionAlias": "PRJ"},
	"MND00006": {"id": uid("V6"), "code": "MND00006", "name": "Blok Lama", "active": false, "dimensionId": uid("D6"), "dimensionAlias": "BLOK", "parentCode": "MND00002"},
	"MND00007": {"id": uid("V7"), "code": "MND00007", "name": "Sumatera", "active": true, "dimensionId": uid("D7"), "dimensionAlias": "WIL"},
}

func rule(code, role, account string, extra map[string]any) map[string]any {
	m := map[string]any{"code": code, "active": true, "accountRole": role, "accountCode": account}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

var determinations = []map[string]any{
	rule("MPK0001", "RECEIVABLE", "MCA0004", map[string]any{"sourceModule": "ff"}),
	rule("MPK0002", "PAYABLE", "MCA0008", nil),
	rule("MPK0003", "CUSTOMER_DEPOSIT", "MCA0011", nil),
	rule("MPK0004", "PASS_THROUGH", "MCA0007", nil),
	rule("MPK0005", "FX_GAIN", "MCA0019", nil),
	rule("MPK0006", "FX_LOSS", "MCA0020", nil),
	rule("MPK0007", "ROUNDING", "MCA0021", nil),
	rule("MPK0008", "RETAINED_EARNINGS", "MCA0014", nil),
	rule("MPK0009", "BANK_FEE", "MCA0023", nil),
	rule("MPK0010", "REVENUE", "MCA0019", map[string]any{"sourceModule": "ff", "docType": "invoice", "chargeGroup": "surcharge"}), // never matches freight
}

var taxTypes = map[string]map[string]any{
	"MPJ001": {"code": "MPJ001", "name": "PPN 1,1%", "method": "added", "outputVatAccountCode": "MCA0009", "inputVatAccountCode": "MCA0005"},
	"MPJ002": {"code": "MPJ002", "name": "PPh 23", "method": "withheld", "whtPayableAccountCode": "MCA0010", "whtPrepaidAccountCode": "MCA0006"},
}

func bankAcc(code, name, kind, cur, gl, glNo string, extra map[string]any) map[string]any {
	m := map[string]any{"code": code, "name": name, "active": true, "kind": kind, "currencyIso": cur, "glAccountCode": gl, "glAccountNo": glNo,
		"bankCode": "", "accountNumber": "", "statementProfileCode": nil, "cashCeiling": nil}
	if kind == "bank" {
		m["bankCode"], m["accountNumber"] = "MBK001", "00"+code[3:]
	}
	if gl == "" {
		m["glAccountCode"], m["glAccountNo"] = nil, nil
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

// statementProfiles: a CSV profile with debit/credit columns and the draft BRI profile (xlsx).
var statementProfiles = map[string]map[string]any{
	"MPB001": {"code": "MPB001", "name": "Mandiri CSV", "active": true, "fileFormat": "csv", "csvDelimiter": ";", "headerMarker": "Tanggal",
		"colDate": "Tanggal", "colDescription": "Keterangan", "colReference": "Referensi", "colDebit": "Debet", "colCredit": "Kredit", "colBalance": "Saldo",
		"dateFormats": "dd/MM/yyyy", "thousandSeparator": ".", "decimalSeparator": ",", "ignorePrefixes": "SALDO AWAL; SALDO AKHIR", "assumption": false},
	"MPB002": {"code": "MPB002", "name": "BRI (draf)", "active": true, "fileFormat": "xlsx", "headerMarker": "TANGGAL TRANSAKSI",
		"colDate": "TANGGAL TRANSAKSI", "colDescription": "URAIAN TRANSAKSI", "colReference": "TELLER", "colDebit": "DEBET", "colCredit": "KREDIT",
		"colBalance": "SALDO", "dateFormats": "dd/MM/yy HH:mm:ss; dd/MM/yyyy", "thousandSeparator": ",", "decimalSeparator": ".",
		"ignorePrefixes": "SALDO AWAL; SALDO AKHIR; TOTAL", "assumption": true},
	"MPB003": {"code": "MPB003", "name": "MT940", "active": true, "fileFormat": "mt940", "decimalSeparator": ",", "assumption": false},
}

var bankAccounts = map[string]map[string]any{
	"MRP001": bankAcc("MRP001", "BRI Operasional", "bank", "IDR", "MCA0003", "1-1200", nil),
	"MRP002": bankAcc("MRP002", "Mandiri IDR", "bank", "IDR", "MCA0024", "1-1210", map[string]any{"statementProfileCode": "MPB001"}),
	"MRP003": bankAcc("MRP003", "Mandiri USD", "bank", "USD", "MCA0025", "1-1220", nil),
	"MRP004": bankAcc("MRP004", "Kas Kecil Kantor", "cash", "IDR", "MCA0026", "1-1150", map[string]any{"cashCeiling": 5000000.0}),
	"MRP005": bankAcc("MRP005", "Rekening Tanpa Akun", "bank", "IDR", "", "", nil),
	"MRP006": bankAcc("MRP006", "BCA Rekon", "bank", "IDR", "MCA0029", "1-1230", map[string]any{"statementProfileCode": "MPB001"}),
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func notFound(w http.ResponseWriter) { writeJSON(w, 404, map[string]string{"code": "NOT_FOUND", "message": "Data tidak ditemukan."}) }

func (f *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	tid := r.Header.Get("X-Tenant-ID")
	if r.Method == http.MethodPost && p == "/internal/service-token" {
		writeJSON(w, 200, map[string]any{"accessToken": "fake-token", "expiresIn": 300})
		return
	}
	if r.Header.Get("Authorization") != "Bearer fake-token" {
		writeJSON(w, 401, map[string]string{"code": "TOKEN_INVALID", "message": "no token"})
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	last := p[strings.LastIndex(p, "/")+1:]
	switch {
	case r.Method == http.MethodPost && strings.HasPrefix(p, "/pm/legal-entities/") && strings.HasSuffix(p, "/books-open"):
		code := strings.TrimSuffix(strings.TrimPrefix(p, "/pm/legal-entities/"), "/books-open")
		f.opened[tid+"|"+code] = true
		writeJSON(w, 200, map[string]any{"code": code, "status": "books_open"})
	case p == "/pm/masters/legal-entities":
		writeJSON(w, 200, legalEntities)
	case strings.HasPrefix(p, "/pm/masters/legal-entities/"):
		for _, e := range legalEntities {
			if strings.EqualFold(e["code"].(string), last) {
				writeJSON(w, 200, e)
				return
			}
		}
		notFound(w)
	case p == "/pm/masters/accounts":
		writeJSON(w, 200, accounts)
	case strings.HasPrefix(p, "/pm/masters/accounts/"):
		for _, a := range accounts {
			if strings.EqualFold(a["code"].(string), last) {
				writeJSON(w, 200, a)
				return
			}
		}
		notFound(w)
	case p == "/pm/masters/dimensions":
		writeJSON(w, 200, dimensions)
	case strings.HasPrefix(p, "/pm/masters/dimension-values/"):
		if v, ok := dimValues[strings.ToUpper(last)]; ok {
			writeJSON(w, 200, v)
			return
		}
		notFound(w)
	case strings.HasPrefix(p, "/pm/masters/org-units/"):
		if v, ok := orgUnits[strings.ToUpper(last)]; ok {
			writeJSON(w, 200, v)
			return
		}
		notFound(w)
	case p == "/pm/masters/account-determinations":
		writeJSON(w, 200, determinations)
	case strings.HasPrefix(p, "/pm/masters/tax-types/"):
		if v, ok := taxTypes[strings.ToUpper(last)]; ok {
			writeJSON(w, 200, v)
			return
		}
		notFound(w)
	case p == "/pm/masters/company-bank-accounts":
		list := []map[string]any{}
		for _, k := range []string{"MRP001", "MRP002", "MRP003", "MRP004", "MRP005", "MRP006"} {
			list = append(list, bankAccounts[k])
		}
		writeJSON(w, 200, list)
	case strings.HasPrefix(p, "/pm/masters/bank-statement-profiles/"):
		if v, ok := statementProfiles[strings.ToUpper(last)]; ok {
			writeJSON(w, 200, v)
			return
		}
		notFound(w)
	case strings.HasPrefix(p, "/pm/masters/company-bank-accounts/"):
		if v, ok := bankAccounts[strings.ToUpper(last)]; ok {
			writeJSON(w, 200, v)
			return
		}
		notFound(w)
	case strings.HasPrefix(p, "/pm/masters/charges/"):
		if v, ok := f.charges[strings.ToUpper(last)]; ok {
			writeJSON(w, 200, v)
			return
		}
		notFound(w)
	case strings.HasPrefix(p, "/pm/numbering/"):
		if last == "ACCT.OB" {
			writeJSON(w, 200, map[string]any{"pattern": "SA-{PT}-{YYYY}-{SEQ:2}", "reset": "yearly", "scope": "company", "start": 1})
			return
		}
		notFound(w)
	case strings.HasPrefix(p, "/pm/parameters/"):
		if v, ok := f.params[last]; ok {
			writeJSON(w, 200, map[string]string{"key": last, "value": v})
			return
		}
		notFound(w)
	case p == "/pm/masters/exchange-rates/lookup":
		if r.URL.Query().Get("from") == "USD" && r.URL.Query().Get("type") == "bi_middle" {
			writeJSON(w, 200, map[string]any{"rate": 16200})
			return
		}
		notFound(w)
	case p == "/ff/accounting/summary":
		rows := f.summaries[r.URL.Query().Get("date")]
		if rows == nil {
			rows = []map[string]any{}
		}
		writeJSON(w, 200, rows)
	default:
		notFound(w)
	}
}

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }
