package mfa

import (
	"slices"
	"time"
)

// Acceptance is the resolved method filter, after applicable holds. A nil
// list inherits the compiled choices. An explicit empty list accepts none.
// A method outside the compiled choices (the email OTP, off by default)
// counts only where a list names it. Classes, algorithms and the transport
// filter a second factor and a recovery code, never a mailed code (Rule 7).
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
	if a.Methods != nil && !slices.Contains(a.Methods, p.Method) ||
		a.Methods == nil && !p.Method.primary() && !slices.Contains(compiledMethods, p.Method) && compiled.knows(p.Method) {
		return false
	}
	// ADR-191 §2 Rule 7 judges class, algorithm and enrolment transport for
	// a second factor, a recovery code or a passkey only: a mailbox proof is
	// none of them, so its method's allowance and Rule 6's trust decide it.
	return p.Method.primary() || compiled.mailAnchored(p.Method) ||
		((a.Classes == nil || slices.Contains(a.Classes, p.Class)) &&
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
	return e.gate.supports(p) && e.acceptedFor(p, Requirement{Scope: level})
}

// acceptedFor is Policy.acceptedFor over the holds naming the proof's
// credential.
func (e evaluation) acceptedFor(p Proof, req Requirement) bool {
	return e.Policy.acceptedAmong(p, req, e.Now, e.awardsOf(p.FactorID))
}

func (e evaluation) counts(p Proof, level Scope) bool {
	return e.accepted(p, level) && e.trustsProof(level, p)
}

// trustsProof applies Rule 6 to one proof. `mail` is trusted only in a
// proof of the mailbox, where its profile counts (an org or a team), beside
// anchors the level trusts; every other proof that carries it counts
// nowhere (ADR-191 §2).
func (e evaluation) trustsProof(level Scope, p Proof) bool {
	if !e.gate.mailAnchored(p.Method) {
		return e.Account.trusts(level, p.Anchors, e.accountTrust)
	}
	if !e.gate.countsAt(p.Method, level) {
		return false
	}
	rest := slices.DeleteFunc(slices.Clone(p.Anchors), func(a string) bool { return a == Mail })
	return e.Account.trusts(level, rest, e.accountTrust)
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

// held reports a held factor or recovery batch that can answer and that
// the platform accepts. Each call is one visit (visitHook), so the work of
// a walk that asks it (eachPair's second credentials, offerable) is
// measured wherever the walk asks.
func (e evaluation) held(c Credential) bool {
	visited(1)
	return !c.Method.primary() && !e.gate.notHeld(c.Method) && !c.Unusable && e.accepted(c.Proof(time.Time{}), PlatformScope())
}

func (e evaluation) heldProof(p Proof) bool {
	c, ok := e.find(p.FactorID)
	return ok && c.Version == p.FactorVersion && c.Method == p.Method && e.held(c)
}

func (e evaluation) heldSecond(req Requirement) bool {
	if e.memo != nil {
		if held, ok := e.memo.heldSecond[req]; ok {
			return held
		}
	}
	visited(len(e.Account.Credentials))
	held := slices.ContainsFunc(e.Account.Credentials, func(c Credential) bool {
		return c.Method != KindRecovery && e.held(c) && e.acceptedFor(c.Proof(e.Now), req)
	})
	if e.memo != nil {
		if e.memo.heldSecond == nil {
			e.memo.heldSecond = map[Requirement]bool{}
		}
		e.memo.heldSecond[req] = held
	}
	return held
}

func (e evaluation) meets(req Requirement, proofs []Proof) bool {
	var primary, second bool
	for i, p := range proofs {
		if !e.counts(p, req.Scope) || !e.acceptedFor(p, req) {
			continue
		}
		if p.Method.primary() {
			primary = true
		} else if p.Level.rank() >= req.Minimum.rank() &&
			(p.Method != KindRecovery || e.heldSecond(req)) &&
			(!e.gate.mailAnchored(p.Method) || !otherMail(proofs, i)) {
			second = true
		}
	}
	return primary && second
}

// otherMail reports a proof of the set other than its i-th that carries
// `mail`: a mailbox proof never completes a pair with one, a second proof
// of the mailbox included (ADR-191 §1, Rule 6: "another proof").
func otherMail(proofs []Proof, i int) bool {
	for j, o := range proofs {
		if j != i && o.Anchors.Contains(Mail) {
			return true
		}
	}
	return false
}

// offerable reports a credential whose proof Rule 10 may ask for: a held
// factor, or the mailbox where the requirement's level counts it. pairs
// asks meets, which counts the proof again: the check here keeps the
// predicate whole on its own.
func (e evaluation) offerable(c Credential, req Requirement) bool {
	if e.held(c) {
		return true
	}
	return !c.Method.primary() && e.gate.notHeld(c.Method) && !c.Unusable && e.counts(c.Proof(e.Now), req.Scope)
}

// offers lists what Rule 10 asks for req: each primary credential and
// credential it may ask (offerable) whose fresh pair would meet it.
func (e evaluation) offers(req Requirement) []string {
	return e.pairs(req, func(c Credential) bool { return e.offerable(c, req) })
}

// offersAny reports whether offers(req) lists anything, stopping at the
// first pair that meets req.
func (e evaluation) offersAny(req Requirement) bool {
	found := false
	e.eachPair(req, func(c Credential) bool { return e.offerable(c, req) }, func(_, _ string) bool {
		found = true
		return false
	})
	return found
}

// floorOffers is offers for a floor judged under required, the requirement
// in force. Below it the level binds at what held factors meet (ADR-191 §2
// Rule 9): the mailbox counts only toward a requirement it meets in full.
func (e evaluation) floorOffers(req Requirement, required Level) []string {
	if req.Minimum.rank() < required.rank() {
		return e.pairs(req, e.held)
	}
	return e.offers(req)
}

// An offer is useful only if a fresh pair, after re-anchoring together,
// would meet the requirement. The projection never commits the plan.
func (e evaluation) pairs(req Requirement, second func(Credential) bool) []string {
	var ids []string
	e.eachPair(req, second, func(primary, factor string) bool {
		ids = append(ids, primary, factor)
		return true
	})
	return ids
}

// eachPair calls found with each primary and second credential whose fresh
// pair meets req, in the account's order, until found returns false. The
// second credentials are chosen once, so the work is the account's size
// plus the primaries times the seconds, not the primaries times the size.
func (e evaluation) eachPair(req Requirement, second func(Credential) bool, found func(primary, factor string) bool) {
	visited(len(e.Account.Credentials))
	var seconds []Credential
	for _, f := range e.Account.Credentials {
		if second(f) {
			seconds = append(seconds, f)
		}
	}
	if len(seconds) == 0 {
		return
	}
	visited(len(e.Account.Credentials))
	for _, p := range e.Account.Credentials {
		if !p.Method.primary() || p.Unusable {
			continue
		}
		visited(len(seconds))
		for _, f := range seconds {
			pair, _ := e.narrow([]Proof{p.Proof(e.Now), f.Proof(e.Now)})
			if e.meets(req, pair) && !found(p.ID, f.ID) {
				return
			}
		}
	}
}
