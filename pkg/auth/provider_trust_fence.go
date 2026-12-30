package auth

import (
	"context"
	"errors"
	"fmt"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// ErrProviderChanged refuses an act on a provider whose trust record or
// configuration moved since the act read it. It is permanent for the
// request: the client reads the provider again and submits anew.
var ErrProviderChanged = errors.New("auth: the identity provider changed since it was read")

// actTrustFence is what an act read of a provider's trust before its
// transaction: the record's revision, the discovery it observed, if any, and
// the link sequence its linked accounts were read under, when it judged them
// (providerTaking).
type actTrustFence struct {
	Key      mfa.ProviderKey
	Revision int64
	LinkSeq  *int64
	Observed *mfa.Live
}

// admittedTrust is a provider's trust as an act's transaction found it:
// Pre, the record it first read, the one every admission value is compared
// with; Cur, the record once a void Live shows is committed, the one the
// act writes over; Live, the configuration read in the transaction, with
// the discovery the act carries.
type admittedTrust struct {
	Pre, Cur mfa.ProviderTrust
	Live     mfa.Live
}

// voided reports a void the fence committed.
func (a admittedTrust) voided() bool { return a.Cur.Voids > a.Pre.Voids }

type admittedTrustKey struct{}

func admittedTrustFrom(ctx context.Context) (admittedTrust, bool) {
	a, ok := ctx.Value(admittedTrustKey{}).(admittedTrust)
	return a, ok
}

// fenceActTrust is the first statement of an act's transaction that writes
// f.Key's trust record or what it stands on. It compares the record and the
// configuration the transaction reads with what the act read before it, a
// moved one refusing the act with nothing written. A void the configuration
// or the carried discovery shows is then committed as its own entry, before
// the act's: it is judged as a void, which ends no protection (ADR-191 §6).
//
// It runs before anything reads the actor's facts in the transaction:
// folding them commits the same void and moves the record's revision, which
// the act would then take for another writer's.
func (s *Service) fenceActTrust(tx context.Context, f actTrustFence) (context.Context, error) {
	if !credentialtx.InTransaction(tx) {
		return nil, mfa.ErrTransactionRequired
	}
	trust, err := s.trustRecords()
	if err != nil {
		return nil, err
	}
	pre, err := trust.Get(tx, f.Key)
	if err != nil {
		return nil, fmt.Errorf("auth: read the trust record of %s: %w", f.Key, err)
	}
	if pre.Revision != f.Revision || f.LinkSeq != nil && pre.LinkSeq != *f.LinkSeq {
		return nil, ErrProviderChanged
	}
	live, err := s.liveConfig(tx, f.Key)
	if err != nil {
		return nil, err
	}
	if f.Observed != nil {
		if live.Row != mfa.RowPresent || live.Binding.Config() != f.Observed.Binding.Config() {
			// Observed on another configuration than the one it would bind.
			return nil, ErrProviderChanged
		}
		live.Binding, live.Full = f.Observed.Binding, f.Observed.Full
	}
	writers, err := s.writerEpoch()
	if err != nil {
		return nil, err
	}
	cur := pre
	if pre.Assess(live, writers.known, s.records.Armed()).Materialize != nil {
		if cur, err = s.ensureTrustCurrent(tx, f.Key, live, pre); err != nil {
			return nil, err
		}
	}
	return context.WithValue(tx, admittedTrustKey{}, admittedTrust{Pre: pre, Cur: cur, Live: live}), nil
}

// permanentMiss runs do as an act whose refusal is permanent for the
// request. The first refusal is answered as a conflict: another replica may
// have committed this same act, and the next attempt reads its receipt
// before refusing. do never runs again.
func permanentMiss(refusal error, do func(context.Context) error) func(context.Context) error {
	missed := false
	return func(tx context.Context) error {
		if missed {
			return refusal
		}
		err := do(tx)
		if errors.Is(err, refusal) {
			missed = true
			return ErrCredentialConflict
		}
		return err
	}
}
