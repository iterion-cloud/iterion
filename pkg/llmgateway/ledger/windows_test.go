package ledger

import (
	"testing"
	"time"
)

func TestWindowsFollowTheBudgetTimeZone(t *testing.T) {
	paris, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		t.Fatal(err)
	}
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, c := range []struct {
		name, at                    string
		day, week, month            string
		dayEnd, weekEnd, monthEndAt string
	}{
		{"the last second of a day", "2026-12-29T22:59:59Z",
			"d20261229", "w20261228", "m202612", "2026-12-29T23:00:00Z", "2027-01-03T23:00:00Z", "2026-12-31T23:00:00Z"},
		{"midnight opens the next day", "2026-12-29T23:00:00Z",
			"d20261230", "w20261228", "m202612", "2026-12-30T23:00:00Z", "2027-01-03T23:00:00Z", "2026-12-31T23:00:00Z"},
		{"a new year inside a week", "2026-12-31T23:00:00Z",
			"d20270101", "w20261228", "m202701", "2027-01-01T23:00:00Z", "2027-01-03T23:00:00Z", "2027-01-31T23:00:00Z"},
		{"a Sunday belongs to the week before", "2027-01-03T12:00:00Z",
			"d20270103", "w20261228", "m202701", "2027-01-03T23:00:00Z", "2027-01-03T23:00:00Z", "2027-01-31T23:00:00Z"},
		{"a Monday opens a week", "2027-01-03T23:00:00Z",
			"d20270104", "w20270104", "m202701", "2027-01-04T23:00:00Z", "2027-01-10T23:00:00Z", "2027-01-31T23:00:00Z"},
		{"the 23-hour day", "2027-03-28T00:30:00Z",
			"d20270328", "w20270322", "m202703", "2027-03-28T22:00:00Z", "2027-03-28T22:00:00Z", "2027-03-31T22:00:00Z"},
		{"the 25-hour day", "2027-10-31T22:30:00Z",
			"d20271031", "w20271025", "m202710", "2027-10-31T23:00:00Z", "2027-10-31T23:00:00Z", "2027-10-31T23:00:00Z"},
		{"a leap day", "2028-02-29T10:00:00Z",
			"d20280229", "w20280228", "m202802", "2028-02-29T23:00:00Z", "2028-03-05T23:00:00Z", "2028-02-29T23:00:00Z"},
	} {
		t.Run(c.name, func(t *testing.T) {
			want := []Window{
				{Day, c.day, at(c.dayEnd)}, {Week, c.week, at(c.weekEnd)},
				{Month, c.month, at(c.monthEndAt)}, {Total, "t", time.Time{}},
			}
			got := WindowsAt(at(c.at), paris)
			for i, w := range want {
				if got[i].Period != w.Period || got[i].Key != w.Key || !got[i].End.Equal(w.End) {
					t.Errorf("window %d = %+v, want %+v", i, got[i], w)
				}
			}
		})
	}
}

// Every instant of two years falls in a window that has not ended, and the
// next window starts where one ends.
func TestWindowsLeaveNoGap(t *testing.T) {
	for zone, year := range map[string]int{
		"Europe/Paris": 2027, "America/New_York": 2027, "Asia/Kolkata": 2027, "UTC": 2027,
		"America/Sao_Paulo": 2018, // midnight skipped in November
		"America/Havana":    2027, // midnight twice in November
		"Pacific/Apia":      2011, // December 30 skipped
	} {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Date(year-1, 12, 1, 0, 0, 0, 0, time.UTC)
		for at := start; at.Before(start.AddDate(2, 0, 0)); at = at.Add(47 * time.Minute) {
			for i, w := range WindowsAt(at, loc)[:3] {
				if !w.End.After(at) {
					t.Fatalf("%s: %s window %s of %s ended at %s", zone, w.Period, w.Key, at, w.End)
				}
				if before := WindowsAt(w.End.Add(-time.Millisecond), loc)[i]; before.Key != w.Key {
					t.Fatalf("%s: %s window %s ends inside %s", zone, w.Period, w.Key, before.Key)
				}
				if next := WindowsAt(w.End, loc)[i]; next.Key == w.Key {
					t.Fatalf("%s: %s window %s holds its own end", zone, w.Period, w.Key)
				}
			}
		}
	}
}
