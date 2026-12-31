package mfa

import (
	"maps"
	"slices"
	"time"
)

// Replay walks only the unseen revisions of the account's setters and the
// unseen trust changes of its linked providers, merged in sequence order (a
// single counter allocates both). A personal writer drains them against
// its pre-change facts in the same act.
//
// Each trust change applies at its own At to the links of its provider
// born before it (Sequence > IdPTrust.From), and a loss it causes is dated
// there (EligibilityLoss): re-evaluating current trust never dates one.
//
// I-T11: Replay never writes through f. It walks a working copy w whose
// IdPTrust map is replaced, never mutated (Account.withIdPTrust), so after
// it returns the caller's facts, which ResolveFor and Evaluate read next,
// still hold the live assessment, and each change's before state is the
// state before that change, never its after. A revision merged into the
// walk is judged on w, the trust state at its own sequence.
func (s Snapshot) Replay(t *Timeline, f Facts, now, armedAt time.Time) {
	if len(s.Changes) == 0 && len(s.Trust) == 0 {
		s.expire(t, f, now, armedAt)
		return
	}
	work := Snapshot{Current: maps.Clone(s.Current)}
	for _, r := range slices.Backward(s.Changes) {
		work.Current[r.Key] = Revision{Key: r.Key, Scope: r.Scope, Revision: r.Revision - 1, Policy: r.Before}
	}
	w := f
	w.Account = w.Account.withIdPTrust(func(_ string, lt IdPTrust) (IdPTrust, bool) {
		for _, e := range s.Trust {
			if e.Key == lt.Key && e.Sequence > lt.From {
				return overlayTrust(lt, e.Before), true
			}
		}
		return lt, false
	})
	revisions, changes := s.Changes, s.Trust
	for len(revisions) > 0 || len(changes) > 0 {
		if len(changes) == 0 || len(revisions) > 0 && revisions[0].Sequence < changes[0].Sequence {
			r := revisions[0]
			revisions = revisions[1:]
			work.replayRevision(t, w, r, armedAt)
			t.Through = max(t.Through, r.Sequence)
			continue
		}
		e := changes[0]
		changes = changes[1:]
		work.expire(t, w, e.At, armedAt)
		before := w
		w.Account = w.Account.withIdPTrust(func(_ string, lt IdPTrust) (IdPTrust, bool) {
			if e.Key != lt.Key || e.Sequence <= lt.From {
				return lt, false
			}
			return overlayTrust(lt, e.After), true
		})
		if !armedAt.IsZero() && !e.At.Before(armedAt) {
			work.ApplyLoss(t, before, w, e.At, EligibilityLoss)
		}
		t.Through = max(t.Through, e.Sequence)
	}
	work.expire(t, w, now, armedAt)
}

// overlayTrust is lt with the trust state st replayed onto it, built from
// scratch: the state's standing (kept only where the current read's
// records-armed and writer terms held), its bound issuer, binding digest,
// epoch, family, transport and a deep copy of its required_amr. The key,
// the change cursor, the birth cursor, the on-history read and the
// operator's word on plaintext stay the current read's.
func overlayTrust(lt IdPTrust, st TrustState) IdPTrust {
	return IdPTrust{
		Key: lt.Key, ChangeSeq: lt.ChangeSeq, From: lt.From, OnHistory: lt.OnHistory, Assessable: lt.Assessable,
		Flagged: st.Standing && lt.Assessable,
		Issuer:  st.Binding.Issuer, Binding: st.Binding.Digest(), Epoch: st.Epoch,
		Family: st.Family, RequiredAMR: cloneAMR(st.RequiredAMR),
		TransportOK: BindingHTTPS(st.Binding) || lt.PlaintextAllowed, PlaintextAllowed: lt.PlaintextAllowed,
	}
}

// replayRevision replays one policy revision r against the facts f, the
// trust state at its sequence.
func (s Snapshot) replayRevision(t *Timeline, f Facts, r Revision, armedAt time.Time) {
	s.expire(t, f, r.At, armedAt)
	old := s.at(f, *t, r.At)
	previousRules := s.assignments(f)
	previous := requirements(previousRules)
	s.Current[r.Key] = r
	old.awards = slices.Clone(t.Awards)
	// A hold whose date passed ends with its credential, a break or a
	// reopening of its filter as a running one does: a later rise of
	// that filter dates from its own hold (the model's reopen).
	cancelled := func(a Award) bool {
		c, ok := f.Account.find(a.ID)
		if !ok || !a.names(c.ID, c.Version, c.Method) {
			return true
		}
		if brokenClass(r.Policy.Broken, c.Method, c.Class) {
			return true
		}
		return a.Setter == r.Key && !slices.Contains(layerSpec(r.Scope, r.Policy).excluded(c.Proof(r.At)), a.Field)
	}
	t.Awards = slices.DeleteFunc(t.Awards, cancelled)
	t.Ended = slices.DeleteFunc(t.Ended, cancelled)
	next := s.at(f, *t, r.At)
	rules := s.assignments(f)
	current := requirements(rules)
	lowered := s.loweredFailure(t, r)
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
		if len(r.Fields) > 0 && r.At.Before(r.HoldUntil) {
			s.award(t, f, scope, minima(previousRules, scope), old, next, r)
		}
		next.awards = t.Awards
		if armedAt.IsZero() || r.At.Before(armedAt) {
			continue
		}
		met := next.inventoryFloor(f, scope, r.At, current[scope])
		// What this edit took, each requirement in force judged before
		// and after it, as the model reads a break and a hold's end.
		lost := lostLevel(old, f, r.At, next, f, r.At, scope, minima(rules, scope))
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
		} else if reopenNarrowed(r.Before, r.Policy) {
			// A reopen withdrawn takes its classes back at once.
			cause = EligibilityLoss
		}
		d := t.deadline(scope.PolicyKey())
		d.Advance(Transition{assignments: rules, At: r.At, Grace: s.Effective(PlatformScope()).Grace(), Required: current[scope], PreviouslyMet: lost, Met: met, Cause: cause, Lowered: lower, Historical: true, holdEnd: s.holdEnded(t, f, scope, rules)})
	}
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
	if compiled.mailAnchored(proof.Method) {
		// Only the method filters a mailbox proof (Acceptance.accepts).
		return fields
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

// award issues a rise's hold to each credential that met a minimum level
// of scope's requirements mins before the rise, at the strongest of the
// setter's met levels its fresh pair met, and names the minima it met in
// full (ADR-191 §4: the factor counts for every minimum level of that
// setting level it met).
func (s Snapshot) award(t *Timeline, f Facts, scope Scope, mins []Level, old, next Policy, r Revision) {
	e := evaluation{Request: Request{Account: f.Account, Policy: old, Now: r.At, StepUpArmed: f.StepUpArmed}, gate: compiled, memo: &memo{}}
	levels := old.metLevels(f, scope, r.At, mins)
	offered := map[Level][]string{}
	for _, l := range slices.Concat(levels, mins) {
		if _, ok := offered[l]; !ok {
			offered[l], _ = e.offers(Requirement{Scope: scope, Minimum: l})
		}
	}
	prior, edited := layerSpec(r.Scope, r.Before), layerSpec(r.Scope, r.Policy)
	visited(len(f.Account.Credentials))
	for _, c := range f.Account.Credentials {
		if c.Unusable || brokenClass(next.broken, c.Method, c.Class) {
			continue
		}
		var met Level
		for _, l := range levels {
			if slices.Contains(offered[l], c.ID) {
				met = l
				break
			}
		}
		var full []Level
		for _, m := range mins {
			if slices.Contains(offered[m], c.ID) {
				full = append(full, m)
			}
		}
		if scope.Kind != ScopePlatform && met == "" {
			continue
		}
		proof := c.Proof(r.At)
		if !old.acceptedAt(proof, scope, met, r.At) {
			continue
		}
		before := prior.excluded(proof)
		for _, field := range edited.excluded(proof) {
			if slices.Contains(before, field) {
				continue
			}
			t.Awards = append(t.Awards, Award{Setter: r.Key, Field: field, At: scope.PolicyKey(), ID: c.ID, Version: c.Version, Minimum: met, Met: slices.Clone(full), Until: r.HoldUntil})
		}
	}
}

func (p Policy) acceptedAt(proof Proof, scope Scope, minimum Level, now time.Time) bool {
	return p.acceptedFor(proof, Requirement{Scope: scope, Minimum: minimum}, now)
}

// brokenClass reports a credential of kind k whose class c a broken list
// names: it counts nowhere (Rule 7). A class judges a second factor, a
// recovery code or a passkey; a mailbox proof is none of them (Acceptance).
func brokenClass(broken []Class, k Kind, c Class) bool {
	return !compiled.mailAnchored(k) && slices.Contains(broken, c)
}

// admits reports whether every level of scope's path accepts proof by its
// resolved policy, no rise's hold needed.
func (p Policy) admits(proof Proof, scope Scope) bool {
	return p.Platform.accepts(proof) && (scope.OrgID == "" || p.Levels[ScopeForOrg(scope.OrgID)].accepts(proof)) && (scope.Kind != ScopeTeam || p.Levels[scope].accepts(proof))
}

func (p Policy) acceptedFor(proof Proof, req Requirement, now time.Time) bool {
	return p.acceptedAmong(proof, req, now, p.awards)
}

// acceptedAmong is acceptedFor where awards holds at least every hold of
// the policy naming the proof's credential.
func (p Policy) acceptedAmong(proof Proof, req Requirement, now time.Time, awards []Award) bool {
	if brokenClass(p.broken, proof.Method, proof.Class) {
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
	if p.admits(proof, scope) {
		return true
	}
	if len(awards) == 0 || p.local == nil {
		return false
	}
	denied := false
	for _, level := range scope.PolicyPath() {
		for _, field := range p.local[level].excluded(proof) {
			denied = true
			visited(len(awards))
			if !slices.ContainsFunc(awards, func(a Award) bool {
				return a.Setter == level.PolicyKey() && a.Field == field && a.At == origin.PolicyKey() && a.names(proof.FactorID, proof.FactorVersion, proof.Method) && req.Minimum.rank() <= a.Minimum.rank() && now.Before(a.Until)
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
// At the account level each level brings the minimum it sets itself,
// judged where it sets it: an ancestor's stronger minimum that level
// cannot meet never takes the place of the level's own (ADR-191 §4).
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
		minimum := c.Minimum
		if dest.Kind == ScopeAccount {
			minimum = layerSpec(scope, s.Current[scope.PolicyKey()].Policy).Categories[cat].Minimum
			if !spec.CanMeetAt(scope, minimum) {
				continue
			}
		}
		out.Minimum = stronger(out.Minimum, minimum)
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
			met := p.inventoryFloor(f, r.setter, now, all[r.setter])
			floors[r.setter] = d.Advance(Transition{assignments: rules, At: now, Grace: s.Effective(PlatformScope()).Grace(), Required: all[r.setter], Met: met, holdEnd: s.holdEnded(t, f, r.setter, rules)})
		}
		if !r.admin && now.Before(t.Exemption.ExpiresAt) {
			continue
		}
		scope := r.setter
		if dest.Kind == ScopeAccount && !r.admin {
			// Rule 9 judges the import at its setting level, where an email
			// OTP may meet it; the account level then counts by the
			// platform policy, where mail never counts. A method a rise
			// excluded counts as refused from the rise, the mailbox aside
			// while its hold keeps it meeting the requirement there: the
			// account level binds while the setting level counts the
			// mailbox, as the model's world binds both or neither.
			if !s.Effective(r.setter).CanMeetAt(r.setter, r.minimum) && !p.mailboxHeld(f, r.setter, now, r.minimum) {
				continue
			}
			scope = AccountScope()
		}
		// Rule 9 and §4: a requirement binds an account that meets it, the
		// mailbox included, and inside the setter's grace at least at its
		// floor, what held factors meet and any debt.
		floor := stronger(capped(floors[r.setter], r.minimum), p.metFor(f, r.setter, now, r.minimum))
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

// mailboxHeld reports whether the account's mailbox counts for a requirement
// of minimum at its setting level scope only under a rise's hold, the path
// no longer allowing the method: until the hold date, for a minimum level it
// met there before the rise (Rule 7, the award). A mailbox the path still
// allows is CanMeetAt's to judge. A held factor needs no such reading: Rule
// 11 asks it at every sign-in.
func (p Policy) mailboxHeld(f Facts, scope Scope, now time.Time, minimum Level) bool {
	visited(len(f.Account.Credentials))
	return slices.ContainsFunc(f.Account.Credentials, func(c Credential) bool {
		proof := c.Proof(now)
		return compiled.mailAnchored(c.Method) && !p.admits(proof, scope) && p.acceptedAt(proof, scope, minimum, now)
	})
}

// names reports whether the award is the hold of credential id at version.
// A mailbox's hold follows the mailbox, whichever address the account holds
// (ADR-191 Rule 1), not the account's credential version its proofs carry:
// a credential act, an address change included, never ends it. Every other
// credential's hold names the version that earned it.
func (a Award) names(id string, version int64, k Kind) bool {
	return a.ID == id && (a.Version == version || compiled.mailAnchored(k))
}
