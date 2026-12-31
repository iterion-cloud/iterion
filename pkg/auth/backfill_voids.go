package auth

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// trustView is what an account's provider trust is assessed with: the
// providers' live configuration (Service.liveConfig), whether records are
// armed, whether the idp-trust step is, the writer that commits a void the
// live configuration shows (Service.ensureTrustCurrent), and the report of
// a protection a vanished link's judgement kept. A nil live reads no
// configuration: nothing assesses On, and no void is pending.
type trustView struct {
	live        func(context.Context, mfa.ProviderKey) (mfa.Live, error)
	armed       bool
	latch       bool
	plaintext   func(mfa.ProviderKey) bool
	materialize func(tx context.Context, key mfa.ProviderKey, live mfa.Live, expect mfa.ProviderTrust) (mfa.ProviderTrust, error)
	kept        func(tx context.Context, user string)
}

// inEffect reports whether the trust fields of an account are written: the
// idp-trust step is armed here, or the act read a provider trust record
// with a history, which only an armed fleet writes. Each pod arms at its
// own poll, and a flag protects from the first pod that serves it: a
// lagging pod that dropped those fields would lose what the flag protected.
// also are the records the act read beside the account's links. An absent
// record is no evidence.
func (v trustView) inEffect(a mfa.Account, also ...mfa.ProviderTrust) bool {
	if v.latch {
		return true
	}
	for _, t := range a.IdPTrust {
		if t.OnHistory {
			return true
		}
	}
	return slices.ContainsFunc(also, mfa.ProviderTrust.OnHistory)
}

// keyTrust is one provider's trust record as a read assessed it. pending
// holds while a void of it took every link, committed or not: the live
// configuration invalidates the binding the flag stood on. stands holds on
// a pending void this read's act cannot commit. voids is the record's
// committed count once this read's act commits.
type keyTrust struct {
	record  mfa.ProviderTrust
	state   mfa.AssessState
	pending bool
	stands  bool
	voids   int64
}

// keyTrust reads and assesses a provider's record once per read. In an
// act's transaction it first commits the void the live configuration shows,
// so the account that act reads is the account the void leaves; any other
// read counts that void without writing it.
func (p *accountPlan) keyTrust(ctx context.Context, store mfa.TrustStore, key mfa.ProviderKey) (keyTrust, error) {
	if k, ok := p.keys[key]; ok {
		return k, nil
	}
	rec, err := store.Get(ctx, key)
	if err != nil {
		return keyTrust{}, fmt.Errorf("auth: read the trust record of %s: %w", key, err)
	}
	var live mfa.Live
	if p.trust.live != nil {
		if live, err = p.trust.live(ctx, key); err != nil {
			return keyTrust{}, err
		}
	}
	as := rec.Assess(live, p.writers.known, p.trust.armed)
	k := keyTrust{record: rec, state: as.State, pending: as.State == mfa.TrustVoidPending && p.trust.live != nil, voids: rec.Voids}
	commits := as.Materialize != nil && p.trust.materialize != nil
	k.stands = k.pending && !commits
	if commits {
		if p.staging {
			if k.record, err = p.trust.materialize(ctx, key, live, rec); err != nil {
				return keyTrust{}, err
			}
			k.state, k.voids = k.record.Assess(live, p.writers.known, p.trust.armed).State, k.record.Voids
		} else {
			k.voids++
		}
	}
	p.keys[key] = k
	return k, nil
}

// inventory is the account with its held factors: a loss of protection is
// judged on every credential, never on the primaries alone.
func (p *accountPlan) inventory(a mfa.Account) (mfa.Account, error) {
	if !p.hasHeld {
		return mfa.Account{}, errHeldInventoryMissing
	}
	a.Credentials = slices.Concat(a.Credentials, p.held)
	return a, nil
}

// lossState is the loss state a read folded: what the voids the account had
// not absorbed left, and the voids it has absorbed.
type lossState struct {
	sticky    bool
	flagKept  *mfa.KeptFlag
	trustSeen []mfa.TrustMark
}

func (l lossState) write(p *identity.AccountProvenance) {
	p.Sticky, p.FlagKept, p.TrustSeen = l.sticky, l.flagKept.Clone(), slices.Clone(l.trustSeen)
}

// foldVoids judges the voids a's loss state has not absorbed (ADR-191 §2
// Rule 3, §6): each took the links of its provider born before it, and a
// void that took a flagged link keeps the protection it gave. The order of
// a void and a birth is the shared sequence's (mfa.VoidTakes). a gets the
// folded state; the caller writes p.folded where it may.
func (p *accountPlan) foldVoids(a *mfa.Account, record *identity.AccountProvenance) error {
	taken, stands := map[mfa.ProviderKey][]string{}, false
	seen := slices.Clone(record.TrustSeen)
	for _, c := range a.Credentials {
		t, ok := a.IdPTrust[c.ID]
		if c.Method != mfa.KindLink || !ok {
			continue
		}
		k := p.keys[t.Key]
		if mfa.VoidTakes(k.record, trustSeen(record.TrustSeen, t.Key), t.From, k.pending) {
			taken[t.Key] = append(taken[t.Key], c.ID)
			stands = stands || k.stands && !c.Anchors.Contains(mfa.Mail)
		}
		seen = ackVoids(seen, t.Key, k.voids)
	}
	next := *a
	if len(taken) > 0 {
		full, err := p.inventory(*a)
		if err != nil {
			return err
		}
		after := full.AfterVoids(taken)
		next.Sticky, next.FlagKept = after.Sticky, after.FlagKept
	}
	if len(taken) == 0 && slices.Equal(seen, record.TrustSeen) || !p.trust.inEffect(*a) {
		return nil
	}
	a.Sticky, a.FlagKept, a.VoidStands = next.Sticky, next.FlagKept, stands
	p.folded = &lossState{sticky: next.Sticky, flagKept: next.FlagKept, trustSeen: seen}
	return nil
}

// trustSeen is the number of voids of key a loss state absorbed.
func trustSeen(marks []mfa.TrustMark, key mfa.ProviderKey) int64 {
	for _, m := range marks {
		if m.Key == key {
			return m.Voids
		}
	}
	return 0
}

// ackVoids records that a loss state absorbed voids voids of key, in key
// order. It is the one writer of a TrustMark.
func ackVoids(marks []mfa.TrustMark, key mfa.ProviderKey, voids int64) []mfa.TrustMark {
	i, found := slices.BinarySearchFunc(marks, key, func(m mfa.TrustMark, k mfa.ProviderKey) int { return strings.Compare(string(m.Key), string(k)) })
	switch {
	case voids == 0 || found && marks[i].Voids >= voids:
		return marks
	case found:
		marks[i].Voids = voids
		return marks
	}
	return slices.Insert(marks, i, mfa.TrustMark{Key: key, Voids: voids})
}
