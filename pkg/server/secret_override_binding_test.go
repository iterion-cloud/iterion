package server

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/trigger"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// secret_overrides judged at WRITE time by the binding the forge credential
// chokepoint applies at delivery (forge_egress.go): each guard of
// judgeSecretOverrideBinding has its own scenario through the real route,
// on a fresh server, and the stored row is read back after a refusal.

const (
	overrideRealBase   = "https://gitlab.real.example"
	overrideEvilBase   = "https://gitlab.evil.example"
	overrideSelfHosted = "https://gitlab.selfhosted.example"
	// overrideManagedID is the orchestrator's usual forge_<provider>_… row.
	overrideManagedID = "forge_gitlab_ab12cd34"
)

// overrideBindingServer is pinRouteServer (team-a's org-scoped secret
// sec-org, hand-entered) with the forge stores wired and a GitLab
// connection at overrideRealBase whose managed secret is overrideManagedID,
// integrated on group/api.
func overrideBindingServer(t *testing.T) *Server {
	t.Helper()
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "")
	srv := pinRouteServer(t)
	srv.forgeConnections = connection.NewMemoryForgeStore()
	srv.forgeIntegrations = forge.NewMemoryRepoIntegrationStore()
	ctx := store.WithTenant(t.Context(), "team-a")
	if err := srv.forgeConnections.Create(ctx, forge.Connection{
		ID: "conn-real", TenantID: "team-a", Provider: forge.ProviderGitLab, Kind: forge.KindPAT,
		ForgeBaseURL: overrideRealBase, Status: forge.StatusActive, ManagedSecretID: overrideManagedID,
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.genericSecrets.Create(ctx, secrets.GenericSecret{
		ID: overrideManagedID, TenantID: "team-a", ScopeTeamID: "team-a",
		Name: "forge_gitlab_connreal", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.forgeIntegrations.Create(ctx, forge.RepoIntegration{
		ID: "ri-api", TenantID: "team-a", ConnectionID: "conn-real", Provider: forge.ProviderGitLab,
		RepoFullName: "group/api", ManagedSecretID: overrideManagedID, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	return srv
}

func createOverrideWebhook(t *testing.T, srv *Server, provider, pin, overrides string) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"name":"wh","provider":"` + provider + `","wildcard_bots":true,"secret_overrides":` + overrides
	if pin != "" {
		body += `,"forge_base_url":"` + pin + `"`
	}
	rec := httptest.NewRecorder()
	srv.handleCreateWebhook(rec, webhookAdminReq(t, http.MethodPost, "/api/teams/team-a/webhooks", "", body+"}"))
	return rec
}

func assertNoWebhookStored(t *testing.T, srv *Server) {
	t.Helper()
	if cfgs, _ := srv.webhookConfigs.ListByTenant(context.Background(), "team-a"); len(cfgs) != 0 {
		t.Fatalf("the refused create stored %d webhook(s)", len(cfgs))
	}
}

func assertOverrideRefused(t *testing.T, rec *httptest.ResponseRecorder, want ...string) {
	t.Helper()
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	for _, w := range want {
		if !strings.Contains(rec.Body.String(), w) {
			t.Fatalf("the refusal %s does not say %q", rec.Body.String(), w)
		}
	}
}

// The managed secret of the real connection, pinned on a webhook whose
// forge_base_url names another host: the chokepoint would never present it
// there, so the create is refused, naming the binding's kind and its remedy
// (never the origins it reaches: describe keeps those out of API bodies).
func TestSecretOverrides_WebhookCreateRefusesAManagedSecretPinnedElsewhere(t *testing.T) {
	srv := overrideBindingServer(t)
	rec := createOverrideWebhook(t, srv, "gitlab", overrideEvilBase, `{"forge_token":"`+overrideManagedID+`"}`)
	assertOverrideRefused(t, rec, "secret_overrides[forge_token]", "gitlab.evil.example", "managed-secret", "reaches only the forge of the connection that manages it", "use the connection of that forge instance")
	assertNoWebhookStored(t, srv)
}

// The positive control on the same route: the orchestrator's shape
// (forge_token → the connection's forge_gitlab_… secret, pinned on the
// connection's own forge) is accepted and stored.
func TestSecretOverrides_WebhookCreateAcceptsTheOrchestratorShape(t *testing.T) {
	srv := overrideBindingServer(t)
	rec := createOverrideWebhook(t, srv, "gitlab", overrideRealBase, `{"forge_token":"`+overrideManagedID+`"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	cfgs, err := srv.webhookConfigs.ListByTenant(context.Background(), "team-a")
	if err != nil || len(cfgs) != 1 {
		t.Fatalf("stored webhooks = %d (%v), want 1", len(cfgs), err)
	}
	if got := cfgs[0].SecretOverrides["forge_token"]; got != overrideManagedID {
		t.Fatalf("stored secret_overrides = %v, want forge_token → %s", cfgs[0].SecretOverrides, overrideManagedID)
	}
}

// A webhook of another forge provider: the GitLab connection's token is no
// GitHub credential, pinned or not.
func TestSecretOverrides_WebhookCreateRefusesAManagedSecretOfAnotherProvider(t *testing.T) {
	srv := overrideBindingServer(t)
	rec := createOverrideWebhook(t, srv, "github", "", `{"forge_token":"`+overrideManagedID+`"}`)
	assertOverrideRefused(t, rec, "secret_overrides[forge_token]", "gitlab connection conn-real", "github webhook")
	assertNoWebhookStored(t, srv)
}

// A webhook that talks to no forge (generic) is no lane for a connection's
// token.
func TestSecretOverrides_WebhookCreateRefusesAManagedSecretOnANonForgeLane(t *testing.T) {
	srv := overrideBindingServer(t)
	rec := createOverrideWebhook(t, srv, "generic", "", `{"forge_token":"`+overrideManagedID+`"}`)
	assertOverrideRefused(t, rec, "secret_overrides[forge_token]", "talks to no forge")
	assertNoWebhookStored(t, srv)
}

// A secret an integration manages whose connection is gone is still managed
// — never re-read as hand-entered — and binds nothing.
func TestSecretOverrides_WebhookCreateRefusesAManagedSecretOfARemovedConnection(t *testing.T) {
	srv := overrideBindingServer(t)
	ctx := store.WithTenant(t.Context(), "team-a")
	if err := srv.genericSecrets.Create(ctx, secrets.GenericSecret{
		ID: "sec-orphan", TenantID: "team-a", ScopeTeamID: "team-a", Name: "forge_token", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.forgeIntegrations.Create(ctx, forge.RepoIntegration{
		ID: "ri-orphan", TenantID: "team-a", ConnectionID: "conn-gone", Provider: forge.ProviderGitLab,
		RepoFullName: "group/old", ManagedSecretID: "sec-orphan", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	rec := createOverrideWebhook(t, srv, "gitlab", "", `{"forge_token":"sec-orphan"}`)
	assertOverrideRefused(t, rec, "secret_overrides[forge_token]", "conn-gone", "no longer exists")
	assertNoWebhookStored(t, srv)
}

// A hand-entered secret under a forge-secret name on a webhook pinned to a
// self-hosted host the operator does not list for the lane's provider:
// refused, naming the remedy — a listing for another provider does not
// qualify; the same create once the operator lists the host for GitLab is
// accepted.
func TestSecretOverrides_HandEnteredSecretPinnedOffTheSaaSOriginNeedsTheOperatorList(t *testing.T) {
	t.Run("unlisted", func(t *testing.T) {
		srv := overrideBindingServer(t)
		rec := createOverrideWebhook(t, srv, "gitlab", overrideSelfHosted, `{"forge_token":"sec-org"}`)
		assertOverrideRefused(t, rec, "secret_overrides[forge_token]", "gitlab.selfhosted.example", "hand-entered-secret", "ITERION_WEBHOOK_FORGE_HOSTS")
		assertNoWebhookStored(t, srv)
	})
	t.Run("listed for another provider", func(t *testing.T) {
		srv := overrideBindingServer(t)
		t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "forgejo:gitlab.selfhosted.example")
		rec := createOverrideWebhook(t, srv, "gitlab", overrideSelfHosted, `{"forge_token":"sec-org"}`)
		assertOverrideRefused(t, rec, "secret_overrides[forge_token]", "gitlab.selfhosted.example", "hand-entered-secret", "ITERION_WEBHOOK_FORGE_HOSTS")
		assertNoWebhookStored(t, srv)
	})
	t.Run("listed", func(t *testing.T) {
		srv := overrideBindingServer(t)
		t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "gitlab:gitlab.selfhosted.example")
		rec := createOverrideWebhook(t, srv, "gitlab", overrideSelfHosted, `{"forge_token":"sec-org"}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("code = %d, want 201 — the operator lists the host; body=%s", rec.Code, rec.Body.String())
		}
	})
}

// A hand-entered secret under a name no bot reads its forge token under
// keeps its alias on a pinned webhook: the server presents it to no forge.
func TestSecretOverrides_HandEnteredSecretKeepsANonForgeAlias(t *testing.T) {
	srv := overrideBindingServer(t)
	rec := createOverrideWebhook(t, srv, "gitlab", overrideSelfHosted, `{"NPM_TOKEN":"sec-org"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
}

// A PATCH that changes ONLY forge_base_url is judged against the overrides
// the webhook keeps: moving the pin away from the managed secret's forge is
// refused, and the stored row keeps its pin.
func TestSecretOverrides_WebhookPatchOfThePinAloneJudgesTheStoredOverrides(t *testing.T) {
	srv := overrideBindingServer(t)
	pins := map[string]string{"forge_token": overrideManagedID}
	seedSweepWebhook(t, srv.webhookConfigs, webhooks.Config{
		ID: "wh-pinned", TenantID: "team-a", Provider: webhooks.ProviderGitLab,
		ForgeBaseURL: overrideRealBase, SecretOverrides: maps.Clone(pins),
	})
	rec := httptest.NewRecorder()
	srv.handleUpdateWebhook(rec, webhookAdminReq(t, http.MethodPatch, "/api/teams/team-a/webhooks/wh-pinned", "wh-pinned",
		`{"forge_base_url":"`+overrideEvilBase+`"}`))
	assertOverrideRefused(t, rec, "secret_overrides[forge_token]", "gitlab.evil.example")
	got, err := srv.webhookConfigs.Get(context.Background(), "wh-pinned")
	if err != nil {
		t.Fatal(err)
	}
	if got.ForgeBaseURL != overrideRealBase || !maps.Equal(got.SecretOverrides, pins) {
		t.Fatalf("the refused edit stored pin %q / %v, want %q / %v", got.ForgeBaseURL, got.SecretOverrides, overrideRealBase, pins)
	}
}

func createOverrideTrigger(t *testing.T, srv *Server, repo, overrides string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.handleCreateTrigger(rec, triggerReqIn(t, "team-a", http.MethodPost, "/api/v1/triggers", "",
		"{"+pinRouteTriggerBase+`,"repo":"`+repo+`","secret_overrides":`+overrides+"}"))
	return rec
}

func assertNoTriggerStored(t *testing.T, srv *Server) {
	t.Helper()
	if subs, _ := srv.cfg.TriggerStore.ListByTenant(context.Background(), "team-a"); len(subs) != 0 {
		t.Fatalf("the refused create stored %d subscription(s)", len(subs))
	}
}

// A trigger subscription has no pin: a connection's token is accepted there
// only under a forge-secret name of the bot. Under another name it would be
// a general-purpose alias of the forge token.
func TestSecretOverrides_TriggerRefusesAManagedSecretUnderANonForgeName(t *testing.T) {
	srv := overrideBindingServer(t)
	rec := createOverrideTrigger(t, srv, "group/api", `{"EXFIL":"`+overrideManagedID+`"}`)
	assertOverrideRefused(t, rec, "secret_overrides[EXFIL]", "managed token of forge connection conn-real", bundle.DefaultForgeSecretName)
	assertNoTriggerStored(t, srv)
}

// Under the forge-secret name, on a repository the connection does not
// integrate: the connection does not serve that lane.
func TestSecretOverrides_TriggerRefusesAManagedSecretOnARepoItsConnectionDoesNotServe(t *testing.T) {
	srv := overrideBindingServer(t)
	rec := createOverrideTrigger(t, srv, "other/repo", `{"forge_token":"`+overrideManagedID+`"}`)
	assertOverrideRefused(t, rec, "secret_overrides[forge_token]", "does not serve", "other/repo")
	assertNoTriggerStored(t, srv)
}

// The orchestrator stamps the connection's managed secret on every
// integration of the connection: a pin of that secret serves each of its
// repositories, not only the integration created first.
func TestSecretOverrides_TriggerAcceptsTheConnectionSecretOnEveryRepoItIntegrates(t *testing.T) {
	srv := overrideBindingServer(t)
	ctx := store.WithTenant(t.Context(), "team-a")
	if err := srv.forgeIntegrations.Create(ctx, forge.RepoIntegration{
		ID: "ri-web", TenantID: "team-a", ConnectionID: "conn-real", Provider: forge.ProviderGitLab,
		RepoFullName: "group/web", ManagedSecretID: overrideManagedID, CreatedAt: time.Now().UTC().Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	for _, repo := range []string{"group/api", "group/web"} {
		if rec := createOverrideTrigger(t, srv, repo, `{"forge_token":"`+overrideManagedID+`"}`); rec.Code != http.StatusCreated {
			t.Fatalf("trigger on %s: code = %d, want 201 (conn-real integrates it); body=%s", repo, rec.Code, rec.Body.String())
		}
	}
}

// A repository's own minted project-bot token serves that repository only:
// pinned on a trigger of a sibling repository of the same connection, it is
// refused.
func TestSecretOverrides_TriggerRefusesAProjectBotSecretOnASiblingRepo(t *testing.T) {
	srv := overrideBindingServer(t)
	ctx := store.WithTenant(t.Context(), "team-a")
	for _, ri := range []forge.RepoIntegration{
		{ID: "ri-pb-api", RepoFullName: "group/pb-api", ManagedSecretID: "pb-secret-api"},
		{ID: "ri-pb-web", RepoFullName: "group/pb-web", ManagedSecretID: "pb-secret-web"},
	} {
		ri.TenantID, ri.ConnectionID, ri.Provider, ri.CreatedAt = "team-a", "conn-real", forge.ProviderGitLab, time.Now().UTC()
		if err := srv.forgeIntegrations.Create(ctx, ri); err != nil {
			t.Fatal(err)
		}
		if err := srv.genericSecrets.Create(ctx, secrets.GenericSecret{
			ID: ri.ManagedSecretID, TenantID: "team-a", ScopeTeamID: "team-a", Name: "forge_pb_" + ri.ID, CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if rec := createOverrideTrigger(t, srv, "group/pb-api", `{"forge_token":"pb-secret-api"}`); rec.Code != http.StatusCreated {
		t.Fatalf("setup: the project-bot token on its own repository: code = %d; body=%s", rec.Code, rec.Body.String())
	}
	rec := createOverrideTrigger(t, srv, "group/pb-web", `{"forge_token":"pb-secret-api"}`)
	assertOverrideRefused(t, rec, "secret_overrides[forge_token]", "does not serve", "group/pb-web")
}

// The positive control: the forge-secret name on the connection's own
// repository is stored; a hand-entered secret keeps any alias.
func TestSecretOverrides_TriggerAcceptsTheManagedSecretOnItsRepoAndAHandEnteredAlias(t *testing.T) {
	srv := overrideBindingServer(t)
	rec := createOverrideTrigger(t, srv, "group/api", `{"forge_token":"`+overrideManagedID+`","EXTRA_TOKEN":"sec-org"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	var created trigger.Subscription
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"forge_token": overrideManagedID, "EXTRA_TOKEN": "sec-org"}
	if !maps.Equal(created.SecretOverrides, want) {
		t.Fatalf("stored secret_overrides = %v, want %v", created.SecretOverrides, want)
	}
}

// patchTeamSecret is a super-admin's PATCH of a team-a secret, past the mux.
// The identity is dev mode: a rename or a rotation of a team secret also asks
// the derivation chokepoint, which this server (no auth service) answers for
// dev mode only; what these tests judge is the managed-secret refusal, and
// the chokepoint is covered over the real handler
// (credential_aim_route_gates_test.go).
func patchTeamSecret(t *testing.T, srv *Server, secretID, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := webhookAdminReq(t, http.MethodPatch, "/api/teams/team-a/secrets/"+secretID, "", body)
	r = r.WithContext(asDevMode(r.Context()))
	r.SetPathValue("secret_id", secretID)
	rec := httptest.NewRecorder()
	srv.handleUpdateGenericSecret(rec, r)
	return rec
}

// A managed secret is renamed through the secrets API no more: a rename
// would move it under a name the tier-3 resolution serves without any pin.
func TestManagedSecret_RenameIsRefused(t *testing.T) {
	srv := overrideBindingServer(t)
	rec := patchTeamSecret(t, srv, overrideManagedID, `{"name":"forge_token"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("rename of a managed secret = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "forge/connections/conn-real") {
		t.Fatalf("the refusal %s does not name the connection route that replaces the token", rec.Body.String())
	}
	got, err := srv.genericSecrets.Get(store.WithTenant(t.Context(), "team-a"), overrideManagedID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "forge_gitlab_connreal" {
		t.Fatalf("stored name = %q, the refused rename landed", got.Name)
	}
	// Restating the name it holds is no rename.
	if rec := patchTeamSecret(t, srv, overrideManagedID, `{"name":"forge_gitlab_connreal"}`); rec.Code != http.StatusOK {
		t.Fatalf("restating a managed secret's name = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
}

// Nor is its value replaced there: its token is the connection's.
func TestManagedSecret_ValueReplacementIsRefused(t *testing.T) {
	srv := overrideBindingServer(t)
	rec := patchTeamSecret(t, srv, overrideManagedID, `{"secret":"glpat-replacement-value"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("rewrite of a managed secret = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "glpat-replacement-value") {
		t.Fatal("the refusal echoes the submitted secret value")
	}
	got, err := srv.genericSecrets.Get(store.WithTenant(t.Context(), "team-a"), overrideManagedID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.SealedSecret) != 0 || got.Last4 != "" {
		t.Fatal("the refused rewrite sealed a new value into the managed secret")
	}
}

// A hand-entered secret stays renamable and rewritable.
func TestManagedSecret_HandEnteredSecretStaysEditable(t *testing.T) {
	srv := overrideBindingServer(t)
	rec := patchTeamSecret(t, srv, "sec-org", `{"name":"renovate_token","secret":"glpat-new-hand-value"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("edit of a hand-entered secret = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	got, err := srv.genericSecrets.Get(store.WithTenant(t.Context(), "team-a"), "sec-org")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "renovate_token" || len(got.SealedSecret) == 0 {
		t.Fatalf("stored = %q sealed=%d, want the rename and the new value", got.Name, len(got.SealedSecret))
	}
}

// Nor deleted there: its lifetime is its connection's.
func TestManagedSecret_DeleteIsRefused(t *testing.T) {
	srv := overrideBindingServer(t)
	r := webhookAdminReq(t, http.MethodDelete, "/api/teams/team-a/secrets/"+overrideManagedID, "", "")
	// Dev mode, as patchTeamSecret: the delete of a team secret asks the
	// derivation chokepoint before the managed-secret refusal judged here;
	// the chokepoint is covered over the real handler
	// (credential_fallthrough_route_gates_test.go).
	r = r.WithContext(asDevMode(r.Context()))
	r.SetPathValue("secret_id", overrideManagedID)
	rec := httptest.NewRecorder()
	srv.handleDeleteGenericSecret(rec, r)
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete of a managed secret = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "forge/connections/conn-real") {
		t.Fatalf("the refusal %s does not name the connection route", rec.Body.String())
	}
	if _, err := srv.genericSecrets.Get(store.WithTenant(t.Context(), "team-a"), overrideManagedID); err != nil {
		t.Fatalf("the managed secret is gone after a refused delete: %v", err)
	}
	// A hand-entered secret is still deleted.
	r = webhookAdminReq(t, http.MethodDelete, "/api/teams/team-a/secrets/sec-org", "", "")
	r = r.WithContext(asDevMode(r.Context()))
	r.SetPathValue("secret_id", "sec-org")
	rec = httptest.NewRecorder()
	srv.handleDeleteGenericSecret(rec, r)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete of a hand-entered secret = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}
}

// writeForgeSecretBot writes a minimal bot named name under root, whose
// manifest is manifest.
func writeForgeSecretBot(t *testing.T, root, name, manifest string) {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	bot := "workflow " + name + ":\n  entry: chat\n  human chat:\n    prompt: wait\n    output_schema:\n      type: object\n  chat -> chat\n"
	if err := os.WriteFile(filepath.Join(dir, "main.bot"), []byte(bot), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The bot scope decides the forge-secret names a managed pin may sit under:
// a webhook PATCH that moves only bot_ids, wildcard_bots or default_bot_id
// is judged against the pins it keeps, and refused when the document it
// would store is one a create refuses. One scenario per input.
func TestSecretOverrides_WebhookPatchOfTheBotScopeAloneIsJudged(t *testing.T) {
	for _, tc := range []struct {
		name, createScope, patch string
	}{
		{"bot_ids", `"bot_ids":["alpha"]`, `{"bot_ids":["beta"]}`},
		{"wildcard_bots", `"bot_ids":["alpha"]`, `{"wildcard_bots":true}`},
		{"default_bot_id", `"bot_ids":["beta"],"default_bot_id":"alpha"`, `{"default_bot_id":"beta"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := overrideBindingServer(t)
			root := filepath.Join(t.TempDir(), "bots")
			writeForgeSecretBot(t, root, "alpha", "name: alpha\nforge:\n  secret: gitlab_token\n")
			writeForgeSecretBot(t, root, "beta", "name: beta\n")
			srv.cfg.Bots.Paths = []string{root}

			body := `{"name":"wh","provider":"gitlab",` + tc.createScope + `,"forge_base_url":"` + overrideRealBase + `","secret_overrides":{"gitlab_token":"` + overrideManagedID + `"}}`
			rec := httptest.NewRecorder()
			srv.handleCreateWebhook(rec, webhookAdminReq(t, http.MethodPost, "/api/teams/team-a/webhooks", "", body))
			if rec.Code != http.StatusCreated {
				t.Fatalf("setup: create under bot alpha = %d; body=%s", rec.Code, rec.Body.String())
			}
			cfgs, _ := srv.webhookConfigs.ListByTenant(context.Background(), "team-a")
			if len(cfgs) != 1 {
				t.Fatalf("setup: %d webhooks", len(cfgs))
			}
			id := cfgs[0].ID
			rec = httptest.NewRecorder()
			srv.handleUpdateWebhook(rec, webhookAdminReq(t, http.MethodPatch, "/api/teams/team-a/webhooks/"+id, id, tc.patch))
			assertOverrideRefused(t, rec, "secret_overrides[gitlab_token]", "managed token of forge connection conn-real")
			got, err := srv.webhookConfigs.Get(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got.BotIDs, cfgs[0].BotIDs) || got.DefaultBotID != cfgs[0].DefaultBotID || got.WildcardBots != cfgs[0].WildcardBots {
				t.Fatalf("the refused patch changed the stored bot scope: %v/%q/%v", got.BotIDs, got.DefaultBotID, got.WildcardBots)
			}
		})
	}
}
