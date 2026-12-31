package auth

import (
	"context"
	"fmt"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

// admitReopens refuses, in a platform policy write's transaction, to reopen
// a class for a provider this fleet or its trust record cannot carry
// (ADR-191 §5). A reopening binds to the record's issuer and epoch. The
// record must be the provider's as configured now: one accepted against a
// binding the provider left would stop counting at the next observation, and
// a provider that is gone names none.
func (s *Service) admitReopens(tx context.Context, widened []mfa.ProviderReopen) error {
	if len(widened) == 0 {
		return nil
	}
	if s.offline {
		return ErrNotDerivable
	}
	if err := s.idpTrustGate(ErrIdPTrustNotArmed); err != nil {
		return err
	}
	trust, err := s.trustRecords()
	if err != nil {
		return err
	}
	for _, r := range widened {
		rec, err := trust.Get(tx, r.Key)
		if err != nil {
			return fmt.Errorf("auth: read the trust record of %s: %w", r.Key, err)
		}
		live, err := s.liveConfig(tx, r.Key)
		if err != nil {
			return err
		}
		switch {
		case mfa.FlagRefused(r.Key, live.Row, live.Binding):
			return fmt.Errorf("%w: %s", mfa.ErrReopenRefusedProvider, r.Key)
		case !rec.Binding.JWKSObserved || !r.Binds(rec.Key, rec.Binding.Issuer, rec.Epoch) ||
			rec.Binding.Config() != live.Binding.Config():
			return fmt.Errorf("%w: %s", ErrProviderRebound, r.Key)
		case !s.plaintextAllowed(r.Key) && !mfa.BindingHTTPS(rec.Binding):
			return fmt.Errorf("%w: %s", ErrFlagNeedsHTTPS, r.Key)
		}
	}
	return nil
}

// reopenBinds reports whether the platform policy, as ctx reads it, reopens
// a class on rec's binding: settings that stand on a record whose flag and
// own settings do not.
func (s *Service) reopenBinds(ctx context.Context, rec mfa.ProviderTrust) (bool, error) {
	platform := mfa.PlatformScope().PolicyKey()
	snap, err := s.records.store.PolicySnapshot(ctx, []string{platform}, -1)
	if err != nil {
		return false, fmt.Errorf("auth: read the platform policy: %w", err)
	}
	for _, r := range snap.Current[platform].Policy.ProviderClasses {
		if r.Binds(rec.Key, rec.Binding.Issuer, rec.Epoch) {
			return true, nil
		}
	}
	return false, nil
}
