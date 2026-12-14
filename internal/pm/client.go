// Package pm reads the Portal Master service: the masters the books rest on (Bagan Akun, Badan Hukum, Dimensi, Nilai
// Dimensi, Unit Organisasi, Penentuan Akun, Jenis Pajak, Rekening Bank, Kode Biaya), number patterns and System
// Parameters. It calls with this service's own token (Authentication service token "acct"), in the caller's company:
// the books follow the masters whoever posts (a module's service token, a user without Portal Master rights, background
// work). Reads of one request are kept in a memo on the context, so a journal of fifty lines reads an account once.
package pm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"alir.local/acct-service/internal/platform/apperr"
	"alir.local/acct-service/internal/svctoken"
)

// ErrNotFound is a code Portal Master does not know (or a deleted record).
var ErrNotFound = errors.New("not found in Portal Master")

type Client struct {
	Base   string
	HTTP   *http.Client
	Tokens *svctoken.Source
}

type memoKey struct{}

type memo struct {
	mu   sync.Mutex
	vals map[string][]byte
}

// WithMemo gives ctx a memo of Portal Master answers (one request, one posting run).
func WithMemo(ctx context.Context) context.Context {
	if _, ok := ctx.Value(memoKey{}).(*memo); ok {
		return ctx
	}
	return context.WithValue(ctx, memoKey{}, &memo{vals: map[string][]byte{}})
}

func unavailable() error {
	return &apperr.Error{Status: http.StatusBadGateway, Code: "PM_UNAVAILABLE", Message: "Portal Master tidak dapat dihubungi; coba lagi sebentar."}
}

// get reads path into out in company tid; a 404 is ErrNotFound.
func (c Client) get(ctx context.Context, tid, path string, out any) error {
	m, _ := ctx.Value(memoKey{}).(*memo)
	key := tid + " " + path
	if m != nil {
		m.mu.Lock()
		raw, ok := m.vals[key]
		m.mu.Unlock()
		if ok {
			if raw == nil {
				return ErrNotFound
			}
			return json.Unmarshal(raw, out)
		}
	}
	raw, status, err := c.do(ctx, tid, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		if m != nil {
			m.mu.Lock()
			m.vals[key] = nil
			m.mu.Unlock()
		}
		return ErrNotFound
	}
	if status != http.StatusOK {
		return fmt.Errorf("portal master %s: %d %s", path, status, truncate(raw))
	}
	if m != nil {
		m.mu.Lock()
		m.vals[key] = raw
		m.mu.Unlock()
	}
	return json.Unmarshal(raw, out)
}

// do calls Portal Master with the service token; a refused token is dropped and asked once more.
func (c Client) do(ctx context.Context, tid, method, path string, body any) ([]byte, int, error) {
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := c.Tokens.Token(ctx, tid)
		if err != nil {
			return nil, 0, err
		}
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.Base+path, rd)
		if err != nil {
			return nil, 0, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-Tenant-ID", tid) // default-user mode of the e2e fake reads the company from it
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := c.HTTP.Do(req)
		if err != nil {
			return nil, 0, unavailable()
		}
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 32<<20))
		res.Body.Close()
		if res.StatusCode == http.StatusUnauthorized && attempt == 0 {
			c.Tokens.Forget(tid)
			continue
		}
		return raw, res.StatusCode, nil
	}
	return nil, 0, unavailable()
}

func truncate(b []byte) string {
	if len(b) > 300 {
		return string(b[:300])
	}
	return string(b)
}

func esc(s string) string { return url.PathEscape(s) }

/* ---------------- Masters ---------------- */

type LegalEntity struct {
	ID                   string  `json:"id"`
	Code                 string  `json:"code"`
	Name                 string  `json:"name"`
	Active               bool    `json:"active"`
	Status               *string `json:"status"`
	UnitID               string  `json:"unitId"`
	UnitCode             string  `json:"unitCode"`
	Abbreviation         string  `json:"abbreviation"`
	NPWP                 *string `json:"npwp"`
	CurrencyISO          string  `json:"currencyIso"`
	FiscalYearStartMonth int     `json:"fiscalYearStartMonth"`
	ReportingStandard    string  `json:"reportingStandard"`
	BookStartDate        *string `json:"bookStartDate"`
}

func (c Client) LegalEntity(ctx context.Context, tid, code string) (LegalEntity, error) {
	var x LegalEntity
	return x, c.get(ctx, tid, "/pm/masters/legal-entities/"+esc(code), &x)
}

func (c Client) LegalEntities(ctx context.Context, tid string) ([]LegalEntity, error) {
	var x []LegalEntity
	return x, c.get(ctx, tid, "/pm/masters/legal-entities", &x)
}

// BooksOpen marks the legal entity's books as started (its start date, currency and fiscal year then stay).
func (c Client) BooksOpen(ctx context.Context, tid, code string) error {
	raw, status, err := c.do(ctx, tid, http.MethodPost, "/pm/legal-entities/"+esc(code)+"/books-open", map[string]any{})
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		var e apperr.Error
		if json.Unmarshal(raw, &e) == nil && e.Message != "" {
			e.Status = http.StatusConflict
			return &e
		}
		return fmt.Errorf("portal master books-open: %d %s", status, truncate(raw))
	}
	return nil
}

type DimensionRule struct {
	DimensionCode  string `json:"dimensionCode"`
	DimensionAlias string `json:"dimensionAlias"`
	Rule           string `json:"rule"`
}

type Account struct {
	ID               string          `json:"id"`
	Code             string          `json:"code"`
	Name             string          `json:"name"`
	Active           bool            `json:"active"`
	AccountNo        string          `json:"accountNo"`
	AccountType      string          `json:"accountType"`
	NormalBalance    string          `json:"normalBalance"`
	Header           bool            `json:"header"`
	CurrencyCode     *string         `json:"currencyCode"`
	ControlKind      string          `json:"controlKind"`
	CashFlowCategory string          `json:"cashFlowCategory"`
	Dimensions       []DimensionRule `json:"dimensions"`
	ValidFrom        *string         `json:"validFrom"`
	ValidTo          *string         `json:"validTo"`
}

// Accounts is the whole Bagan Akun of the company (reports and lookups by number).
func (c Client) Accounts(ctx context.Context, tid string) ([]Account, error) {
	var x []Account
	return x, c.get(ctx, tid, "/pm/masters/accounts", &x)
}

// Account finds an account by its code (MCA…) or its number (4-1100), in any case.
func (c Client) Account(ctx context.Context, tid, codeOrNo string) (Account, error) {
	var x Account
	err := c.get(ctx, tid, "/pm/masters/accounts/"+esc(codeOrNo), &x)
	if !errors.Is(err, ErrNotFound) {
		return x, err
	}
	list, err := c.Accounts(ctx, tid)
	if err != nil {
		return x, err
	}
	for _, a := range list {
		if strings.EqualFold(a.AccountNo, codeOrNo) {
			return a, nil
		}
	}
	return x, ErrNotFound
}

// AccountByID finds an account of the company by id.
func (c Client) AccountByID(ctx context.Context, tid, id string) (Account, error) {
	list, err := c.Accounts(ctx, tid)
	if err != nil {
		return Account{}, err
	}
	for _, a := range list {
		if a.ID == id {
			return a, nil
		}
	}
	return Account{}, ErrNotFound
}

type Dimension struct {
	ID               string   `json:"id"`
	Code             string   `json:"code"`
	Name             string   `json:"name"`
	Active           bool     `json:"active"`
	Alias            string   `json:"alias"`
	Kind             string   `json:"kind"`
	ValueSource      string   `json:"valueSource"`
	ParentID         *string  `json:"parentId"`
	ParentAlias      *string  `json:"parentAlias"`
	SortOrder        int      `json:"sortOrder"`
	AllEntities      bool     `json:"allEntities"`
	LegalEntityCodes []string `json:"legalEntityCodes"`
}

func (c Client) Dimensions(ctx context.Context, tid string) ([]Dimension, error) {
	var x []Dimension
	return x, c.get(ctx, tid, "/pm/masters/dimensions", &x)
}

type DimensionValue struct {
	ID             string            `json:"id"`
	Code           string            `json:"code"`
	Name           string            `json:"name"`
	Active         bool              `json:"active"`
	DimensionID    string            `json:"dimensionId"`
	DimensionAlias string            `json:"dimensionAlias"`
	ParentID       *string           `json:"parentId"`
	ParentCode     *string           `json:"parentCode"`
	Attributes     map[string]string `json:"attributes"`
}

func (c Client) DimensionValue(ctx context.Context, tid, code string) (DimensionValue, error) {
	var x DimensionValue
	return x, c.get(ctx, tid, "/pm/masters/dimension-values/"+esc(code), &x)
}

type OrgUnit struct {
	ID         string  `json:"id"`
	Code       string  `json:"code"`
	Name       string  `json:"name"`
	Active     bool    `json:"active"`
	ParentCode *string `json:"parentCode"`
	LevelCode  string  `json:"levelCode"`
}

func (c Client) OrgUnit(ctx context.Context, tid, code string) (OrgUnit, error) {
	var x OrgUnit
	return x, c.get(ctx, tid, "/pm/masters/org-units/"+esc(code), &x)
}

// Ancestors are the unit codes from code up to the top of the tree (code first).
func (c Client) Ancestors(ctx context.Context, tid, code string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for code != "" && !seen[strings.ToLower(code)] && len(out) < 20 {
		seen[strings.ToLower(code)] = true
		u, err := c.OrgUnit(ctx, tid, code)
		if err != nil {
			return out, err
		}
		out = append(out, u.Code)
		if u.ParentCode == nil {
			break
		}
		code = *u.ParentCode
	}
	return out, nil
}

type Determination struct {
	Code         string  `json:"code"`
	Active       bool    `json:"active"`
	SourceModule *string `json:"sourceModule"`
	DocType      *string `json:"docType"`
	AccountRole  string  `json:"accountRole"`
	EntityCode   *string `json:"legalEntityCode"`
	CurrencyISO  *string `json:"currencyIso"`
	ChargeGroup  *string `json:"chargeGroup"`
	AccountCode  string  `json:"accountCode"`
	ValidFrom    *string `json:"validFrom"`
	ValidTo      *string `json:"validTo"`
}

func (c Client) Determinations(ctx context.Context, tid string) ([]Determination, error) {
	var x []Determination
	return x, c.get(ctx, tid, "/pm/masters/account-determinations", &x)
}

type TaxType struct {
	Code                  string  `json:"code"`
	Name                  string  `json:"name"`
	Method                string  `json:"method"`
	OutputVATAccountCode  *string `json:"outputVatAccountCode"`
	InputVATAccountCode   *string `json:"inputVatAccountCode"`
	WHTPayableAccountCode *string `json:"whtPayableAccountCode"`
	WHTPrepaidAccountCode *string `json:"whtPrepaidAccountCode"`
}

func (c Client) TaxType(ctx context.Context, tid, code string) (TaxType, error) {
	var x TaxType
	return x, c.get(ctx, tid, "/pm/masters/tax-types/"+esc(code), &x)
}

type BankAccount struct {
	Code                 string   `json:"code"`
	Name                 string   `json:"name"`
	Active               bool     `json:"active"`
	Kind                 string   `json:"kind"` // bank | cash
	BankCode             string   `json:"bankCode"`
	AccountNumber        string   `json:"accountNumber"`
	CurrencyISO          string   `json:"currencyIso"`
	CashCeiling          *float64 `json:"cashCeiling"`
	StatementProfileCode *string  `json:"statementProfileCode"`
	GLAccountCode        *string  `json:"glAccountCode"`
	GLAccountNo          *string  `json:"glAccountNo"`
}

func (c Client) BankAccount(ctx context.Context, tid, code string) (BankAccount, error) {
	var x BankAccount
	return x, c.get(ctx, tid, "/pm/masters/company-bank-accounts/"+esc(code), &x)
}

// BankAccounts are the company's bank accounts and cash boxes.
func (c Client) BankAccounts(ctx context.Context, tid string) ([]BankAccount, error) {
	var x []BankAccount
	return x, c.get(ctx, tid, "/pm/masters/company-bank-accounts", &x)
}

// StatementProfile is a Profil Mutasi Bank: how a bank's statement file is read.
type StatementProfile struct {
	Code              string  `json:"code"`
	Name              string  `json:"name"`
	Active            bool    `json:"active"`
	Format            string  `json:"fileFormat"`
	CSVDelimiter      *string `json:"csvDelimiter"`
	HeaderMarker      *string `json:"headerMarker"`
	ColDate           *string `json:"colDate"`
	ColDescription    *string `json:"colDescription"`
	ColReference      *string `json:"colReference"`
	ColDebit          *string `json:"colDebit"`
	ColCredit         *string `json:"colCredit"`
	ColAmount         *string `json:"colAmount"`
	ColDirection      *string `json:"colDirection"`
	DebitMarker       *string `json:"debitMarker"`
	ColBalance        *string `json:"colBalance"`
	DateFormats       *string `json:"dateFormats"`
	ThousandSeparator *string `json:"thousandSeparator"`
	DecimalSeparator  string  `json:"decimalSeparator"`
	IgnorePrefixes    *string `json:"ignorePrefixes"`
	Assumption        bool    `json:"assumption"`
}

func (c Client) StatementProfile(ctx context.Context, tid, code string) (StatementProfile, error) {
	var x StatementProfile
	return x, c.get(ctx, tid, "/pm/masters/bank-statement-profiles/"+esc(code), &x)
}

type Charge struct {
	Code               string  `json:"code"`
	Name               string  `json:"name"`
	Group              string  `json:"group"`
	RevenueAccountCode *string `json:"revenueAccountCode"`
	CostAccountCode    *string `json:"costAccountCode"`
}

func (c Client) Charge(ctx context.Context, tid, code string) (Charge, error) {
	var x Charge
	return x, c.get(ctx, tid, "/pm/masters/charges/"+esc(code), &x)
}

// Numbering is the number pattern of docType valid on date (YYYY-MM-DD).
type Numbering struct {
	Pattern string  `json:"pattern"`
	Reset   string  `json:"reset"`
	Scope   string  `json:"scope"`
	Start   float64 `json:"start"`
}

func (c Client) Numbering(ctx context.Context, tid, docType, date string) (Numbering, error) {
	var x Numbering
	return x, c.get(ctx, tid, "/pm/numbering/"+esc(docType)+"?date="+url.QueryEscape(date), &x)
}

// Parameter is a System Parameter's value ("" when the company has not set it).
func (c Client) Parameter(ctx context.Context, tid, key string) (string, error) {
	var x struct {
		Value string `json:"value"`
	}
	err := c.get(ctx, tid, "/pm/parameters/"+esc(key), &x)
	if errors.Is(err, ErrNotFound) {
		return "", nil
	}
	return strings.TrimSpace(x.Value), err
}

// Rate is the rate of currency from into to of a rate type valid on date (Kurs master; "" when there is none).
func (c Client) Rate(ctx context.Context, tid, from, to, rateType, date string) (string, error) {
	var x struct {
		Rate json.Number `json:"rate"`
	}
	err := c.get(ctx, tid, "/pm/masters/exchange-rates/lookup?from="+url.QueryEscape(from)+"&to="+url.QueryEscape(to)+"&type="+url.QueryEscape(rateType)+"&date="+url.QueryEscape(date), &x)
	if errors.Is(err, ErrNotFound) {
		return "", nil
	}
	return x.Rate.String(), err
}
