// Package money keeps amounts as whole cents (int64: up to ±92 trillion in a currency with two decimals) and does the
// arithmetic of rates exactly (math/big), rounding half away from zero only at the end. Amounts travel as decimal
// strings ("1011.00"); floating point is never used for money.
package money

import (
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
)

// Cents is an amount in hundredths of the currency unit.
type Cents int64

// Max is the largest amount accepted (numeric(20,2) holds more; this keeps every sum of a journal in int64).
const Max Cents = 1_000_000_000_000_000 // 10 trillion units

var amountRe = regexp.MustCompile(`^-?\d{1,16}(\.\d{1,2})?$`)

// ErrAmount: the text is not an amount with at most two decimals.
var ErrAmount = errors.New("amount")

// Parse reads "1011", "1011.5" or "1011.50" (a point for decimals, no thousands separator).
func Parse(s string) (Cents, error) {
	s = strings.TrimSpace(s)
	if !amountRe.MatchString(s) {
		return 0, ErrAmount
	}
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	whole, frac, _ := strings.Cut(s, ".")
	for len(frac) < 2 {
		frac += "0"
	}
	var c int64
	for _, r := range whole + frac {
		c = c*10 + int64(r-'0')
	}
	if Cents(c) > Max {
		return 0, ErrAmount
	}
	if neg {
		c = -c
	}
	return Cents(c), nil
}

// String writes the amount with two decimals ("1011.00", "-0.50").
func (c Cents) String() string {
	sign := ""
	v := int64(c)
	if v < 0 {
		sign, v = "-", -v
	}
	return fmt.Sprintf("%s%d.%02d", sign, v/100, v%100)
}

// MarshalJSON writes the amount as a decimal string.
func (c Cents) MarshalJSON() ([]byte, error) { return []byte(`"` + c.String() + `"`), nil }

// Rate is an exchange rate as text (up to 8 decimals), kept exact.
type Rate struct{ r *big.Rat }

var rateRe = regexp.MustCompile(`^\d{1,12}(\.\d{1,8})?$`)

// ParseRate reads a positive rate, e.g. "16250" or "0.00006154".
func ParseRate(s string) (Rate, error) {
	s = strings.TrimSpace(s)
	if !rateRe.MatchString(s) {
		return Rate{}, ErrAmount
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok || r.Sign() <= 0 {
		return Rate{}, ErrAmount
	}
	return Rate{r}, nil
}

// One is the rate of an amount already in the functional currency.
func One() Rate { return Rate{big.NewRat(1, 1)} }

// String writes the rate with up to 8 decimals, trailing zeros removed.
func (r Rate) String() string {
	if r.r == nil {
		return "1"
	}
	s := r.r.FloatString(8)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	return s
}

// IsOne reports a rate of exactly 1.
func (r Rate) IsOne() bool { return r.r == nil || r.r.Cmp(big.NewRat(1, 1)) == 0 }

// Convert is amount × rate in cents, rounded half away from zero.
func (r Rate) Convert(c Cents) Cents {
	if r.r == nil {
		return c
	}
	x := new(big.Rat).Mul(new(big.Rat).SetInt64(int64(c)), r.r)
	return roundRat(x)
}

func roundRat(x *big.Rat) Cents {
	num, den := new(big.Int).Set(x.Num()), x.Denom()
	neg := num.Sign() < 0
	if neg {
		num.Neg(num)
	}
	q, m := new(big.Int).QuoRem(num, den, new(big.Int))
	if new(big.Int).Mul(m, big.NewInt(2)).Cmp(den) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	if neg {
		q.Neg(q)
	}
	return Cents(q.Int64())
}
