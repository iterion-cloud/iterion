package mfa

import (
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
func (p PolicySpec) excludedChoices(scope Scope) map[choice]bool {
	if scope.Kind == ScopePlatform {
		p = Resolve([]Layer{{Scope: scope, Spec: p}}).Effective
	}
	out := map[choice]bool{}
	exclusions(out, "primaries", p.Primaries, []Kind{KindPassword, KindLink})
	exclusions(out, "methods", p.Methods, []Kind{KindTOTP, KindRecovery})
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

// CompareAt checks the independent requirement, not just the value
// displayed after the merge. A local minimum can bind through inherited
// required=true. Removing it also removes the local trust check.
func CompareAt(before, after Snapshot, scope Scope) ([]string, bool) {
	prev, next := before.Effective(scope), after.Effective(scope)
	_, proof := Compare(prev, next)
	old := Layer{Scope: scope, Spec: before.Current[scope.PolicyKey()].Policy}
	cur := Layer{Scope: scope, Spec: after.Current[scope.PolicyKey()].Policy}
	prior, now := old.Spec.excludedChoices(scope), cur.Spec.excludedChoices(scope)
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
		if b.rank() < a.rank() || b != "" && (a != b || len(rises) > 0) && !next.CanMeet(b) {
			proof = true
		}
	}
	return rises, proof
}

// ActiveHolds reports the original date for each still excluded choice.
// A partial reopening may leave a different choice on the same field held.
func (s Snapshot) ActiveHolds(now time.Time) []Hold {
	type item struct {
		key string
		choice
	}
	active := map[item]int{}
	for i, r := range s.Changes {
		before, after := r.Before.excludedChoices(r.Scope), r.Policy.excludedChoices(r.Scope)
		for c := range before {
			if !after[c] {
				delete(active, item{r.Key, c})
			}
		}
		if !r.HoldUntil.After(now) {
			continue
		}
		for c := range after {
			if !before[c] {
				active[item{r.Key, c}] = i
			}
		}
	}
	fields := map[int][]string{}
	for it, i := range active {
		if !slices.Contains(fields[i], it.field) {
			fields[i] = append(fields[i], it.field)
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
