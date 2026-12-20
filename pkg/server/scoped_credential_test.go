package server

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

func armStoredRoutes(f *policyFixture) {
	f.Helper()
	if f.armed.IsZero() {
		f.arm()
	}
	generic := secrets.NewMemoryGenericSecretStore()
	for _, s := range []*Server{f.a, f.b} {
		s.genericSecrets = generic
		s.registerGenericSecretRoutes()
		s.registerOrgCredentialRoutes()
		s.authSvc.SetStepUpObserver(func() (time.Time, time.Time, bool) { return f.claim, f.armed, f.known })
	}
}

// One account created through q, no password. TOTP enrollment and
// confirmation cross the two services before the policy activates.
func storedSession(f *policyFixture) (auth.LoginResult, string) {
	f.Helper()
	ctx := f.Context()
	if err := f.providers.Create(ctx, orgsso.OrgSSOProvider{ID: "q", TenantID: "tx", Kind: orgsso.KindOIDC, Enabled: true, IssuerURL: "https://sso.example.test", ClientID: "iterion", DefaultRole: identity.RoleMember, CreatedAt: time.Now()}); err != nil {
		f.Fatal(err)
	}
	f.evidence.Catalog = []auth.ProviderFact{{ID: "q", TeamID: "tx", Kind: orgsso.KindOIDC, DefaultRole: identity.RoleMember}}
	ext := oidc.ExternalUser{Provider: "oidc-org-q", Subject: "external", Name: "external", Email: "sso-only@example.test"}
	member, err := f.a.authSvc.LoginWithExternalForOrg(ctx, ext, "tx", "q", "ua", "ip")
	if err != nil {
		f.Fatal(err)
	}
	seedTeamGrant(f.T, f.a, member.User.ID, "ty", identity.RoleMember)
	seedOrgRow(f.T, f.a, member.User.ID, "oy", identity.OrgRoleMember)
	_, answers := f.firstEnrollment(f.b, member, false)
	time.Sleep(time.Minute)
	initial, err := f.a.authSvc.LoginWithExternalForOrg(ctx, ext, "tx", "q", "ua", "ip")
	member = f.answer(initial, err, mfa.KindTOTP, answers.totp())
	if member.Restricted || member.ActiveTeamID != "tx" {
		f.Fatal("missing full session in X")
	}
	y := policyResult[AuthSessionResponse](f.T, f.do(f.a, member.AccessToken, "POST", "/api/auth/me/team/ty", "", 200))
	other, err := f.b.signer.Verify(y.AccessToken)
	if err != nil || other.TeamID != "ty" || other.UserID != member.User.ID {
		f.Fatal("missing Y selector")
	}
	f.put(policyPlatform, `{"grace_seconds":0,"roles":{"super_admin":{"required":false}}}`)
	return member, y.AccessToken
}

const storedKeyBody = `{"provider":"anthropic","name":"example","secret":"synthetic"}`
const storedGenericBody = `{"name":"EXAMPLE","secret":"synthetic"}`

func TestStepUpActions(t *testing.T) {
	platformBranchCases(t)
	migratedProviderCases(t, false)
	providerActions(t)
	patActionCases(t)
	policyWitness(t, "W31/TeamCredentials", func(f *policyFixture) {
		member, _ := storedSession(f)
		seedOrg(f.T, f.a, "ol", "org-l")
		seedTeamInOrg(f.T, f.a, "tl", "ol")
		seedOrgRow(f.T, f.a, member.User.ID, "ol", identity.OrgRoleMember)
		seedTeamGrant(f.T, f.a, member.User.ID, "tl", identity.RoleMember)
		armStoredRoutes(f)
		// q's own permissive scope and a second permissive destination.
		for _, team := range []string{"tx", "tl"} {
			f.do(f.b, member.AccessToken, "POST", "/api/me/secrets", storedGenericBody, 200, tenantScopeHeader, team)
			rows, err := f.a.genericSecrets.ListByUser(store.WithTenant(f.Context(), team), team, member.User.ID)
			if err != nil || len(rows) != 1 || rows[0].TenantID != team {
				f.Fatal("held proof did not reach the selected permissive scope")
			}
		}
	})
	policyWitness(t, "W104/PersonalKey", func(f *policyFixture) {
		member, y := storedSession(f)
		f.put(policyX, policyRequire)
		f.put(policyY, policyRequire)
		armStoredRoutes(f)
		for _, tc := range []struct{ path, body string }{{"/api/me/api-keys", storedKeyBody}, {"/api/me/secrets", storedGenericBody}} {
			f.do(f.b, y, "POST", tc.path, tc.body, 403)
			f.do(f.a, member.AccessToken, "POST", tc.path, tc.body, 200)
		}
		checkPersonalRows(f, member.User.ID)
	})
	policyWitness(t, "W122/RecordOwner", func(f *policyFixture) {
		member, y := storedSession(f)
		f.put(policyX, policyRequire)
		f.put(policyY, policyRequire)
		armStoredRoutes(f)
		for _, tc := range []struct{ path, body string }{{"/api/me/api-keys", storedKeyBody}, {"/api/me/secrets", storedGenericBody}} {
			f.do(f.a, member.AccessToken, "POST", tc.path, tc.body, 403, tenantScopeHeader, "ty")
			f.do(f.b, y, "POST", tc.path, tc.body, 200, tenantScopeHeader, "tx")
		}
		checkPersonalRows(f, member.User.ID)
		for _, team := range []string{"ty", "tx"} {
			ctx := store.WithTenant(f.Context(), team)
			key := secrets.ApiKey{ID: "key-" + team, ScopeTeamID: team, ScopeUserID: member.User.ID, Name: "old", Provider: secrets.ProviderAnthropic}
			rec := secrets.GenericSecret{ID: "generic-" + team, ScopeTeamID: team, ScopeUserID: member.User.ID, Name: "old"}
			if err := f.a.apiKeys.Create(ctx, key); err != nil {
				f.Fatal(err)
			}
			if err := f.a.genericSecrets.Create(ctx, rec); err != nil {
				f.Fatal(err)
			}
			access, want, status := y, "renamed", 200
			if team == "ty" {
				access, want, status = member.AccessToken, "old", 403
			}
			for _, path := range []string{"/api/me/api-keys/" + key.ID, "/api/me/secrets/" + rec.ID} {
				f.do(f.b, access, "PATCH", path, `{"name":"renamed"}`, status, tenantScopeHeader, team)
			}
			k, err := f.a.apiKeys.Get(ctx, key.ID)
			if err != nil || k.Name != want {
				f.Fatal("key edit landed at wrong owner")
			}
			r, err := f.a.genericSecrets.Get(ctx, rec.ID)
			if err != nil || r.Name != want {
				f.Fatal("generic edit landed at wrong owner")
			}
			if team == "tx" {
				status = 204
			}
			f.do(f.a, access, "DELETE", "/api/me/api-keys/"+key.ID, "", status, tenantScopeHeader, team)
			f.do(f.b, access, "DELETE", "/api/me/secrets/"+rec.ID, "", status, tenantScopeHeader, team)
			_, ke := f.b.apiKeys.Get(ctx, key.ID)
			_, re := f.a.genericSecrets.Get(ctx, rec.ID)
			if team == "ty" && (ke != nil || re != nil) || team == "tx" && (!errors.Is(ke, secrets.ErrApiKeyNotFound) || !errors.Is(re, secrets.ErrGenericSecretNotFound)) {
				f.Fatal("delete landed at wrong owner")
			}
		}
	})
}

func checkPersonalRows(f *policyFixture, user string) {
	f.Helper()
	for team, want := range map[string]int{"tx": 1, "ty": 0} {
		ctx := store.WithTenant(f.Context(), team)
		keys, err := f.a.apiKeys.ListByUser(ctx, team, user)
		if err != nil || len(keys) != want || want != 0 && keys[0].TenantID != team {
			f.Fatal("key created outside selected team")
		}
		rows, err := f.b.genericSecrets.ListByUser(ctx, team, user)
		if err != nil || len(rows) != want || want != 0 && rows[0].TenantID != team {
			f.Fatal("generic created outside selected team")
		}
	}
}

func TestStoredCredentialActions(t *testing.T) {
	policyWitness(t, "SharedAndAudience", func(f *policyFixture) {
		f.put(policyPlatform, `{"roles":{"super_admin":{"required":false}}}`)
		armStoredRoutes(f)
		access := f.admin.AccessToken
		ctx := store.WithTenant(f.Context(), "tx")
		key := policyResult[apiKeyView](f.T, f.do(f.a, access, "POST", "/api/teams/tx/api-keys", storedKeyBody, 200))
		rec := policyResult[genericSecretView](f.T, f.do(f.b, access, "POST", "/api/teams/tx/secrets", storedGenericBody, 200))
		f.do(f.b, access, "PATCH", "/api/me/api-keys/"+key.ID, `{"name":"renamed"}`, 200, tenantScopeHeader, "tx")
		f.do(f.a, access, "PATCH", "/api/me/secrets/"+rec.ID, `{"name":"renamed"}`, 200, tenantScopeHeader, "tx")
		k, err := f.a.apiKeys.Get(ctx, key.ID)
		if err != nil || k.Name != "renamed" || k.ScopeUserID != "" {
			f.Fatal("shared key edit failed")
		}
		r, err := f.b.genericSecrets.Get(ctx, rec.ID)
		if err != nil || r.Name != "renamed" || r.ScopeUserID != "" {
			f.Fatal("shared generic edit failed")
		}
		const audience = "/api/orgs/ox/credential-audience"
		f.do(f.b, access, "PATCH", audience, `{"teams":["ty"]}`, 422)
		f.do(f.a, access, "PATCH", audience, `{"teams":["tx","tx"]}`, 200)
		f.do(f.b, access, "PATCH", audience, `{"all_teams":true}`, 200)
		org, err := f.a.authStore().GetOrg(ctx, "ox")
		if err != nil || !org.CredentialAudience.AllTeams || len(org.CredentialAudience.Teams) != 1 || org.CredentialAudience.Teams[0] != "tx" {
			f.Fatal("org audience merge failed")
		}
		f.do(f.a, access, "POST", "/api/orgs/ox/api-keys", storedKeyBody, 200)
		f.do(f.b, access, "DELETE", "/api/me/api-keys/"+key.ID, "", 204, tenantScopeHeader, "tx")
		f.do(f.a, access, "DELETE", "/api/me/secrets/"+rec.ID, "", 204, tenantScopeHeader, "tx")
	})
	policyWitness(t, "MissingRow", func(f *policyFixture) {
		f.put(policyPlatform, `{"roles":{"super_admin":{"required":false}}}`)
		armStoredRoutes(f)
		cfgs := webhooks.NewMemoryConfigStore()
		seedSweepWebhook(f.T, cfgs, webhooks.Config{ID: "hook", TenantID: "tx", SecretOverrides: map[string]string{"a": "gone"}})
		f.a.webhookConfigs, f.b.webhookConfigs = cfgs, cfgs
		const path = "/api/me/secrets/gone"
		check := func(want int) {
			row, err := cfgs.Get(f.Context(), "hook")
			if err != nil || len(row.SecretOverrides) != want {
				f.Fatal("missing-record pin sweep had wrong authority")
			}
		}
		f.do(f.b, f.member.AccessToken, "DELETE", path, "", 404, tenantScopeHeader, "tx")
		check(1)
		f.do(f.a, f.admin.AccessToken, "DELETE", path, "", 404, tenantScopeHeader, "tx")
		check(0)
	})

	policyWitness(t, "ArmAndAge", func(f *policyFixture) {
		f.put(policyX, `{"categories":{"credentials":{"max_age_seconds":1}}}`)
		f.arm()
		access := f.member.AccessToken
		// The platform floors this one-second request at five minutes.
		time.Sleep(5*time.Minute + time.Second)
		const path = "/api/me/api-keys"
		f.do(f.a, access, "POST", path, storedKeyBody, 200, tenantScopeHeader, "tx")
		armStoredRoutes(f)
		f.do(f.b, access, "GET", path, "", 200, tenantScopeHeader, "tx")
		denied := f.do(f.b, access, "POST", path, storedKeyBody, 403, tenantScopeHeader, "tx")
		prompt := policyResult[stepUpResponse](f.T, denied)
		if prompt.ErrorCode != "step_up_required" || prompt.Scope != mfa.ScopeForTeam("ox", "tx") || prompt.Category != mfa.Credentials || prompt.MaximumAgeSeconds != 300 {
			f.Fatal("missing freshly bound credential prompt")
		}
		ctx := store.WithTenant(f.Context(), "tx")
		keys, err := f.b.apiKeys.ListByUser(ctx, "tx", f.member.User.ID)
		if err != nil || len(keys) != 1 {
			f.Fatal("post-arm refusal left a second key")
		}
		f.do(f.a, access, "POST", path, storedKeyBody, 200, tenantScopeHeader, "ty")
	})
	policyWitness(t, "Replay", func(f *policyFixture) {
		armStoredRoutes(f)
		access := f.member.AccessToken
		const path = "/api/me/api-keys"
		first := f.do(f.a, access, "POST", path, storedKeyBody, 200, tenantScopeHeader, "tx")
		act := first.Header().Get("Idempotency-Key")
		if act == "" {
			f.Fatal("missing action id")
		}
		replay := f.do(f.b, access, "POST", path, storedKeyBody, 200, tenantScopeHeader, "tx", "Idempotency-Key", act)
		result := policyResult[map[string]any](f.T, replay)
		if len(result) != 2 || result["done"] != true || result["act_id"] != act {
			f.Fatal("replay disclosed the protected response")
		}
		f.do(f.a, access, "POST", path, storedKeyBody, 422, tenantScopeHeader, "ty", "Idempotency-Key", act)
		ctx := store.WithTenant(f.Context(), "tx")
		keys, err := f.b.apiKeys.ListByUser(ctx, "tx", f.member.User.ID)
		if err != nil || len(keys) != 1 {
			f.Fatal("replay wrote a second key")
		}
	})
	policyWitness(t, "DeleteRollback", func(f *policyFixture) {
		f.put(policyPlatform, `{"roles":{"super_admin":{"required":false}}}`)
		armStoredRoutes(f)
		ctx := store.WithTenant(f.Context(), "tx")
		key := seedSweepKey(f.T, f.a.apiKeys, "tx", "pinned", secrets.ProviderAnthropic)
		cfgs := webhooks.NewMemoryConfigStore()
		seedSweepWebhook(f.T, cfgs, webhooks.Config{ID: "hook", TenantID: "tx", KeyOverrides: map[string]string{"a": key.ID}})
		f.b.webhookConfigs = failingPinSweep{ConfigStore: cfgs}
		access := f.admin.AccessToken
		path := "/api/teams/tx/api-keys/" + key.ID
		f.do(f.b, access, "DELETE", path, "", 500)
		if _, err := f.a.apiKeys.Get(ctx, key.ID); err != nil {
			f.Fatal("failed sweep committed deletion")
		}
		f.a.webhookConfigs = cfgs
		f.do(f.a, access, "DELETE", path, "", 204)
		row, err := cfgs.Get(f.Context(), "hook")
		if err != nil || len(row.KeyOverrides) != 0 {
			f.Fatal("completed delete kept a dead pin")
		}
	})

	policyWitness(t, "W2209/Expiry", func(f *policyFixture) {
		actor, err := f.a.signer.Verify(f.member.AccessToken)
		if err != nil || actor.ExpiresAt.IsZero() {
			f.Fatal("missing actor")
		}
		actor.ExpiresAt = time.Now().Add(time.Second)
		ctx := dispatchContext(f.T, actor)
		req := httptest.NewRequestWithContext(ctx, "POST", "/api/me/api-keys", nil)
		dst := storedTarget{"tx", actor.UserID, "tx"}
		k := secrets.ApiKey{ID: "expired", ScopeTeamID: "tx", ScopeUserID: actor.UserID, Provider: secrets.ProviderAnthropic}
		var called bool
		w := httptest.NewRecorder()
		ok := f.a.writeStored(w, req, dst, "key-create", "expiry", func(tx secrets.StoredWrite) error {
			if err := tx.CreateKey(k); err != nil {
				return err
			}
			called = true
			time.Sleep(time.Until(actor.ExpiresAt))
			return nil
		})
		if ok || !called || w.Code != 401 {
			f.Fatalf("expired write status %d, candidate staged %v", w.Code, called)
		}
		if _, err = f.b.apiKeys.Get(store.WithTenant(context.Background(), "tx"), k.ID); !errors.Is(err, secrets.ErrApiKeyNotFound) {
			f.Fatal("expired key escaped rollback")
		}
	})
}

func TestStoredCredentialAuthority(t *testing.T) {
	for _, scenario := range []string{"grant", "platform", "missing"} {
		t.Run(scenario, func(t *testing.T) {
			hook := &interleavedActRing{}
			a, b, actor, demote := platformTestPods(t, "", nil, platformTestConfig{authOnly: true, ring: hook})
			if err := a.authSvc.ArmRecords(t.Context(), time.Now(), map[string]bool{actor.UserID: true}); err != nil {
				t.Fatal(err)
			}
			seedOrg(t, a, "org", "org")
			seedTeamInOrg(t, a, "team", "org")
			if scenario != "platform" {
				seedTeamGrant(t, a, actor.UserID, "team", identity.RoleAdmin)
				seedOrgRow(t, a, actor.UserID, "org", identity.OrgRoleAdmin)
			}
			keys := secrets.NewMemoryApiKeyStore()
			a.apiKeys, b.apiKeys = keys, keys
			ctx := store.WithTenant(dispatchContext(t, actor), "team")
			var crossed bool
			hook.before = func() {
				crossed = true
				switch scenario {
				case "grant":
					// Two other grants would still allow this write.
					seedTeamGrant(t, b, actor.UserID, "team", identity.RoleMember)
				case "platform":
					demote()
				case "missing":
					seedSweepKey(t, b.apiKeys, "team", "created", secrets.ProviderAnthropic)
				}
			}
			w := httptest.NewRecorder()
			if scenario == "missing" {
				cfgs := webhooks.NewMemoryConfigStore()
				seedSweepWebhook(t, cfgs, webhooks.Config{ID: "hook", TenantID: "team", KeyOverrides: map[string]string{"a": "created"}})
				a.webhookConfigs = cfgs
				r := httptest.NewRequestWithContext(ctx, "DELETE", "/api/teams/team/api-keys/created", nil)
				r.SetPathValue("id", "team")
				r.SetPathValue("key_id", "created")
				a.handleDeleteApiKey(w, r)
				row, err := cfgs.Get(ctx, "hook")
				if !crossed || w.Code != 409 || err != nil || len(row.KeyOverrides) != 1 {
					t.Fatalf("missing row reappeared, status %d, crossed %v", w.Code, crossed)
				}
				return
			}
			r := httptest.NewRequestWithContext(ctx, "POST", "/api/teams/team/api-keys", strings.NewReader(storedKeyBody))
			r.SetPathValue("id", "team")
			a.handleCreateTeamApiKey(w, r)
			rows, err := b.apiKeys.ListByTeam(ctx, "team", "")
			if !crossed || w.Code != 403 && w.Code != 401 || err != nil || len(rows) != 0 {
				t.Fatalf("changed authority was not refused, status %d, crossed %v", w.Code, crossed)
			}
		})
	}
}

// The writer committed under the original platform authority. The new
// standing controls disclosure even when the receipt is durable.
func TestStoredCredentialDisclosure(t *testing.T) {
	a, b, actor, demote := platformTestPods(t, "", nil, platformTestConfig{authOnly: true})
	if err := a.authSvc.ArmRecords(t.Context(), time.Now(), map[string]bool{actor.UserID: true}); err != nil {
		t.Fatal(err)
	}
	seedOrg(t, a, "org", "org")
	seedTeamInOrg(t, a, "team", "org")
	keys := secrets.NewMemoryApiKeyStore()
	a.apiKeys, b.apiKeys = keys, keys
	ctx := store.WithTenant(dispatchContext(t, actor), "team")
	r := httptest.NewRequestWithContext(ctx, "POST", "/api/teams/team/api-keys", nil)
	w := httptest.NewRecorder()
	dst := storedTarget{"team", "", "team"}
	key := secrets.ApiKey{ID: "stored", ScopeTeamID: "team", Provider: secrets.ProviderAnthropic}
	ok := a.writeStored(w, r, dst, "key-create", "example", func(tx secrets.StoredWrite) error {
		credentialtx.AfterCommit(tx.Context(), demote)
		return tx.CreateKey(key)
	})
	if _, err := b.apiKeys.Get(ctx, key.ID); err != nil {
		t.Fatal("initial write did not commit")
	}
	if ok || w.Code != 401 && w.Code != 403 {
		t.Fatalf("post-commit revocation disclosed a result, status %d", w.Code)
	}
}
