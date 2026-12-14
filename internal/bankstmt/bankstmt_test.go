package bankstmt

import (
	"bytes"
	"testing"

	"github.com/xuri/excelize/v2"

	"alir.local/acct-service/internal/money"
)

var bri = Profile{Format: "xlsx", HeaderMarker: "TANGGAL TRANSAKSI", ColDate: "TANGGAL TRANSAKSI", ColDescription: "URAIAN TRANSAKSI",
	ColReference: "TELLER", ColDebit: "DEBET", ColCredit: "KREDIT", ColBalance: "SALDO", DateFormat: "dd/MM/yy HH:mm:ss; dd/MM/yyyy",
	ThousandSeparator: ",", DecimalSeparator: ".", IgnorePrefixes: "SALDO AWAL; SALDO AKHIR; TOTAL"}

func cents(t *testing.T, s string) money.Cents {
	t.Helper()
	c, err := money.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAmount(t *testing.T) {
	for _, c := range []struct{ in, th, dec, want string }{
		{"1,250,000.00", ",", ".", "1250000.00"}, {"1.250.000,50", ".", ",", "1250000.50"}, {"", ",", ".", "0.00"},
		{"(1,000.00)", ",", ".", "-1000.00"}, {"1,000.00-", ",", ".", "-1000.00"}, {"500.00 DB", ",", ".", "-500.00"},
		{"500.00 CR", ",", ".", "500.00"}, {"1 250 000,5", " ", ",", "1250000.50"}, {"1250000.499999", "", ".", "1250000.50"},
		{"Rp 12,500.00", ",", ".", "12500.00"},
	} {
		got, err := Amount(c.in, c.th, c.dec)
		if err != nil || got.String() != c.want {
			t.Errorf("%q → %v %v, want %s", c.in, got, err, c.want)
		}
	}
	if _, err := Amount("1.2.3", "", "."); err == nil {
		t.Error("1.2.3 read")
	}
}

func TestDates(t *testing.T) {
	l := Layouts("dd/MM/yy HH:mm:ss; dd/MM/yyyy; dd-MMM-yyyy")
	for in, want := range map[string]string{"05/12/26 08:15:00": "2026-12-05", "05/12/2026": "2026-12-05", "05/12/2026 08:15": "2026-12-05",
		"05-Dec-2026": "2026-12-05", "46361": "2026-12-05"} {
		d, err := ParseDate(in, l)
		if err != nil || d.Format("2006-01-02") != want {
			t.Errorf("%q → %v %v", in, d, err)
		}
	}
}

func TestCSVDebitCreditSemicolon(t *testing.T) {
	p := Profile{Format: "csv", HeaderMarker: "Tanggal", ColDate: "Tanggal", ColDescription: "Keterangan", ColReference: "Referensi", ColDebit: "Debet",
		ColCredit: "Kredit", ColBalance: "Saldo", DateFormat: "dd/MM/yyyy", ThousandSeparator: ".", DecimalSeparator: ",", IgnorePrefixes: "SALDO AWAL; SALDO AKHIR"}
	file := "\xef\xbb\xbfRekening;1234567890\nPeriode;01/12/2026 - 31/12/2026\n\nTanggal;Keterangan;Referensi;Debet;Kredit;Saldo\n" +
		";SALDO AWAL;;;;10.000.000,00\n" +
		"01/12/2026;TRF DARI PT ABC INV/0011/12/26;TRX001;;5.000.000,00;15.000.000,00\n" +
		"02/12/2026;BIAYA ADM;;6.500,00;;14.993.500,00\n" +
		"03/12/2026;\"SETORAN; TUNAI\";;;1.000,50;14.994.500,50\n" +
		";SALDO AKHIR;;;;14.994.500,50\n"
	st, err := Read(p, []byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Rows) != 3 || len(st.Problems) != 0 || len(st.Warnings) != 0 {
		t.Fatalf("%+v", st)
	}
	if st.Opening == nil || *st.Opening != cents(t, "10000000") || st.Closing == nil || *st.Closing != cents(t, "14994500.50") {
		t.Errorf("balances %v %v", st.Opening, st.Closing)
	}
	r := st.Rows[0]
	if r.Date != "2026-12-01" || r.Credit != cents(t, "5000000") || r.Reference != "TRX001" || st.Rows[1].Debit != cents(t, "6500") || st.Rows[2].Description != "SETORAN; TUNAI" {
		t.Errorf("rows %+v", st.Rows)
	}
}

func TestCSVAmountDirectionGuessedDelimiter(t *testing.T) {
	p := Profile{Format: "csv", HeaderMarker: "Date", ColDate: "Date", ColDescription: "Remark", ColAmount: "Amount", ColDirection: "D/C", DebitMarker: "D",
		DateFormat: "yyyy-MM-dd", ThousandSeparator: ",", DecimalSeparator: "."}
	st, err := Read(p, []byte("Date,Remark,Amount,D/C\n2026-12-01,FEE,\"6,500.00\",D\n2026-12-02,IN,100.00,C\n2026-13-01,BAD,1.00,C\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Rows) != 2 || st.Rows[0].Debit != cents(t, "6500") || st.Rows[1].Credit != cents(t, "100") || len(st.Problems) != 1 || st.Problems[0].Line != 4 {
		t.Errorf("%+v", st)
	}
}

func TestXLSXBRIDraftAndRunningBalance(t *testing.T) {
	f := excelize.NewFile()
	rows := [][]any{
		{"LAPORAN MUTASI REKENING"}, {"No. Rekening", "0123-01-000001-30-1"}, {},
		{"TANGGAL TRANSAKSI", "URAIAN TRANSAKSI", "TELLER", "DEBET", "KREDIT", "SALDO"},
		{"", "SALDO AWAL", "", "", "", "1,000,000.00"},
		{"05/12/26 08:15:00", "NBMB PT ABC TO PT GEX", "8888", "", "2,500,000.00", "3,500,000.00"},
		{"06/12/26 10:00:00", "BIAYA ADM", "", "6,500.00", "", "3,493,500.00"},
		{"07/12/26 10:00:00", "ATM TARIK", "", "100,000.00", "", "3,000,000.00"}, // balance does not follow
		{"TOTAL", "", "", "106,500.00", "2,500,000.00", ""},
	}
	for i, r := range rows {
		cell, _ := excelize.CoordinatesToCellName(1, i+1)
		_ = f.SetSheetRow("Sheet1", cell, &r)
	}
	var buf bytes.Buffer
	_ = f.Write(&buf)
	st, err := Read(bri, buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Rows) != 3 || *st.Opening != cents(t, "1000000") || *st.Closing != cents(t, "3000000") || len(st.Warnings) != 2 {
		t.Errorf("%+v %v %v", st.Rows, st.Warnings, st.Problems)
	}
	if _, err := Read(Profile{Format: "xlsx", HeaderMarker: "TANGGAL", ColDate: "TANGGAL", ColDescription: "X", ColAmount: "Y"}, buf.Bytes()); err == nil {
		t.Error("missing header read")
	}
	if _, err := Read(bri, []byte("not excel")); err == nil {
		t.Error("garbage read")
	}
}

func TestMT940(t *testing.T) {
	file := ":20:STMT2612\n:25:0123456789\n:28C:00001/001\n:60F:C261204IDR10000000,00\n" +
		":61:2612050105C2500000,00NTRFINV0011//BRI8888\n:86:TRF DARI PT ABC\nINV/0011/12/26\n" +
		":61:261206D6500,NMSCNONREF//ADM\n:86:BIAYA ADM\n" +
		":62F:C261206IDR12493500,00\n-}\n"
	st, err := Read(Profile{Format: "mt940"}, []byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if st.Account != "0123456789" || len(st.Rows) != 2 || *st.Opening != cents(t, "10000000") || *st.Closing != cents(t, "12493500") || len(st.Warnings) != 0 {
		t.Fatalf("%+v", st)
	}
	r := st.Rows[0]
	if r.Date != "2026-12-05" || r.Credit != cents(t, "2500000") || r.Reference != "INV0011" || r.Description != "TRF DARI PT ABC INV/0011/12/26" {
		t.Errorf("row %+v", r)
	}
	if st.Rows[1].Debit != cents(t, "6500") || st.Rows[1].Reference != "ADM" {
		t.Errorf("row 2 %+v", st.Rows[1])
	}
	if _, err := Read(Profile{Format: "mt940"}, []byte("hello")); err == nil {
		t.Error("not mt940 read")
	}
}
