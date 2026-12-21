package mfa

import (
	"slices"
	"time"
)

// Acceptance is the resolved method filter, after applicable holds. A nil
// list inherits the compiled choices. An explicit empty list accepts none.
type Acceptance struct {
	Primaries          []Kind
	Methods            []Kind
	Classes            []Class
	Algorithms         []string
	RequirePQTransport bool
}

func (a Acceptance) accepts(p Proof) bool {
	if p.Method.primary() && a.Primaries != nil {
		return p.Method == KindStandIn || slices.Contains(a.Primaries, p.Method)
	}
	if a.Methods != nil && !slices.Contains(a.Methods, p.Method) {
		return false
	}
	return p.Method.primary() || ((a.Classes == nil || slices.Contains(a.Classes, p.Class)) &&
		(a.Algorithms == nil || slices.Contains(a.Algorithms, p.Algorithm)) &&
		(!a.RequirePQTransport || p.Transport == TransportPQ))
}

// Requirement names the level whose trust binds this landing, after
// resolving membership and deadlines. A requirement imported at account
// scope is supplied with AccountScope, a platform one with PlatformScope.
type Requirement struct {
	Scope   Scope
	Minimum Level
	// Account proofs use platform trust. Each imported requirement
	// independently remembers where its withdrawal hold was earned.
	origin Scope
}

// Policy is the resolved input, not a policy store. The compiled zero
// value is optional with a challenge on every login. No age override can
// weaken the defaults for an always-required step-up.
type Policy struct {
	local       map[Scope]PolicySpec
	asOf        time.Time
	awards      []Award
	broken      []Class
	enrolment   []Acceptance
	Platform    Acceptance
	Levels      map[Scope]Acceptance
	Binding     []Requirement
	Minimum     Level
	MaximumAge  time.Duration
	ageCategory Category // Only a resolved category may lift a compiled age.
	// OnRisk is the platform's challenge mode; RiskRules are the rules
	// effective at the landing scope; Remember is the effective
	// remember-device duration, zero when disabled. LandingRequired marks a
	// scope where a level holds the account's role to a requirement, even
	// while its grace runs: on_risk never skips the owed held factor there.
	OnRisk          bool
	RiskRules       []RiskRule
	Remember        time.Duration
	LandingRequired bool
}

func (e evaluation) accepted(p Proof, level Scope) bool {
	if p.Method == KindPassword && e.Account.Marked && e.designatedVersion(p) {
		return e.gate.supports(p)
	}
	return e.gate.supports(p) && e.Policy.acceptedAt(p, level, "", e.Now)
}

func (e evaluation) counts(p Proof, level Scope) bool {
	return e.accepted(p, level) && e.Account.Trusts(level, p.Anchors)
}

func (e evaluation) countsOnPath(p Proof, step bool) bool {
	if e.counts(p, PlatformScope()) {
		return true
	}
	if e.Scope == PlatformScope() {
		return false
	}
	if step && e.counts(p, AccountScope()) {
		return true
	}
	if e.Scope.Kind == ScopeTeam && e.Scope.OrgID != "" && e.counts(p, ScopeForOrg(e.Scope.OrgID)) {
		return true
	}
	return e.counts(p, e.Scope)
}

func (e evaluation) held(c Credential) bool {
	return !c.Method.primary() && !c.Unusable && e.accepted(c.Proof(time.Time{}), PlatformScope())
}

func (e evaluation) heldProof(p Proof) bool {
	c, ok := e.Account.find(p.FactorID)
	return ok && c.Version == p.FactorVersion && c.Method == p.Method && e.held(c)
}

func (e evaluation) heldSecond(req Requirement) bool {
	return slices.ContainsFunc(e.Account.Credentials, func(c Credential) bool {
		return c.Method != KindRecovery && e.held(c) && e.Policy.acceptedFor(c.Proof(e.Now), req, e.Now)
	})
}

func (e evaluation) meets(req Requirement, proofs []Proof) bool {
	var primary, second bool
	for _, p := range proofs {
		if !e.counts(p, req.Scope) || !e.Policy.acceptedFor(p, req, e.Now) {
			continue
		}
		if p.Method.primary() {
			primary = true
		} else if p.Level.rank() >= req.Minimum.rank() &&
			(p.Method != KindRecovery || e.heldSecond(req)) {
			second = true
		}
	}
	return primary && second
}

// An offer is useful only if a fresh pair, after re-anchoring together,
// would meet the requirement. The projection never commits the plan.
func (e evaluation) offers(req Requirement) []string {
	var ids []string
	for _, p := range e.Account.Credentials {
		if !p.Method.primary() || p.Unusable {
			continue
		}
		for _, f := range e.Account.Credentials {
			if !e.held(f) {
				continue
			}
			pair, _ := e.narrow([]Proof{p.Proof(e.Now), f.Proof(e.Now)})
			if e.meets(req, pair) {
				ids = append(ids, p.ID, f.ID)
			}
		}
	}
	return ids
}
