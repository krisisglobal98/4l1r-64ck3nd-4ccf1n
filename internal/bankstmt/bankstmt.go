// Package bankstmt reads a bank statement file (CSV, Excel xlsx or MT940) with a Profil Mutasi Bank: where the table
// starts, which column holds each field, the date and number formats and the rows to skip. No code per bank.
package bankstmt

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/xuri/excelize/v2"

	"alir.local/acct-service/internal/money"
)

// Profile is how a bank's file is read (the fields of Portal Master's Profil Mutasi Bank).
type Profile struct {
	Format                                                       string // csv | xlsx | mt940
	CSVDelimiter                                                 string
	HeaderMarker                                                 string
	ColDate, ColDescription, ColReference, ColDebit, ColCredit   string
	ColAmount, ColDirection, DebitMarker, ColBalance, DateFormat string // DateFormat: patterns separated by ;
	ThousandSeparator, DecimalSeparator, IgnorePrefixes          string
}

// Row is a statement row: money out (Debit) or in (Credit) of the account.
type Row struct {
	Line        int          `json:"line"` // row of the file (1-based)
	Date        string       `json:"date"` // YYYY-MM-DD
	Description string       `json:"description"`
	Reference   string       `json:"reference"`
	Debit       money.Cents  `json:"debit"`
	Credit      money.Cents  `json:"credit"`
	Balance     *money.Cents `json:"balance"`
}

// Problem is a row that could not be read.
type Problem struct {
	Line    int    `json:"line"`
	Message string `json:"message"`
}

// Statement is what a file holds.
type Statement struct {
	Rows     []Row        `json:"rows"`
	Problems []Problem    `json:"problems"`
	Warnings []string     `json:"warnings"`
	Opening  *money.Cents `json:"opening"`
	Closing  *money.Cents `json:"closing"`
	Account  string       `json:"account"` // MT940 :25:
}

// ErrFormat: the file is not what the profile describes.
var ErrFormat = errors.New("format")

// Read reads a file with a profile.
func Read(p Profile, data []byte) (Statement, error) {
	switch p.Format {
	case "mt940":
		return readMT940(p, data)
	case "csv":
		rows, err := csvRows(p, data)
		if err != nil {
			return Statement{}, err
		}
		return readTable(p, rows)
	case "xlsx":
		rows, err := xlsxRows(data)
		if err != nil {
			return Statement{}, err
		}
		return readTable(p, rows)
	}
	return Statement{}, fmt.Errorf("%w: format %q", ErrFormat, p.Format)
}

func csvRows(p Profile, data []byte) ([][]string, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	delim := p.CSVDelimiter
	if delim == "" {
		// guess from the line holding the header marker (else the first line): the separator seen most
		head := string(data)
		if i := strings.Index(strings.ToUpper(head), strings.ToUpper(p.HeaderMarker)); p.HeaderMarker != "" && i >= 0 {
			head = head[strings.LastIndex(head[:i], "\n")+1:]
		}
		if j := strings.IndexByte(head, '\n'); j >= 0 {
			head = head[:j]
		}
		best := 0
		for _, c := range []string{";", ",", "\t", "|"} {
			if n := strings.Count(head, c); n > best {
				best, delim = n, c
			}
		}
		if delim == "" {
			delim = ","
		}
	}
	r := csv.NewReader(bytes.NewReader(data))
	r.Comma = []rune(delim)[0]
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	r.TrimLeadingSpace = true
	rows, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("%w: CSV tidak terbaca (%v)", ErrFormat, err)
	}
	return rows, nil
}

func xlsxRows(data []byte) ([][]string, error) {
	f, err := excelize.OpenReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: bukan file Excel (.xlsx)", ErrFormat)
	}
	defer f.Close()
	sheets := f.GetSheetList()
	if len(sheets) == 0 {
		return nil, fmt.Errorf("%w: file Excel tanpa sheet", ErrFormat)
	}
	return f.GetRows(sheets[0], excelize.Options{RawCellValue: false})
}

func norm(s string) string { return strings.Join(strings.Fields(strings.ToUpper(s)), " ") }

func readTable(p Profile, rows [][]string) (Statement, error) {
	var st Statement
	marker := norm(p.HeaderMarker)
	head := -1
	for i, r := range rows {
		for _, c := range r {
			if norm(c) == marker {
				head = i
				break
			}
		}
		if head >= 0 {
			break
		}
	}
	if head < 0 {
		return st, fmt.Errorf("%w: baris judul dengan kolom %q tidak ditemukan; periksa Profil Mutasi Bank", ErrFormat, p.HeaderMarker)
	}
	col := map[string]int{}
	for j, c := range rows[head] {
		if _, ok := col[norm(c)]; !ok {
			col[norm(c)] = j
		}
	}
	idx := func(name string, required bool) (int, error) {
		if strings.TrimSpace(name) == "" {
			return -1, nil
		}
		j, ok := col[norm(name)]
		if !ok && required {
			return -1, fmt.Errorf("%w: kolom %q tidak ada di baris judul", ErrFormat, name)
		}
		if !ok {
			return -1, nil
		}
		return j, nil
	}
	var err error
	var cDate, cDesc, cRef, cDebit, cCredit, cAmount, cDir, cBal int
	if cDate, err = idx(p.ColDate, true); err != nil {
		return st, err
	}
	if cDesc, err = idx(p.ColDescription, true); err != nil {
		return st, err
	}
	if cRef, err = idx(p.ColReference, false); err != nil {
		return st, err
	}
	if cDebit, err = idx(p.ColDebit, p.ColAmount == ""); err != nil {
		return st, err
	}
	if cCredit, err = idx(p.ColCredit, p.ColAmount == ""); err != nil {
		return st, err
	}
	if cAmount, err = idx(p.ColAmount, p.ColDebit == ""); err != nil {
		return st, err
	}
	if cDir, err = idx(p.ColDirection, p.ColDirection != ""); err != nil {
		return st, err
	}
	if cBal, err = idx(p.ColBalance, false); err != nil {
		return st, err
	}
	cell := func(r []string, j int) string {
		if j < 0 || j >= len(r) {
			return ""
		}
		return strings.TrimSpace(r[j])
	}
	var ignore []string
	for _, x := range strings.Split(p.IgnorePrefixes, ";") {
		if x = norm(x); x != "" {
			ignore = append(ignore, x)
		}
	}
	layouts := Layouts(p.DateFormat)
	for i := head + 1; i < len(rows); i++ {
		r := rows[i]
		line := i + 1
		empty := true
		for _, c := range r {
			if strings.TrimSpace(c) != "" {
				empty = false
				break
			}
		}
		if empty {
			continue
		}
		desc := cell(r, cDesc)
		nd := norm(desc)
		skip := false
		for _, x := range ignore {
			if strings.HasPrefix(nd, x) || (cell(r, cDate) == "" && strings.HasPrefix(norm(strings.Join(r, " ")), x)) {
				skip = true
				// a "saldo awal / akhir" row gives the balances
				if bal, err := Amount(cell(r, cBal), p.ThousandSeparator, p.DecimalSeparator); err == nil && cell(r, cBal) != "" {
					b := bal
					switch {
					case strings.Contains(x, "AWAL") || strings.Contains(x, "OPENING"):
						st.Opening = &b
					case strings.Contains(x, "AKHIR") || strings.Contains(x, "CLOSING"):
						st.Closing = &b
					}
				}
				break
			}
		}
		if skip {
			continue
		}
		raw := cell(r, cDate)
		d, err := ParseDate(raw, layouts)
		if err != nil {
			st.Problems = append(st.Problems, Problem{line, fmt.Sprintf("Tanggal %q tidak sesuai format %s.", raw, p.DateFormat)})
			continue
		}
		row := Row{Line: line, Date: d.Format("2006-01-02"), Description: desc, Reference: cell(r, cRef)}
		if len(row.Description) > 500 {
			row.Description = row.Description[:500]
		}
		if len(row.Reference) > 100 {
			row.Reference = row.Reference[:100]
		}
		bad := false
		if cAmount >= 0 {
			a, err := Amount(cell(r, cAmount), p.ThousandSeparator, p.DecimalSeparator)
			if err != nil {
				st.Problems = append(st.Problems, Problem{line, fmt.Sprintf("Nilai %q bukan angka.", cell(r, cAmount))})
				continue
			}
			if cDir >= 0 {
				if a < 0 {
					a = -a
				}
				if norm(cell(r, cDir)) == norm(p.DebitMarker) {
					row.Debit = a
				} else {
					row.Credit = a
				}
			} else if a < 0 {
				row.Debit = -a
			} else {
				row.Credit = a
			}
		} else {
			dv, err1 := Amount(cell(r, cDebit), p.ThousandSeparator, p.DecimalSeparator)
			cv, err2 := Amount(cell(r, cCredit), p.ThousandSeparator, p.DecimalSeparator)
			if err1 != nil || err2 != nil {
				st.Problems = append(st.Problems, Problem{line, fmt.Sprintf("Debit %q atau kredit %q bukan angka.", cell(r, cDebit), cell(r, cCredit))})
				continue
			}
			if dv < 0 { // some banks write money out as a negative debit
				dv = -dv
			}
			if cv < 0 { // or as a negative credit
				dv, cv = dv-cv, 0
			}
			row.Debit, row.Credit = dv, cv
			bad = dv > 0 && cv > 0
		}
		if bad {
			st.Problems = append(st.Problems, Problem{line, "Satu baris berisi debit dan kredit sekaligus."})
			continue
		}
		if row.Debit == 0 && row.Credit == 0 {
			continue // an information row
		}
		if s := cell(r, cBal); s != "" {
			b, err := Amount(s, p.ThousandSeparator, p.DecimalSeparator)
			if err != nil {
				st.Problems = append(st.Problems, Problem{line, fmt.Sprintf("Saldo %q bukan angka.", s)})
				continue
			}
			row.Balance = &b
		}
		st.Rows = append(st.Rows, row)
	}
	finish(&st)
	return st, nil
}

// finish fills the opening and closing balances from the rows' balances and checks the running balance.
func finish(st *Statement) {
	if len(st.Rows) == 0 {
		return
	}
	first, last := st.Rows[0], st.Rows[len(st.Rows)-1]
	if st.Opening == nil && first.Balance != nil {
		o := *first.Balance - first.Credit + first.Debit
		st.Opening = &o
	}
	if st.Closing == nil && last.Balance != nil {
		c := *last.Balance
		st.Closing = &c
	}
	run := st.Opening
	breaks := 0
	for _, r := range st.Rows {
		if run == nil {
			if r.Balance != nil {
				b := *r.Balance
				run = &b
			}
			continue
		}
		next := *run + r.Credit - r.Debit
		if r.Balance != nil && *r.Balance != next {
			breaks++
			b := *r.Balance
			run = &b
			continue
		}
		run = &next
	}
	if breaks > 0 {
		st.Warnings = append(st.Warnings, fmt.Sprintf("%d baris saldonya tidak sama dengan saldo sebelumnya + kredit − debit; urutan baris atau isi file mungkin tidak lengkap.", breaks))
	}
	if st.Opening != nil && st.Closing != nil {
		var in, out money.Cents
		for _, r := range st.Rows {
			in += r.Credit
			out += r.Debit
		}
		if *st.Opening+in-out != *st.Closing {
			st.Warnings = append(st.Warnings, fmt.Sprintf("Saldo awal %s + kredit %s − debit %s ≠ saldo akhir %s.", *st.Opening, in, out, *st.Closing))
		}
	}
}

// Layouts turns profile patterns ("dd/MM/yy HH:mm:ss; dd/MM/yyyy") into Go layouts.
func Layouts(patterns string) []string {
	var out []string
	rep := strings.NewReplacer("yyyy", "2006", "yy", "06", "MMM", "Jan", "MM", "01", "dd", "02", "HH", "15", "mm", "04", "ss", "05")
	for _, p := range strings.Split(patterns, ";") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, rep.Replace(p))
		}
	}
	return out
}

// ParseDate reads a date with the layouts; an Excel serial date (e.g. 46005) is read too.
func ParseDate(s string, layouts []string) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, l := range layouts {
		if t, err := time.Parse(l, s); err == nil {
			return t, nil
		}
		// a date written with a time the pattern lacks ("05/12/2026 08:15:00" for dd/MM/yyyy)
		if len(s) > len(l) {
			if t, err := time.Parse(l, strings.TrimSpace(s[:len(l)])); err == nil {
				return t, nil
			}
		}
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && f > 20000 && f < 80000 {
		return time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC).AddDate(0, 0, int(math.Floor(f))), nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t, nil
	}
	return time.Time{}, errors.New("date")
}

var amountClean = regexp.MustCompile(`[^0-9.\-]`)

// Amount reads a number written with the profile's separators; empty is 0; (1.000) and 1.000- are negative; a
// trailing DB/CR marks the side (DB negative).
func Amount(s, thousand, decimal string) (money.Cents, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "-" {
		return 0, nil
	}
	neg := false
	u := strings.ToUpper(s)
	switch {
	case strings.HasSuffix(u, "DB") || strings.HasSuffix(u, " D"):
		neg, s = true, strings.TrimSpace(s[:len(s)-2])
	case strings.HasSuffix(u, "CR") || strings.HasSuffix(u, " C"):
		s = strings.TrimSpace(s[:len(s)-2])
	}
	if strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") {
		neg, s = true, s[1:len(s)-1]
	}
	if strings.HasSuffix(s, "-") {
		neg, s = true, strings.TrimSuffix(s, "-")
	}
	if thousand != "" {
		s = strings.ReplaceAll(s, thousand, "")
	}
	s = strings.ReplaceAll(s, " ", "")
	if decimal == "," {
		s = strings.ReplaceAll(s, ",", ".")
	}
	if strings.HasPrefix(s, "-") {
		neg, s = !neg, s[1:]
	}
	s = strings.TrimSuffix(amountClean.ReplaceAllString(s, ""), ".") // MT940 writes 6500, for 6500.00
	if strings.Count(s, ".") > 1 {
		return 0, errors.New("amount")
	}
	// at most two decimals: Excel may write 1250000.5 or 1250000.499999
	if i := strings.IndexByte(s, '.'); i >= 0 && len(s)-i-1 > 2 {
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0, err
		}
		s = strconv.FormatFloat(math.Round(f*100)/100, 'f', 2, 64)
	}
	c, err := money.Parse(s)
	if err != nil {
		return 0, err
	}
	if neg {
		c = -c
	}
	return c, nil
}

/* ---------------- MT940 ---------------- */

var (
	mt61  = regexp.MustCompile(`^(\d{6})(\d{4})?(R?[CD])([A-Z])?(\d+(?:,\d{0,2})?)(.*)$`)
	mtBal = regexp.MustCompile(`^([CD])(\d{6})([A-Z]{3})(\d+(?:,\d{0,2})?)`)
)

func readMT940(p Profile, data []byte) (Statement, error) {
	var st Statement
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	var cur *Row
	var tag, val string
	lineNo, tagLine := 0, 0
	flush := func() {
		if tag == "" {
			return
		}
		v := strings.TrimSpace(val)
		switch tag {
		case "25":
			st.Account = v
		case "60F", "60M":
			if m := mtBal.FindStringSubmatch(v); m != nil {
				c, _ := Amount(m[4], "", ",")
				if m[1] == "D" {
					c = -c
				}
				if st.Opening == nil {
					st.Opening = &c
				}
			}
		case "62F", "62M":
			if m := mtBal.FindStringSubmatch(v); m != nil {
				c, _ := Amount(m[4], "", ",")
				if m[1] == "D" {
					c = -c
				}
				st.Closing = &c
			}
		case "61":
			first := strings.SplitN(v, "\n", 2)
			m := mt61.FindStringSubmatch(first[0])
			if m == nil {
				st.Problems = append(st.Problems, Problem{tagLine, fmt.Sprintf("Baris :61: %q tidak terbaca.", first[0])})
				cur = nil
				break
			}
			d, err := time.Parse("060102", m[1])
			if err != nil {
				st.Problems = append(st.Problems, Problem{tagLine, "Tanggal :61: tidak terbaca."})
				cur = nil
				break
			}
			a, _ := Amount(m[5], "", ",")
			row := Row{Line: tagLine, Date: d.Format("2006-01-02")}
			if m[3] == "D" || m[3] == "RC" {
				row.Debit = a
			} else {
				row.Credit = a
			}
			rest := m[6]
			if len(rest) >= 4 && (rest[0] == 'N' || rest[0] == 'F' || rest[0] == 'S') {
				rest = rest[4:] // transaction type code (NTRF, NMSC, FCHG, S…)
			}
			ref := rest
			if i := strings.Index(rest, "//"); i >= 0 {
				ref = rest[i+2:]
				if r0 := strings.TrimSpace(rest[:i]); r0 != "" && r0 != "NONREF" {
					ref = r0
				}
			}
			row.Reference = strings.TrimSpace(ref)
			if len(first) > 1 {
				row.Description = strings.TrimSpace(first[1])
			}
			st.Rows = append(st.Rows, row)
			cur = &st.Rows[len(st.Rows)-1]
		case "86":
			if cur != nil {
				d := strings.TrimSpace(strings.Join(strings.Fields(strings.ReplaceAll(v, "\n", " ")), " "))
				if cur.Description != "" {
					d = cur.Description + " " + d
				}
				if len(d) > 500 {
					d = d[:500]
				}
				cur.Description = d
			}
		}
		tag, val = "", ""
	}
	for _, l := range strings.Split(text, "\n") {
		lineNo++
		if strings.HasPrefix(l, ":") {
			if i := strings.Index(l[1:], ":"); i > 0 {
				flush()
				tag, val, tagLine = l[1:i+1], l[i+2:], lineNo
				continue
			}
		}
		if tag != "" && !strings.HasPrefix(l, "-}") && strings.TrimSpace(l) != "-" {
			val += "\n" + l
		}
	}
	flush()
	if len(st.Rows) == 0 && st.Opening == nil {
		return st, fmt.Errorf("%w: bukan file MT940 (tag :60F:/:61: tidak ditemukan)", ErrFormat)
	}
	for i := range st.Rows {
		if st.Rows[i].Description == "" {
			st.Rows[i].Description = st.Rows[i].Reference
		}
	}
	finish(&st)
	return st, nil
}
