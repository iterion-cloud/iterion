package mfa

import (
	"maps"
	"slices"
	"time"
)

// Replay walks only the unseen revisions of the account's setters. A
// personal writer drains them against its pre-change facts in the same act.
func (s Snapshot) Replay(t *Timeline, f Facts, now, armedAt time.Time) {
	if len(s.Changes) == 0 {
		s.expire(t, f, now, armedAt)
		return
	}
	work := Snapshot{Current: maps.Clone(s.Current)}
	for _, r := range slices.Backward(s.Changes) {
		work.Current[r.Key] = Revision{Key: r.Key, Scope: r.Scope, Revision: r.Revision - 1, Policy: r.Before}
	}
	for _, r := range s.Changes {
		work.expire(t, f, r.At, armedAt)
		old := work.at(f, *t, r.At)
		previous := requirements(work.assignments(f))
		work.Current[r.Key] = r
		old.awards = slices.Clone(t.Awards)
		t.Awards = slices.DeleteFunc(t.Awards, func(a Award) bool {
			c, ok := f.Account.find(a.ID)
			if !ok || c.Version != a.Version {
				return true
			}
			if slices.Contains(r.Policy.Broken, c.Class) {
				return true
			}
			return a.Setter == r.Key && !slices.Contains(r.Policy.excluded(c.Proof(r.At)), a.Field)
		})
		next := work.at(f, *t, r.At)
		rules := work.assignments(f)
		current := requirements(rules)
		lowered := work.loweredFailure(t, r)
		scopes := f.scopes()
		// A departed account has no active requirements at its old setter.
		// Its own lowering can clear the debt, but never awards a new hold.
		if lowered && !slices.Contains(scopes, r.Scope) {
			scopes = append(scopes, r.Scope)
		}
		for _, scope := range scopes {
			if !scope.includes(r.Scope) {
				continue
			}
			prevFloor := capped(old.inventoryFloor(f, scope, r.At), previous[scope])
			if len(r.Fields) > 0 && r.At.Before(r.HoldUntil) {
				work.award(t, f, scope, prevFloor, old, next, r)
			}
			next.awards = t.Awards
			if armedAt.IsZero() || r.At.Before(armedAt) {
				continue
			}
			met := next.inventoryFloor(f, scope, r.At)
			lower := scope == r.Scope && lowered
			if !lower && previous[scope] == "" && current[scope] == "" {
				continue
			}
			cause := Evaluation
			if !subset(r.Policy.Broken, r.Before.Broken) {
				cause = Break
			} else if len(r.Fields) > 0 && r.At.Equal(r.HoldUntil) {
				// No award is issued for zero grace. An actual loss
				// still binds at the withdrawal, even on a later read.
				cause = HoldEnd
			}
			d := t.deadline(scope.PolicyKey())
			d.Advance(Transition{assignments: rules, At: r.At, Grace: work.Effective(PlatformScope()).Grace(), Required: current[scope], PreviouslyMet: prevFloor, Met: met, Cause: cause, Lowered: lower, Historical: true})
		}
		t.Through = max(t.Through, r.Sequence)
	}
	work.expire(t, f, now, armedAt)
}

// A hold excuses exactly one filter on one path. Reopening cancels
// that filter's award, so a later withdrawal can have its own date.
func (p PolicySpec) excluded(proof Proof) []string {
	var fields []string
	if proof.Method.primary() {
		if proof.Method != KindStandIn && p.Primaries != nil && !slices.Contains(p.Primaries, proof.Method) {
			return []string{"primaries"}
		}
		return nil
	}
	if p.Methods != nil && !slices.Contains(p.Methods, proof.Method) {
		fields = append(fields, "methods")
	}
	if p.Classes != nil && !slices.Contains(p.Classes, proof.Class) {
		fields = append(fields, "classes")
	}
	if p.Algorithms != nil && !slices.Contains(p.Algorithms, proof.Algorithm) {
		fields = append(fields, "algorithms")
	}
	if proof.Method == KindTOTP && p.TOTPAlgorithms != nil && !slices.Contains(p.TOTPAlgorithms, proof.Algorithm) {
		fields = append(fields, "totp_algorithms")
	}
	if p.RequirePQTransport != nil && *p.RequirePQTransport && proof.Transport != TransportPQ {
		fields = append(fields, "require_pq_transport")
	}
	return fields
}

func (s Snapshot) award(t *Timeline, f Facts, scope Scope, minimum Level, old, next Policy, r Revision) {
	var eligible []string
	if minimum != "" {
		e := evaluation{Request: Request{Account: f.Account, Policy: old, Now: r.At}, gate: compiled}
		eligible = e.offers(Requirement{Scope: scope, Minimum: minimum})
	}
	for _, c := range f.Account.Credentials {
		if c.Unusable || slices.Contains(next.broken, c.Class) {
			continue
		}
		met := minimum
		if !slices.Contains(eligible, c.ID) {
			met = ""
		}
		if scope.Kind != ScopePlatform && met == "" {
			continue
		}
		proof := c.Proof(r.At)
		if !old.acceptedAt(proof, scope, met, r.At) {
			continue
		}
		before := r.Before.excluded(proof)
		for _, field := range r.Policy.excluded(proof) {
			if slices.Contains(before, field) {
				continue
			}
			t.Awards = append(t.Awards, Award{Setter: r.Key, Field: field, At: scope.PolicyKey(), ID: c.ID, Version: c.Version, Minimum: met, Until: r.HoldUntil})
		}
	}
}

func (p Policy) acceptedAt(proof Proof, scope Scope, minimum Level, now time.Time) bool {
	return p.acceptedFor(proof, Requirement{Scope: scope, Minimum: minimum}, now)
}
func (p Policy) acceptedFor(proof Proof, req Requirement, now time.Time) bool {
	if slices.Contains(p.broken, proof.Class) {
		return false
	}
	scope := req.Scope
	if scope.Kind == ScopeAccount {
		scope = PlatformScope()
	}
	origin := scope
	if req.origin.Kind != "" {
		origin = req.origin
	}
	if p.Platform.accepts(proof) && (scope.OrgID == "" || p.Levels[ScopeForOrg(scope.OrgID)].accepts(proof)) && (scope.Kind != ScopeTeam || p.Levels[scope].accepts(proof)) {
		return true
	}
	if len(p.awards) == 0 || p.local == nil {
		return false
	}
	denied := false
	for _, level := range scope.PolicyPath() {
		for _, field := range p.local[level].excluded(proof) {
			denied = true
			if !slices.ContainsFunc(p.awards, func(a Award) bool {
				return a.Setter == level.PolicyKey() && a.Field == field && a.At == origin.PolicyKey() && a.ID == proof.FactorID && a.Version == proof.FactorVersion && req.Minimum.rank() <= a.Minimum.rank() && now.Before(a.Until)
			}) {
				return false
			}
		}
	}
	return denied
}

// Enrolment first filters by platform acceptance. A holder can then
// admit a complete tuple and a category setter can add an accepted tuple.
func (s Snapshot) Enrolment(f Facts, t Timeline, now time.Time) []Acceptance {
	top := s.Effective(PlatformScope()).Acceptance()
	holders := map[Scope]bool{}
	for _, r := range s.assignments(f) {
		if r.admin || !t.Exemption.ExpiresAt.After(now) {
			holders[r.setter] = true
		}
	}
	if len(holders) == 0 || holders[PlatformScope()] {
		return []Acceptance{top}
	}
	for _, scope := range f.scopes() {
		for _, c := range s.Current[scope.PolicyKey()].Policy.Categories {
			if c.Minimum != "" {
				holders[scope] = true
			}
		}
	}
	var out []Acceptance
	for scope := range holders {
		out = append(out, s.Effective(scope).Acceptance())
	}
	return out
}
func (p Policy) CanEnrol(proof Proof) bool {
	if p.enrolment == nil {
		return p.Platform.accepts(proof)
	}
	return slices.ContainsFunc(p.enrolment, func(a Acceptance) bool { return a.accepts(proof) })
}
func (p Policy) TOTPAllowed(alg string, transport Transport) bool {
	class := Symmetric
	if alg == SHA1 {
		class = SymmetricLegacy
	}
	return (alg == SHA1 || alg == SHA512) && p.CanEnrol(Proof{Method: KindTOTP, Algorithm: alg, Class: class, Transport: transport})
}

// Category resolves the strongest achievable minimum and shortest age.
// The pre-step-up gate continues to cap always-required acts at their
// compiled age and refuses PATs independently of these display fields.
func (s Snapshot) Category(f Facts, dest Scope, cat Category) CategoryRule {
	scopes := dest.PolicyPath()
	if dest.Kind == ScopeAccount {
		scopes = f.scopes()
	}
	var out CategoryRule
	for _, scope := range scopes {
		spec := s.Effective(scope)
		c := spec.Categories[cat]
		if c.MaxAgeSeconds != nil && *c.MaxAgeSeconds > 0 && (out.MaxAgeSeconds == nil || *out.MaxAgeSeconds > *c.MaxAgeSeconds) {
			out.MaxAgeSeconds = c.MaxAgeSeconds
		}
		if dest.Kind != ScopeAccount || spec.CanMeet(c.Minimum) {
			out.Minimum = stronger(out.Minimum, c.Minimum)
		}
	}
	return out
}

func (r assigned) applies(scope Scope) bool {
	return r.admin || scope.Kind == ScopeAccount || scope.includes(r.role)
}
func (s Snapshot) ResolveFor(t *Timeline, f Facts, dest Scope, cat Category, now, armedAt time.Time) (Policy, Guidance) {
	p := s.at(f, *t, now)
	p.asOf = now
	p.enrolment = s.Enrolment(f, *t, now)
	eff := s.Effective(dest)
	p.OnRisk = eff.Mode == "on_risk"
	p.RiskRules = slices.Clone(eff.RiskRules)
	if eff.RememberSeconds != nil {
		p.Remember = time.Duration(*eff.RememberSeconds) * time.Second
	}
	info := Guidance{UserID: t.UserID, Armed: !armedAt.IsZero(), Mode: eff.Mode, AllowedTOTP: []string{}}
	if info.Mode == "" {
		info.Mode = "every_login"
	}
	for _, alg := range []string{SHA512, SHA1} {
		if p.TOTPAllowed(alg, TransportPQ) {
			info.AllowedTOTP = append(info.AllowedTOTP, alg)
			if !p.TOTPAllowed(alg, TransportClassical) {
				info.TOTPRequiresPQ = append(info.TOTPRequiresPQ, alg)
			}
		}
	}
	info.RequirePQTransport = len(info.AllowedTOTP) > 0 && len(info.AllowedTOTP) == len(info.TOTPRequiresPQ)
	if cat != "" {
		p.ageCategory = cat
		rule := s.Category(f, dest, cat)
		p.Minimum = rule.Minimum
		if rule.MaxAgeSeconds != nil {
			p.MaximumAge = time.Duration(*rule.MaxAgeSeconds) * time.Second
		}
	}
	rules := s.assignments(f)
	for _, r := range rules {
		if r.applies(dest) {
			p.LandingRequired = true
			break
		}
	}
	if armedAt.IsZero() {
		return p, info
	}
	all := requirements(rules)
	floors := map[Scope]Level{}
	for _, r := range rules {
		if !r.applies(dest) {
			continue
		}
		if _, ok := floors[r.setter]; !ok {
			d := t.deadline(r.setter.PolicyKey())
			met := p.inventoryFloor(f, r.setter, now)
			floors[r.setter] = d.Advance(Transition{assignments: rules, At: now, Grace: s.Effective(PlatformScope()).Grace(), Required: all[r.setter], Met: met})
		}
		if !r.admin && now.Before(t.Exemption.ExpiresAt) {
			continue
		}
		scope := r.setter
		if dest.Kind == ScopeAccount && !r.admin {
			if !s.Effective(r.setter).CanMeet(r.minimum) {
				continue
			}
			scope = AccountScope()
		}
		floor := capped(floors[r.setter], r.minimum)
		if floor.rank() < r.minimum.rank() {
			d := t.deadline(r.setter.PolicyKey())
			due := d.Due
			if !d.Taken.IsZero() && r.minimum.rank() <= d.TakenMinimum.rank() {
				due = d.Taken
			}
			warning := Warning{r.setter.PolicyKey(), r.minimum, due}
			if due.After(now) && !slices.Contains(info.Warnings, warning) {
				info.Warnings = append(info.Warnings, warning)
			}
		}
		if floor != "" {
			req := Requirement{Scope: scope, Minimum: floor}
			if scope.Kind == ScopeAccount {
				req.origin = r.setter
			}
			if !slices.Contains(p.Binding, req) {
				p.Binding = append(p.Binding, req)
			}
		}
	}
	return p, info
}
