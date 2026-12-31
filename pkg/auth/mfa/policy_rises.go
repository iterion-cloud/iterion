package mfa

import (
	"maps"
	"slices"
	"time"
)

// A withdrawal belongs to its setter even when an ancestor already
// excludes the same choice. A nil child list excludes nothing of its own.
type choice struct{ field, value string }

func exclusions[T ~string](out map[choice]bool, field string, allowed, domain []T) {
	if allowed == nil {
		return
	}
	for _, v := range domain {
		if !slices.Contains(allowed, v) {
			out[choice{field, string(v)}] = true
		}
	}
}

// layerSpec reads a level's own policy as the gate applies it: the
// platform's stands over the compiled defaults, so an unset list there is
// the compiled default, which refuses a method outside it (the email OTP).
// A lower level's unset list inherits and refuses nothing of its own.
func layerSpec(scope Scope, p PolicySpec) PolicySpec {
	if scope.Kind == ScopePlatform {
		return Resolve([]Layer{{Scope: scope, Spec: p}}).Effective
	}
	return p
}

// excludedChoices lists the choices p refuses at scope; its methods list is
// judged over methods, the domain its setter can refuse (methodDomain).
func (p PolicySpec) excludedChoices(scope Scope, methods []Kind) map[choice]bool {
	p = layerSpec(scope, p)
	out := map[choice]bool{}
	exclusions(out, "primaries", p.Primaries, []Kind{KindPassword, KindLink})
	exclusions(out, "methods", p.Methods, methods)
	exclusions(out, "classes", p.Classes, slices.Concat(secondClasses, publicClasses))
	exclusions(out, "algorithms", p.Algorithms, secondAlgorithms)
	exclusions(out, "totp_algorithms", p.TOTPAlgorithms, []string{SHA512, SHA1})
	exclusions(out, "passwordless_classes", p.PasswordlessClasses, publicClasses)
	exclusions(out, "passwordless_algorithms", p.PasswordlessAlgorithms, publicAlgorithms)
	if p.RequirePQTransport != nil && *p.RequirePQTransport {
		out[choice{"require_pq_transport", "classical"}] = true
	}
	return out
}

// levelChoice is a choice a level's own policy refuses.
type levelChoice struct {
	key string
	choice
}

// heldChoice is the hold a rise earned: index is its revision in Changes,
// until its hold date.
type heldChoice struct {
	index int
	until time.Time
}

// rises replays s.Changes oldest first, from the state before them, each
// revision judged under the parent it was written under at its own time
// (methodDomain), and returns every choice still refused by the rise that
// refused it, with that rise's hold date. Changes holds every revision of
// the levels it covers.
func (s Snapshot) rises() map[levelChoice]heldChoice {
	work := Snapshot{Current: maps.Clone(s.Current)}
	for _, r := range slices.Backward(s.Changes) {
		work.Current[r.Key] = Revision{Key: r.Key, Scope: r.Scope, Revision: r.Revision - 1, Policy: r.Before}
	}
	held := map[levelChoice]heldChoice{}
	for i, r := range s.Changes {
		domain := work.methodDomain(r.Scope, r.At, held)
		work.Current[r.Key] = r
		before, after := r.Before.excludedChoices(r.Scope, domain), r.Policy.excludedChoices(r.Scope, domain)
		for c := range before {
			if !after[c] {
				delete(held, levelChoice{r.Key, c})
			}
		}
		if !r.HoldUntil.After(r.At) {
			continue
		}
		for c := range after {
			if !before[c] {
				held[levelChoice{r.Key, c}] = heldChoice{i, r.HoldUntil}
			}
		}
	}
	return held
}

// methodDomain is the methods a setter at scope can refuse: every method a
// policy can name for the platform, whose allowance widens and whose removal
// rises, and below it what its parent allows, so a list never refuses what
// its parent does not allow. A method an ancestor refused under a hold still
// running at `at` still counts there (ADR-191 §2 Rule 7): the parent allows
// it until that hold date, and a level refusing it meanwhile makes a rise
// of its own.
func (s Snapshot) methodDomain(scope Scope, at time.Time, held map[levelChoice]heldChoice) []Kind {
	if scope.Kind == ScopePlatform {
		return policyMethods
	}
	path := scope.PolicyPath()
	ancestors := path[:len(path)-1]
	var out []Kind
	for _, m := range policyMethods {
		refused := slices.ContainsFunc(ancestors, func(level Scope) bool {
			methods := layerSpec(level, s.Current[level.PolicyKey()].Policy).Methods
			h, holds := held[levelChoice{level.PolicyKey(), choice{"methods", string(m)}}]
			running := holds && h.until.After(at)
			return methods != nil && !slices.Contains(methods, m) && !running
		})
		if !refused {
			out = append(out, m)
		}
	}
	return out
}

// CompareAt checks the independent requirement, not just the value
// displayed after the merge. A local minimum can bind through inherited
// required=true. Removing it also removes the local trust check. Both sides
// judge their exclusions over one parent, the one the edit lands under at
// at, the edit's time; after.Changes holds the history of scope's ancestors,
// whose running holds that parent still allows.
func CompareAt(before, after Snapshot, scope Scope, at time.Time) ([]string, bool) {
	prev, next := before.Effective(scope), after.Effective(scope)
	_, proof := Compare(scope, prev, next)
	old := Layer{Scope: scope, Spec: before.Current[scope.PolicyKey()].Policy}
	cur := Layer{Scope: scope, Spec: after.Current[scope.PolicyKey()].Policy}
	domain := after.methodDomain(scope, at, after.rises())
	prior, now := old.Spec.excludedChoices(scope, domain), cur.Spec.excludedChoices(scope, domain)
	var rises []string
	for c := range now {
		if !prior[c] && !slices.Contains(rises, c.field) {
			rises = append(rises, c.field)
		}
	}
	slices.Sort(rises)
	for c := range prior {
		if !now[c] {
			proof = true
		}
	}
	for _, role := range roleKeys {
		a, b := old.RequirementsAt(prev, role), cur.RequirementsAt(next, role)
		if b.rank() < a.rank() || b != "" && (a != b || len(rises) > 0) && !next.CanMeetAt(scope, b) {
			proof = true
		}
	}
	return rises, proof || dropsUnknownRule(old.Spec, cur.Spec)
}

// dropsUnknownRule reports whether next leaves out a role's or a category's
// rule that old holds and this binary does not know (ValidateEdit keeps the
// others as they are). It cannot tell what the rule asks, so dropping it reads
// as a loosening, at any level.
func dropsUnknownRule(old, next PolicySpec) bool {
	for k := range old.Roles {
		if _, kept := next.Roles[k]; !kept && !slices.Contains(roleKeys, k) {
			return true
		}
	}
	for k := range old.Categories {
		if _, kept := next.Categories[k]; !kept && !slices.Contains(categories, k) {
			return true
		}
	}
	return false
}

// ActiveHolds reports the original date for each still excluded choice.
// A partial reopening may leave a different choice on the same field held.
// Each revision is judged under the parent it was written under, as
// CompareAt judged it (rises).
func (s Snapshot) ActiveHolds(now time.Time) []Hold {
	fields := map[int][]string{}
	for it, h := range s.rises() {
		if h.until.After(now) && !slices.Contains(fields[h.index], it.field) {
			fields[h.index] = append(fields[h.index], it.field)
		}
	}
	var out []Hold
	for i, r := range s.Changes {
		if len(fields[i]) > 0 {
			slices.Sort(fields[i])
			out = append(out, Hold{Scope: r.Key, Until: r.HoldUntil, Fields: fields[i]})
		}
	}
	return out
}
