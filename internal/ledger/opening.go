package ledger

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/xuri/excelize/v2"

	"alir.local/acct-service/internal/money"
	"alir.local/acct-service/internal/platform/access"
	"alir.local/acct-service/internal/platform/apperr"
	"alir.local/acct-service/internal/pm"
)

// The opening balances of a book (K16): one journal in period 0 (the day before the book starts), from an Excel sheet.
// Control accounts are allowed (the receivables and payables brought over); the journal waits for approval and posting
// like any journal, by someone other than who uploaded it.

var openingCols = []struct{ Header, Key, Hint, Example string }{
	{"No. Akun*", "account", "No. akun detail di Bagan Akun (sheet Akun).", "1-1110"},
	{"Nama Akun", "name", "Hanya pengingat; tidak dibaca.", "Kas Kecil"},
	{"Debit", "debit", "Saldo debit dalam mata uang baris; isi Debit atau Kredit.", "15000000"},
	{"Kredit", "credit", "Saldo kredit dalam mata uang baris.", ""},
	{"Mata Uang", "currency", "Kode ISO; kosong = mata uang buku.", ""},
	{"Kurs", "rate", "Kurs ke mata uang buku, wajib bila mata uang lain.", ""},
	{"Dimensi", "dims", "SINGKATAN=kode dipisah titik koma, mis. CC=MUO012; PRJ=MND00004.", ""},
	{"Mitra", "partner", "Kode Mitra Bisnis (piutang/utang per mitra).", ""},
	{"Keterangan", "description", "Opsional.", ""},
}

// OpeningTemplate is the Excel template of a book's opening balances.
func (s *Service) OpeningTemplate(ctx context.Context, bookKey string) ([]byte, string, error) {
	u, err := access.Require(ctx, "acct.openingBalance", "read")
	if err != nil {
		return nil, "", err
	}
	ctx = pm.WithMemo(ctx)
	b, err := s.book(ctx, u, bookKey)
	if err != nil {
		return nil, "", err
	}
	accs, err := s.PM.Accounts(ctx, u.TenantID)
	if err != nil {
		return nil, "", err
	}
	f := excelize.NewFile()
	defer f.Close()
	const data = "Saldo Awal"
	f.SetSheetName("Sheet1", data)
	for i, c := range openingCols {
		cell, _ := excelize.CoordinatesToCellName(i+1, 1)
		_ = f.SetCellValue(data, cell, c.Header)
		col, _ := excelize.ColumnNumberToName(i + 1)
		_ = f.SetColWidth(data, col, col, 18)
	}
	bold, _ := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}, Fill: excelize.Fill{Type: "pattern", Color: []string{"E8EDF5"}, Pattern: 1}})
	_ = f.SetRowStyle(data, 1, 1, bold)
	_, _ = f.NewSheet("Akun")
	_ = f.SetSheetRow("Akun", "A1", &[]any{"No. Akun", "Nama Akun", "Tipe", "Akun Kontrol", "Dimensi Wajib"})
	r := 2
	for _, a := range accs {
		if a.Header || !a.Active {
			continue
		}
		var req []string
		for _, d := range a.Dimensions {
			if d.Rule == "required" {
				req = append(req, d.DimensionAlias)
			}
		}
		ctl := ""
		if a.ControlKind != "" && a.ControlKind != "none" {
			ctl = controlName(a.ControlKind)
		}
		cell, _ := excelize.CoordinatesToCellName(1, r)
		_ = f.SetSheetRow("Akun", cell, &[]any{a.AccountNo, a.Name, TypeLabels[a.AccountType], ctl, strings.Join(req, ", ")})
		r++
	}
	_, _ = f.NewSheet("Petunjuk")
	_ = f.SetSheetRow("Petunjuk", "A1", &[]any{"Kolom", "Penjelasan", "Contoh"})
	_ = f.SetCellValue("Petunjuk", "A2", fmt.Sprintf("Saldo awal buku %s per %s (sebelum %s). Debit dan kredit harus seimbang.", b.Name, b.start().AddDate(0, 0, -1).Format(day), b.BookStartDate))
	for i, c := range openingCols {
		cell, _ := excelize.CoordinatesToCellName(1, i+3)
		_ = f.SetSheetRow("Petunjuk", cell, &[]any{c.Header, c.Hint, c.Example})
	}
	var buf bytes.Buffer
	if err := f.Write(&buf); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), fmt.Sprintf("saldo-awal-%s.xlsx", strings.ToLower(b.Abbreviation)), nil
}

// OpeningRow is a row of an uploaded sheet as checked.
type OpeningRow struct {
	Row      int              `json:"row"`
	Account  string           `json:"account"`
	Name     string           `json:"name"`
	Debit    money.Cents      `json:"debit"`
	Credit   money.Cents      `json:"credit"`
	Problems []apperr.Problem `json:"problems"`
}

// OpeningResult is what an upload found (and did, with commit).
type OpeningResult struct {
	Rows      []OpeningRow `json:"rows"`
	Debit     money.Cents  `json:"debit"`
	Credit    money.Cents  `json:"credit"`
	Problems  []string     `json:"problems"`
	Committed bool         `json:"committed"`
	JournalID *string      `json:"journalId"`
}

// UploadOpening checks a sheet of opening balances row by row; with commit and no problem, it saves the opening journal
// (submitted, waiting for approval). All or nothing.
func (s *Service) UploadOpening(ctx context.Context, bookKey string, file []byte, commit bool) (OpeningResult, error) {
	u, err := access.Require(ctx, "acct.openingBalance", "upload")
	if err != nil {
		return OpeningResult{}, err
	}
	ctx = pm.WithMemo(ctx)
	b, err := s.book(ctx, u, bookKey)
	if err != nil {
		return OpeningResult{}, err
	}
	f, err := excelize.OpenReader(bytes.NewReader(file))
	if err != nil {
		return OpeningResult{}, apperr.Validation([]apperr.Problem{{Field: "file", Message: "File bukan Excel (.xlsx) yang dapat dibaca."}})
	}
	defer f.Close()
	sheet := f.GetSheetName(0)
	rows, err := f.GetRows(sheet)
	if err != nil || len(rows) < 2 {
		return OpeningResult{}, apperr.Validation([]apperr.Problem{{Field: "file", Message: "Sheet pertama kosong; isi mulai baris 2."}})
	}
	idx := map[string]int{}
	for i, h := range rows[0] {
		hn := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(h), "*")))
		for _, c := range openingCols {
			if hn == strings.ToLower(strings.TrimSuffix(c.Header, "*")) {
				idx[c.Key] = i
			}
		}
	}
	if _, ok := idx["account"]; !ok {
		return OpeningResult{}, apperr.Validation([]apperr.Problem{{Field: "file", Message: "Kolom No. Akun tidak ditemukan di baris 1; pakai template."}})
	}
	cell := func(r []string, key string) string {
		i, ok := idx[key]
		if !ok || i >= len(r) {
			return ""
		}
		return strings.TrimSpace(r[i])
	}
	var res OpeningResult
	var inputs []LineInput
	var rowNo []int
	for i, r := range rows[1:] {
		if strings.Join(r, "") == "" {
			continue
		}
		if len(inputs) >= 5000 {
			return OpeningResult{}, apperr.Validation([]apperr.Problem{{Field: "file", Message: "Paling banyak 5.000 baris per unggahan."}})
		}
		dims := map[string]string{}
		var dimProb string
		for _, part := range strings.Split(cell(r, "dims"), ";") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			k, v, ok := strings.Cut(part, "=")
			if !ok || strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
				dimProb = fmt.Sprintf("Dimensi \"%s\" tidak terbaca; tulis SINGKATAN=kode.", part)
				continue
			}
			dims[strings.ToUpper(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
		in := LineInput{Account: cell(r, "account"), Debit: plain(cell(r, "debit")), Credit: plain(cell(r, "credit")), Currency: cell(r, "currency"),
			Rate: plain(cell(r, "rate")), Dims: dims, Partner: cell(r, "partner"), Description: cell(r, "description")}
		row := OpeningRow{Row: i + 2, Account: in.Account, Problems: []apperr.Problem{}}
		if dimProb != "" {
			row.Problems = append(row.Problems, apperr.Problem{Field: "dims", Message: dimProb})
		}
		res.Rows = append(res.Rows, row)
		inputs = append(inputs, in)
		rowNo = append(rowNo, len(res.Rows)-1)
	}
	if len(inputs) == 0 {
		return OpeningResult{}, apperr.Validation([]apperr.Problem{{Field: "file", Message: "Tidak ada baris saldo; isi mulai baris 2."}})
	}
	eve := b.start().AddDate(0, 0, -1)
	built, total, probs, err := s.buildLines(ctx, u.TenantID, b, eve, inputs, lineRules{allowControl: true})
	if err != nil {
		return OpeningResult{}, err
	}
	for _, p := range probs {
		var li int
		var field string
		if n, _ := fmt.Sscanf(p.Field, "lines.%d.%s", &li, &field); n == 2 && li < len(rowNo) {
			r := &res.Rows[rowNo[li]]
			r.Problems = append(r.Problems, apperr.Problem{Field: field, Message: p.Message})
		} else {
			res.Problems = append(res.Problems, p.Message)
		}
	}
	for i, x := range built {
		r := &res.Rows[rowNo[i]]
		r.Debit, r.Credit, r.Name = x.debit, x.credit, x.acct.Name
		res.Debit += x.debit
		res.Credit += x.credit
	}
	bad := len(res.Problems) > 0
	for _, r := range res.Rows {
		bad = bad || len(r.Problems) > 0
	}
	if !commit || bad {
		return res, nil
	}
	err = s.DB.InTx(ctx, func(ctx context.Context) error {
		p0, err := s.special(ctx, b, FiscalYear(b.start(), b.FiscalYearStartMonth), 0, s.softDays(ctx, u.TenantID))
		if err != nil {
			return err
		}
		if p0.GL != Open {
			return apperr.Conflict("PERIOD_CLOSED", "Periode saldo awal sudah ditutup (bersama periode pertama); buka ulang periode pertama bila saldo awal perlu dikoreksi.")
		}
		var id string
		if err := s.DB.Q(ctx).QueryRow(ctx, `INSERT INTO acct.journal (book_id, period_id, kind, status, accounting_date, document_date, description, total,
			created_by, submitted_at, submitted_by) VALUES ($1, $2, 'opening', 'submitted', $3::date, $3::date, $4, $5::numeric / 100, $6, now(), $6) RETURNING id`,
			b.ID, p0.ID, eve.Format(day), fmt.Sprintf("Saldo awal %s per %s", b.Abbreviation, eve.Format(day)), int64(total), u.ID).Scan(&id); err != nil {
			return err
		}
		if err := s.storeLines(ctx, id, built); err != nil {
			return err
		}
		res.Committed, res.JournalID = true, &id
		return s.audit(ctx, u, "opening.uploaded", "opening", id, b.ID, fmt.Sprintf("Saldo awal %s diunggah: %d baris, %s %s", b.Abbreviation, len(built), total, b.Currency), nil)
	})
	return res, err
}

// plain drops thousands separators an Excel cell may carry ("15,000,000.00" → "15000000.00").
func plain(s string) string {
	if strings.Count(s, ",") > 0 && strings.Contains(s, ".") {
		return strings.ReplaceAll(s, ",", "")
	}
	if strings.Count(s, ",") > 1 {
		return strings.ReplaceAll(s, ",", "")
	}
	return s
}
