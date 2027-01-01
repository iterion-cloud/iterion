package ledger

import (
	"fmt"
	"time"
)

// Period is how often a limit starts again.
type Period string

const (
	Day   Period = "day"
	Week  Period = "week" // from Monday
	Month Period = "month"
	Total Period = "total" // never
)

// Periods are all of them, the shortest first.
var Periods = []Period{Day, Week, Month, Total}

// Window is one occurrence of a period.
type Window struct {
	Period Period `bson:"p"`
	// Key names the window among a holder's amounts: letters and digits only.
	Key string `bson:"k"`
	// End is the first instant after the window; zero for the total.
	End time.Time `bson:"e,omitempty"`
}

// keys are the layouts of the dated windows' keys.
var keys = map[Period]string{Day: "d20060102", Week: "w20060102", Month: "m200601"}

const totalKey = "t"

// validate refuses a window whose parts disagree. A total with an end would be
// removed with what it counted.
func (w Window) validate() error {
	ok := w.Period == Total && w.Key == totalKey && w.End.IsZero()
	if layout, dated := keys[w.Period]; dated {
		_, err := time.Parse(layout, w.Key)
		ok = err == nil && !w.End.IsZero()
	}
	if !ok {
		return fmt.Errorf("ledger: %+v is not a window", w)
	}
	return nil
}

// Day returns the date of a window that is one day, without a time zone.
func (w Window) Day() (time.Time, error) {
	if w.Period != Day {
		return time.Time{}, fmt.Errorf("ledger: %s is not a day", w.Key)
	}
	return time.Parse(keys[Day], w.Key)
}

// WindowsAt returns the window of every period that contains t, in loc. A
// holder counts all of them, limited or not, so a limit set in the middle of a
// period applies to what the period already spent.
func WindowsAt(t time.Time, loc *time.Location) []Window {
	y, m, d := t.In(loc).Date()
	// The weekday comes from the civil date: midnight may not exist in loc.
	monday := -(int(time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Weekday()+6) % 7)
	my, mm, md := time.Date(y, m, d+monday, 0, 0, 0, 0, time.UTC).Date()
	return []Window{
		{Period: Day, Key: civil(y, m, d).Format(keys[Day]), End: dayStart(y, m, d+1, loc).UTC()},
		{Period: Week, Key: civil(my, mm, md).Format(keys[Week]), End: dayStart(y, m, d+monday+7, loc).UTC()},
		{Period: Month, Key: civil(y, m, 1).Format(keys[Month]), End: dayStart(y, m+1, 1, loc).UTC()},
		{Period: Total, Key: totalKey},
	}
}

// civil is a date without a time zone.
func civil(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

// dayStart is the first instant of a civil date in loc, or of the date that
// follows if loc skips it. A change of offset may leave a day without a
// midnight, or with two.
func dayStart(y int, m time.Month, d int, loc *time.Location) time.Time {
	want := civil(y, m, d)
	date := func(t time.Time) time.Time { return civil(t.Date()) }
	t := time.Date(y, m, d, 0, 0, 0, 0, loc)
	since, until := t.ZoneBounds()
	if date(t).Before(want) {
		return until
	}
	if since.IsZero() {
		return t
	}
	_, offset := t.Zone()
	_, before := since.Add(-time.Second).Zone()
	if first := t.Add(time.Duration(offset-before) * time.Second); first.Before(since) && date(first).Equal(want) {
		return first
	}
	return t
}
