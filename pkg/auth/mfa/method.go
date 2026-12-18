// Package mfa evaluates the assurance of human credentials under ADR-191.
// It accepts store snapshots and completed proofs. The caller owns the
// transaction that validates standing and commits the resulting changes.
package mfa

// Kind identifies a method on a stored record. An unknown factor is still
// evidence of enrolment but cannot answer a challenge on this binary.
type Kind string

const (
	KindPassword Kind = "password"
	KindLink     Kind = "link"
	KindTOTP     Kind = "totp"
	KindRecovery Kind = "recovery"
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

type methodProfile struct {
	kind      Kind
	class     Class
	level     Level
	algorithm string
}

var compiled = NewGate()

// NewGate adds locally supported second factors to the compiled methods.
func NewGate(methods ...Method) Gate {
	gate := Gate{methods: []methodProfile{
		{KindTOTP, Symmetric, AAL2, SHA512},
		{KindTOTP, SymmetricLegacy, AAL2, SHA1},
		{KindRecovery, Symmetric, AAL2, HMACSHA384},
	}}
	for _, m := range methods {
		k, l, c := m.Kind(), m.Level(), m.Class()
		if k == "" || k.primary() || k == KindTOTP || k == KindRecovery || c == "" || l.rank() < AAL2.rank() {
			panic("mfa: invalid factor method")
		}
		gate.methods = append(gate.methods, methodProfile{k, c, l, ""})
	}
	return gate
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
