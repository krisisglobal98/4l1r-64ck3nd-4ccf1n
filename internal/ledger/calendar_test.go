package ledger

import (
	"testing"
	"time"
)

func d(s string) time.Time { t, _ := ParseDay(s); return t }

func TestFiscalCalendar(t *testing.T) {
	if FiscalYear(d("2027-03-15"), 4) != 2026 || FiscalYear(d("2027-04-01"), 4) != 2027 || FiscalYear(d("2027-12-31"), 1) != 2027 {
		t.Error("fiscal year")
	}
	if PeriodNo(d("2027-04-10"), 4) != 1 || PeriodNo(d("2027-03-10"), 4) != 12 || PeriodNo(d("2027-02-10"), 1) != 2 {
		t.Error("period no")
	}
	s, e := MonthBounds(2026, 11, 4) // fiscal year from April 2026: period 11 = February 2027
	if s.Format(day) != "2027-02-01" || e.Format(day) != "2027-02-28" {
		t.Errorf("bounds %s %s", s.Format(day), e.Format(day))
	}
	if YearEnd(2026, 4).Format(day) != "2027-03-31" || YearEnd(2027, 1).Format(day) != "2027-12-31" {
		t.Error("year end")
	}
	// Friday 2027-01-29 + 5 working days = Friday 2027-02-05
	if AddWorkingDays(d("2027-01-29"), 5).Format(day) != "2027-02-05" {
		t.Errorf("working days %s", AddWorkingDays(d("2027-01-29"), 5).Format(day))
	}
}

func TestToday(t *testing.T) {
	// 18:30 UTC on 31 January is already 1 February in Jakarta.
	if Today(time.Date(2027, 1, 31, 18, 30, 0, 0, time.UTC)).Format(day) != "2027-02-01" {
		t.Error("jakarta day")
	}
}

func TestEffectiveStatus(t *testing.T) {
	jan, janEnd := d("2027-01-01"), d("2027-01-31")
	at := func(s string) time.Time { return d(s).Add(5 * time.Hour) } // 12:00 WIB
	cases := []struct {
		name string
		a    AreaState
		no   int
		now  time.Time
		want string
	}{
		{"future month before it starts", AreaState{"gl", Future, nil}, 1, at("2026-12-20"), Future},
		{"future month on its first day", AreaState{"gl", Future, nil}, 1, at("2027-01-01"), Open},
		{"source open within the soft-close days", AreaState{"source", Open, nil}, 1, at("2027-02-05"), Open},
		{"source soft closed after five working days", AreaState{"source", Open, nil}, 1, at("2027-02-08"), SoftClosed},
		{"gl stays open after the month", AreaState{"gl", Open, nil}, 1, at("2027-03-01"), Open},
		{"closed stays closed", AreaState{"gl", Closed, nil}, 1, at("2027-03-01"), Closed},
		{"reopened until later", AreaState{"source", Open, ptr(at("2027-03-02"))}, 1, at("2027-03-01"), Open},
		{"reopen ran out", AreaState{"gl", Open, ptr(at("2027-03-01"))}, 1, at("2027-03-02"), Closed},
		{"period 13 never auto-opens", AreaState{"gl", Future, nil}, 13, at("2028-02-01"), Future},
	}
	for _, c := range cases {
		if got := Effective(c.a, c.no, jan, janEnd, c.now, 5); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func ptr(t time.Time) *time.Time { return &t }
