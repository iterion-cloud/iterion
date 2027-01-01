// Package usage says who used the LLM gateway, day by day: how many calls, how many
// tokens, for how much (ADR-196, "What was used").
//
// It counts the ledger's records of the calls that are over, beside the ledger: a
// call waits for nothing here, and the budgets do not read it. Count counts the last
// days again as a whole, so it may stop anywhere, run twice, or miss a day.
package usage

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

const (
	// recount is how many days before the last count are counted again: what a call
	// cost may be learned after its end, and a call ends after its day.
	recount = 3
	// KeptMonths is how long a day is kept, far longer than the records it comes from.
	KeptMonths = 25
	// MostDays bounds one report.
	MostDays = 366
)

// Cell is what one key spent on one model in one day, under the budgets its calls
// counted against then: a key or a member that is gone keeps its own.
type Cell struct {
	// Day is the day of the budgets, 2026-12-31 in their time zone, in which the
	// call was admitted.
	Day  string `bson:"day"`
	Org  string `bson:"org"`
	Team string `bson:"team"`
	// Member is empty for a key of the team or of a bot.
	Member   string `bson:"member"`
	Key      string `bson:"key"`
	Model    string `bson:"model"`
	Provider string `bson:"provider"`
}

// Sums are what calls add up to.
type Sums struct {
	// Calls reached a provider, or may have. One that the budgets refused, or that no
	// provider answered and that cost nothing, is in no sum.
	Calls int64 `bson:"calls"`
	// Failed are those the provider refused or failed, and that cost nothing.
	Failed int64 `bson:"failed"`
	// The tokens the provider reported. Input includes Cached.
	Input  int64 `bson:"input"`
	Cached int64 `bson:"cached"`
	Output int64 `bson:"output"`
	// Amount is what the budgets counted.
	Amount ledger.Micros `bson:"amount"`
	// Estimated calls ended without anybody saying what they used. The budgets
	// counted the most they could cost: EstimatedAmount, a part of Amount.
	Estimated       int64         `bson:"estimated"`
	EstimatedAmount ledger.Micros `bson:"estimated_amount"`
	// Corrected is what the cost of some of them, learned too late for the budgets,
	// adds to Amount: below zero most often.
	Corrected ledger.Micros `bson:"corrected"`
}

func (s *Sums) add(o Sums) {
	s.Calls += o.Calls
	s.Failed += o.Failed
	s.Input += o.Input
	s.Cached += o.Cached
	s.Output += o.Output
	s.Amount += o.Amount
	s.Estimated += o.Estimated
	s.EstimatedAmount += o.EstimatedAmount
	s.Corrected += o.Corrected
}

// Dimension is what a report tells apart.
type Dimension string

const (
	ByDay      Dimension = "day"
	ByOrg      Dimension = "org"
	ByTeam     Dimension = "team"
	ByMember   Dimension = "member"
	ByKey      Dimension = "key"
	ByModel    Dimension = "model"
	ByProvider Dimension = "provider"
)

// Dimensions are all of them.
var Dimensions = []Dimension{ByDay, ByOrg, ByTeam, ByMember, ByKey, ByModel, ByProvider}

// of returns the part of c that d names.
func (d Dimension) of(c *Cell) *string {
	switch d {
	case ByDay:
		return &c.Day
	case ByOrg:
		return &c.Org
	case ByTeam:
		return &c.Team
	case ByMember:
		return &c.Member
	case ByKey:
		return &c.Key
	case ByModel:
		return &c.Model
	case ByProvider:
		return &c.Provider
	}
	return nil
}

// Query asks for the sums of some days.
type Query struct {
	// From and To are days, both included.
	From, To string
	// Org, Team and Member narrow the report; Member goes with its Team.
	Org, Team, Member string
	// By tells the lines apart. A line says its team with its member, and both with
	// its key, since neither names itself alone.
	By []Dimension
	// Most is how many lines the report has at most, the dearest first.
	Most int
}

// ErrQuery refuses a query that no retry makes right.
var ErrQuery = errors.New("usage")

const dayLayout = "2006-01-02"

// normal checks q and completes By.
func (q Query) normal() (Query, error) {
	from, err1 := time.Parse(dayLayout, q.From)
	to, err2 := time.Parse(dayLayout, q.To)
	switch {
	case err1 != nil || err2 != nil:
		return q, fmt.Errorf("%w: from and to are days such as 2026-12-31", ErrQuery)
	case to.Before(from):
		return q, fmt.Errorf("%w: the last day %s is before the first %s", ErrQuery, q.To, q.From)
	case to.Sub(from) >= MostDays*24*time.Hour:
		return q, fmt.Errorf("%w: a report has %d days at most", ErrQuery, MostDays)
	case q.Member != "" && q.Team == "":
		return q, fmt.Errorf("%w: a member without a team", ErrQuery)
	case q.Most < 1:
		return q, fmt.Errorf("%w: a report of %d lines", ErrQuery, q.Most)
	}
	by := map[Dimension]bool{}
	for _, d := range q.By {
		if d.of(&Cell{}) == nil {
			return q, fmt.Errorf("%w: %q is not something a report tells apart", ErrQuery, d)
		}
		by[d] = true
		if d == ByKey {
			by[ByMember] = true
		}
		if d == ByKey || d == ByMember {
			by[ByTeam] = true
		}
		if d == ByKey || d == ByMember || d == ByTeam {
			by[ByOrg] = true
		}
	}
	q.By = nil
	for _, d := range Dimensions {
		if by[d] {
			q.By = append(q.By, d)
		}
	}
	return q, nil
}

// Line is one line of a report: the parts of Cell that it tells apart, and its sums.
type Line struct {
	Cell `bson:"_id"`
	Sums `bson:",inline"`
}

// Report answers a query.
type Report struct {
	// By is what tells its lines apart: Query.By, completed, in the order of
	// Dimensions.
	By []Dimension
	// Lines are the dearest first. More is how many others there are.
	Lines []Line
	More  int
	// Total is over all of them.
	Total Sums
	// Counted is when the calls were counted last, zero if they never were. It stays
	// behind while a call is under way for days.
	Counted time.Time
}

// Trial is one certification of a model, which spends beside the budgets.
type Trial struct {
	// ID is the token of the certification.
	ID       string `bson:"_id"`
	Model    string `bson:"model"`
	Provider string `bson:"provider"`
	// Day is the one it began in.
	Day   string `bson:"day"`
	Calls int    `bson:"calls"`
	// Spent is by the usage the provider reported, and the most a call could cost
	// where it reported none.
	Spent ledger.Micros `bson:"spent"`
	// Over is false while it runs, and for one whose server was lost: what it spent
	// after its last word is not in Spent.
	Over bool `bson:"over"`
}

// after reports whether t is a later state of the same certification than was.
func (t Trial) after(was Trial) bool { return !was.Over && t.Calls >= was.Calls }

// Store keeps the days.
type Store interface {
	// Count counts the calls that ended, as now stands: today and the days before
	// it that may have changed.
	Count(ctx context.Context, now time.Time) error
	Report(ctx context.Context, q Query) (Report, error)
	// PutTrial writes how far a certification is. It changes nothing once the store
	// knows a later state: more calls, or the end.
	PutTrial(ctx context.Context, t Trial) error
	// Trials returns those that began in the days from and to, or between, the
	// oldest first.
	Trials(ctx context.Context, from, to string) ([]Trial, error)
}

// DayOf is the day of the budgets that contains t, in their time zone.
func DayOf(t time.Time, loc *time.Location) string { return t.In(loc).Format(dayLayout) }

// first is the first day to count again, when the last count was at last, zero if
// there was none, and the records are kept for kept.
func first(last, now time.Time, kept time.Duration, loc *time.Location) string {
	// The records of a day go one by one, from kept after its first call. A day that
	// lost some would be counted for less than it was, and the next one may begin to go
	// during the count.
	y, m, d := now.Add(-kept).In(loc).Date()
	whole := time.Date(y, m, d+2, 0, 0, 0, 0, time.UTC)
	if !last.IsZero() {
		y, m, d = last.In(loc).Date()
		if day := time.Date(y, m, d-recount, 0, 0, 0, 0, time.UTC); day.After(whole) {
			whole = day
		}
	}
	return whole.Format(dayLayout)
}

// since is the last count, as now sees it. One that is more than a day ahead was made by
// a clock that was wrong, and says nothing: zero.
func since(last, now time.Time) time.Time {
	if last.After(now.Add(24 * time.Hour)) {
		return time.Time{}
	}
	return last
}

// until is the last count to remember after one at now, when the oldest call under way was
// admitted at open, zero if there is none. Its day is counted again for as long as it takes.
func until(open, now time.Time) time.Time {
	if far := open.AddDate(0, 0, recount-1); !open.IsZero() && far.Before(now) {
		return far
	}
	return now
}

// next is the day after day.
func next(day string) string {
	t, _ := time.Parse(dayLayout, day)
	return t.AddDate(0, 0, 1).Format(dayLayout)
}

// oldest is the first day that is kept at now: the same day of its month, or the last one
// of a month that is shorter.
func oldest(now time.Time, loc *time.Location) string {
	y, m, d := now.In(loc).Date()
	last := time.Date(y, m-KeptMonths+1, 0, 0, 0, 0, 0, time.UTC)
	return last.AddDate(0, 0, min(d-last.Day(), 0)).Format(dayLayout)
}

// cellOf is where a call that ended counts, and for what. It is false for one that no provider
// answered and that cost nothing.
func cellOf(a ledger.Attempt) (Cell, Sums, bool) {
	if a.Usage == nil && !a.Estimated && a.Status == 0 && a.Amount == 0 {
		return Cell{}, Sums{}, false
	}
	c := Cell{Model: a.Model, Provider: a.Terms.Provider}
	for _, w := range a.Windows {
		if day, err := w.Day(); err == nil {
			c.Day = day.Format(dayLayout)
		}
	}
	holder := func(kind string) string {
		for _, h := range a.Holders {
			if id, is := strings.CutPrefix(string(h), kind+":"); is {
				return id
			}
		}
		return ""
	}
	c.Org, c.Team, c.Key = holder("org"), holder("team"), holder("key")
	_, c.Member, _ = strings.Cut(holder("member"), "/")
	s := Sums{Calls: 1, Amount: a.Amount}
	switch {
	case a.Usage != nil:
		s.Input, s.Cached, s.Output = int64(a.Usage.Input), int64(a.Usage.Cached), int64(a.Usage.Output)
	case a.Estimated:
		s.Estimated, s.EstimatedAmount = 1, a.Amount
	case a.Amount == 0:
		s.Failed = 1
	}
	if a.Reported != nil {
		s.Corrected = *a.Reported - a.Amount
	}
	return c, s, true
}

// report answers q, normal, over cells.
func report(q Query, cells map[Cell]Sums) Report {
	lines := map[Cell]*Sums{}
	r := Report{By: q.By}
	for c, s := range cells {
		if c.Day < q.From || c.Day > q.To || q.Org != "" && c.Org != q.Org || q.Team != "" && c.Team != q.Team || q.Member != "" && c.Member != q.Member {
			continue
		}
		var at Cell
		for _, d := range q.By {
			*d.of(&at) = *d.of(&c)
		}
		if lines[at] == nil {
			lines[at] = &Sums{}
		}
		lines[at].add(s)
		r.Total.add(s)
	}
	for c, s := range lines {
		r.Lines = append(r.Lines, Line{c, *s})
	}
	slices.SortFunc(r.Lines, func(a, b Line) int {
		if by := cmp.Compare(b.Amount, a.Amount); by != 0 {
			return by
		}
		for _, d := range Dimensions {
			if by := cmp.Compare(*d.of(&a.Cell), *d.of(&b.Cell)); by != 0 {
				return by
			}
		}
		return 0
	})
	if r.More = max(0, len(r.Lines)-q.Most); r.More > 0 {
		r.Lines = r.Lines[:q.Most]
	}
	return r
}
