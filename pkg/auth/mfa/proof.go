package mfa

import (
	"slices"
	"time"
)

// Credential is the store's read model, independent of any reusable
// material. An exhausted batch is absent. Unusable includes an unavailable
// key and an invalid writer annotation. A nil cap means uncapped. A nil
// StandsFor means a mailed credential did not replace another primary.
type Credential struct {
	ID             string    `bson:"id" json:"id"`
	Version        int64     `bson:"version" json:"version"`
	Method         Kind      `bson:"method" json:"method"`
	Class          Class     `bson:"class" json:"class"`
	Algorithm      string    `bson:"algorithm" json:"algorithm"`
	Transport      Transport `bson:"transport" json:"transport"`
	Level          Level     `bson:"level" json:"level"`
	Anchors        Anchors   `bson:"anchors" json:"anchors"`
	Provider       string    `bson:"provider,omitempty" json:"provider,omitempty"`
	ProviderAnchor string    `bson:"provider_anchor,omitempty" json:"provider_anchor,omitempty"`
	AccountCap     Anchors   `bson:"account_cap" json:"account_cap"`
	StandsFor      Anchors   `bson:"stands_for" json:"stands_for"`
	Designated     bool      `bson:"designated,omitempty" json:"designated,omitempty"`
	SessionWritten bool      `bson:"session_written,omitempty" json:"session_written,omitempty"`
	Unproven       bool      `bson:"unproven,omitempty" json:"unproven,omitempty"`
	Unusable       bool      `bson:"unusable,omitempty" json:"unusable,omitempty"`
}

func (c Credential) Clone() Credential {
	c.Anchors = slices.Clone(c.Anchors)
	c.AccountCap = slices.Clone(c.AccountCap)
	c.StandsFor = slices.Clone(c.StandsFor)
	return c
}

// CountedFor is the historical contribution to the account intersection.
// Keep empty and absent distinct across resets, links and removals.
func (c Credential) CountedFor() Anchors {
	if c.Anchors.Contains(Mail) {
		return slices.Clone(c.StandsFor)
	}
	if c.AccountCap != nil {
		return c.Anchors.intersect(c.AccountCap)
	}
	return Union(c.Anchors)
}

// Proof is portable across replicas (including a desktop redemption).
// Challenge orders proof groups within a lineage. A callback timestamp
// cannot supply an IdP authentication time for a privileged action.
type Proof struct {
	FactorID       string    `bson:"factor_id" json:"factor_id"`
	FactorVersion  int64     `bson:"factor_version" json:"factor_version"`
	Method         Kind      `bson:"method" json:"method"`
	Class          Class     `bson:"class" json:"class"`
	Algorithm      string    `bson:"algorithm" json:"algorithm"`
	Transport      Transport `bson:"transport" json:"transport"`
	Level          Level     `bson:"level" json:"level"`
	At             time.Time `bson:"at" json:"at"`
	Anchors        Anchors   `bson:"anchors" json:"anchors"`
	Provider       string    `bson:"provider,omitempty" json:"provider,omitempty"`
	ProviderAnchor string    `bson:"provider_anchor,omitempty" json:"provider_anchor,omitempty"`
	AssertedTime   bool      `bson:"asserted_time,omitempty" json:"asserted_time,omitempty"`
	Challenge      int64     `bson:"challenge" json:"challenge"`
	Opening        bool      `bson:"opening,omitempty" json:"opening,omitempty"`
	Unproven       bool      `bson:"unproven,omitempty" json:"unproven,omitempty"`
	Replaced       bool      `bson:"replaced,omitempty" json:"replaced,omitempty"`
	// RiskSkipped marks an opening proof that passed Rule 11 under on_risk
	// without proving a held factor. The session owes that factor before it
	// lands in a scope that holds the account to a requirement.
	RiskSkipped bool `bson:"risk_skipped,omitempty" json:"risk_skipped,omitempty"`
	// IdP is a link proof's verified identity-provider evidence; nil on
	// every other proof. It is the last field, so a proof without it keeps
	// its encoding and the exact filters that compare stored proofs still
	// match.
	IdP *IdPEvidence `bson:"idp,omitempty" json:"idp,omitempty"`
}

// Proof snapshots a verified credential. At is the verification instant,
// the issuer's authentication time, or a link's callback time when absent.
// AssertedTime must be explicitly supplied for a timed link.
func (c Credential) Proof(at time.Time) Proof {
	level := c.Level
	if c.Method.primary() {
		level = AAL1
	}
	return Proof{
		FactorID: c.ID, FactorVersion: c.Version, Method: c.Method, Class: c.Class,
		Algorithm: c.Algorithm, Transport: c.Transport, Level: level, At: at,
		Anchors: Union(c.Anchors), Provider: c.Provider, ProviderAnchor: c.ProviderAnchor,
		Unproven: c.Unproven,
	}
}

// Within reports a proof dated no later than now and no older than age. An
// undated one is older than any age.
func (p Proof) Within(age time.Duration, now time.Time) bool {
	return !p.At.After(now) && now.Sub(p.At) <= age
}

func (p Proof) Clone() Proof {
	p.Anchors = slices.Clone(p.Anchors)
	p.IdP = p.IdP.Clone()
	return p
}

func cloneProofs(ps []Proof) []Proof {
	out := slices.Clone(ps)
	for i := range out {
		out[i] = out[i].Clone()
	}
	return out
}

func ProofAnchors(proofs []Proof) Anchors {
	var sets []Anchors
	for _, p := range proofs {
		sets = append(sets, p.Anchors)
	}
	return Union(sets...)
}

const AssuranceVersion = 1

// Assurance is copied verbatim on refresh and frozen on PAT mint. Missing
// data must first go through the migration. Never synthesize a proof from
// an account's current inventory.
type Assurance struct {
	Version          int     `bson:"version" json:"version"`
	Proofs           []Proof `bson:"proofs" json:"proofs"`
	PostClaim        bool    `bson:"post_claim,omitempty" json:"post_claim,omitempty"`
	MarkedRestricted bool    `bson:"marked_restricted,omitempty" json:"marked_restricted,omitempty"`
}

func (a Assurance) Clone() Assurance {
	a.Proofs = cloneProofs(a.Proofs)
	return a
}

// LegacyAssurance is for records predating the first claim. A stand-in
// has no authentication time and can never designate a password.
func LegacyAssurance(anchors Anchors) Assurance {
	return Assurance{Version: AssuranceVersion, Proofs: []Proof{{
		Method: KindStandIn, Level: AAL1, Anchors: Union(anchors), Challenge: 1, Opening: true,
	}}}
}

// MissingAssurance is for an unannotated credential written by an older
// binary from the first claim on. Its lineage is restricted. A PAT fails.
func MissingAssurance() Assurance {
	return Assurance{Version: AssuranceVersion, PostClaim: true}
}

func (a Assurance) lastChallenge() int64 {
	var last int64
	for _, q := range a.Proofs {
		last = max(last, q.Challenge)
	}
	return last
}

// Latest returns the proofs of the most recent challenge as one group.
func (a Assurance) Latest() []Proof {
	return challengeProofs(a.Proofs, a.lastChallenge())
}

func challengeProofs(ps []Proof, challenge int64) []Proof {
	var group []Proof
	for _, p := range ps {
		if p.Challenge == challenge {
			group = append(group, p.Clone())
		}
	}
	return group
}
