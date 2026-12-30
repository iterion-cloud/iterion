package auth

import (
	"context"
	"fmt"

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

// UpdateOrgProvider writes an org provider row and, when it moves the
// issuer or the client id of an OIDC provider whose flag does not stand,
// rebinds the provider's trust record in the same act transaction: a new
// epoch, with required_amr, the issuer family and the classes reopened for
// the former binding gone (ADR-191 §6). A flag that stands on the former
// configuration reads void pending from the write on, and the next act or
// discovery commits its void. It is the only editor of an org provider row
// (TestProviderRowCreators).
func (s *Service) UpdateOrgProvider(tx context.Context, store orgsso.Store, orgID string, row orgsso.OrgSSOProvider) error {
	if err := store.Update(tx, row); err != nil {
		return err
	}
	if !s.RecordsEnabled() || row.Kind != orgsso.KindOIDC {
		return nil
	}
	b, err := oidc.ConfigBinding(row.IssuerURL, row.ClientID)
	if err != nil {
		// A stored configuration no binding is made on, left as it is.
		return nil
	}
	trust, err := s.trustRecords()
	if err != nil {
		return fmt.Errorf("%w: an OIDC provider is not edited without its trust record", err)
	}
	key := mfa.OrgKey(orgID, row.OIDCSlug())
	rec, err := trust.Get(tx, key)
	if err != nil {
		return fmt.Errorf("auth: read the trust record of %s: %w", key, err)
	}
	now, err := s.sessions.Now(tx)
	if err != nil {
		return err
	}
	next, out := mfa.Normalize(rec, mfa.Live{Binding: b, Row: mfa.RowPresent}, now)
	if out.Kind != mfa.OutcomeRebind {
		return nil
	}
	_, err = s.rebindTrust(tx, trust, rec, next, out, now)
	return err
}
