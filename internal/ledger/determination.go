package ledger

import (
	"context"
	"errors"
	"strings"

	"alir.local/acct-service/internal/pm"
)

// Hint is what an event line says about the master its account comes from.
type Hint struct {
	ChargeCode  string `json:"chargeCode,omitempty"`
	TaxType     string `json:"taxType,omitempty"`
	BankAccount string `json:"bankAccount,omitempty"`
	Account     string `json:"account,omitempty"` // a module that knows the account may name it (still checked)
	// Settles is the id of the module's document this line settles (a payment's receivable or payable line): the line
	// takes that document's own rate, and the difference with today's rate goes to FX_GAIN / FX_LOSS.
	Settles string `json:"settles,omitempty"`
}

// lookup is the context of one account determination.
type lookup struct {
	source, docType, currency, chargeGroup string
	role                                   string
	hint                                   Hint
}

// resolveAccount finds the account a role posts to (K9): the most specific live Penentuan Akun rule that matches
// (module, document type, legal entity, currency, Kode Biaya group), then the default of the master the line points to
// (a Kode Biaya's revenue/cost account, a Jenis Pajak's PPN/PPh account, a bank account's GL account), then a rule
// that names only the role. "" when nothing applies (the event waits in the queue).
func (s *Service) resolveAccount(ctx context.Context, tid string, b Book, date string, l lookup) (string, error) {
	rules, err := s.PM.Determinations(ctx, tid)
	if err != nil {
		return "", err
	}
	best, bestScore := "", -1
	for _, r := range rules {
		if !r.Active || r.AccountRole != l.role || (r.ValidFrom != nil && *r.ValidFrom > date) || (r.ValidTo != nil && *r.ValidTo < date) {
			continue
		}
		score := 0
		match := func(v *string, want string, weight int) bool {
			if v == nil || *v == "" {
				return true
			}
			if !strings.EqualFold(*v, want) {
				return false
			}
			score += weight
			return true
		}
		if !match(r.SourceModule, l.source, 8) || !match(r.DocType, l.docType, 4) || !match(r.EntityCode, b.LegalEntityCode, 16) ||
			!match(r.CurrencyISO, l.currency, 2) || !match(r.ChargeGroup, l.chargeGroup, 1) {
			continue
		}
		generic := score == 0
		if generic {
			continue // a rule naming only the role comes after the masters' defaults
		}
		if score > bestScore {
			best, bestScore = r.AccountCode, score
		}
	}
	if best != "" {
		return best, nil
	}
	if code, err := s.masterDefault(ctx, tid, l); err != nil || code != "" {
		return code, err
	}
	for _, r := range rules {
		if r.Active && r.AccountRole == l.role && empty(r.SourceModule) && empty(r.DocType) && empty(r.EntityCode) && empty(r.CurrencyISO) && empty(r.ChargeGroup) &&
			(r.ValidFrom == nil || *r.ValidFrom <= date) && (r.ValidTo == nil || *r.ValidTo >= date) {
			return r.AccountCode, nil
		}
	}
	return "", nil
}

func empty(s *string) bool { return s == nil || *s == "" }

// masterDefault is the account the line's master gives for the role.
func (s *Service) masterDefault(ctx context.Context, tid string, l lookup) (string, error) {
	h := l.hint
	if h.Account != "" {
		return h.Account, nil
	}
	pick := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	switch {
	case h.ChargeCode != "" && (l.role == "REVENUE" || l.role == "COST" || l.role == "EXPENSE"):
		c, err := s.PM.Charge(ctx, tid, h.ChargeCode)
		if errors.Is(err, pm.ErrNotFound) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if l.role == "REVENUE" {
			return pick(c.RevenueAccountCode), nil
		}
		return pick(c.CostAccountCode), nil
	case h.TaxType != "" && (l.role == "OUTPUT_VAT" || l.role == "INPUT_VAT" || l.role == "WHT_PAYABLE" || l.role == "WHT_PREPAID"):
		t, err := s.PM.TaxType(ctx, tid, h.TaxType)
		if errors.Is(err, pm.ErrNotFound) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		switch l.role {
		case "OUTPUT_VAT":
			return pick(t.OutputVATAccountCode), nil
		case "INPUT_VAT":
			return pick(t.InputVATAccountCode), nil
		case "WHT_PAYABLE":
			return pick(t.WHTPayableAccountCode), nil
		}
		return pick(t.WHTPrepaidAccountCode), nil
	case h.BankAccount != "" && l.role == "BANK":
		a, err := s.PM.BankAccount(ctx, tid, h.BankAccount)
		if errors.Is(err, pm.ErrNotFound) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		return pick(a.GLAccountCode), nil
	}
	return "", nil
}

// chargeGroup is the group of a Kode Biaya ("" when unknown).
func (s *Service) chargeGroup(ctx context.Context, tid, code string) string {
	if code == "" {
		return ""
	}
	c, err := s.PM.Charge(ctx, tid, code)
	if err != nil {
		return ""
	}
	return c.Group
}
