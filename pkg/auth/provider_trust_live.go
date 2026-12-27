package auth

import (
	"context"
	"errors"
	"fmt"
	"maps"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
)

// SetDeploymentBindings records the configured binding of each
// deployment-level connector, by slug (oidc.DeploymentSlugs), as the
// server's OIDC registry holds it. liveConfig reads it: a deployment key
// with no binding recorded has no live configuration, so its trust never
// assesses On on this server.
func (s *Service) SetDeploymentBindings(bindings map[string]idpbind.Binding) {
	m := maps.Clone(bindings)
	s.deploymentBindings.Store(&m)
}

// liveConfig is a provider's live configuration, read now and never a
// discovery (the row ID in the key's slug names the row; its team's org is
// the key's): an org provider's row (present with its configured binding,
// a GitHub team gate, or absent), or a deployment connector's configured
// binding. It is not authoritative: a reader judges with it and never
// materializes a void.
func (s *Service) liveConfig(ctx context.Context, key mfa.ProviderKey) (mfa.Live, error) {
	_, slug, deployment, ok := key.Parse()
	if !ok {
		// A key that names no provider (an anchor the evidence could not
		// resolve: a deleted provider, a team without an org) has no live
		// configuration: its trust never assesses On.
		return mfa.Live{}, nil
	}
	if deployment {
		if m := s.deploymentBindings.Load(); m != nil {
			if b, ok := (*m)[slug]; ok {
				return mfa.Live{Binding: b, Row: mfa.RowPresent}, nil
			}
		}
		return mfa.Live{}, nil
	}
	id, ok := orgsso.ParseOIDCSlug(slug)
	if !ok || s.orgSSO == nil {
		return mfa.Live{Row: mfa.RowAbsent}, nil
	}
	row, err := s.orgSSO.Get(ctx, id)
	if errors.Is(err, orgsso.ErrNotFound) {
		return mfa.Live{Row: mfa.RowAbsent}, nil
	}
	if err != nil {
		return mfa.Live{}, fmt.Errorf("auth: read SSO provider %s: %w", id, err)
	}
	switch {
	case row.Kind == orgsso.KindGitHub:
		return mfa.Live{Row: mfa.RowGitHub}, nil
	case row.Kind != orgsso.KindOIDC:
		return mfa.Live{Row: mfa.RowAbsent}, nil
	}
	b, err := oidc.ConfigBinding(row.IssuerURL, row.ClientID)
	if err != nil {
		// A row no binding is built on confirms no stored binding.
		return mfa.Live{Row: mfa.RowPresent}, nil
	}
	return mfa.Live{Binding: b, Row: mfa.RowPresent}, nil
}
