package record

import "testing"

func TestDecimalPlaces(t *testing.T) {
	for _, c := range []struct {
		v      float64
		places int
		ok     bool
	}{
		{1500000.0002, 4, true}, // large value with 4 places (GEX Arsip money)
		{2800000.0001, 4, true},
		{123456789.1234, 4, true},
		{0.12345, 4, false},
		{1.5, 0, false},
		{1850000, 0, true},
		{650.5, 2, true},
	} {
		var p Problems
		got := Decimal(Values{"x": c.v}, "x", "X", 0, 1e12, c.places, true, &p)
		if (got != nil) != c.ok {
			t.Errorf("%v with %d places: ok %v, want %v (%v)", c.v, c.places, got != nil, c.ok, p)
		}
		if got != nil && *got != c.v {
			t.Errorf("%v kept as %v", c.v, *got)
		}
	}
}
