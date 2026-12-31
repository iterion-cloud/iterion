// Package mfa evaluates the assurance of human credentials under ADR-191.
// It accepts store snapshots and completed proofs. The caller owns the
// transaction that validates standing and commits the resulting changes.
package mfa

import (
	"slices"

	"github.com/iterion-cloud/iterion/pkg/auth/sigclass"
)

// Kind identifies a method on a stored record. An unknown factor is still
// evidence of enrolment but cannot answer a challenge on this binary.
type Kind string

const (
	KindPassword Kind = "password"
	KindLink     Kind = "link"
	KindTOTP     Kind = "totp"
	KindRecovery Kind = "recovery"
	KindEmailOTP Kind = "email_otp"
	KindStandIn  Kind = "stand_in"
)

// Method is the common seam for a second factor and a recovery batch.
// A password and an external identity are verified by the sign-in service.
type Method interface {
	Kind() Kind
	Level() Level
	Class() Class
	Enroll(EnrollRequest) (Enrollment, error)
	Challenge(ChallengeRequest) (Prompt, error)
	Verify(VerifyRequest) (Verification, error)
}

// Beside marks a method that stands beside the second factors without
// being one (ADR-191 §1). A method that is not held never makes an account
// enrolled and never answers Rule 11's held-factor challenge; a
// mail-anchored one proves control of the mailbox, so its proof carries
// `mail`, counts at an org or a team only and re-anchors nothing (§2).
type Beside interface {
	Held() bool
	MailAnchored() bool
}

type Level string

const (
	AAL1              Level = "aal1"
	AAL2              Level = "aal2"
	PhishingResistant Level = "phishing_resistant"
)

func (l Level) rank() int {
	switch l {
	case AAL1:
		return 1
	case AAL2:
		return 2
	case PhishingResistant:
		return 3
	default:
		return 0
	}
}

type Class string

// The signature classes of ADR-191 §5, from the one table.
const (
	ClassPQ           = Class(sigclass.PQ)
	ClassInterim      = Class(sigclass.Interim)
	ClassLegacy       = Class(sigclass.Legacy)
	ClassClassical256 = Class(sigclass.Classical256)
	ClassEdDSA        = Class(sigclass.EdDSA)
)

const (
	Symmetric       Class = "symmetric"
	SymmetricLegacy Class = "symmetric_legacy"

	SHA512     = "SHA512"
	SHA1       = "SHA1"
	HMACSHA384 = "HMAC-SHA384"
)

type Transport string

const (
	TransportUnknown   Transport = "unknown"
	TransportClassical Transport = "classical"
	TransportPQ        Transport = "pq"
)

// Gate is the set of factor methods this binary understands. Algorithm
// selection belongs to enrolment and verification. A stored record cannot
// promote its own level by supplying a stronger string.
type Gate struct {
	methods []methodProfile
}

// methodProfile is what the gate knows of a method. held is false for a
// method beside the factors (Beside); mailAnchored marks a proof of the
// mailbox. algorithm pins the proof's algorithm, empty when any.
type methodProfile struct {
	kind         Kind
	class        Class
	level        Level
	algorithm    string
	held         bool
	mailAnchored bool
}

var compiled = NewGate(emailOTP{})

// NewGate adds locally supported second factors to the compiled methods.
// A method below AAL2 is accepted only when it declares itself not held
// (Beside): whatever is held or enrols stays at AAL2 or above.
func NewGate(methods ...Method) Gate {
	gate := Gate{methods: []methodProfile{
		{kind: KindTOTP, class: Symmetric, level: AAL2, algorithm: SHA512, held: true},
		{kind: KindTOTP, class: SymmetricLegacy, level: AAL2, algorithm: SHA1, held: true},
		{kind: KindRecovery, class: Symmetric, level: AAL2, algorithm: HMACSHA384, held: true},
	}}
	for _, m := range methods {
		k, l, c := m.Kind(), m.Level(), m.Class()
		profile := methodProfile{kind: k, class: c, level: l, held: true}
		if b, ok := m.(Beside); ok {
			profile.held, profile.mailAnchored = b.Held(), b.MailAnchored()
		}
		if a, ok := m.(interface{ Algorithm() string }); ok {
			profile.algorithm = a.Algorithm()
		}
		if k == "" || k.primary() || gate.knows(k) || c == "" || l.rank() == 0 || l.rank() < AAL2.rank() && profile.held {
			panic("mfa: invalid factor method")
		}
		gate.methods = append(gate.methods, profile)
	}
	return gate
}

func (g Gate) knows(k Kind) bool {
	return slices.ContainsFunc(g.methods, func(m methodProfile) bool { return m.kind == k })
}

// notHeld reports a kind every profile of which stands beside the factors.
// A kind this gate does not know is held: a newer binary's factor still
// reads as enrolled (ADR-191 §9).
func (g Gate) notHeld(k Kind) bool {
	return g.knows(k) && !slices.ContainsFunc(g.methods, func(m methodProfile) bool { return m.kind == k && m.held })
}

// mailAnchored reports a kind whose proofs are proofs of the mailbox.
func (g Gate) mailAnchored(k Kind) bool {
	return slices.ContainsFunc(g.methods, func(m methodProfile) bool { return m.kind == k && m.mailAnchored })
}

// countsAt reports whether a proof of this profile can count at scope at
// all: a mailbox proof counts at an org or a team only (ADR-191 §2 Rule 6).
// Feasibility (CanMeetAt) and the gate (trustsProof) both read it.
func (m methodProfile) countsAt(scope Scope) bool {
	return !m.mailAnchored || scope.Kind == ScopeOrg || scope.Kind == ScopeTeam
}

// countsAt reports a kind of which a proof can count at scope at all.
func (g Gate) countsAt(k Kind, scope Scope) bool {
	return slices.ContainsFunc(g.methods, func(m methodProfile) bool { return m.kind == k && m.countsAt(scope) })
}

// StrongProof reports a proof of a held factor, the evidence the risk
// signals read as strong. A primary credential's proof and a proof of a
// method beside the factors that is not held (the email OTP) are not.
func StrongProof(p Proof) bool {
	return !p.Method.primary() && !compiled.notHeld(p.Method)
}

func (k Kind) primary() bool {
	return k == KindPassword || k == KindLink || k == KindStandIn
}

func (g Gate) supports(p Proof) bool {
	if p.Method.primary() {
		return p.Level == AAL1
	}
	for _, m := range g.methods {
		if p.Method == m.kind && p.Level == m.level && p.Class == m.class &&
			p.Algorithm != "" && (m.algorithm == "" || p.Algorithm == m.algorithm) {
			return true
		}
	}
	return false
}
