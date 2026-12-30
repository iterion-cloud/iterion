package mfa

import (
	"maps"
	"slices"
	"time"
)

// ProtectionCause names the act that took a source of protection away. It
// is persisted: a cause this binary does not know decodes and is never
// refused.
type ProtectionCause string

const (
	ProtectionUnlink        ProtectionCause = "unlink"
	ProtectionSignOut       ProtectionCause = "sign_out"
	ProtectionReuse         ProtectionCause = "reuse"
	ProtectionDisable       ProtectionCause = "disable"
	ProtectionUndo          ProtectionCause = "undo"
	ProtectionFactorRemoval ProtectionCause = "factor_removal"
	ProtectionGoneLink      ProtectionCause = "gone_link"
	ProtectionVoid          ProtectionCause = "void"
	ProtectionProviderAct   ProtectionCause = "provider_act"
	ProtectionBootstrap     ProtectionCause = "bootstrap"
)

// keepsCredential reports a cause that ends a provider's flag and leaves
// the link itself.
func (c ProtectionCause) keepsCredential() bool {
	return c == ProtectionVoid || c == ProtectionProviderAct
}

// KeptFlag records that an act which did not end the protection a flagged
// link gave took that link from an account neither enrolled nor protected
// by a factor: its first enrolment goes through the administrator's reset
// (ADR-191 §4).
type KeptFlag struct {
	// At is the act's own time, for display; a void records none, so that
	// every pod folds the same value.
	At    time.Time       `bson:"at,omitempty"`
	Cause ProtectionCause `bson:"cause"`
	// VoidLinks, set by voids alone, are the links they took and those that
	// protected the account when an act judged them, sorted, less those whose
	// protection an untainted act ended since: the obligation lifts once they
	// all protect it again.
	VoidLinks []string `bson:"void_links,omitempty"`
}

func (k *KeptFlag) Clone() *KeptFlag {
	if k == nil {
		return nil
	}
	out := *k
	out.VoidLinks = slices.Clone(k.VoidLinks)
	return &out
}

// TrustMark is the number of committed voids of a provider trust record an
// account's loss state has absorbed. No writer deletes a record, so its
// count only grows.
type TrustMark struct {
	Key   ProviderKey `bson:"key"`
	Voids int64       `bson:"voids"`
}

// ProtectionLoss is an act that takes sources of protection: the
// credentials it removes, or the links whose provider's flag it ends.
type ProtectionLoss struct {
	Taken     []string
	Authority Authority
	// Grant is the anchors of the actor's grant in the org whose
	// configuration the act changes.
	Grant Anchors
	Void  bool
	Cause ProtectionCause
}

// Ends reports a loss that ends the protections it takes: untainted proofs
// authorize it, and no anchor sits on the actor's grant. Any other act keeps
// what it takes.
func (l ProtectionLoss) Ends() bool { return l.Authority.Untainted() && len(l.Grant) == 0 && !l.Void }

// ProtectionOutcome is the account an act leaves. Kept reports a protection
// that outlives what gave it; Ended, one the act ended.
type ProtectionOutcome struct {
	Account Account
	Kept    bool
	Ended   bool
}

// FlaggedSources are the account's links that protect it (ADR-191 §2 Rule
// 3), by sorted credential ID: a flagged provider's, carrying no mail. A
// link that carries mail protects nothing, for the mailbox could have
// written it.
func (a Account) FlaggedSources() []string {
	visited(len(a.Credentials))
	var out []string
	for _, c := range a.Credentials {
		if c.Method == KindLink && !c.Anchors.Contains(Mail) && a.IdPTrust[c.ID].Flagged {
			out = append(out, c.ID)
		}
	}
	slices.Sort(out)
	return out
}

// FlaggedThrough are the FlaggedSources that key's flag gives.
func (a Account) FlaggedThrough(key ProviderKey) []string {
	return slices.DeleteFunc(a.FlaggedSources(), func(id string) bool { return a.IdPTrust[id].Key != key })
}

// BareWithout reports an account that would be left with no source of
// protection, nor one an act kept, were the flag its links links stand on
// taken away.
func (a Account) BareWithout(links []string) bool {
	out, _ := a.without(ProtectionLoss{Taken: links, Cause: ProtectionProviderAct})
	return !out.Protected()
}

func (a Account) baseProtected() bool {
	return a.Marked || a.Enrolled() || len(a.FlaggedSources()) > 0
}

// liftedKept reports an obligation a void left whose links all protect the
// account again.
func (a Account) liftedKept() bool {
	if a.FlagKept == nil || len(a.FlagKept.VoidLinks) == 0 {
		return false
	}
	sources := a.FlaggedSources()
	return !slices.ContainsFunc(a.FlagKept.VoidLinks, func(id string) bool { return !slices.Contains(sources, id) })
}

// ResetPath reports an account whose first enrolment, and every link before
// it, waits for an administrator's reset (ADR-191 §4). On a marked account
// that reset has happened: its designated password proves the enrolment.
func (a Account) ResetPath() bool { return !a.Marked && a.FlagKept != nil && !a.liftedKept() }

// AfterProtectionLoss is the state an act that takes sources of protection
// writes with it (ADR-191 §2 Rule 3). Its receiver is the account before
// the act, with every held factor. An act ends a protection only when
// untainted proofs authorize it, no anchor sits on the actor's grant, and
// nothing else protects the account; any other keeps what it took, even
// while another source remains.
func (a Account) AfterProtectionLoss(l ProtectionLoss, now time.Time) ProtectionOutcome {
	if a.liftedKept() {
		a.FlagKept = nil
	}
	sources, protected := a.FlaggedSources(), a.Protected()
	tookFlag := slices.ContainsFunc(sources, func(id string) bool { return slices.Contains(l.Taken, id) })
	out, lost := a.without(l)
	if !protected || !lost && !tookFlag {
		return ProtectionOutcome{Account: out}
	}
	if l.Ends() {
		out.FlagKept = out.FlagKept.released(l.Taken, sources)
		return ProtectionOutcome{Account: out, Kept: !out.baseProtected() && out.Sticky, Ended: !out.baseProtected() && !out.Sticky}
	}
	out.Sticky = true
	if tookFlag && !out.Enrolled() {
		out.FlagKept = out.FlagKept.after(l, sources, now)
	}
	return ProtectionOutcome{Account: out, Kept: true}
}

// released is the obligation once an untainted act took links from an account
// sources protected: it no longer waits for those of them that did. A taken
// link whose flag a void took stays owed, for whoever holds the password
// alone could otherwise unlink it and enrol. What is left is never empty: an
// obligation whose links all protect the account is lifted before.
func (k *KeptFlag) released(taken, sources []string) *KeptFlag {
	if k == nil {
		return nil
	}
	out := k.Clone()
	out.VoidLinks = slices.DeleteFunc(out.VoidLinks, func(id string) bool {
		return slices.Contains(taken, id) && slices.Contains(sources, id)
	})
	return out
}

// after is the obligation once l took a flag from an account sources
// protected. A void adds them to the links an earlier void owes, so the
// voids one read folds together owe what voids folded one at a time do.
// Any other act owes the reset whatever returns, and no void relaxes it.
func (k *KeptFlag) after(l ProtectionLoss, sources []string, now time.Time) *KeptFlag {
	switch {
	case !l.Void:
		return &KeptFlag{At: now.UTC().Truncate(time.Millisecond), Cause: l.Cause}
	case k == nil:
		return &KeptFlag{Cause: l.Cause, VoidLinks: sources}
	case len(k.VoidLinks) == 0:
		return k
	}
	owed := slices.Concat(k.VoidLinks, sources)
	slices.Sort(owed)
	return &KeptFlag{Cause: k.Cause, VoidLinks: slices.Compact(owed)}
}

// AfterStickyCleared is the account after its own untainted step-up ended
// the protection an act kept (ADR-191 §2 Rule 3). The reset path stays: the
// step-up proves no more than the primary that would enrol.
func (a Account) AfterStickyCleared() ProtectionOutcome {
	a.Sticky = false
	return ProtectionOutcome{Account: a, Ended: !a.baseProtected()}
}

// Marked is the outcome once the same act marks the account until its first
// enrolment: the marking protects it, and its designated password proves
// that enrolment in place of the reset path.
func (o ProtectionOutcome) Marked() ProtectionOutcome {
	o.Account.Marked, o.Account.FlagKept, o.Ended = true, nil, false
	return o
}

// AfterGoneLinks is the account after links that protected it vanished with
// no act that authorized their removal: taken are their credential IDs,
// which the account no longer holds. Its loss state alone changes.
func (a Account) AfterGoneLinks(taken []string, now time.Time) Account {
	if len(taken) == 0 {
		return a
	}
	view := a.protectedBy(taken)
	visited(len(a.Credentials))
	view.Credentials = slices.Clone(a.Credentials)
	for _, id := range taken {
		view.Credentials = append(view.Credentials, Credential{ID: id, Method: KindLink, Level: AAL1})
	}
	return a.withLossOf(view.AfterProtectionLoss(ProtectionLoss{Taken: taken, Cause: ProtectionGoneLink}, now).Account)
}

// AfterVoids is the account after the voids its loss state has not
// absorbed: taken holds the links each provider's void took. Its loss state
// alone changes. The voids are judged one by one, each from a view in which
// the links it took still protect: neither their order nor folding again a
// void an earlier read folded changes what the account owes. An obligation
// its links lift already may be left or dropped.
func (a Account) AfterVoids(taken map[ProviderKey][]string) Account {
	view := a
	for _, key := range slices.Sorted(maps.Keys(taken)) {
		view = view.protectedBy(taken[key]).AfterProtectionLoss(ProtectionLoss{Taken: taken[key], Void: true, Cause: ProtectionVoid}, time.Time{}).Account
	}
	return a.withLossOf(view)
}

// protectedBy is the account as it stood while the providers of links
// protected it.
func (a Account) protectedBy(links []string) Account {
	trust := make(map[string]IdPTrust, len(a.IdPTrust)+len(links))
	for id, t := range a.IdPTrust {
		trust[id] = t.clone()
	}
	for _, id := range links {
		t := trust[id]
		t.Flagged = true
		trust[id] = t
	}
	a.IdPTrust = trust
	return a
}

func (a Account) withLossOf(judged Account) Account {
	a.Sticky, a.FlagKept = judged.Sticky, judged.FlagKept
	return a
}

// AfterRemoval is the account after the act auth authorized removed one
// credential.
func (a Account) AfterRemoval(removed Credential, auth Authority) Account {
	return a.AfterProtectionLoss(ProtectionLoss{Taken: []string{removed.ID}, Authority: auth, Cause: ProtectionFactorRemoval}, time.Time{}).Account
}

// without is the account after l took its credentials, or their provider's
// flag. lost reports a held factor among them. A primary removed without
// an authorizing proof leaves its account trust contribution, even the
// empty set.
func (a Account) without(l ProtectionLoss) (out Account, lost bool) {
	visited(len(a.Credentials))
	if l.Void || l.Cause.keepsCredential() {
		return a.withIdPTrust(func(id string, t IdPTrust) (IdPTrust, bool) {
			t.Flagged = false
			return t, slices.Contains(l.Taken, id)
		}), false
	}
	unproved := !l.Authority.Met || len(l.Authority.Proofs) == 0
	a.Retained = slices.Clone(a.Retained)
	a.Credentials = slices.DeleteFunc(slices.Clone(a.Credentials), func(c Credential) bool {
		if !slices.Contains(l.Taken, c.ID) {
			return false
		}
		if !c.Method.primary() {
			lost = true
		} else if unproved {
			if set := c.CountedFor(); set != nil {
				a.Retained = append(a.Retained, set)
			}
		}
		return true
	})
	return a, lost
}

// VoidTakes reports whether a void of rec took a link born at the cursor
// from out of an account whose loss state absorbed seen voids of it. A
// pending void takes it too. The order is the shared sequence's, never a
// clock's: a void committed before the link's transaction read the record
// is at or below its birth.
func VoidTakes(rec ProviderTrust, seen, from int64, pending bool) bool {
	return pending || rec.Voids > seen && rec.VoidSeq > from
}
