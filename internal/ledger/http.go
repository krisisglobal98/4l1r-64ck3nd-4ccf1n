package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"alir.local/acct-service/internal/platform/access"
	"alir.local/acct-service/internal/platform/apperr"
	"alir.local/acct-service/internal/platform/httpx"
)

const maxBody = 4 << 20

// decode reads a JSON body into v (at most 4 MiB; numbers given as numbers are read as their text).
func decode(r *http.Request, v any) error {
	if ct := r.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(ct, "application/json") {
		return apperr.BadRequest("Isi permintaan harus JSON.")
	}
	raw, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, maxBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return &apperr.Error{Status: http.StatusRequestEntityTooLarge, Code: "TOO_LARGE", Message: "Isi permintaan terlalu besar (maksimal 4 MiB)."}
		}
		return apperr.BadRequest("Isi permintaan tidak terbaca.")
	}
	if err := json.Unmarshal(numbersAsText(raw), v); err != nil {
		return apperr.BadRequest("Isi permintaan bukan JSON yang sah.")
	}
	return nil
}

// numbersAsText turns the amount fields a form may send as numbers ("debit": 1500) into strings, so amounts are read
// exactly as decimals (never through float64).
func numbersAsText(raw []byte) []byte {
	var x any
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if dec.Decode(&x) != nil {
		return raw
	}
	var walk func(v any) any
	walk = func(v any) any {
		switch t := v.(type) {
		case map[string]any:
			for k, e := range t {
				if n, ok := e.(json.Number); ok && amountKey[k] {
					t[k] = n.String()
				} else {
					t[k] = walk(e)
				}
			}
		case []any:
			for i := range t {
				t[i] = walk(t[i])
			}
		}
		return v
	}
	out, err := json.Marshal(walk(x))
	if err != nil {
		return raw
	}
	return out
}

var amountKey = map[string]bool{"debit": true, "credit": true, "amount": true, "rate": true}

func q(r *http.Request, k string) string { return strings.TrimSpace(r.URL.Query().Get(k)) }

func qint(r *http.Request, k string) int {
	n, _ := strconv.Atoi(q(r, k))
	return n
}

// dimsOf reads dimension filters dim.<ALIAS>=<value code> from the query.
func dimsOf(r *http.Request) map[string]string {
	out := map[string]string{}
	for k, v := range r.URL.Query() {
		if strings.HasPrefix(k, "dim.") && len(v) > 0 && strings.TrimSpace(v[0]) != "" {
			out[strings.ToUpper(strings.TrimPrefix(k, "dim."))] = strings.TrimSpace(v[0])
		}
	}
	return out
}

func reportQuery(r *http.Request) ReportQuery {
	return ReportQuery{Book: q(r, "book"), From: q(r, "from"), To: q(r, "to"), Account: q(r, "account"), Dims: dimsOf(r)}
}

// Routes registers the ledger's API.
func Routes(mux *http.ServeMux, s *Service, sr SummaryReader) {
	h := func(pattern string, fn func(w http.ResponseWriter, r *http.Request) error) {
		mux.Handle(pattern, httpx.Handler(fn))
	}

	// Books
	h("GET /acct/books", func(w http.ResponseWriter, r *http.Request) error {
		list, err := s.Books(r.Context())
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, list)
	})
	h("POST /acct/books", func(w http.ResponseWriter, r *http.Request) error {
		var in struct {
			LegalEntityCode string `json:"legalEntityCode"`
		}
		if err := decode(r, &in); err != nil {
			return err
		}
		b, err := s.OpenBook(r.Context(), in.LegalEntityCode)
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusCreated, b)
	})

	// Periods
	h("GET /acct/periods", func(w http.ResponseWriter, r *http.Request) error {
		list, err := s.Periods(r.Context(), q(r, "book"), qint(r, "year"))
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, list)
	})
	h("GET /acct/periods/{id}/checklist", func(w http.ResponseWriter, r *http.Request) error {
		list, err := s.Checklist(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, list)
	})
	h("POST /acct/periods/{id}/{area}/{action}", func(w http.ResponseWriter, r *http.Request) error {
		var in struct {
			Reason string `json:"reason"`
		}
		if r.ContentLength != 0 {
			if err := decode(r, &in); err != nil {
				return err
			}
		}
		p, err := s.PeriodAction(r.Context(), r.PathValue("id"), r.PathValue("area"), r.PathValue("action"), in.Reason)
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, p)
	})

	// Journals
	h("GET /acct/journals", func(w http.ResponseWriter, r *http.Request) error {
		page, err := s.Journals(r.Context(), JournalFilter{Book: q(r, "book"), Status: q(r, "status"), Kind: q(r, "kind"), Q: q(r, "q"), From: q(r, "from"),
			To: q(r, "to"), Source: q(r, "source"), Account: q(r, "account"), CashKind: q(r, "cashKind"), CashAccount: q(r, "cashAccount"),
			Page: qint(r, "page"), Size: qint(r, "size")})
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, page)
	})
	h("POST /acct/journals", func(w http.ResponseWriter, r *http.Request) error {
		var in JournalInput
		if err := decode(r, &in); err != nil {
			return err
		}
		j, err := s.CreateJournal(r.Context(), in)
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusCreated, j)
	})
	// Kas & Bank: a cash document is a journal of kind cash (list, view, actions, reversal: the journal routes).
	h("POST /acct/cash", func(w http.ResponseWriter, r *http.Request) error {
		var in CashInput
		if err := decode(r, &in); err != nil {
			return err
		}
		j, err := s.CreateCash(r.Context(), in)
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusCreated, j)
	})
	h("PUT /acct/cash/{id}", func(w http.ResponseWriter, r *http.Request) error {
		var in CashInput
		if err := decode(r, &in); err != nil {
			return err
		}
		j, err := s.UpdateCash(r.Context(), r.PathValue("id"), in)
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, j)
	})
	h("GET /acct/cash/positions", func(w http.ResponseWriter, r *http.Request) error {
		list, err := s.Positions(r.Context(), q(r, "book"))
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, list)
	})

	// Mutasi Bank and Rekonsiliasi
	h("POST /acct/statements/upload", func(w http.ResponseWriter, r *http.Request) error {
		data, name, err := readUploadNamed(r)
		if err != nil {
			return err
		}
		if n := q(r, "fileName"); n != "" {
			name = n
		}
		res, err := s.ImportStatement(r.Context(), q(r, "book"), q(r, "account"), q(r, "profile"), name, data, q(r, "commit") == "true")
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, res)
	})
	h("GET /acct/statements", func(w http.ResponseWriter, r *http.Request) error {
		list, err := s.Statements(r.Context(), q(r, "account"))
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, list)
	})
	h("GET /acct/statements/{id}", func(w http.ResponseWriter, r *http.Request) error {
		x, err := s.StatementByID(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, x)
	})
	h("DELETE /acct/statements/{id}", func(w http.ResponseWriter, r *http.Request) error {
		if err := s.DeleteStatement(r.Context(), r.PathValue("id")); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	h("POST /acct/statement-lines/{id}/{action}", func(w http.ResponseWriter, r *http.Request) error {
		var in struct {
			Reason string `json:"reason"`
		}
		if r.ContentLength > 0 {
			if err := decode(r, &in); err != nil {
				return err
			}
		}
		var err error
		switch r.PathValue("action") {
		case "ignore":
			err = s.IgnoreLine(r.Context(), r.PathValue("id"), in.Reason, true)
		case "restore":
			err = s.IgnoreLine(r.Context(), r.PathValue("id"), in.Reason, false)
		default:
			return apperr.NotFound()
		}
		if err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	h("GET /acct/reconciliation", func(w http.ResponseWriter, r *http.Request) error {
		x, err := s.Reconcile(r.Context(), q(r, "book"), q(r, "account"), q(r, "period"))
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, x)
	})
	h("POST /acct/reconciliation/auto-match", func(w http.ResponseWriter, r *http.Request) error {
		u, err := access.Require(r.Context(), "acct.reconciliation", "update")
		if err != nil {
			return err
		}
		b, err := s.book(r.Context(), u, q(r, "book"))
		if err != nil {
			return err
		}
		n, err := s.AutoMatch(r.Context(), b, q(r, "account"))
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, map[string]int{"matched": n})
	})
	h("POST /acct/reconciliation/match", func(w http.ResponseWriter, r *http.Request) error {
		var in MatchInput
		if err := decode(r, &in); err != nil {
			return err
		}
		if err := s.Match(r.Context(), in); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	h("DELETE /acct/reconciliation/match/{id}", func(w http.ResponseWriter, r *http.Request) error {
		if err := s.Unmatch(r.Context(), r.PathValue("id")); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	h("POST /acct/reconciliation/{action}", func(w http.ResponseWriter, r *http.Request) error {
		var in struct {
			Book, Account, Period, Note string
		}
		if err := decode(r, &in); err != nil {
			return err
		}
		var reopen bool
		switch r.PathValue("action") {
		case "close":
		case "reopen":
			reopen = true
		default:
			return apperr.NotFound()
		}
		x, err := s.CloseReconciliation(r.Context(), in.Book, in.Account, in.Period, in.Note, reopen)
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, x)
	})
	h("GET /acct/journals/{id}", func(w http.ResponseWriter, r *http.Request) error {
		j, err := s.Journal(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, j)
	})
	h("PUT /acct/journals/{id}", func(w http.ResponseWriter, r *http.Request) error {
		var in JournalInput
		if err := decode(r, &in); err != nil {
			return err
		}
		j, err := s.UpdateJournal(r.Context(), r.PathValue("id"), in)
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, j)
	})
	h("DELETE /acct/journals/{id}", func(w http.ResponseWriter, r *http.Request) error {
		if err := s.DeleteJournal(r.Context(), r.PathValue("id")); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	h("POST /acct/journals/{id}/{action}", func(w http.ResponseWriter, r *http.Request) error {
		var in struct {
			Version int    `json:"version"`
			Reason  string `json:"reason"`
			Date    string `json:"date"`
		}
		if r.ContentLength != 0 {
			if err := decode(r, &in); err != nil {
				return err
			}
		}
		var j Journal
		var err error
		if r.PathValue("action") == "reverse" {
			j, err = s.Reverse(r.Context(), r.PathValue("id"), in.Date, in.Reason)
			if err == nil {
				return httpx.JSON(w, http.StatusCreated, j)
			}
		} else {
			j, err = s.JournalAction(r.Context(), r.PathValue("id"), r.PathValue("action"), in.Version, in.Reason)
		}
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, j)
	})

	// Recurring journals
	h("GET /acct/recurring", func(w http.ResponseWriter, r *http.Request) error {
		list, err := s.Recurrings(r.Context(), q(r, "book"))
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, list)
	})
	h("POST /acct/recurring", func(w http.ResponseWriter, r *http.Request) error {
		var in RecurringInput
		if err := decode(r, &in); err != nil {
			return err
		}
		x, err := s.SaveRecurring(r.Context(), "", in)
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusCreated, x)
	})
	h("PUT /acct/recurring/{id}", func(w http.ResponseWriter, r *http.Request) error {
		var in RecurringInput
		if err := decode(r, &in); err != nil {
			return err
		}
		x, err := s.SaveRecurring(r.Context(), r.PathValue("id"), in)
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, x)
	})

	h("POST /acct/recurring/run", func(w http.ResponseWriter, r *http.Request) error {
		u, err := access.Require(r.Context(), "acct.period", "update")
		if err != nil {
			return err
		}
		if err := s.RunDue(r.Context(), u.TenantID); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})

	// Opening balances
	h("GET /acct/opening-balance/template.xlsx", func(w http.ResponseWriter, r *http.Request) error {
		b, name, err := s.OpeningTemplate(r.Context(), q(r, "book"))
		if err != nil {
			return err
		}
		w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
		_, err = w.Write(b)
		return err
	})
	h("POST /acct/opening-balance/upload", func(w http.ResponseWriter, r *http.Request) error {
		data, err := readUpload(r)
		if err != nil {
			return err
		}
		res, err := s.UploadOpening(r.Context(), q(r, "book"), data, q(r, "commit") == "true")
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, res)
	})

	// Accounting events and the integration queue
	h("POST /acct/events", func(w http.ResponseWriter, r *http.Request) error {
		var in EventInput
		if err := decode(r, &in); err != nil {
			return err
		}
		res, code, err := s.Receive(r.Context(), in)
		if err != nil {
			return err
		}
		return httpx.JSON(w, code, res)
	})
	h("GET /acct/events", func(w http.ResponseWriter, r *http.Request) error {
		page, err := s.Events(r.Context(), q(r, "status"), q(r, "source"), q(r, "docId"), q(r, "q"), qint(r, "page"), qint(r, "size"))
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, page)
	})
	h("POST /acct/events/retry-all", func(w http.ResponseWriter, r *http.Request) error {
		res, err := s.RetryAll(r.Context())
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, res)
	})
	h("POST /acct/events/{id}/retry", func(w http.ResponseWriter, r *http.Request) error {
		res, err := s.Retry(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, res)
	})
	h("GET /acct/completeness", func(w http.ResponseWriter, r *http.Request) error {
		from, to := q(r, "from"), q(r, "to")
		if to == "" {
			to = Today(s.now()).Format(day)
		}
		if from == "" {
			t, _ := ParseDay(to)
			from = t.AddDate(0, 0, -6).Format(day)
		}
		rows, err := s.CheckCompleteness(r.Context(), sr, q(r, "source"), from, to)
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, rows)
	})

	// Reports
	h("GET /acct/reports/trial-balance", func(w http.ResponseWriter, r *http.Request) error {
		x, err := s.TrialBalance(r.Context(), reportQuery(r))
		if err != nil {
			return err
		}
		if q(r, "format") == "xlsx" {
			return writeXLSX(w, s.trialBalanceXLSX(x))
		}
		return httpx.JSON(w, http.StatusOK, x)
	})
	h("GET /acct/reports/ledger", func(w http.ResponseWriter, r *http.Request) error {
		x, err := s.Ledger(r.Context(), reportQuery(r))
		if err != nil {
			return err
		}
		if q(r, "format") == "xlsx" {
			return writeXLSX(w, s.ledgerXLSX(x))
		}
		return httpx.JSON(w, http.StatusOK, x)
	})
	h("GET /acct/reports/balance-sheet", func(w http.ResponseWriter, r *http.Request) error {
		x, err := s.BalanceSheet(r.Context(), reportQuery(r))
		if err != nil {
			return err
		}
		if q(r, "format") == "xlsx" {
			return writeXLSX(w, s.statementXLSX(x))
		}
		return httpx.JSON(w, http.StatusOK, x)
	})
	h("GET /acct/reports/profit-loss", func(w http.ResponseWriter, r *http.Request) error {
		x, err := s.ProfitLoss(r.Context(), reportQuery(r))
		if err != nil {
			return err
		}
		if q(r, "format") == "xlsx" {
			return writeXLSX(w, s.statementXLSX(x))
		}
		return httpx.JSON(w, http.StatusOK, x)
	})

	// Audit trail
	h("GET /acct/audit", func(w http.ResponseWriter, r *http.Request) error {
		list, err := s.Audit(r.Context(), q(r, "book"), q(r, "entity"), qint(r, "page"), qint(r, "size"))
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, list)
	})
	// Home: what waits for the caller.
	h("GET /acct/home", func(w http.ResponseWriter, r *http.Request) error {
		x, err := s.Home(r.Context())
		if err != nil {
			return err
		}
		return httpx.JSON(w, http.StatusOK, x)
	})
}

// readUploadNamed reads the uploaded file and its name (multipart only; a raw body has none).
func readUploadNamed(r *http.Request) ([]byte, string, error) {
	const max = 10 << 20
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		r.Body = http.MaxBytesReader(nil, r.Body, max+1024)
		if err := r.ParseMultipartForm(max); err != nil {
			return nil, "", apperr.BadRequest("File terlalu besar atau tidak terbaca (maksimal 10 MB).")
		}
		f, h, err := r.FormFile("file")
		if err != nil {
			return nil, "", apperr.BadRequest("Pilih file mutasi.")
		}
		defer f.Close()
		b, err := io.ReadAll(f)
		return b, h.Filename, err
	}
	b, err := readUpload(r)
	return b, "", err
}

// readUpload reads the uploaded file: a multipart field "file" or the raw body (at most 10 MiB).
func readUpload(r *http.Request) ([]byte, error) {
	const max = 10 << 20
	r.Body = http.MaxBytesReader(nil, r.Body, max+1024)
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		if err := r.ParseMultipartForm(max); err != nil {
			return nil, apperr.BadRequest("File terlalu besar atau tidak terbaca (maksimal 10 MB).")
		}
		f, _, err := r.FormFile("file")
		if err != nil {
			return nil, apperr.BadRequest("Pilih file Excel (.xlsx).")
		}
		defer f.Close()
		return io.ReadAll(f)
	}
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, apperr.BadRequest("File terlalu besar atau tidak terbaca (maksimal 10 MB).")
	}
	return b, nil
}

/* ---------------- Audit and home ---------------- */

// AuditEntry is a line of the audit trail.
type AuditEntry struct {
	At        time.Time `json:"at"`
	ActorID   string    `json:"actorId"`
	ActorName *string   `json:"actorName"`
	Action    string    `json:"action"`
	Entity    string    `json:"entity"`
	EntityID  *string   `json:"entityId"`
	Book      *string   `json:"book"`
	Summary   string    `json:"summary"`
}

type AuditPage struct {
	Items []AuditEntry `json:"items"`
	Total int          `json:"total"`
	Page  int          `json:"page"`
	Size  int          `json:"size"`
}

// Audit lists the audit trail, newest first.
func (s *Service) Audit(ctx context.Context, book, entity string, page, size int) (AuditPage, error) {
	if _, err := access.Require(ctx, "acct.audit", "read"); err != nil {
		return AuditPage{}, err
	}
	if size <= 0 || size > 200 {
		size = 50
	}
	if page <= 0 {
		page = 1
	}
	where, args := []string{"true"}, []any{}
	if book != "" {
		args = append(args, book)
		where = append(where, "(lower(b.abbreviation) = lower($1) OR lower(b.legal_entity_code) = lower($1))")
	}
	if entity != "" {
		args = append(args, entity)
		where = append(where, "a.entity = $"+strconv.Itoa(len(args)))
	}
	cond := strings.Join(where, " AND ")
	out := AuditPage{Page: page, Size: size, Items: []AuditEntry{}}
	if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT count(*) FROM acct.audit a LEFT JOIN acct.book b ON b.id = a.book_id WHERE `+cond, args...).Scan(&out.Total); err != nil {
		return out, err
	}
	rows, err := s.DB.Q(ctx).Query(ctx, `SELECT a.at, a.actor_id, ac.name, a.action, a.entity, a.entity_id, b.abbreviation, a.summary FROM acct.audit a
		LEFT JOIN acct.book b ON b.id = a.book_id LEFT JOIN acct.actor ac ON ac.user_id = a.actor_id WHERE `+cond+
		` ORDER BY a.at DESC LIMIT `+strconv.Itoa(size)+` OFFSET `+strconv.Itoa((page-1)*size), args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(&e.At, &e.ActorID, &e.ActorName, &e.Action, &e.Entity, &e.EntityID, &e.Book, &e.Summary); err != nil {
			return out, err
		}
		out.Items = append(out.Items, e)
	}
	return out, rows.Err()
}

// HomeView is what the module's home page shows the caller: their queues and the books' state.
type HomeView struct {
	Books          []Book   `json:"books"`
	ToApprove      int      `json:"toApprove"`
	ToPost         int      `json:"toPost"`
	MyDrafts       int      `json:"myDrafts"`
	MyRejected     int      `json:"myRejected"`
	Exceptions     int      `json:"exceptions"`
	CanOpenBook    bool     `json:"canOpenBook"`
	CurrentPeriods []Period `json:"currentPeriods"`
}

// Home is the module's home: queues by the caller's rights and each visible book's current period.
func (s *Service) Home(ctx context.Context) (HomeView, error) {
	u, err := anyRead(ctx)
	if err != nil {
		return HomeView{}, err
	}
	books, err := s.Books(ctx)
	if err != nil {
		return HomeView{}, err
	}
	v := HomeView{Books: books, CanOpenBook: access.Can(u, "acct.period", "update"), CurrentPeriods: []Period{}}
	ids := make([]string, len(books))
	for i, b := range books {
		ids[i] = b.ID
	}
	if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT count(*) FILTER (WHERE status = 'submitted' AND created_by <> $2 AND coalesce(submitted_by, created_by) <> $2),
		count(*) FILTER (WHERE status = 'approved' AND created_by <> $2), count(*) FILTER (WHERE status = 'draft' AND created_by = $2),
		count(*) FILTER (WHERE status = 'rejected' AND created_by = $2) FROM acct.journal WHERE book_id = ANY($1)`, ids, u.ID).
		Scan(&v.ToApprove, &v.ToPost, &v.MyDrafts, &v.MyRejected); err != nil {
		return v, err
	}
	if !access.Can(u, "acct.journal", "approve") {
		v.ToApprove = 0
	}
	if !access.Can(u, "acct.journal", "post") {
		v.ToPost = 0
	}
	if access.Can(u, "acct.exception", "read") {
		if err := s.DB.Q(ctx).QueryRow(ctx, `SELECT count(*) FROM acct.event WHERE status = 'exception'`).Scan(&v.Exceptions); err != nil {
			return v, err
		}
	}
	for _, b := range books {
		list, err := s.Periods(ctx, b.ID, 0)
		if err != nil {
			return v, err
		}
		today := Today(s.now()).Format(day)
		for _, p := range list {
			if p.No >= 1 && p.No <= 12 && p.Start <= today && today <= p.End {
				v.CurrentPeriods = append(v.CurrentPeriods, p)
			}
		}
	}
	return v, nil
}
