package model

import (
	"context"

	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
	"github.com/iterion-cloud/iterion/pkg/backend/modelroute"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// ACPHost is a launcher, outside both the workflow and the tool container.
// Admission can build the client without starting a process or an inference.
// A turn must still get its key under the same run and dispatch context.
type ACPHost interface {
	Bind(model string, authorize func(context.Context) (string, error)) (api.APIClient, error)
}

type acpHostKey struct{}
type acpBinding struct {
	tenant, runID string
	lease         store.LeaseIdentity
	host          ACPHost
}

// WithACPHost is installed by the runner after checking the durable run
// against the admitted message. The credential arm uses a fresh registry,
// so bind the host to the invocation, never to the process or its cache.
func WithACPHost(ctx context.Context, tenant, runID string, host ACPHost) context.Context {
	lease, _ := store.LeaseIdentityFromContext(ctx)
	return context.WithValue(ctx, acpHostKey{}, &acpBinding{tenant: tenant, runID: runID, lease: lease, host: host})
}

func (b *acpBinding) valid(ctx context.Context) bool {
	lease, admitted := store.LeaseIdentityFromContext(ctx)
	tenant, scoped := store.TenantFromContext(ctx)
	return b.host != nil && b.runID != "" && scoped && tenant != "" && tenant == b.tenant &&
		admitted && lease == b.lease && lease.TenantID == tenant && ctx.Value(acpHostKey{}) == b &&
		store.RequireRunValueFormat(ctx, b.runID) == nil && credroute.CarriedRunTrust(ctx).Trusted() &&
		providerHintFromContext(ctx) == ""
}

func (b *acpBinding) resolve(ctx context.Context, route modelroute.Route) (api.APIClient, credroute.Spend, error) {
	slot := secrets.Provider(route.ACPProvider())
	if slot == "" || !b.valid(ctx) {
		return nil, credroute.Spend{}, relayUnsupported("qualified ACP model and trusted run identity")
	}
	creds, _ := secrets.CredentialsFromContext(ctx)
	key := creds.APIKeyForRoute(slot)
	if key == "" {
		if creds.AmbientRefused {
			return nil, credroute.Spend{}, &ErrAmbientCredentialRefused{Provider: string(slot), Spec: route.Spec}
		}
		return nil, credroute.Spend{}, &errNoClawCredential{Spec: route.Spec}
	}
	spend := credroute.KeySpend(creds, slot)
	client, err := b.host.Bind(route.Wire, func(turn context.Context) (string, error) {
		current, ok := secrets.CredentialsFromContext(turn)
		if !ok || !b.valid(turn) || current.APIKeyForRoute(slot) != key || credroute.KeySpend(current, slot) != spend {
			return "", relayUnsupported("changed ACP funding or invocation")
		}
		return key, nil
	})
	if err != nil || client == nil {
		return nil, credroute.Spend{}, relayUnsupported("qualified ACP host")
	}
	return client, spend, nil
}
