package auth

import (
	"context"
	"errors"
	"fmt"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// ensureTrustCurrent commits, in an account act's transaction, the void
// that key's live configuration shows on expect, the record the same
// transaction read, and audits it. The record it returns is off: the
// account is judged on the void rather than on a flag nothing confirms.
// The fence was read inside the attempt, so a lost compare-and-set is a
// conflict the act retries.
func (s *Service) ensureTrustCurrent(tx context.Context, key mfa.ProviderKey, live mfa.Live, expect mfa.ProviderTrust) (mfa.ProviderTrust, error) {
	if !credentialtx.InTransaction(tx) {
		return mfa.ProviderTrust{}, mfa.ErrTransactionRequired
	}
	trust, err := s.trustRecords()
	if err != nil {
		return mfa.ProviderTrust{}, err
	}
	audit := s.trustAuditor()
	if audit == nil {
		return mfa.ProviderTrust{}, errNoTrustAudit
	}
	now, err := s.sessions.Now(tx)
	if err != nil {
		return mfa.ProviderTrust{}, err
	}
	var direct mfa.BindingCause
	if live.Row != mfa.RowPresent { // no OIDC row to compare with
		direct = mfa.CauseRowAbsent
	}
	after, out, err := trust.MaterializeBinding(tx, key, expect.Revision, live, direct, false, now)
	if errors.Is(err, mfa.ErrTrustMoved) {
		return mfa.ProviderTrust{}, credentialtx.ErrConflict
	}
	if err != nil {
		return mfa.ProviderTrust{}, err
	}
	if out.Kind != mfa.OutcomeVoid || after.Voids != expect.Voids+1 {
		return mfa.ProviderTrust{}, fmt.Errorf("auth: the void of %s the live configuration shows was not written", key)
	}
	if err := audit(tx, key, TrustObservation{Outcome: out, Before: expect, After: after, ByWriter: true}); err != nil {
		return mfa.ProviderTrust{}, fmt.Errorf("auth: audit the trust write of %s: %w", key, err)
	}
	return after, nil
}

// birthTrust is the trust record a link of key is born under, inserted off
// when absent. A void the live configuration shows is committed first, in
// the link's own transaction, so the link is born after it and that void
// never takes it.
//
// It moves the record's link sequence, whether the flag stands or not: an
// act that takes the flag away read the linked accounts before its
// transaction, and a link born since refuses it (providerTaking). Google's
// and GitHub's flag never stands, so their sign-ups share no write.
func (s *Service) birthTrust(tx context.Context, trust mfa.TrustStore, key mfa.ProviderKey) (mfa.ProviderTrust, error) {
	var rec mfa.ProviderTrust
	var err error
	if mfa.FlagRefused(key, mfa.RowPresent, idpbind.Binding{}) {
		rec, err = trust.EnsureOff(tx, key, s.now().UTC())
	} else {
		rec, err = trust.AdvanceLinkSeq(tx, key, s.now().UTC())
	}
	if err != nil {
		return mfa.ProviderTrust{}, err
	}
	live, err := s.liveConfig(tx, key)
	if err != nil {
		return mfa.ProviderTrust{}, err
	}
	writers, err := s.writerEpoch()
	if err != nil {
		return mfa.ProviderTrust{}, err
	}
	if rec.Assess(live, writers.known, s.records.Armed()).Materialize == nil {
		return rec, nil
	}
	return s.ensureTrustCurrent(tx, key, live, rec)
}

// trustView is what this service assesses provider trust with.
func (s *Service) trustView() trustView {
	return trustView{live: s.liveConfig, armed: s.records.Armed(), latch: s.IdPTrustArmed(), plaintext: s.plaintextAllowed, materialize: s.ensureTrustCurrent, kept: s.reportKept}
}

// trustInEffect is trustView.inEffect for an act of this service.
func (s *Service) trustInEffect(a mfa.Account, also ...mfa.ProviderTrust) bool {
	return s.trustView().inEffect(a, also...)
}
