package ledger

import (
	"bytes"
	"fmt"
	"net/http"

	"github.com/xuri/excelize/v2"
)

// sheet is a report as rows for an Excel download.
type sheet struct {
	name   string
	title  string
	header []string
	rows   [][]any
}

func writeXLSX(w http.ResponseWriter, s sheet) error {
	f := excelize.NewFile()
	defer f.Close()
	f.SetSheetName("Sheet1", s.name)
	_ = f.SetCellValue(s.name, "A1", s.title)
	bold, _ := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}})
	_ = f.SetCellStyle(s.name, "A1", "A1", bold)
	_ = f.SetSheetRow(s.name, "A3", &s.header)
	_ = f.SetRowStyle(s.name, 3, 3, bold)
	for i, r := range s.rows {
		cell, _ := excelize.CoordinatesToCellName(1, i+4)
		row := r
		_ = f.SetSheetRow(s.name, cell, &row)
	}
	for i := range s.header {
		col, _ := excelize.ColumnNumberToName(i + 1)
		_ = f.SetColWidth(s.name, col, col, 18)
	}
	var buf bytes.Buffer
	if err := f.Write(&buf); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.xlsx"`, s.name))
	_, err := w.Write(buf.Bytes())
	return err
}

// num is an amount for a spreadsheet cell (a number, two decimals).
func num(c interface{ String() string }) float64 {
	var f float64
	fmt.Sscanf(c.String(), "%f", &f)
	return f
}

func (s *Service) trialBalanceXLSX(x TrialBalance) sheet {
	out := sheet{name: "neraca-saldo-" + x.Book, title: fmt.Sprintf("Neraca Saldo %s, %s s.d. %s (%s)", x.BookName, x.From, x.To, x.Currency),
		header: []string{"No. Akun", "Nama Akun", "Tipe", "Saldo Awal", "Debit", "Kredit", "Saldo Akhir"}}
	for _, r := range x.Rows {
		out.rows = append(out.rows, []any{r.AccountNo, r.AccountName, r.TypeLabel, num(r.Opening), num(r.Debit), num(r.Credit), num(r.Closing)})
	}
	out.rows = append(out.rows, []any{"", "Total", "", num(x.Opening), num(x.Debit), num(x.Credit), num(x.Closing)})
	return out
}

func (s *Service) ledgerXLSX(x Ledger) sheet {
	out := sheet{name: "buku-besar-" + x.AccountNo, title: fmt.Sprintf("Buku Besar %s %s, %s s.d. %s (%s)", x.AccountNo, x.AccountName, x.From, x.To, x.Currency),
		header: []string{"Tanggal", "No. Jurnal", "Keterangan", "Dokumen", "Debit", "Kredit", "Saldo"}}
	out.rows = append(out.rows, []any{x.From, "", "Saldo awal", "", "", "", num(x.Opening)})
	for _, e := range x.Entries {
		doc := ""
		if e.SourceDocNo != nil {
			doc = *e.SourceDocNo
		}
		out.rows = append(out.rows, []any{e.Date, e.Number, e.Description, doc, num(e.Debit), num(e.Credit), num(e.Balance)})
	}
	out.rows = append(out.rows, []any{x.To, "", "Saldo akhir", "", num(x.Debit), num(x.Credit), num(x.Closing)})
	return out
}

func (s *Service) statementXLSX(x Statement) sheet {
	title := map[string]string{"balance_sheet": "Neraca", "profit_loss": "Laba Rugi"}[x.Kind]
	period := "per " + x.To
	if x.From != "" {
		period = x.From + " s.d. " + x.To
	}
	out := sheet{name: x.Kind + "-" + x.Book, title: fmt.Sprintf("%s %s, %s (%s)", title, x.BookName, period, x.Currency), header: []string{"No. Akun", "Pos", "Jumlah"}}
	for _, sec := range x.Sections {
		out.rows = append(out.rows, []any{"", sec.Label, ""})
		for _, l := range sec.Lines {
			out.rows = append(out.rows, []any{l.AccountNo, l.Name, num(l.Amount)})
		}
		out.rows = append(out.rows, []any{"", "Total " + sec.Label, num(sec.Total)})
	}
	for k, v := range x.Totals {
		out.rows = append(out.rows, []any{"", k, num(v)})
	}
	return out
}
