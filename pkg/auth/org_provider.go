package auth

import (
	"context"
	"fmt"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
)

// CreateOrgProvider creates an org provider row and, for an OIDC provider,
// its trust record off and unbound in the same act transaction (ADR-191
// F15): no OIDC provider exists without the record its flag will stand on.
// The record is written whenever records are enabled, armed or not, a
// dormant write like the records step's own. It is the only creator of an
// org provider row (TestProviderRowCreators).
func (s *Service) CreateOrgProvider(tx context.Context, store orgsso.Store, orgID string, row orgsso.OrgSSOProvider) error {
	var trust mfa.TrustStore
	if s.RecordsEnabled() && row.Kind == orgsso.KindOIDC {
		var err error
		if trust, err = s.trustRecords(); err != nil {
			return fmt.Errorf("%w: an OIDC provider is not created without its trust record", err)
		}
	}
	if err := store.Create(tx, row); err != nil || trust == nil {
		return err
	}
	at := row.CreatedAt
	if at.IsZero() {
		at = s.now().UTC()
	}
	_, err := trust.EnsureOff(tx, mfa.OrgKey(orgID, row.OIDCSlug()), at)
	return err
}

// UpdateOrgProvider writes an org provider row and, when it moves the issuer
// or the client id of an OIDC provider, its trust record in the same act
// transaction (ADR-191 §6). A record whose flag does not stand is rebound: a
// new epoch, with required_amr, the issuer family and the classes reopened
// for the former binding gone. A flag that stands goes with them, in an act
// that judged the accounts it protects (GrantChange.Repoint); the result
// then names the change. It is the only editor of an org provider row
// (TestProviderRowCreators).
func (s *Service) UpdateOrgProvider(tx context.Context, store orgsso.Store, orgID string, row orgsso.OrgSSOProvider) (TrustPutResult, error) {
	var res TrustPutResult
	if s.RecordsEnabled() {
		before, err := store.Get(tx, row.ID)
		if err != nil {
			return res, err
		}
		if RepointsProvider(before, row) {
			if res, err = s.repointTrust(tx, mfa.OrgKey(orgID, row.OIDCSlug()), row); err != nil {
				return TrustPutResult{}, err
			}
		}
	}
	return res, store.Update(tx, row)
}

func (s *Service) repointTrust(tx context.Context, key mfa.ProviderKey, row orgsso.OrgSSOProvider) (TrustPutResult, error) {
	b, err := oidc.ConfigBinding(row.IssuerURL, row.ClientID)
	if err != nil {
		return TrustPutResult{}, fmt.Errorf("auth: bind the trust of %s to its new configuration: %w", key, err)
	}
	at, ok := admittedTrustFrom(tx)
	if !ok {
		return TrustPutResult{}, errTakingUnjudged
	}
	live := mfa.Live{Binding: b, Row: mfa.RowPresent}
	if at.Cur.Stood() {
		return s.takeFlag(tx, key, mfa.TrustCauseRepoint, func(rec mfa.ProviderTrust, now time.Time) mfa.ProviderTrust {
			next, _ := mfa.Normalize(TrustBody{}.ApplyTo(rec, now), live, now)
			return next
		})
	}
	trust, err := s.trustRecords()
	if err != nil {
		return TrustPutResult{}, err
	}
	now, err := s.sessions.Now(tx)
	if err != nil {
		return TrustPutResult{}, err
	}
	next, out := mfa.Normalize(at.Cur, live, now)
	if out.Kind == mfa.OutcomeRebind {
		_, err = s.rebindTrust(tx, trust, at.Cur, next, out, now)
	} else {
		err = fenceFlagOn(tx, trust, key, now)
	}
	return TrustPutResult{}, err
}

// fenceFlagOn makes a write of the provider's row conflict with an act that
// turns its flag on meanwhile. That act reads the row and writes the record
// alone, so without it both would commit, and a flag stand on a configuration
// already gone.
func fenceFlagOn(tx context.Context, trust mfa.TrustStore, key mfa.ProviderKey, now time.Time) error {
	if _, err := trust.AdvanceLinkSeq(tx, key, now); err != nil {
		return fmt.Errorf("auth: fence the trust of %s: %w", key, err)
	}
	return nil
}

// DeleteOrgProvider deletes an org provider row. The flag of an OIDC
// provider goes with it, in an act that judged the accounts it protects; the
// result then names the change. Its trust record outlives it, and so do the
// links it signed in (ADR-191 §2, §6). It is the only deleter of an org
// provider row but the purge of its org (TestProviderRowCreators).
func (s *Service) DeleteOrgProvider(tx context.Context, store orgsso.Store, orgID string, row orgsso.OrgSSOProvider) (TrustPutResult, error) {
	var res TrustPutResult
	if s.RecordsEnabled() && row.Kind == orgsso.KindOIDC {
		var err error
		if res, err = s.takeFlag(tx, mfa.OrgKey(orgID, row.OIDCSlug()), mfa.TrustCauseDelete, mfa.ProviderTrust.Retired); err != nil {
			return TrustPutResult{}, err
		}
	}
	return res, store.Delete(tx, row.ID)
}
