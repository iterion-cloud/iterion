package auth

import (
	"context"
	"fmt"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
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
