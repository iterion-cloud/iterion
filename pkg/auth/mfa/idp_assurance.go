package mfa

import (
	"slices"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
)

// The predicates below are the only ones of this package that judge a
// link's identity-provider evidence (ADR-191 §6, §2 Rule 8). None reads the
// evidence's VerifiedAt, which only orders observations (evidenceAfter).

// signatureAccepted reports evidence whose verifying key is a signing key
// every class of which the policy accepts for this provider: none broken,
// and each either post-quantum or interim, or reopened for the provider at
// its bound issuer and epoch (ADR-191 §5: all of the key's classes).
func (p Policy) signatureAccepted(t IdPTrust, ev IdPEvidence) bool {
	if ev.KeyUse != "sig" || len(ev.KeyClasses) == 0 {
		return false
	}
	for _, c := range ev.KeyClasses {
		if slices.Contains(p.broken, c) {
			return false
		}
		if c == ClassPQ || c == ClassInterim {
			continue
		}
		if !slices.ContainsFunc(p.reopened, func(r ProviderReopen) bool {
			return r.Binds(t.Key, t.Issuer, t.Epoch) && slices.Contains(r.Classes, c)
		}) {
			return false
		}
	}
	return true
}

// decisionTwo is decision 2 on the link's provider at its bound issuer
// (FlagRefused): a flag there neither protects nor counts.
func decisionTwo(t IdPTrust) bool {
	return FlagRefused(t.Key, RowPresent, idpbind.Binding{Issuer: t.Issuer})
}

// amrUsableByClass reports evidence whose amr is usable by its signature
// class alone, whatever required_amr names (ADR-191 §5): decision 2 does
// not refuse the provider and the signature is accepted. It reads no
// identity, required_amr or flag term.
func (p Policy) amrUsableByClass(t IdPTrust, ev IdPEvidence) bool {
	return !decisionTwo(t) && p.signatureAccepted(t, ev)
}

// idpUsable is the identity predicate and the class predicate together.
func (p Policy) idpUsable(t IdPTrust, ev IdPEvidence) bool {
	return EvidenceDescribes(t, ev) && p.amrUsableByClass(t, ev)
}

// effectiveFamily is the provider's declared family, or the one its bound
// issuer gives.
func effectiveFamily(t IdPTrust) Family { return FamilyOf(t.Family, t.Issuer) }

// idpStands reports evidence the flagged provider's required_amr admits:
// the flag stands on a binding reached over https, the evidence is usable
// and was exchanged over https, both unless the operator vouches for the
// plaintext path, and an admitted set of the provider's required_amr is among the asserted
// methods.
func (p Policy) idpStands(t IdPTrust, ev IdPEvidence) bool {
	return t.Flagged && t.TransportOK && exchangeAdmitted(t, ev) && p.idpUsable(t, ev) && amrAdmitted(t, ev)
}

// EvidenceUsable reports evidence whose amr may count at the provider under
// the platform's policy: asserted, exchanged over an admitted path and
// usable (idpUsable), whatever sets required_amr asks for. It tells an
// administrator what the provider sends; no proof is judged by it.
func (s Snapshot) EvidenceUsable(t IdPTrust, ev IdPEvidence) bool {
	return len(ev.AMR) > 0 && exchangeAdmitted(t, ev) && s.at(Facts{}, Timeline{}, time.Time{}).idpUsable(t, ev)
}

// exchangeAdmitted reports evidence exchanged over https, or over the
// plaintext path the operator vouches for.
func exchangeAdmitted(t IdPTrust, ev IdPEvidence) bool {
	return ev.ExchangeHTTPS || t.PlaintextAllowed
}

// amrAdmitted reports evidence whose asserted methods meet the provider's
// required_amr under its family.
func amrAdmitted(t IdPTrust, ev IdPEvidence) bool {
	return MeetsRequiredAMR(effectiveFamily(t), t.RequiredAMR, ev.AMR)
}

// EvidenceLoss is the cause of what an account loses when ev replaces its
// link's evidence. Whoever answers at the provider chooses what to present
// there, and whoever holds a plaintext leg what it delivers, so an amr short
// of required_amr or an exchange no one vouches for takes away only as a removal no
// proof authorized does: what the link met keeps binding until the deadline
// (ADR-191 §4). Otherwise the loss is the provider's own, a signing key whose
// class the policy refuses: like any trust change, it gets the grace.
func EvidenceLoss(t IdPTrust, ev IdPEvidence) Loss {
	if exchangeAdmitted(t, ev) && amrAdmitted(t, ev) {
		return EligibilityLoss
	}
	return UnprovedRemoval
}

// multiFactor reports a link proof the evaluation counts as multi-factor
// (ADR-191 §2 Rule 8): step-ups armed, a proven link proof carrying
// evidence of its credential's provider and trust key, of the account's
// current proven and usable link credential, whose provider's flag stands
// for that evidence. Every consumer reaches the evidence through it, so a
// carried proof is held to the same credential terms prepare checks on a
// verified one. It is derived at every
// evaluation, never stored: the proof's Level stays aal1.
func (e evaluation) multiFactor(p Proof) bool {
	if !e.StepUpArmed || p.Method != KindLink || p.IdP == nil || p.Unproven {
		return false
	}
	c, ok := e.find(p.FactorID)
	if !ok || c.Method != KindLink || c.Version != p.FactorVersion || c.Unproven || c.Unusable ||
		p.IdP.Provider != c.Provider || p.IdP.TrustKey != LinkKey(c.Provider, c.ProviderAnchor) {
		return false
	}
	t, ok := e.Account.IdPTrust[c.ID]
	return ok && e.Policy.idpStands(t, *p.IdP)
}

// level is the level a proof proves at this evaluation: aal2 for a
// multi-factor link proof, its stored level otherwise.
func (e evaluation) level(p Proof) Level {
	if e.multiFactor(p) {
		return AAL2
	}
	return p.Level
}

// projected is the proof a fresh answer of c would give: c's proof now,
// and for a link an asserted time and the newest evidence of c the
// request or the account's hint row holds at c's version and of c's
// provider and trust key (evidenceAfter; a hint only in its minted shape),
// marked Projected. A projection never commits, and an evaluation refuses
// projected evidence outside one (Request.projection).
func (e evaluation) projected(c Credential) Proof {
	p := c.Proof(e.Now)
	if c.Method != KindLink {
		return p
	}
	p.AssertedTime = true
	// Only evidence of c's provider and trust key is lent: other evidence
	// would make every trial of the answer refused (prepare) instead of
	// judging it the plain link proof it is.
	key := LinkKey(c.Provider, c.ProviderAnchor)
	var newest *IdPEvidence
	consider := func(ev *IdPEvidence) {
		if ev != nil && ev.Provider == c.Provider && ev.TrustKey == key && (newest == nil || evidenceAfter(*ev, *newest)) {
			newest = ev
		}
	}
	for _, q := range slices.Concat(e.Carried.Proofs, e.Verified) {
		if q.FactorID == c.ID && q.FactorVersion == c.Version && q.Method == c.Method {
			consider(q.IdP)
		}
	}
	// A hint lends only evidence in its minted shape.
	if hint, ok := e.Account.IdPEvidence[c.ID]; ok && hint.Version == c.Version && hint.Evidence.valid() {
		consider(&hint.Evidence)
	}
	if newest != nil {
		p.IdP = newest.Clone()
		p.IdP.Projected = true
	}
	return p
}
