package server

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// Two independently wired services use the same test replica set. The
// ring hook moves a grant between admission and the transaction.
func TestMongoStoredCredentialActions(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("requires the MongoDB conformance fixture")
	}
	name := "stored_actions_" + uuid.NewString()
	ctx, cancel := mongotest.Ctx(t)
	t.Cleanup(cancel)
	ring, err := secrets.NewKeyRingSealer(map[string][]byte{"fixture": make([]byte, 32)}, "fixture")
	if err != nil {
		t.Fatal("fixture setup failed")
	}
	signer := mustSigner(t)
	hook := &interleavedActRing{ActKeyRing: ring}
	pod := func(bindings auth.ActKeyRing) *Server {
		client, err := mongo.Connect(options.Client().ApplyURI(uri))
		if err != nil {
			t.Fatal("MongoDB client unavailable")
		}
		db := client.Database(name)
		t.Cleanup(func() {
			ctx, cancel := mongotest.TeardownCtx()
			defer cancel()
			if bindings == hook {
				_ = db.Drop(ctx)
			}
			_ = client.Disconnect(ctx)
		})
		users, sessions := identity.NewMongoStore(db), auth.NewMongoSessionStore(db)
		factors, acts := mfa.NewMongoStore(db), auth.NewMongoCredentialActs(db, bindings, steadyActBudget, 0)
		keys, generic := secrets.NewMongoApiKeyStore(db), secrets.NewMongoGenericSecretStore(db)
		for _, ensure := range []func(context.Context) error{users.EnsureSchema, sessions.EnsureSchema, factors.EnsureSchema, acts.EnsureSchema, keys.EnsureSchema, generic.EnsureSchema} {
			if err := ensure(ctx); err != nil {
				t.Fatal("failed to prepare credential schema")
			}
		}
		records, err := auth.NewRecords(factors, ring, acts, auth.Backfill{DB: db, Sessions: sessions, Timeout: steadyActBudget}, mfa.Options{})
		if err != nil {
			t.Fatal("records setup failed")
		}
		svc, err := auth.NewService(auth.Config{Store: users, Sessions: sessions, Signer: signer, SignupMode: auth.SignupOpen, Records: records, RefreshTTL: time.Hour})
		if err != nil {
			t.Fatal("auth service setup failed")
		}
		s := &Server{mux: newRecordingMux(), authSvc: svc, signer: signer, sealer: ring, logger: iterlog.Nop(), apiKeys: keys, genericSecrets: generic, webhookConfigs: webhooks.NewMongoStores(db).Configs}
		s.registerAuthRoutes()
		s.registerBYOKRoutes()
		s.registerGenericSecretRoutes()
		s.registerOrgCredentialRoutes()
		return s
	}
	f := &policyFixture{T: t, a: pod(hook), b: pod(ring)}
	login, err := f.b.authSvc.Register(ctx, policyMemberEmail, fixturePassword, "Member", "", "ua", "ip")
	if err != nil {
		t.Fatal("registration failed")
	}
	seedOrg(t, f.b, "ox", "org-x")
	seedTeamInOrg(t, f.b, "tx", "ox")
	seedTeamGrant(t, f.b, login.User.ID, "tx", identity.RoleAdmin)
	seedOrgRow(t, f.b, login.User.ID, "ox", identity.OrgRoleAdmin)
	at := time.Now().UTC().Truncate(time.Millisecond)
	observe := func() (time.Time, time.Time, bool) { return at, at, true }
	for _, s := range []*Server{f.a, f.b} {
		if err := s.authSvc.ArmRecords(ctx, at, map[string]bool{}); err != nil {
			t.Fatal("records activation failed")
		}
		s.authSvc.SetEnforcementObserver(observe)
		s.authSvc.SetStepUpObserver(observe)
	}
	tenant := store.WithTenant(ctx, "tx")
	access := login.AccessToken
	key := policyResult[apiKeyView](t, f.do(f.a, access, "POST", "/api/me/api-keys", storedKeyBody, 200, tenantScopeHeader, "tx"))
	f.do(f.b, access, "PATCH", "/api/me/api-keys/"+key.ID, `{"name":"new"}`, 200, tenantScopeHeader, "tx")
	saved, err := f.a.apiKeys.Get(tenant, key.ID)
	if err != nil || saved.Name != "new" || saved.ScopeUserID != login.User.ID {
		t.Fatal("personal key edit failed")
	}
	rec := policyResult[genericSecretView](t, f.do(f.a, access, "POST", "/api/teams/tx/secrets", storedGenericBody, 200))
	path := "/api/me/secrets/" + rec.ID
	f.do(f.b, access, "PATCH", path, `{"name":"rotated"}`, 200, tenantScopeHeader, "tx")
	f.do(f.a, access, "PATCH", "/api/orgs/ox/credential-audience", `{"teams":["tx"]}`, 200)
	org, err := f.b.authStore().GetOrg(ctx, "ox")
	if err != nil || len(org.CredentialAudience.Teams) != 1 || org.CredentialAudience.Teams[0] != "tx" {
		t.Fatal("org audience was not committed")
	}
	seedSweepWebhook(t, f.b.webhookConfigs, webhooks.Config{ID: "hook", TenantID: "tx", SecretOverrides: map[string]string{"a": rec.ID}})
	f.a.webhookConfigs = failingPinSweep{ConfigStore: f.a.webhookConfigs}
	f.do(f.a, access, "DELETE", path, "", 500, tenantScopeHeader, "tx")
	if row, err := f.b.genericSecrets.Get(tenant, rec.ID); err != nil || row.Name != "rotated" {
		t.Fatal("failed pin sweep committed deletion")
	}
	f.do(f.b, access, "DELETE", path, "", 204, tenantScopeHeader, "tx")
	if _, err := f.a.genericSecrets.Get(tenant, rec.ID); !errors.Is(err, secrets.ErrGenericSecretNotFound) {
		t.Fatal("successful deletion left a row")
	}
	cfg, err := f.a.webhookConfigs.Get(ctx, "hook")
	if err != nil || len(cfg.SecretOverrides) != 0 {
		t.Fatal("successful deletion left a pin")
	}
	hook.before = func() { seedTeamGrant(t, f.b, login.User.ID, "tx", identity.RoleMember) }
	f.do(f.a, access, "POST", "/api/teams/tx/api-keys", storedKeyBody, 403)
	rows, err := f.b.apiKeys.ListByTeam(tenant, "tx", "")
	if err != nil || len(rows) != 0 || hook.before != nil {
		t.Fatal("grant changed and the write fell back to the org")
	}
}
