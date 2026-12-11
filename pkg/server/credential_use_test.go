package server

import (
	"context"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// credentialUseServer is a forge test server whose credential stores are
// all memory twins and whose credential-use ledger writes through them at a
// fixed clock.
func credentialUseServer(t *testing.T, at time.Time) *Server {
	t.Helper()
	s := newForgeTestServer(t)
	s.apiKeys = secrets.NewMemoryApiKeyStore()
	s.oauthStore = secrets.NewMemoryOAuthStore()
	s.forgeOAuthApps = forge.NewMemoryOAuthAppStore()
	s.orgSSO = orgsso.NewMemoryStore()
	l := NewCredentialUseLedger(nil, CredentialUseStores{
		GenericSecrets:   s.genericSecrets,
		ApiKeys:          s.apiKeys,
		OAuth:            s.oauthStore,
		ForgeConnections: s.forgeConnections,
		ForgeOAuthApps:   s.forgeOAuthApps,
		Webhooks:         s.webhookConfigs,
		OrgSSO:           s.orgSSO,
	})
	l.SetClock(func() time.Time { return at })
	s.credUses = l
	return s
}

func sameTime(got *time.Time, want time.Time) bool { return got != nil && got.Equal(want) }

// TestEveryServerReaderOfAStoredCredentialMovesItsLastUsedAt: one row per
// credential kind the server opens, each through the server's own reader,
// asserting the record's last_used_at in its store. The webhook kind's row
// is TestIngress_ARefusedDeliveryDoesNotMarkTheIngressUsed: an accepted
// delivery commits the secret's use, a refused one does not.
func TestEveryServerReaderOfAStoredCredentialMovesItsLastUsedAt(t *testing.T) {
	at := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	ctx := store.WithTenant(context.Background(), "t1")

	t.Run("forge connection: the admin client factory", func(t *testing.T) {
		s := credentialUseServer(t, at)
		conn := forge.Connection{ID: "fc1", TenantID: "t1", Provider: forge.ProviderGitLab, Kind: forge.KindPAT, ForgeBaseURL: "https://gitlab.com", Status: forge.StatusActive}
		sealed, err := connection.SealForgeCredential(s.sealer, conn.ID, connection.ForgeCredential{PATToken: "glpat-usetest"})
		if err != nil {
			t.Fatal(err)
		}
		conn.SealedPayload = sealed
		if err := s.forgeConnections.Create(ctx, conn); err != nil {
			t.Fatal(err)
		}
		if _, err := s.forgeAdminFor(ctx, conn); err != nil {
			t.Fatal(err)
		}
		got, err := s.forgeConnections.Get(ctx, "t1", conn.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !sameTime(got.LastUsedAt, at) {
			t.Fatalf("last_used_at = %v, want %v", got.LastUsedAt, at)
		}
	})

	t.Run("generic secret: a bot's forge_token bound to its forge", func(t *testing.T) {
		s := credentialUseServer(t, at)
		gs := secrets.GenericSecret{ID: secrets.NewGenericSecretID(), ScopeTeamID: "t1", Name: "forge_token"}
		if err := secrets.SealInto(s.sealer, &gs, "ghp_usetest"); err != nil {
			t.Fatal(err)
		}
		if err := s.genericSecrets.Create(ctx, gs); err != nil {
			t.Fatal(err)
		}
		cred, ok, err := s.resolveBotForgeCredential(ctx, "t1", "bot", forge.ProviderGitHub, nil)
		if err != nil || !ok || len(cred.forges) == 0 {
			t.Fatalf("resolve = (%+v, %v, %v), want a bound credential", cred, ok, err)
		}
		got, err := s.genericSecrets.Get(ctx, gs.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !sameTime(got.LastUsedAt, at) {
			t.Fatalf("last_used_at = %v, want %v", got.LastUsedAt, at)
		}
	})

	t.Run("api key: the BYOK resolution", func(t *testing.T) {
		s := credentialUseServer(t, at)
		k := secrets.ApiKey{ID: "k1", ScopeTeamID: "t1", Provider: secrets.ProviderOpenAI, Name: "k"}
		sealed, err := secrets.SealAPIKeyFor(s.sealer, k, []byte("sk-usetest"))
		if err != nil {
			t.Fatal(err)
		}
		k.SealedSecret = sealed
		if err := s.apiKeys.Create(ctx, k); err != nil {
			t.Fatal(err)
		}
		res, err := secrets.Resolve(ctx, s.apiKeys, "t1", "", "", []secrets.Provider{secrets.ProviderOpenAI}, nil, s.sealer, s.credentialUses(), nil, nil)
		if err != nil || string(res[secrets.ProviderOpenAI].Plaintext) != "sk-usetest" {
			t.Fatalf("resolve = (%v, %v)", res, err)
		}
		got, err := s.apiKeys.Get(ctx, k.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !sameTime(got.LastUsedAt, at) {
			t.Fatalf("last_used_at = %v, want %v", got.LastUsedAt, at)
		}
	})

	t.Run("oauth record: the subscription opener", func(t *testing.T) {
		s := credentialUseServer(t, at)
		rec := secrets.OAuthRecord{ID: "o1", UserID: "u1", Kind: secrets.OAuthKindClaudeCode}
		sealed, err := secrets.SealOAuthPayload(s.sealer, rec.UserID, rec.Kind, []byte(`{"claudeAiOauth":{}}`))
		if err != nil {
			t.Fatal(err)
		}
		rec.SealedPayload = sealed
		if err := s.oauthStore.Upsert(ctx, rec); err != nil {
			t.Fatal(err)
		}
		if _, err := secrets.UseOAuthPayload(ctx, s.credentialUses(), s.sealer, rec); err != nil {
			t.Fatal(err)
		}
		got, err := s.oauthStore.GetByID(ctx, rec.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !sameTime(got.LastUsedAt, at) {
			t.Fatalf("last_used_at = %v, want %v", got.LastUsedAt, at)
		}
	})

	t.Run("forge oauth app: its client secret and its App key", func(t *testing.T) {
		for _, which := range []string{"client secret", "app private key"} {
			s := credentialUseServer(t, at)
			app := forge.ForgeOAuthApp{ID: "app1", TenantID: "t1", Provider: forge.ProviderGitHub, ClientID: "cid", ProviderAppID: "42"}
			var err error
			if app.SealedSecret, err = forge.SealOAuthAppSecret(s.sealer, app.ID, "csecret"); err != nil {
				t.Fatal(err)
			}
			if app.SealedPrivateKey, err = forge.SealForgeAppPrivateKey(s.sealer, app.ID, "pem"); err != nil {
				t.Fatal(err)
			}
			if err := s.forgeOAuthApps.Create(ctx, app); err != nil {
				t.Fatal(err)
			}
			if which == "client secret" {
				if _, ok := s.forgeOAuthClientFromRecord(ctx, app); !ok {
					t.Fatal("the OAuth client was not built")
				}
			} else if _, ok := s.githubAppConfigFromRecord(ctx, app); !ok {
				t.Fatal("the App config was not built")
			}
			got, err := s.forgeOAuthApps.Get(ctx, app.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !sameTime(got.LastUsedAt, at) {
				t.Fatalf("%s: last_used_at = %v, want %v", which, got.LastUsedAt, at)
			}
		}
	})

	t.Run("org sso provider: the OIDC connector", func(t *testing.T) {
		s := credentialUseServer(t, at)
		row := orgsso.OrgSSOProvider{ID: "sso1", TenantID: "t1", Kind: orgsso.KindOIDC, Enabled: true, IssuerURL: "https://idp.example.com", ClientID: "c"}
		sealed, err := orgsso.SealClientSecret(s.sealer, row.ID, "oidc-secret")
		if err != nil {
			t.Fatal(err)
		}
		row.SealedSecret = sealed
		if err := s.orgSSO.Create(ctx, row); err != nil {
			t.Fatal(err)
		}
		if _, err := s.buildOrgOIDCConnector(ctx, row); err != nil {
			t.Fatal(err)
		}
		got, err := s.orgSSO.Get(ctx, row.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !sameTime(got.LastUsedAt, at) {
			t.Fatalf("last_used_at = %v, want %v", got.LastUsedAt, at)
		}
	})
}

// TestARefusedForgeTokenRecordsNoUse: a managed secret copying a pat
// connection's token the pasted-token policy refuses is opened, refused at
// the binding, and leaves last_used_at untouched.
func TestARefusedForgeTokenRecordsNoUse(t *testing.T) {
	at := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	ctx := store.WithTenant(context.Background(), "t1")
	s := credentialUseServer(t, at)
	gs := secrets.GenericSecret{ID: secrets.NewGenericSecretID(), ScopeTeamID: "t1", Name: "forge_token"}
	if err := secrets.SealInto(s.sealer, &gs, "gho_16C7e42F292c6912E7710c838347Ae178B4a"); err != nil {
		t.Fatal(err)
	}
	if err := s.genericSecrets.Create(ctx, gs); err != nil {
		t.Fatal(err)
	}
	conn := forge.Connection{ID: "fc1", TenantID: "t1", Provider: forge.ProviderGitHub, Kind: forge.KindPAT, Status: forge.StatusActive, ManagedSecretID: gs.ID}
	if err := s.forgeConnections.Create(ctx, conn); err != nil {
		t.Fatal(err)
	}
	cred, ok, err := s.resolveBotForgeCredential(ctx, "t1", "bot", forge.ProviderGitHub, nil)
	if err != nil || !ok {
		t.Fatalf("resolve = (%v, %v)", ok, err)
	}
	if len(cred.forges) != 0 {
		t.Fatalf("the refused token was bound to %v", cred.forges)
	}
	got, err := s.genericSecrets.Get(ctx, gs.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastUsedAt != nil {
		t.Fatalf("a refused token recorded a use at %v", got.LastUsedAt)
	}
}
