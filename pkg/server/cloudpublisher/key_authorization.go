package cloudpublisher

import (
	"context"
	"fmt"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/authz"
	"github.com/SocialGouv/iterion/pkg/secrets"
)

// authorizedAPIKeys is a view used by every credential path in one admission.
// Filtering before selection covers pins, capacity restores, gateway probes and
// preview without treating authorization as the optional usable optimization.
// Existing sealed bundles are not revoked: launch and resume admit afresh.
type authorizedAPIKeys struct {
	secrets.ApiKeyStore
	principal      func(context.Context, string, string) (authz.Principal, error)
	policy         authz.Policy
	credentialUser string
	owner          string
	team           string
}

func (s authorizedAPIKeys) allowed(ctx context.Context, k secrets.ApiKey) (bool, error) {
	if !k.IsTeamKey() {
		return true, nil
	}
	if k.ScopeTeamID != s.team || (k.TenantID != "" && k.TenantID != s.team) {
		return false, nil
	}
	if s.principal == nil {
		return false, fmt.Errorf("cloudpublisher: team key authorization identity unavailable")
	}
	user := s.owner
	if s.credentialUser != "" {
		// The marker comes only from a server-only launch field or persisted run.
		// Keep the caller's team pin, never its claimed role/admin authority.
		original, _ := auth.FromContext(ctx)
		if original.PinRefusesTeam(s.team) {
			return false, nil
		}
		user = s.credentialUser
		ctx = auth.WithIdentity(ctx, auth.Identity{UserID: user, TeamID: s.team, TeamPin: original.TeamPin})
	}
	p, err := s.principal(ctx, s.team, user)
	if err != nil {
		return false, err
	}
	return s.policy.Decide(p, authz.KeyUse, authz.Resource{ID: k.ID, TenantID: s.team, Access: k.Access}).Allowed, nil
}

func (s authorizedAPIKeys) ListByTeam(ctx context.Context, team, user string) ([]secrets.ApiKey, error) {
	rows, err := s.ApiKeyStore.ListByTeam(ctx, team, user)
	if err != nil {
		return nil, err
	}
	out := make([]secrets.ApiKey, 0, len(rows))
	for _, k := range rows {
		ok, err := s.allowed(ctx, k)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, k)
		}
	}
	return out, nil
}

func (s authorizedAPIKeys) Get(ctx context.Context, id string) (secrets.ApiKey, error) {
	k, err := s.ApiKeyStore.Get(ctx, id)
	if err != nil {
		return secrets.ApiKey{}, err
	}
	ok, err := s.allowed(ctx, k)
	if err != nil {
		return secrets.ApiKey{}, err
	}
	if !ok {
		return secrets.ApiKey{}, secrets.ErrApiKeyNotFound
	}
	return k, nil
}

// A pledge cannot turn an ordinary shared team key into a reserved-tier key.
func (s authorizedAPIKeys) GetForLend(ctx context.Context, id, scope string) (secrets.ApiKey, error) {
	k, err := s.ApiKeyStore.GetForLend(ctx, id, scope)
	if err == nil && k.IsTeamKey() {
		return secrets.ApiKey{}, secrets.ErrApiKeyNotFound
	}
	return k, err
}

type keyAuthorizationContext struct{}
type credentialUserContext struct{}

func withCredentialUser(ctx context.Context, user string) context.Context {
	return context.WithValue(ctx, credentialUserContext{}, user)
}

// The request owns its store view; the Publisher's locks, caches and detached
// task tracking stay on the original instance shared by every admission.
func (p *Publisher) apiKeyStore(ctx context.Context) secrets.ApiKeyStore {
	if view, ok := ctx.Value(keyAuthorizationContext{}).(authorizedAPIKeys); ok {
		return view
	}
	return p.apiKeys
}

func (p *Publisher) withKeyAuthorization(ctx context.Context, team, user string) (context.Context, error) {
	if p.authorizationSettings == nil && p.authorizationPrincipal == nil {
		return ctx, nil
	}
	policy, err := authz.Resolve(ctx, p.authorizationSettings, authz.KeyPolicy())
	if err != nil {
		return nil, fmt.Errorf("cloudpublisher: key authorization policy unavailable: %w", err)
	}
	if p.apiKeys == nil {
		return ctx, nil
	}
	delegate, _ := ctx.Value(credentialUserContext{}).(string)
	view := authorizedAPIKeys{credentialUser: delegate, ApiKeyStore: p.apiKeys, principal: p.authorizationPrincipal, policy: policy, team: team, owner: user}
	return context.WithValue(ctx, keyAuthorizationContext{}, view), nil
}
