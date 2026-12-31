package orgsso

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// SealClientSecret seals an OIDC provider's client_secret, binding the sealed
// blob to the provider id via AAD "org_sso_provider:<id>" (same convention as
// forge_oauth_app:<id> / generic_secret:<id>) so a sealed payload can't be
// silently transplanted onto another provider record or tenant.
func SealClientSecret(sealer secrets.Sealer, providerID, clientSecret string) ([]byte, error) {
	if sealer == nil {
		return nil, errors.New("orgsso: nil sealer")
	}
	return sealer.Seal([]byte(clientSecret), aad(providerID))
}

// UseClientSecret opens an OIDC provider's client_secret for use and records
// the provider's use (last_used_at, through uses). OpenClientSecret is its
// raw primitive (internal/sweep/forgeegress).
func UseClientSecret(ctx context.Context, uses secrets.UseRecorder, sealer secrets.Sealer, p OrgSSOProvider) (string, error) {
	if err := secrets.CheckUseRecorder(uses, secrets.CredentialOrgSSO, p.ID); err != nil {
		return "", err
	}
	secret, err := OpenClientSecret(sealer, p.ID, p.SealedSecret)
	if err != nil {
		return "", err
	}
	uses.RecordUse(ctx, secrets.CredentialUse{Kind: secrets.CredentialOrgSSO, ID: p.ID, TenantID: p.TenantID})
	return secret, nil
}

// UseMarker writes a provider's last_used_at through st. A provider deleted
// since it was read is not an error.
func UseMarker(st Store) secrets.UseMarker {
	return func(ctx context.Context, use secrets.CredentialUse, at time.Time) error {
		err := st.MarkUsed(ctx, use.ID, at)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
}

// OpenClientSecret returns an OIDC provider's client_secret from its sealed
// blob. Raw opener: it records nothing.
func OpenClientSecret(sealer secrets.Sealer, providerID string, sealed []byte) (string, error) {
	if sealer == nil {
		return "", errors.New("orgsso: nil sealer")
	}
	raw, err := sealer.Open(sealed, aad(providerID))
	if err != nil {
		return "", fmt.Errorf("orgsso: open client secret: %w", err)
	}
	return string(raw), nil
}

func aad(providerID string) []byte {
	return []byte("org_sso_provider:" + providerID)
}
