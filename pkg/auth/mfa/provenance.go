package mfa

import (
	"slices"
	"time"
)

// Account contains the current primary reads used by the gate. There is
// no provider-MFA credit in this slice. UnknownPrimary is for a newer
// binary's primary kind, which can never widen trust on this binary.
type Account struct {
	Credentials    []Credential
	Providers      Anchors
	Retained       []Anchors
	Disabled       bool
	Marked         bool
	Sticky         bool
	UnknownPrimary bool
	// FlagKept is the reset path the first enrolment owes; read it through
	// ResetPath, for a restored flag may have lifted it.
	FlagKept *KeptFlag
	// VoidStands holds while a pending void that this read's act cannot
	// commit took a link. Every read judges that void again, so no step-up
	// ends the protection it keeps.
	VoidStands bool
	// IdPTrust is each link's provider trust, keyed by link credential ID,
	// and IdPEvidence each link's projection hint. Both maps are read-only:
	// Facts copies the account by value and the maps by reference, so no one
	// writes through them (withIdPTrust returns a fresh copy).
	IdPTrust    map[string]IdPTrust
	IdPEvidence map[string]LinkEvidence
}

// Enrolled reports a second factor or a recovery batch, held or not. The
// mailbox stands beside the factors without being one, so it enrols nothing;
// a factor of a kind this binary does not know still does (ADR-191 §9).
func (a Account) Enrolled() bool {
	visited(len(a.Credentials))
	return slices.ContainsFunc(a.Credentials, func(c Credential) bool { return !c.Method.primary() && !compiled.notHeld(c.Method) })
}

// Protected is ADR-191 §2 Rule 3: enrolled, linked to a flagged provider,
// reset by an administrator since, or a protection an act kept.
func (a Account) Protected() bool { return a.Sticky || a.baseProtected() }

// LinkProofsOwed reports an account whose flagged links each owe their own
// fresh proof beside an act that enrols its first factor, writes a link or
// takes such a link away (ADR-191 §4). A held factor stands for them, and on
// a marked account the designated password proves the enrolment instead.
func (a Account) LinkProofsOwed() bool { return !a.Marked && !a.Enrolled() }

func (a Account) RecoveryPending() bool {
	visited(len(a.Credentials))
	return a.Protected() && slices.ContainsFunc(a.Credentials, func(c Credential) bool {
		return c.Method.primary() && c.Anchors.Contains(Mail)
	})
}

func (a Account) find(id string) (Credential, bool) {
	for i, c := range a.Credentials {
		if c.ID == id {
			visited(i + 1)
			return c, true
		}
	}
	visited(len(a.Credentials))
	return Credential{}, false
}

// MailedPassword records the trust contribution of the displaced password,
// even on a second reset, without granting that trust to a mailbox proof.
func (a Account) MailedPassword(id string, version int64) Credential {
	next := Credential{ID: id, Version: version, Method: KindPassword, Level: AAL1, Anchors: Anchors{}}
	if a.Protected() {
		next.Anchors = Anchors{Mail}
		visited(len(a.Credentials))
		for _, c := range a.Credentials {
			if c.Method == KindPassword {
				next.StandsFor = c.CountedFor()
				break
			}
		}
	}
	return next
}

// SessionPrimary applies Rule 4 to a password or link. The caller must
// include the re-proof of the current password for a password change.
func (a Account) SessionPrimary(c Credential, authorized []Proof, met bool) Credential {
	c = c.Clone()
	c.AccountCap = a.AccountTrust()
	c.SessionWritten = true
	c.Anchors = ProofAnchors(authorized)
	if c.ProviderAnchor != "" {
		c.AccountCap = Union(c.AccountCap, Anchors{c.ProviderAnchor})
		c.Anchors = Union(c.Anchors, Anchors{c.ProviderAnchor})
	}
	c.Unproven = !met
	if c.Method == KindPassword {
		for _, p := range authorized {
			if p.Method != KindPassword {
				continue
			}
			old, ok := a.find(p.FactorID)
			if ok && p.FactorVersion == old.Version && old.Method == KindPassword {
				c.Unproven = !met && old.Unproven
				c.Designated = old.Designated && !p.Replaced
				if c.Anchors.Contains(Mail) {
					c.StandsFor = old.CountedFor()
				}
			}
		}
	}
	return c
}

// AutoLink has no session authorization. In particular a trusted address
// assertion by a deployment provider still depends on the mailbox.
func AutoLink(id, provider, anchor string, version int64) Credential {
	c := Credential{ID: id, Provider: provider, ProviderAnchor: anchor, Version: version, Method: KindLink, Level: AAL1, Anchors: Anchors{Mail}}
	if anchor != "" {
		c.Anchors = Union(c.Anchors, Anchors{anchor})
	}
	return c
}

// Authority identifies the proofs that authorized an act. An operation
// permitted while its category is dormant records the most recent
// challenge's anchors, but cannot end protection.
type Authority struct {
	Proofs []Proof
	Grant  Anchors
	Met    bool
}

func (a Authority) Untainted() bool {
	return a.Met && len(a.Proofs) > 0 && len(a.Grant) == 0 && len(ProofAnchors(a.Proofs)) == 0
}

// Change is a conditional, auditable edit to one credential. The writer
// checks both predicates at commit, alongside replay and generation checks.
type Change struct {
	ID      string
	Version int64
	Before  Anchors
	After   Anchors
	Proved  bool
}

func (ch Change) Apply(c *Credential) bool {
	if c == nil || c.ID != ch.ID || c.Version != ch.Version || !c.Anchors.Equal(ch.Before) || !ch.After.SubsetOf(ch.Before) ||
		(c.ProviderAnchor != "" && !ch.After.Contains(c.ProviderAnchor)) {
		return false
	}
	c.Anchors = Union(ch.After)
	if ch.Proved {
		c.Unproven = false
	}
	return true
}

// narrow computes every candidate against the pre-challenge snapshot. In
// particular, the first edit must not supply a proof for the second edit.
// A mailbox proof re-anchors nothing, and nothing re-anchors the mailbox.
func (e evaluation) narrow(fresh []Proof) ([]Proof, []Change) {
	next := cloneProofs(fresh)
	var changes []Change
	for i, c := range fresh {
		if e.gate.mailAnchored(c.Method) {
			continue
		}
		var candidates []Anchors
		for _, other := range fresh {
			if other.FactorID == c.FactorID || e.gate.mailAnchored(other.Method) {
				continue
			}
			held := !other.Method.primary() && e.heldProof(other)
			if c.Unproven && e.Use == Open && (held ||
				(other.Method.primary() && !other.Unproven && e.counts(other, AccountScope()))) {
				next[i].Unproven = false
			}
			if !e.countsOnPath(other, false) {
				continue
			}
			subset := other.Anchors
			if c.ProviderAnchor != "" {
				subset = Union(subset, Anchors{c.ProviderAnchor})
			}
			if subset.SubsetOf(c.Anchors) && !c.Anchors.SubsetOf(subset) {
				candidates = append(candidates, subset)
			}
		}
		for _, s := range candidates {
			if !slices.ContainsFunc(candidates, func(t Anchors) bool { return !s.SubsetOf(t) }) {
				next[i].Anchors = Union(s)
				break
			}
		}
		proved := c.Unproven && !next[i].Unproven
		if proved || !next[i].Anchors.Equal(c.Anchors) {
			changes = append(changes, Change{ID: c.FactorID, Version: c.FactorVersion, Before: Union(c.Anchors), After: Union(next[i].Anchors), Proved: proved})
		}
	}
	return next, changes
}

// WriterKnown requires a valid capability stamp for any claim at or
// before the writer's time plus the clock-skew allowance.
func WriterKnown(written time.Time, capabilities []string, claims map[string]time.Time, skew time.Duration) bool {
	if written.IsZero() || skew < 0 {
		return false
	}
	for capability, at := range claims {
		if !at.IsZero() && !written.Before(at.Add(-skew)) && !slices.Contains(capabilities, capability) {
			return false
		}
	}
	return true
}
