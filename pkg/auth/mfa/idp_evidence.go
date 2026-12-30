package mfa

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
)

// IdPEvidence is what an identity provider's verified ID token said of a
// link proof (ADR-191 §6). Only linkProof mints it, from what pkg/auth/oidc
// verified and observed; every copy is verbatim (Clone), so no writer
// stamps it later. It holds no subject: the proof's FactorID, the link
// credential ID of the provider and subject, binds it.
//
// A link proof's stored Level stays aal1 forever. Whether it counts as
// multi-factor is derived at every evaluation (evaluation.multiFactor) from
// this evidence and the provider's trust as the evaluation reads it, so a
// flag-off, a required_amr change, a re-point or a void acts at the next
// evaluation of every carried proof.
type IdPEvidence struct {
	Provider string      `bson:"provider" json:"provider"`
	TrustKey ProviderKey `bson:"trust_key" json:"trust_key"`
	// Issuer is the verified iss in the bound form (idpbind.Issuer).
	Issuer string `bson:"issuer" json:"issuer"`
	// AMR is the token's amr, sorted, deduplicated and never nil;
	// AMRMalformed marks a claim that was not a list of strings (AMR is
	// then empty).
	AMR          []string `bson:"amr" json:"amr"`
	AMRMalformed bool     `bson:"amr_malformed,omitempty" json:"amr_malformed,omitempty"`
	ACR          string   `bson:"acr,omitempty" json:"acr,omitempty"`
	// Alg, KeyID, KeyUse and JWKSURL describe the key that verified the
	// token; KeyClasses are its signature classes (sigclass), sorted and
	// never nil.
	Alg        string  `bson:"alg" json:"alg"`
	KeyID      string  `bson:"key_id,omitempty" json:"key_id,omitempty"`
	KeyUse     string  `bson:"key_use,omitempty" json:"key_use,omitempty"`
	JWKSURL    string  `bson:"jwks_url" json:"jwks_url"`
	KeyClasses []Class `bson:"key_classes" json:"key_classes"`
	// Binding is the digest of the binding the connector observed when it
	// verified the token.
	Binding string `bson:"binding" json:"binding"`
	// Epoch is the trust record's epoch the connector read at read concern
	// majority before verifying the token (IDProof.Generation), never a
	// later read: evidence verified across an epoch never describes the
	// record (EvidenceDescribes).
	Epoch int64 `bson:"epoch" json:"epoch"`
	// VerifiedAt is the mint clock, UTC and millisecond-truncated. On a
	// hint row it is the latest observation of that row's content, the
	// watermark that orders rows and projections (evidenceAfter). It is
	// never a trust judgement.
	VerifiedAt time.Time `bson:"verified_at" json:"verified_at"`
	// ExchangeHTTPS holds when the exchange's discovery document advertised
	// https authorization, token and userinfo endpoints and the token and
	// userinfo requests followed no https→http hop. The authorization leg
	// is the browser's, which no server-side check sees: an advertised http
	// authorization endpoint sends the user's provider authentication in
	// plaintext from its first URL, and pkg/auth/oidc validates no nonce,
	// so a plaintext token leg could deliver another user's captured ID
	// token, amr included. A document that lacks the field decodes false,
	// which fails closed.
	ExchangeHTTPS bool `bson:"exchange_https,omitempty" json:"exchange_https,omitempty"`
	// Projected marks the evidence a projection lends a link credential's
	// fresh proof (evaluation.projected). It is never persisted: an
	// evaluation refuses it outside a projection, and a stored binding or
	// assurance never carries it.
	Projected bool `bson:"-" json:"-"`
}

// Clone is a deep copy; a nil evidence clones to nil.
func (ev *IdPEvidence) Clone() *IdPEvidence {
	if ev == nil {
		return nil
	}
	out := *ev
	out.AMR = slices.Clone(ev.AMR)
	out.KeyClasses = slices.Clone(ev.KeyClasses)
	return &out
}

// valid reports evidence in its minted shape: a provider, a trust key, an
// issuer and a binding named, a non-negative epoch, the amr and key
// classes sorted, deduplicated and non-nil, and a millisecond-truncated
// mint clock. Every copy keeps that shape, so a stored or carried evidence
// that lacks it was not minted by linkProof.
func (ev IdPEvidence) valid() bool {
	return ev.Provider != "" && ev.TrustKey != "" && ev.Issuer != "" && ev.Binding != "" && ev.Epoch >= 0 &&
		normalizedSet(ev.AMR) && normalizedSet(ev.KeyClasses) && (!ev.AMRMalformed || len(ev.AMR) == 0) &&
		!ev.VerifiedAt.IsZero() && ev.VerifiedAt.Equal(ev.VerifiedAt.Truncate(time.Millisecond))
}

// normalizedSet reports a non-nil, strictly increasing list.
func normalizedSet[T ~string](values []T) bool {
	if values == nil {
		return false
	}
	for i := 1; i < len(values); i++ {
		if values[i-1] >= values[i] {
			return false
		}
	}
	return true
}

// IdPTrust is a link's provider trust as the evaluation reads it, keyed in
// Account.IdPTrust by link credential ID. pkg/auth builds it from the
// provider's trust record and the link's manifest entry; the replay
// overlays a dated state on a fresh copy (Account.withIdPTrust), and no one
// writes through the map or its RequiredAMR slices.
type IdPTrust struct {
	Key ProviderKey
	// Issuer is the stored binding's issuer and Binding its digest.
	Issuer  string
	Binding string
	Epoch   int64
	// ChangeSeq is the record's last trust-change sequence and From the
	// link's birth cursor (LinkEntry.TrustFrom): a dated change replays
	// onto the link only when its sequence is above both.
	ChangeSeq int64
	From      int64
	// Flagged holds when the provider's trust assesses On: the flag stands
	// on a binding the live configuration confirms, written by a known
	// writer, records armed.
	Flagged bool
	// Assessable holds when the read's terms beside the binding held:
	// records armed and the record's writer known. A replayed standing
	// state is Flagged only where they held (overlay).
	Assessable bool
	// OnHistory holds on a record actually read that was ever enabled or
	// voided; never on an absent one.
	OnHistory   bool
	Family      Family
	RequiredAMR [][]string
	// TransportOK holds when every location of the binding is https, or
	// PlaintextAllowed. Only what the provider's proofs count for reads it:
	// the flag protects its accounts whatever the transport.
	TransportOK bool
	// PlaintextAllowed holds when the operator vouches for the plaintext
	// path to this provider. It is read from the deployment's setting at
	// every evaluation, never stored, so withdrawing it acts at once.
	PlaintextAllowed bool
}

// BindingHTTPS reports a binding whose issuer, discovery and observed JWKS
// locations are all https. A location never observed is not.
func BindingHTTPS(b idpbind.Binding) bool {
	return b.JWKSObserved && !slices.ContainsFunc([]string{b.Issuer, b.Discovery, b.JWKS}, func(u string) bool { return !strings.HasPrefix(u, "https://") })
}

// clone is a deep copy of the trust's RequiredAMR.
func (t IdPTrust) clone() IdPTrust {
	t.RequiredAMR = cloneAMR(t.RequiredAMR)
	return t
}

// EvidenceDescribes is the one identity predicate: the evidence was
// verified at this provider, at its bound issuer, on its bound binding and
// at its current epoch. An epoch is never crossed: evidence verified before
// a re-point, a void or a rebind never describes the record again, even
// once the record returns to the same binding.
func EvidenceDescribes(t IdPTrust, ev IdPEvidence) bool {
	return t.Key != "" && ev.TrustKey == t.Key && ev.Issuer == t.Issuer && ev.Binding == t.Binding && ev.Epoch == t.Epoch
}

// LinkEvidence is a projection hint: the content of the newest observation
// of a link's evidence, at the link credential's version. Evidence.VerifiedAt
// is the watermark, the latest VerifiedAt seen for that content; FirstSeen
// is the VerifiedAt of the observation that installed the content
// (FirstSeen ≤ VerifiedAt), and dates the content alone.
type LinkEvidence struct {
	Version   int64       `bson:"version"`
	Evidence  IdPEvidence `bson:"evidence"`
	FirstSeen time.Time   `bson:"first_seen"`
}

// Clone is a deep copy.
func (l LinkEvidence) Clone() LinkEvidence {
	l.Evidence = *l.Evidence.Clone()
	return l
}

// SameEvidenceContent compares every field of two evidences but VerifiedAt,
// the watermark, and Projected, which is never stored.
func SameEvidenceContent(x, y IdPEvidence) bool {
	return x.Provider == y.Provider && x.TrustKey == y.TrustKey && x.Issuer == y.Issuer &&
		slices.Equal(x.AMR, y.AMR) && x.AMRMalformed == y.AMRMalformed && x.ACR == y.ACR &&
		x.Alg == y.Alg && x.KeyID == y.KeyID && x.KeyUse == y.KeyUse && x.JWKSURL == y.JWKSURL &&
		slices.Equal(x.KeyClasses, y.KeyClasses) && x.Binding == y.Binding && x.Epoch == y.Epoch &&
		x.ExchangeHTTPS == y.ExchangeHTTPS
}

// contentKey is the stable key of an evidence's content: its BSON encoding
// with the watermark zeroed and the projection mark cleared.
func contentKey(ev IdPEvidence) []byte {
	ev.VerifiedAt = time.Time{}
	ev.Projected = false
	b, err := bson.Marshal(ev)
	if err != nil {
		panic(fmt.Sprintf("mfa: encode IdP evidence content: %v", err))
	}
	return b
}

// evidenceAfter orders observations: the later watermark first, and at an
// equal millisecond the greater content key, so observations made in the
// same millisecond converge in either commit order instead of the first
// committer winning.
func evidenceAfter(x, y IdPEvidence) bool {
	if !x.VerifiedAt.Equal(y.VerifiedAt) {
		return x.VerifiedAt.After(y.VerifiedAt)
	}
	return bytes.Compare(contentKey(x), contentKey(y)) > 0
}

// EvidenceStep is what an observation of a link's evidence writes to its
// hint row.
type EvidenceStep uint8

const (
	// EvidenceSkip writes nothing: the row holds a newer observation.
	EvidenceSkip EvidenceStep = iota
	// EvidenceObserve advances the row's watermark alone: same content,
	// later observation.
	EvidenceObserve
	// EvidenceReplace installs the observation's content.
	EvidenceReplace
)

// StepFor decides an observation ev of a link at credential version
// version, against the row stored (nil when absent) and the link's trust
// t. A row at another version, or whose evidence no longer describes t, is
// inert: any describing observation replaces it, whatever its watermark.
// Otherwise an observation no later than the row's is skipped, one with
// the row's content advances its watermark, and any other replaces it.
func StepFor(stored *LinkEvidence, t IdPTrust, version int64, ev IdPEvidence) EvidenceStep {
	if stored == nil || stored.Version != version || !EvidenceDescribes(t, stored.Evidence) {
		return EvidenceReplace
	}
	if !evidenceAfter(ev, stored.Evidence) {
		return EvidenceSkip
	}
	if SameEvidenceContent(ev, stored.Evidence) {
		return EvidenceObserve
	}
	return EvidenceReplace
}

// Observed is prior with its watermark advanced to at, every other field
// copied: it never mints content.
func Observed(prior LinkEvidence, at time.Time) LinkEvidence {
	next := prior.Clone()
	next.Evidence.VerifiedAt = at
	return next
}
