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
	// holdEnd reads the hold date a deadline starting now dates from
	// (Snapshot.holdEnded); nil or zero when none does.
	holdEnd func() time.Time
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
		} else if x.holdEnd != nil {
			if hd := x.holdEnd(); !hd.IsZero() {
				d.Due = hd
			}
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
	if d.TakenMinimum != "" && !x.At.Before(d.Taken) {
		// Only held factors lift a date taken back (Met above), and none
		// carries less than aal2 (NewGate): it binds at aal2 at least, so
		// the mailbox, which meets aal1 alone, never satisfies it and the
		// account stays restricted until a held factor meets that minimum
		// again (§4; the model's met_min).
		floor = stronger(floor, stronger(d.TakenMinimum, AAL2))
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
	// StepUpArmed is the step-up arming read once with these facts: the
	// gate, the floors and the replay judge a link's multi-factor proof on
	// this one observation.
	StepUpArmed bool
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
	p := Policy{local: map[Scope]PolicySpec{}, Platform: top.Acceptance(), broken: top.Broken, Levels: map[Scope]Acceptance{}, awards: t.Awards,
		reopened: s.Current[PlatformScope().PolicyKey()].Policy.ProviderClasses}
	for _, scope := range f.scopes() {
		p.local[scope] = layerSpec(scope, s.Current[scope.PolicyKey()].Policy)
		if scope.Kind != ScopePlatform {
			p.Levels[scope] = s.Effective(scope).Acceptance()
		}
	}
	return p
}

// inventoryFloor judges credentials available to the account, independent
// of the proofs a particular session or PAT presented, under required, the
// setter's requirement in force: below it only held factors count, so the
// mailbox never floors a requirement it does not meet in full (Rule 9).
func (p Policy) inventoryFloor(f Facts, scope Scope, now time.Time, required Level) Level {
	e := evaluation{Request: Request{Account: f.Account, Policy: p, Now: now, StepUpArmed: f.StepUpArmed}, gate: compiled, memo: &memo{}}
	for _, min := range []Level{PhishingResistant, AAL2, AAL1} {
		if len(e.floorOffers(Requirement{Scope: scope, Minimum: min}, required)) != 0 {
			return min
		}
	}
	return ""
}

// minima lists the distinct minimum levels setter's rules hold the account
// to.
func minima(rules []assigned, setter Scope) []Level {
	var out []Level
	for _, r := range rules {
		if r.setter == setter && !slices.Contains(out, r.minimum) {
			out = append(out, r.minimum)
		}
	}
	return out
}

// metFor is what the account meets a requirement of minimum at, at the
// setting level scope: the minimum when it meets it in full, the mailbox
// included where it counts, else what its held factors meet below it, the
// grace floor (ADR-191 §4; the model's met_level).
func (p Policy) metFor(f Facts, scope Scope, now time.Time, minimum Level) Level {
	return capped(p.inventoryFloor(f, scope, now, minimum), minimum)
}

// metLevels lists, strongest first, what the account meets each of scope's
// requirements mins at (metFor), leaving out what meets none.
func (p Policy) metLevels(f Facts, scope Scope, now time.Time, mins []Level) []Level {
	var out []Level
	for _, m := range mins {
		if met := p.metFor(f, scope, now, m); met != "" && !slices.Contains(out, met) {
			out = append(out, met)
		}
	}
	slices.SortFunc(out, func(a, b Level) int { return b.rank() - a.rank() })
	return out
}

// lostLevel is the strongest level a change took from scope's requirements
// mins: for each requirement, what the account met it at before (p and its
// facts pf at pt) when it meets it at less after (q, qf at qt). A level's
// requirements are judged each on its own: losing what the mailbox met in
// full is a loss inside another requirement's grace too (ADR-191 §4). Empty
// when the change took nothing.
func lostLevel(p Policy, pf Facts, pt time.Time, q Policy, qf Facts, qt time.Time, scope Scope, mins []Level) Level {
	var lost Level
	for _, m := range mins {
		if before := p.metFor(pf, scope, pt, m); q.metFor(qf, scope, qt, m).rank() < before.rank() {
			lost = stronger(lost, before)
		}
	}
	return lost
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
		lost := lostLevel(p, before, now, q, after, now, setter, minima(rules, setter))
		met := q.inventoryFloor(after, setter, now, min)
		d := t.deadline(setter.PolicyKey())
		d.Advance(Transition{assignments: rules, At: now, Grace: grace, Required: min, Met: met, PreviouslyMet: lost, Cause: cause, Historical: true, holdEnd: s.holdEnded(t, after, setter, rules)})
	}
}

// holdEnded reads the latest hold date passed of a rise on setter's path
// (Timeline.Ended), when the account met every requirement setter's rules
// hold it to now until then, the holds still running counting and a passed
// one only for a requirement it met in full at its rise (Award.Met): the
// hold was the grace, so a deadline those requirements start dates from it,
// and no promotion, raise or return after it buys a grace (ADR-191 §4; the
// model's Timeline.hold_end and World fails_only_by_hold_end). Zero
// otherwise; a hold date passed before requirements were armed leaves none
// (expire).
func (s Snapshot) holdEnded(t *Timeline, f Facts, setter Scope, rules []assigned) func() time.Time {
	return func() time.Time {
		path := setter.PolicyPath()
		var hd time.Time
		for _, a := range t.Ended {
			if a.Until.After(hd) && slices.ContainsFunc(path, func(l Scope) bool { return l.PolicyKey() == a.Setter }) {
				hd = a.Until
			}
		}
		mins := minima(rules, setter)
		if hd.IsZero() || len(mins) == 0 {
			return time.Time{}
		}
		p := s.at(f, *t, hd)
		for _, m := range mins {
			p.awards = slices.Clone(t.Awards)
			for _, a := range t.Ended {
				if slices.Contains(a.Met, m) {
					p.awards = append(p.awards, a)
				}
			}
			if p.metFor(f, setter, hd.Add(-time.Nanosecond), m) != m {
				return time.Time{}
			}
		}
		return hd
	}
}

// At a hold boundary, only a loss caused by that boundary can make the
// date binding. A different setter's later hold never restarts this one.
// The holds a passed date ends stay in Ended until a later one of the same
// rising level passes, another level's leaving them, so a requirement
// entering force after it is judged at it too (holdEnded); a date passed
// before requirements were armed keeps none (ADR-191 §4: the grace from the
// first armed evaluation).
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
				if lost := lostLevel(p, f, at.Add(-time.Nanosecond), p, f, at, setter, minima(rules, setter)); lost != "" {
					met := p.inventoryFloor(f, setter, at, min)
					t.deadline(setter.PolicyKey()).Advance(Transition{assignments: rules, At: at, Grace: s.Effective(PlatformScope()).Grace(), Required: min, Met: met, PreviouslyMet: lost, Cause: HoldEnd, Historical: true})
				}
			}
		}
		var ended []Award
		var setters []string
		t.Awards = slices.DeleteFunc(t.Awards, func(a Award) bool {
			if a.Until.After(at) {
				return false
			}
			ended = append(ended, a)
			setters = append(setters, a.Setter)
			return true
		})
		if armedAt.IsZero() || at.Before(armedAt) {
			ended = nil
		}
		t.Ended = append(slices.DeleteFunc(t.Ended, func(a Award) bool { return slices.Contains(setters, a.Setter) }), ended...)
	}
}
