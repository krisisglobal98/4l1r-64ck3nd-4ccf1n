package money

import "testing"

func TestParseAndString(t *testing.T) {
	for in, want := range map[string]string{"1011": "1011.00", "1011.5": "1011.50", "0.05": "0.05", "-12.30": "-12.30", "0": "0.00"} {
		c, err := Parse(in)
		if err != nil || c.String() != want {
			t.Errorf("%s: %v %v", in, c, err)
		}
	}
	for _, bad := range []string{"", "1,000", "1.234", "abc", "1e5", "12345678901234567", " 1 2"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestConvert(t *testing.T) {
	r, _ := ParseRate("16250")
	if got := r.Convert(101100); got != 1642875000 { // 1011.00 USD × 16,250 = 16,428,750.00
		t.Errorf("usd %v", got)
	}
	half, _ := ParseRate("0.5")
	if half.Convert(1) != 1 || half.Convert(-1) != -1 || half.Convert(3) != 2 { // 0.005 → 0.01 (half away from zero)
		t.Errorf("rounding %v %v %v", half.Convert(1), half.Convert(-1), half.Convert(3))
	}
	if _, err := ParseRate("0"); err == nil {
		t.Error("zero rate")
	}
	if One().String() != "1" || !One().IsOne() {
		t.Error("one")
	}
}
