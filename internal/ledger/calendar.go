package ledger

import (
	"time"
)

// Business dates are days without a zone (YYYY-MM-DD). "Today" for a company is the day in Asia/Jakarta: Indonesian
// companies close their day there, and the period checks must not flip at 07:00 WIB (midnight UTC).
var jakarta = func() *time.Location {
	if l, err := time.LoadLocation("Asia/Jakarta"); err == nil {
		return l
	}
	return time.FixedZone("WIB", 7*3600)
}()

const day = "2006-01-02"

// Today is the business day of the instant now.
func Today(now time.Time) time.Time {
	y, m, d := now.In(jakarta).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// ParseDay reads YYYY-MM-DD as a UTC midnight.
func ParseDay(s string) (time.Time, error) { return time.Parse(day, s) }

// FiscalYear is the year (the calendar year it starts in) of the fiscal year holding d, with the year starting in
// month startMonth (1 = January).
func FiscalYear(d time.Time, startMonth int) int {
	if int(d.Month()) >= startMonth {
		return d.Year()
	}
	return d.Year() - 1
}

// PeriodNo is the month number (1–12) of d in its fiscal year.
func PeriodNo(d time.Time, startMonth int) int {
	return (int(d.Month())-startMonth+12)%12 + 1
}

// MonthBounds are the first and last day of period no of fiscal year fy.
func MonthBounds(fy, no, startMonth int) (time.Time, time.Time) {
	first := time.Date(fy, time.Month(startMonth), 1, 0, 0, 0, 0, time.UTC).AddDate(0, no-1, 0)
	return first, first.AddDate(0, 1, -1)
}

// YearEnd is the last day of fiscal year fy.
func YearEnd(fy, startMonth int) time.Time {
	_, end := MonthBounds(fy, 12, startMonth)
	return end
}

// AddWorkingDays is the day n working days (Monday–Friday) after d.
func AddWorkingDays(d time.Time, n int) time.Time {
	for n > 0 {
		d = d.AddDate(0, 0, 1)
		if wd := d.Weekday(); wd != time.Saturday && wd != time.Sunday {
			n--
		}
	}
	return d
}

// Area statuses of a period.
const (
	Future     = "future"
	Open       = "open"
	SoftClosed = "soft_closed"
	Closed     = "closed"
)

// AreaState is a period area as stored.
type AreaState struct {
	Area        string
	Status      string
	ReopenUntil *time.Time
}

// Effective is the status an area of a period really has now: a future period opens on its first day; a reopened
// period closes again when its time ran out; the source area of an open month goes to soft close softDays working
// days after the month ends (K10: then only adjusting journals by accounting). Periods 0 and 13 never soft close.
func Effective(a AreaState, periodNo int, start, end time.Time, now time.Time, softDays int) string {
	today := Today(now)
	st := a.Status
	switch {
	case st == Future && !today.Before(start) && periodNo >= 1 && periodNo <= 12:
		st = Open
	case st == Open && a.ReopenUntil != nil && now.After(*a.ReopenUntil):
		st = Closed
	}
	if st == Open && a.ReopenUntil == nil && a.Area == "source" && periodNo >= 1 && periodNo <= 12 && today.After(AddWorkingDays(end, softDays)) {
		st = SoftClosed
	}
	return st
}
