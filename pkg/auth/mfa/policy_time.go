package mfa

import (
	"slices"
	"time"
)

// A loss is dated at the writer except when the older writer left no
// annotation. Changes to requirements do not qualify as credential loss.
type Loss uint8

const (
	Evaluation Loss = iota
	ProvedRemoval
	UnprovedRemoval
	Break
	HoldEnd
	// EligibilityLoss dates a trust change without attributing a removal
	// to the account or retaining a ghost.
	EligibilityLoss
)

type Transition struct {
	assignments   []assigned
	At            time.Time
	Grace         time.Duration
	Required      Level
	Met           Level
	PreviouslyMet Level
	Cause         Loss
	Lowered       bool
	// Historical policy changes may clear a debt, never start ordinary
	// grace in the absence of an armed evaluation.
	Historical bool
}

// Advance returns the floor currently binding. The persisted higher debt
// and an earlier date taken back for a lower floor are independent.
func (d *Deadline) Advance(x Transition) Level {
	if x.Lowered && x.Met.rank() >= x.Required.rank() {
		*d = Deadline{Key: d.Key}
		return x.Required
	}
	if x.Required == "" {
		return ""
	}
	if x.Met.rank() >= d.Lost.rank() {
		d.Lost = ""
	}
	if d.TakenMinimum != "" && x.Met.rank() >= d.TakenMinimum.rank() {
		d.TakenMinimum = ""
		d.Taken = time.Time{}
	}
	if x.Met.rank() >= x.Required.rank() {
		if d.Due.IsZero() {
			d.Since = time.Time{}
		}
		if d.Failed != "" && x.Met.rank() >= d.Failed.rank() {
			*d = Deadline{Key: d.Key, Cleared: x.At, PriorDate: d.Due, PriorMinimum: d.Failed}
		}
		return x.Required
	}
	loss := x.PreviouslyMet.rank() > x.Met.rank() && x.Cause != Evaluation
	if loss {
		if x.Cause != EligibilityLoss {
			d.Lost = stronger(d.Lost, x.PreviouslyMet)
		}
		if d.Since.IsZero() || x.Cause == EligibilityLoss {
			d.Since = x.At
		}
	}
	if d.Due.IsZero() {
		if x.Historical && (!loss || x.Cause == EligibilityLoss) {
			return x.Met
		}
		if d.Since.IsZero() {
			d.Since = x.At
		}
		d.Due = x.At.Add(x.Grace)
		if loss && (x.Cause == ProvedRemoval || x.Cause == Break || x.Cause == HoldEnd) && x.PreviouslyMet.rank() >= x.Required.rank() {
			d.Due = x.At
		}
		if !d.Cleared.IsZero() && d.Since.Before(d.Cleared.Add(x.Grace)) && d.PriorDate.Before(d.Due) {
			if x.Required.rank() <= d.PriorMinimum.rank() {
				d.Due = d.PriorDate
			} else if x.Met.rank() < d.PriorMinimum.rank() {
				d.Taken, d.TakenMinimum = d.PriorDate, d.PriorMinimum
			}
		}
	}
	if !d.Cleared.IsZero() && d.Since.Before(d.Cleared.Add(x.Grace)) && d.PriorDate.Before(d.Due) && x.Met.rank() < d.PriorMinimum.rank() {
		d.Taken, d.TakenMinimum = d.PriorDate, d.PriorMinimum
	}
	d.Failed = stronger(d.Failed, x.Required)
	for _, rule := range x.assignments {
		if rule.setter.PolicyKey() == d.Key && rule.minimum.rank() > x.Met.rank() && !slices.Contains(d.FailedRoles, rule.name) {
			d.Scope = rule.setter
			d.FailedRoles = append(d.FailedRoles, rule.name)
		}
	}
	floor := stronger(x.Met, d.Lost)
	if !x.At.Before(d.Due) {
		return x.Required
	}
	if !x.At.Before(d.Taken) {
		floor = stronger(floor, d.TakenMinimum)
	}
	if floor.rank() > x.Required.rank() {
		return x.Required
	}
	return floor
}

func (t *Timeline) deadline(key string) *Deadline {
	for i := range t.Levels {
		if t.Levels[i].Key == key {
			return &t.Levels[i]
		}
	}
	t.Levels = append(t.Levels, Deadline{Key: key})
	return &t.Levels[len(t.Levels)-1]
}

// Membership supplies both axes from current grants. The platform flag is
// independent, even when a grant is sufficient to authorize a scoped act.
type Membership struct {
	Scope Scope
	Role  string
}
type Facts struct {
	Account     Account
	Memberships []Membership
	Admin       bool
}

func (f Facts) scopes() []Scope {
	scopes := []Scope{PlatformScope()}
	seen := map[Scope]bool{PlatformScope(): true}
	for _, m := range f.Memberships {
		for _, s := range m.Scope.PolicyPath() {
			if !seen[s] {
				scopes = append(scopes, s)
				seen[s] = true
			}
		}
	}
	return scopes
}
func (f Facts) Keys() []string {
	var keys []string
	for _, s := range f.scopes() {
		keys = append(keys, s.PolicyKey())
	}
	return keys
}

type assigned struct {
	name    string
	setter  Scope
	role    Scope
	minimum Level
	admin   bool
}

func (s Snapshot) assignments(f Facts) []assigned {
	var rules []assigned
	if f.Admin {
		platform := s.Path(PlatformScope())[0]
		if min := platform.RequirementsAt(s.Effective(PlatformScope()), "super_admin"); min != "" {
			rules = append(rules, assigned{"super_admin", PlatformScope(), PlatformScope(), min, true})
		}
	}
	for _, member := range f.Memberships {
		path := s.Path(member.Scope)
		for i, l := range path {
			min := l.RequirementsAt(Resolve(path[:i+1]).Effective, member.Role)
			if min != "" {
				rules = append(rules, assigned{member.Role, l.Scope, member.Scope, min, false})
			}
		}
	}
	return rules
}

func requirements(rules []assigned) map[Scope]Level {
	out := map[Scope]Level{}
	for _, r := range rules {
		out[r.setter] = stronger(out[r.setter], r.minimum)
	}
	return out
}

// loweredFailure runs in revision order, before recording this edit's
// failures. Only roles already failed by this deadline can clear it.
// Compare the setter's own requirement under the same parent on each
// side, independently of the roles the account still holds.
func (s Snapshot) loweredFailure(t *Timeline, r Revision) bool {
	for _, d := range t.Levels {
		if d.Key != r.Key || len(d.FailedRoles) == 0 {
			continue
		}
		path := s.Path(r.Scope)
		i := len(path) - 1
		next, after := path[i], Resolve(path).Effective
		path[i].Spec = r.Before
		prior, before := path[i], Resolve(path).Effective
		return slices.ContainsFunc(d.FailedRoles, func(role string) bool {
			return next.RequirementsAt(after, role).rank() < prior.RequirementsAt(before, role).rank()
		})
	}
	return false
}

func (s Snapshot) at(f Facts, t Timeline, now time.Time) Policy {
	top := s.Effective(PlatformScope())
	p := Policy{local: map[Scope]PolicySpec{}, Platform: top.Acceptance(), broken: top.Broken, Levels: map[Scope]Acceptance{}, awards: t.Awards}
	for _, scope := range f.scopes() {
		p.local[scope] = s.Current[scope.PolicyKey()].Policy
		if scope.Kind != ScopePlatform {
			p.Levels[scope] = s.Effective(scope).Acceptance()
		}
	}
	return p
}

// inventoryFloor judges credentials available to the account, independent
// of the proofs a particular session or PAT presented.
func (p Policy) inventoryFloor(f Facts, scope Scope, now time.Time) Level {
	e := evaluation{Request: Request{Account: f.Account, Policy: p, Now: now}, gate: compiled}
	for _, min := range []Level{PhishingResistant, AAL2, AAL1} {
		if len(e.offers(Requirement{Scope: scope, Minimum: min})) != 0 {
			return min
		}
	}
	return ""
}
func capped(l, limit Level) Level {
	if l.rank() > limit.rank() {
		return limit
	}
	return l
}

// ApplyLoss runs under the same account transaction as the change.
func (s Snapshot) ApplyLoss(t *Timeline, before, after Facts, now time.Time, cause Loss) {
	p, q := s.at(before, *t, now), s.at(after, *t, now)
	grace := s.Effective(PlatformScope()).Grace()
	rules := s.assignments(after)
	for setter, min := range requirements(rules) {
		prev := capped(p.inventoryFloor(before, setter, now), min)
		met := q.inventoryFloor(after, setter, now)
		d := t.deadline(setter.PolicyKey())
		d.Advance(Transition{assignments: rules, At: now, Grace: grace, Required: min, Met: met, PreviouslyMet: prev, Cause: cause, Historical: true})
	}
}

// At a hold boundary, only a loss caused by that boundary can make the
// date binding. A different setter's later hold never restarts this one.
func (s Snapshot) expire(t *Timeline, f Facts, until, armedAt time.Time) {
	var times []time.Time
	for _, a := range t.Awards {
		if !a.Until.After(until) && !slices.Contains(times, a.Until) {
			times = append(times, a.Until)
		}
	}
	slices.SortFunc(times, time.Time.Compare)
	for _, at := range times {
		if !armedAt.IsZero() && !at.Before(armedAt) {
			p := s.at(f, *t, at)
			rules := s.assignments(f)
			for setter, min := range requirements(rules) {
				prev := capped(p.inventoryFloor(f, setter, at.Add(-time.Nanosecond)), min)
				met := p.inventoryFloor(f, setter, at)
				if prev.rank() > met.rank() {
					t.deadline(setter.PolicyKey()).Advance(Transition{assignments: rules, At: at, Grace: s.Effective(PlatformScope()).Grace(), Required: min, Met: met, PreviouslyMet: prev, Cause: HoldEnd, Historical: true})
				}
			}
		}
		t.Awards = slices.DeleteFunc(t.Awards, func(a Award) bool { return !a.Until.After(at) })
	}
}
