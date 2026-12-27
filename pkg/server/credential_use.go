package server

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/iterion-cloud/iterion/pkg/agora/devicetoken"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/pat"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

const patCredential secrets.CredentialKind = "pat"

func patUseMarker(ps pat.Store) secrets.UseMarker {
	if ps == nil {
		return nil
	}
	return func(ctx context.Context, use secrets.CredentialUse, at time.Time) error {
		err := ps.MarkUsed(ctx, use.ID, at)
		if errors.Is(err, pat.ErrNotFound) {
			return nil
		}
		return err
	}
}

// Detached writes must keep the store from the request. The default ledger
// preserves context values through its throttle and write timeout, so the
// worker can use that store without reading the server's fields again.
type detachedMarkerKey struct{ kind secrets.CredentialKind }

func detachedUseContext(kind secrets.CredentialKind, mark secrets.UseMarker) context.Context {
	return context.WithValue(context.Background(), detachedMarkerKey{kind}, mark)
}

func (s *Server) markPATUsed(id string) {
	uses := s.credentialUses()
	ctx := detachedUseContext(patCredential, patUseMarker(s.pats))
	s.goSafe("pat-markused", func() { uses.RecordUse(ctx, secrets.CredentialUse{Kind: patCredential, ID: id}) })
}

// CredentialUseStores are the stores whose records carry a credential's
// `last_used_at`: the server process's credential-use ledger writes each
// kind through its store. A nil store wires no marker for its kind.
type CredentialUseStores struct {
	PAT              pat.Store
	AgoraDevices     devicetoken.Store
	GenericSecrets   secrets.GenericSecretStore
	ApiKeys          secrets.ApiKeyStore
	OAuth            secrets.OAuthStore
	ForgeConnections connection.ForgeStore
	Connections      connection.Store
	ForgeOAuthApps   forge.OAuthAppStore
	Webhooks         webhooks.ConfigStore
	OrgSSO           orgsso.Store
}

// NewCredentialUseLedger is the server process's UseRecorder: one throttle
// table shared by every reader of a stored credential (handlers, workers,
// publisher, credential pool), each kind written through its own store.
func NewCredentialUseLedger(logger *iterlog.Logger, st CredentialUseStores) *secrets.UseLedger {
	markers := map[secrets.CredentialKind]secrets.UseMarker{}
	if st.PAT != nil {
		markers[patCredential] = patUseMarker(st.PAT)
	}
	if st.AgoraDevices != nil {
		markers[agoraCredential] = agoraUseMarker(st.AgoraDevices)
	}
	if st.GenericSecrets != nil {
		markers[secrets.CredentialGenericSecret] = secrets.GenericSecretUseMarker(st.GenericSecrets)
	}
	if st.ApiKeys != nil {
		markers[secrets.CredentialAPIKey] = secrets.ApiKeyUseMarker(st.ApiKeys)
	}
	if st.OAuth != nil {
		markers[secrets.CredentialOAuth] = secrets.OAuthUseMarker(st.OAuth)
	}
	if st.ForgeConnections != nil {
		markers[secrets.CredentialForgeConn] = connection.ForgeConnUseMarker(st.ForgeConnections)
	}
	if st.Connections != nil {
		markers[secrets.CredentialConnection] = connection.ConnectionUseMarker(st.Connections)
	}
	if st.ForgeOAuthApps != nil {
		markers[secrets.CredentialForgeOAuthApp] = forge.OAuthAppUseMarker(st.ForgeOAuthApps)
	}
	if st.Webhooks != nil {
		markers[secrets.CredentialWebhook] = webhookUseMarker(st.Webhooks)
	}
	if st.OrgSSO != nil {
		markers[secrets.CredentialOrgSSO] = orgsso.UseMarker(st.OrgSSO)
	}
	return secrets.NewUseLedger(logger, markers)
}

// webhookUseMarker writes a webhook's last_used_at under the webhook's own
// identity, as its deliveries are authenticated. A webhook deleted since it
// was read is not an error.
func webhookUseMarker(configs webhooks.ConfigStore) secrets.UseMarker {
	if configs == nil {
		return nil
	}
	return func(ctx context.Context, use secrets.CredentialUse, at time.Time) error {
		err := configs.MarkUsed(store.WithIdentity(ctx, use.TenantID, webhookActor(use.ID)), use.ID, at)
		if errors.Is(err, webhooks.ErrNotFound) {
			return nil
		}
		return err
	}
}

// serverUsesMu guards the lazily built default ledger of a server handed no
// Config.CredentialUses. Package-level: a lock in Server must not be copied.
var serverUsesMu sync.Mutex

// credentialUses is the recorder every opening of the server records
// through: Config.CredentialUses when wired, otherwise one ledger over the
// server's own stores, built once. Resolve stores wired after New at
// write time unless the request captured one before detaching the write.
func (s *Server) credentialUses() secrets.UseRecorder {
	serverUsesMu.Lock()
	defer serverUsesMu.Unlock()
	if s.credUses != nil {
		return s.credUses
	}
	lazy := func(kind secrets.CredentialKind, build func() secrets.UseMarker) secrets.UseMarker {
		return func(ctx context.Context, use secrets.CredentialUse, at time.Time) error {
			mark, captured := ctx.Value(detachedMarkerKey{kind}).(secrets.UseMarker)
			if !captured {
				mark = build()
			}
			if mark == nil {
				return fmt.Errorf("no %s store is wired on this server", kind)
			}
			return mark(ctx, use, at)
		}
	}
	s.credUses = secrets.NewUseLedger(s.logger, map[secrets.CredentialKind]secrets.UseMarker{
		patCredential:   lazy(patCredential, func() secrets.UseMarker { return patUseMarker(s.pats) }),
		agoraCredential: lazy(agoraCredential, func() secrets.UseMarker { return agoraUseMarker(s.agoraDevices) }),
		secrets.CredentialGenericSecret: lazy(secrets.CredentialGenericSecret, func() secrets.UseMarker {
			if s.genericSecrets == nil {
				return nil
			}
			return secrets.GenericSecretUseMarker(s.genericSecrets)
		}),
		secrets.CredentialAPIKey: lazy(secrets.CredentialAPIKey, func() secrets.UseMarker {
			if s.apiKeys == nil {
				return nil
			}
			return secrets.ApiKeyUseMarker(s.apiKeys)
		}),
		secrets.CredentialOAuth: lazy(secrets.CredentialOAuth, func() secrets.UseMarker {
			if s.oauthStore == nil {
				return nil
			}
			return secrets.OAuthUseMarker(s.oauthStore)
		}),
		secrets.CredentialForgeConn: lazy(secrets.CredentialForgeConn, func() secrets.UseMarker {
			if s.forgeConnections == nil {
				return nil
			}
			return connection.ForgeConnUseMarker(s.forgeConnections)
		}),
		secrets.CredentialConnection: lazy(secrets.CredentialConnection, func() secrets.UseMarker {
			if s.connectionStore == nil {
				return nil
			}
			return connection.ConnectionUseMarker(s.connectionStore)
		}),
		secrets.CredentialForgeOAuthApp: lazy(secrets.CredentialForgeOAuthApp, func() secrets.UseMarker {
			if s.forgeOAuthApps == nil {
				return nil
			}
			return forge.OAuthAppUseMarker(s.forgeOAuthApps)
		}),
		secrets.CredentialWebhook: lazy(secrets.CredentialWebhook, func() secrets.UseMarker {
			return webhookUseMarker(s.webhookConfigs)
		}),
		secrets.CredentialOrgSSO: lazy(secrets.CredentialOrgSSO, func() secrets.UseMarker {
			if s.orgSSO == nil {
				return nil
			}
			return orgsso.UseMarker(s.orgSSO)
		}),
	})
	return s.credUses
}
