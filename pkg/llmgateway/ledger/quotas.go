package ledger

import (
	"fmt"
	"slices"
	"time"
)

// Quota is a number of calls that a holder may make in a time. It bounds a pace,
// where a limit bounds what is spent: nothing is given back when a call ends, and
// one that another holder refused as it was being held counts.
type Quota string

const (
	// CallsPerMinute bounds every call, searches among them.
	CallsPerMinute Quota = "calls_minute"
	// SearchesPerDay bounds the calls of KindSearch.
	SearchesPerDay Quota = "searches_day"
)

// Quotas are all of them.
var Quotas = []Quota{CallsPerMinute, SearchesPerDay}

// MaxQuota bounds one quota.
const MaxQuota = 1_000_000_000

func validateQuotas(quotas map[Quota]int64) error {
	for q, n := range quotas {
		if !slices.Contains(Quotas, q) {
			return fmt.Errorf("ledger: unknown quota %q", q)
		}
		if n < 0 || n > MaxQuota {
			return fmt.Errorf("ledger: quota %s of %d is outside 0..%d", q, n, MaxQuota)
		}
	}
	return nil
}

// Kind is what a call does, when it is not a completion.
type Kind string

// KindSearch is a web search.
const KindSearch Kind = "search"

// Count is how many calls a holder made in one occurrence of a quota's time. A
// holder counts only for the quotas it has, from when it has them.
type Count struct {
	End time.Time `bson:"e"`
	N   int64     `bson:"n"`
}

// tally is one count that a call adds one to.
type tally struct {
	quota Quota
	// key names the count in a holder's document: letters and digits only.
	key string
	end time.Time
}

// countsKept is how long a count outlives its time. Its removal protects no money:
// were a clock to go back past it, a pace would start again.
const countsKept = 10 * time.Minute

// tallies are the counts of a call of kind k at t, in loc.
func tallies(k Kind, t time.Time, loc *time.Location) []tally {
	minute := t.UTC().Truncate(time.Minute)
	all := []tally{{CallsPerMinute, "cm" + minute.Format("200601021504"), minute.Add(time.Minute)}}
	if k == KindSearch {
		day := WindowsAt(t, loc)[0]
		all = append(all, tally{SearchesPerDay, "s" + day.Key, day.End})
	}
	return all
}

// counted are the tallies of a that h has a quota for.
func (h Holder) counted(a Attempt) []tally {
	var out []tally
	for _, t := range a.tallies {
		if _, ok := h.Quotas[t.quota]; ok {
			out = append(out, t)
		}
	}
	return out
}

// paced says whether the quotas that h had when a read it admit a. One set since
// judges the next call.
func (h Holder) paced(a Attempt) bool {
	for _, t := range a.counts[h.ID] {
		if most, ok := h.Quotas[t.quota]; !ok || h.Counts[t.key].N >= most {
			return false
		}
	}
	return true
}

// outpaced lists the quotas that a would exceed on h.
func (h Holder) outpaced(a Attempt) []Block {
	var out []Block
	for _, t := range h.counted(a) {
		if n := h.Counts[t.key].N; n >= h.Quotas[t.quota] {
			out = append(out, Block{Holder: h.ID, Reason: ReasonQuota, Quota: t.quota, Most: h.Quotas[t.quota], Made: n, ResetsAt: t.end})
		}
	}
	return out
}

// Pace is a quota of a holder as it stands.
type Pace struct {
	Quota      Quota
	Most, Made int64
	ResetsAt   time.Time
}

// paces are the quotas of h at t.
func (h Holder) paces(t time.Time, loc *time.Location) []Pace {
	var out []Pace
	for _, at := range tallies(KindSearch, t, loc) { // the kind that every quota counts
		if most, ok := h.Quotas[at.quota]; ok {
			out = append(out, Pace{Quota: at.quota, Most: most, Made: h.Counts[at.key].N, ResetsAt: at.end})
		}
	}
	return out
}

// pastCounts are the counts of h whose time ended by before.
func (h Holder) pastCounts(before time.Time) []string {
	var keys []string
	for k, n := range h.Counts {
		if !n.End.After(before) {
			keys = append(keys, k)
		}
	}
	return keys
}
