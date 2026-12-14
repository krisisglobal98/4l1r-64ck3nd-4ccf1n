package ledger

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"alir.local/acct-service/internal/bankstmt"
	"alir.local/acct-service/internal/money"
	"alir.local/acct-service/internal/platform/access"
	"alir.local/acct-service/internal/platform/apperr"
	"alir.local/acct-service/internal/pm"
)

// Mutasi Bank (Phase 2 stage 2C): a bank's statement file read with the account's Profil Mutasi Bank (decision P5).
// The same file is refused; rows already imported (account + date + amount + description + balance) are skipped; a
// statement whose opening balance is not the previous closing balance is warned about.

// StatementRow is a row of the preview or of a stored statement.
type StatementRow struct {
	ID          string       `json:"id,omitempty"`
	Line        int          `json:"line"`
	Date        string       `json:"date"`
	Description string       `json:"description"`
	Reference   string       `json:"reference"`
	Debit       money.Cents  `json:"debit"`
	Credit      money.Cents  `json:"credit"`
	Balance     *money.Cents `json:"balance"`
	Duplicate   bool         `json:"duplicate,omitempty"`
	Status      string       `json:"status,omitempty"` // stored: open | matched | ignored
	IgnoreNote  *string      `json:"ignoreReason,omitempty"`
	MatchID     *string      `json:"matchId,omitempty"`
}

// StatementImport is the answer of an upload: the preview, and the statement when it was saved.
type StatementImport struct {
	BankAccount string             `json:"bankAccount"`
	Profile     string             `json:"profile"`
	Assumption  bool               `json:"assumption"`
	FileName    string             `json:"fileName"`
	From        string             `json:"from"`
	To          string             `json:"to"`
	Opening     *money.Cents       `json:"opening"`
	Closing     *money.Cents       `json:"closing"`
	Rows        []StatementRow     `json:"rows"`
	New         int                `json:"new"`
	Duplicates  int                `json:"duplicates"`
	Problems    []bankstmt.Problem `json:"problems"`
	Warnings    []string           `json:"warnings"`
	Saved       bool               `json:"saved"`
	StatementID string             `json:"statementId,omitempty"`
	Matched     int                `json:"matched"`
}

func profileOf(p pm.StatementProfile) bankstmt.Profile {
	v := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	return bankstmt.Profile{Format: p.Format, CSVDelimiter: v(p.CSVDelimiter), HeaderMarker: v(p.HeaderMarker), ColDate: v(p.ColDate),
		ColDescription: v(p.ColDescription), ColReference: v(p.ColReference), ColDebit: v(p.ColDebit), ColCredit: v(p.ColCredit),
		ColAmount: v(p.ColAmount), ColDirection: v(p.ColDirection), DebitMarker: v(p.DebitMarker), ColBalance: v(p.ColBalance),
		DateFormat: v(p.DateFormats), ThousandSeparator: v(p.ThousandSeparator), DecimalSeparator: p.DecimalSeparator, IgnorePrefixes: v(p.IgnorePrefixes)}
}

// dedupKey identifies a statement row across files.
func dedupKey(r bankstmt.Row) string {
	bal := ""
	if r.Balance != nil {
		bal = r.Balance.String()
	}
	d := strings.Join(strings.Fields(strings.ToUpper(r.Description)), " ")
	if len(d) > 120 {
		d = d[:120]
	}
	return fmt.Sprintf("%s|%s|%s|%s|%s", r.Date, r.Debit, r.Credit, bal, d)
}

// ImportStatement reads a statement file for a bank account; commit saves it (then matches what it can).
func (s *Service) ImportStatement(ctx context.Context, bookKey, account, profileCode, fileName string, data []byte, commit bool) (StatementImport, error) {
	u, err := access.Require(ctx, "acct.bankStatement", "upload")
	if err != nil {
		return StatementImport{}, err
	}
	ctx = pm.WithMemo(ctx)
	b, err := s.book(ctx, u, strings.TrimSpace(bookKey))
	if err != nil {
		return StatementImport{}, err
	}
	var probs []apperr.Problem
	acc, gl, ok, err := s.cashAccount(ctx, u.TenantID, account, "account", &probs)
	if err != nil {
		return StatementImport{}, err
	}
	if !ok {
		return StatementImport{}, apperr.Validation(probs)
	}
	if acc.Kind == "cash" {
		return StatementImport{}, apperr.Validation([]apperr.Problem{{Field: "account", Message: "Kas tidak punya mutasi bank."}})
	}
	if strings.TrimSpace(profileCode) == "" && acc.StatementProfileCode != nil {
		profileCode = *acc.StatementProfileCode
	}
	if strings.TrimSpace(profileCode) == "" {
		return StatementImport{}, apperr.Validation([]apperr.Problem{{Field: "profile", Message: fmt.Sprintf("Pilih Profil Mutasi Bank, atau isi profil di rekening %s (Portal Master).", acc.Name)}})
	}
	prof, err := s.PM.StatementProfile(ctx, u.TenantID, profileCode)
	if errors.Is(err, pm.ErrNotFound) {
		return StatementImport{}, apperr.Validation([]apperr.Problem{{Field: "profile", Message: fmt.Sprintf("Profil mutasi %s tidak ditemukan.", profileCode)}})
	}
	if err != nil {
		return StatementImport{}, err
	}
	if len(data) == 0 {
		return StatementImport{}, apperr.Validation([]apperr.Problem{{Field: "file", Message: "Pilih file mutasi."}})
	}
	st, err := bankstmt.Read(profileOf(prof), data)
	if errors.Is(err, bankstmt.ErrFormat) {
		return StatementImport{}, apperr.Validation([]apperr.Problem{{Field: "file", Message: strings.TrimPrefix(err.Error(), "format: ")}})
	}
	if err != nil {
		return StatementImport{}, err
	}
	fileName = strings.TrimSpace(fileName)
	if fileName == "" {
		fileName = "mutasi"
	}
	if len(fileName) > 200 {
		fileName = fileName[:200]
	}
	res := StatementImport{BankAccount: acc.Code, Profile: prof.Code, Assumption: prof.Assumption, FileName: fileName, Opening: st.Opening, Closing: st.Closing,
		Problems: st.Problems, Warnings: st.Warnings}
	if res.Problems == nil {
		res.Problems = []bankstmt.Problem{}
	}
	if res.Warnings == nil {
		res.Warnings = []string{}
	}
	if prof.Assumption {
		res.Warnings = append(res.Warnings, fmt.Sprintf("Profil %s masih asumsi (belum diuji dengan file nyata); periksa pratinjau baris dengan mutasi aslinya.", prof.Name))
	}
	if len(st.Rows) == 0 && len(st.Problems) == 0 {
		return res, apperr.Validation([]apperr.Problem{{Field: "file", Message: "File tidak berisi baris mutasi."}})
	}
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	var id string
	err = s.DB.InTx(ctx, func(ctx context.Context) error {
		if _, err := s.DB.Q(ctx).Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('acct.statement.' || $1, 0))`, acc.Code); err != nil {
			return err
		}
		var other string
		switch err := s.DB.Q(ctx).QueryRow(ctx, `SELECT file_name || ' (' || to_char(created_at AT TIME ZONE 'Asia/Jakarta', 'DD/MM/YYYY HH24:MI') || ')'
			FROM acct.statement WHERE bank_account = $1 AND file_sha256 = $2`, acc.Code, hash).Scan(&other); {
		case err == nil:
			return apperr.Conflict("STATEMENT_DUPLICATE", fmt.Sprintf("File ini sudah diimpor: %s.", other))
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		// the same row twice in one file (two equal transfers on a day without a balance column) stays two rows
		keys := make([]string, len(st.Rows))
		inFile := map[string]int{}
		for i, r := range st.Rows {
			k := dedupKey(r)
			inFile[k]++
			if inFile[k] > 1 {
				k = fmt.Sprintf("%s|#%d", k, inFile[k])
			}
			keys[i] = k
		}
		rows, err := s.DB.Q(ctx).Query(ctx, `SELECT dedup_key FROM acct.statement_line WHERE bank_account = $1 AND dedup_key = ANY($2)`, acc.Code, keys)
		if err != nil {
			return err
		}
		seen, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		have := map[string]bool{}
		for _, k := range seen {
			have[k] = true
		}
		for i, r := range st.Rows {
			dup := have[keys[i]]
			res.Rows = append(res.Rows, StatementRow{Line: r.Line, Date: r.Date, Description: r.Description, Reference: r.Reference, Debit: r.Debit,
				Credit: r.Credit, Balance: r.Balance, Duplicate: dup})
			if dup {
				res.Duplicates++
			} else {
				res.New++
			}
			if res.From == "" || r.Date < res.From {
				res.From = r.Date
			}
			if r.Date > res.To {
				res.To = r.Date
			}
		}
		if res.Rows == nil {
			res.Rows = []StatementRow{}
		}
		if res.Opening != nil {
			var prev *string
			var prevName string
			switch err := s.DB.Q(ctx).QueryRow(ctx, `SELECT closing_balance::text, file_name FROM acct.statement WHERE bank_account = $1 AND date_to <= $2::date
				AND closing_balance IS NOT NULL ORDER BY date_to DESC, created_at DESC LIMIT 1`, acc.Code, res.From).Scan(&prev, &prevName); {
			case err == nil && prev != nil:
				if pc, perr := money.Parse(*prev); perr == nil && pc != *res.Opening {
					res.Warnings = append(res.Warnings, fmt.Sprintf("Saldo awal %s tidak sama dengan saldo akhir mutasi sebelumnya (%s, %s); mungkin ada mutasi yang belum diimpor.", *res.Opening, prevName, pc))
				}
			case err != nil && !errors.Is(err, pgx.ErrNoRows):
				return err
			}
		}
		if !commit {
			return nil
		}
		if len(res.Problems) > 0 {
			return apperr.Validation([]apperr.Problem{{Field: "file", Message: fmt.Sprintf("%d baris tidak terbaca; perbaiki file atau profilnya dulu.", len(res.Problems))}})
		}
		if res.New == 0 {
			return apperr.Conflict("STATEMENT_DUPLICATE", "Semua baris file ini sudah pernah diimpor.")
		}
		var dr, cr money.Cents
		for _, r := range res.Rows {
			if !r.Duplicate {
				dr += r.Debit
				cr += r.Credit
			}
		}
		if err := s.DB.Q(ctx).QueryRow(ctx, `INSERT INTO acct.statement (book_id, bank_account, gl_account_id, currency, profile_code, file_name, file_sha256,
			date_from, date_to, opening_balance, closing_balance, total_debit, total_credit, line_count, warnings, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8::date, $9::date, $10::numeric / 100, $11::numeric / 100, $12::numeric / 100, $13::numeric / 100, $14, $15, $16) RETURNING id`,
			b.ID, acc.Code, gl.ID, acc.CurrencyISO, prof.Code, fileName, hash, res.From, res.To, centsPtr(res.Opening), centsPtr(res.Closing),
			int64(dr), int64(cr), res.New, res.Warnings, u.ID).Scan(&id); err != nil {
			return err
		}
		for i, r := range res.Rows {
			if r.Duplicate {
				continue
			}
			if _, err := s.DB.Q(ctx).Exec(ctx, `INSERT INTO acct.statement_line (statement_id, bank_account, line_no, tx_date, description, reference, debit, credit,
				balance, dedup_key) VALUES ($1, $2, $3, $4::date, $5, $6, $7::numeric / 100, $8::numeric / 100, $9::numeric / 100, $10)`,
				id, acc.Code, r.Line, r.Date, firstNonEmpty(&r.Description, "-"), nullIf(r.Reference), int64(r.Debit), int64(r.Credit), centsPtr(r.Balance), keys[i]); err != nil {
				return err
			}
		}
		return s.audit(ctx, u, "statement.imported", "statement", id, b.ID, fmt.Sprintf("Mutasi %s %s s.d. %s diimpor: %d baris", acc.Name, res.From, res.To, res.New),
			map[string]any{"file": fileName, "duplicates": res.Duplicates, "profile": prof.Code})
	})
	if err != nil {
		return res, err
	}
	if commit {
		res.Saved, res.StatementID = true, id
		if n, err := s.AutoMatch(ctx, b, acc.Code); err == nil {
			res.Matched = n
		}
	}
	return res, nil
}

func centsPtr(c *money.Cents) any {
	if c == nil {
		return nil
	}
	return int64(*c)
}

// BankStatement is a stored statement.
type BankStatement struct {
	ID          string         `json:"id"`
	Book        string         `json:"book"`
	BankAccount string         `json:"bankAccount"`
	Currency    string         `json:"currency"`
	Profile     string         `json:"profile"`
	FileName    string         `json:"fileName"`
	From        string         `json:"from"`
	To          string         `json:"to"`
	Opening     *money.Cents   `json:"opening"`
	Closing     *money.Cents   `json:"closing"`
	TotalDebit  money.Cents    `json:"totalDebit"`
	TotalCredit money.Cents    `json:"totalCredit"`
	Lines       int            `json:"lineCount"`
	Open        int            `json:"open"`
	Matched     int            `json:"matched"`
	Ignored     int            `json:"ignored"`
	Warnings    []string       `json:"warnings"`
	CreatedAt   time.Time      `json:"createdAt"`
	CreatedBy   string         `json:"createdBy"`
	CreatedName *string        `json:"createdByName"`
	Rows        []StatementRow `json:"rows,omitempty"`
}

const statementSel = `SELECT s.id, b.abbreviation, s.bank_account, s.currency, s.profile_code, s.file_name, to_char(s.date_from, 'YYYY-MM-DD'),
	to_char(s.date_to, 'YYYY-MM-DD'), (s.opening_balance * 100)::bigint, (s.closing_balance * 100)::bigint, (s.total_debit * 100)::bigint,
	(s.total_credit * 100)::bigint, s.line_count,
	(SELECT count(*) FROM acct.statement_line l WHERE l.statement_id = s.id AND l.status = 'open'),
	(SELECT count(*) FROM acct.statement_line l WHERE l.statement_id = s.id AND l.status = 'matched'),
	(SELECT count(*) FROM acct.statement_line l WHERE l.statement_id = s.id AND l.status = 'ignored'),
	s.warnings, s.created_at, s.created_by, a.name
	FROM acct.statement s JOIN acct.book b ON b.id = s.book_id LEFT JOIN acct.actor a ON a.user_id = s.created_by`

func scanStatement(row pgx.Row) (BankStatement, error) {
	var x BankStatement
	var open, close *int64
	var dr, cr int64
	err := row.Scan(&x.ID, &x.Book, &x.BankAccount, &x.Currency, &x.Profile, &x.FileName, &x.From, &x.To, &open, &close, &dr, &cr, &x.Lines,
		&x.Open, &x.Matched, &x.Ignored, &x.Warnings, &x.CreatedAt, &x.CreatedBy, &x.CreatedName)
	if open != nil {
		c := money.Cents(*open)
		x.Opening = &c
	}
	if close != nil {
		c := money.Cents(*close)
		x.Closing = &c
	}
	x.TotalDebit, x.TotalCredit = money.Cents(dr), money.Cents(cr)
	if x.Warnings == nil {
		x.Warnings = []string{}
	}
	return x, err
}

func statementReader(ctx context.Context) (access.User, error) {
	u, err := signedIn(ctx)
	if err != nil {
		return u, err
	}
	if !access.Can(u, "acct.bankStatement", "read") && !access.Can(u, "acct.reconciliation", "read") {
		return u, apperr.Forbidden()
	}
	return u, nil
}

// Statements lists the statements of the books the caller sees (an account's, newest first).
func (s *Service) Statements(ctx context.Context, account string) ([]BankStatement, error) {
	if _, err := statementReader(ctx); err != nil {
		return nil, err
	}
	ctx = pm.WithMemo(ctx)
	books, err := s.Books(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(books))
	for i, b := range books {
		ids[i] = b.ID
	}
	rows, err := s.DB.Q(ctx).Query(ctx, statementSel+` WHERE s.book_id = ANY($1) AND ($2 = '' OR lower(s.bank_account) = lower($2))
		ORDER BY s.date_to DESC, s.created_at DESC LIMIT 500`, ids, strings.TrimSpace(account))
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (BankStatement, error) { return scanStatement(r) })
	if out == nil {
		out = []BankStatement{}
	}
	return out, err
}

// StatementByID is a statement with its rows.
func (s *Service) StatementByID(ctx context.Context, id string) (BankStatement, error) {
	u, err := statementReader(ctx)
	if err != nil {
		return BankStatement{}, err
	}
	if !uuidRe.MatchString(id) {
		return BankStatement{}, apperr.NotFound()
	}
	ctx = pm.WithMemo(ctx)
	x, err := scanStatement(s.DB.Q(ctx).QueryRow(ctx, statementSel+` WHERE s.id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return x, apperr.NotFound()
	}
	if err != nil {
		return x, err
	}
	var bookID string
	if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT book_id FROM acct.statement WHERE id = $1`, id).Scan(&bookID); err != nil {
		return x, err
	}
	if _, err := s.bookByID(ctx, u, bookID); err != nil {
		return x, apperr.NotFound()
	}
	x.Rows, err = s.statementRows(ctx, `l.statement_id = $1`, id)
	return x, err
}

func (s *Service) statementRows(ctx context.Context, where string, args ...any) ([]StatementRow, error) {
	rows, err := s.DB.Q(ctx).Query(ctx, `SELECT l.id, l.line_no, to_char(l.tx_date, 'YYYY-MM-DD'), l.description, coalesce(l.reference, ''),
		(l.debit * 100)::bigint, (l.credit * 100)::bigint, (l.balance * 100)::bigint, l.status, l.ignore_reason, l.match_id
		FROM acct.statement_line l WHERE `+where+` ORDER BY l.tx_date, l.line_no`, args...)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (StatementRow, error) {
		var x StatementRow
		var dr, cr int64
		var bal *int64
		err := r.Scan(&x.ID, &x.Line, &x.Date, &x.Description, &x.Reference, &dr, &cr, &bal, &x.Status, &x.IgnoreNote, &x.MatchID)
		x.Debit, x.Credit = money.Cents(dr), money.Cents(cr)
		if bal != nil {
			c := money.Cents(*bal)
			x.Balance = &c
		}
		return x, err
	})
	if out == nil {
		out = []StatementRow{}
	}
	return out, err
}

// DeleteStatement removes a statement none of whose rows is matched or ignored (a wrong file, a wrong profile).
func (s *Service) DeleteStatement(ctx context.Context, id string) error {
	u, err := access.Require(ctx, "acct.bankStatement", "delete")
	if err != nil {
		return err
	}
	x, err := s.StatementByID(ctx, id)
	if err != nil {
		return err
	}
	if x.Matched > 0 || x.Ignored > 0 {
		return apperr.Conflict("STATEMENT_IN_USE", "Sebagian baris mutasi ini sudah dicocokkan atau diabaikan; batalkan dulu di Rekonsiliasi.")
	}
	return s.DB.InTx(ctx, func(ctx context.Context) error {
		var bookID string
		if err := s.DB.Q(ctx).QueryRow(ctx, `DELETE FROM acct.statement WHERE id = $1 RETURNING book_id`, id).Scan(&bookID); err != nil {
			return err
		}
		return s.audit(ctx, u, "statement.deleted", "statement", id, bookID, fmt.Sprintf("Mutasi %s %s s.d. %s (%s) dihapus", x.BankAccount, x.From, x.To, x.FileName), nil)
	})
}
