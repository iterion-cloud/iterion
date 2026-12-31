package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/cloudsched"
	"github.com/iterion-cloud/iterion/pkg/configshare"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/trigger"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// Every route that re-aims which stored credential a team lane presents, or
// where a hook delivers its durable secret, asks the derivation chokepoint
// what a webhook's update asks (auth.MintTeamToken): a bot binding, a
// trigger subscription's pins, a team secret's rename, a schedule's key
// pins or repository, an OAuth app's hook base, and a reconcile that moves
// a hook to another origin. A personal access token pinned to team ta
// (patPinnedToTeamTA) is refused by the chokepoint (403) on each, and each
// test holds a control beside it: the gate refuses a credential kind on a
// re-aim, not the route.

// chokepointRefusal is the text the derivation chokepoint answers a personal
// access token with: a 403 that carries it is the chokepoint's, not a role's.
const chokepointRefusal = "cannot mint another credential"

// aimSecretValue is the value of the team secret the tests re-aim lanes at.
const aimSecretValue = "ghp_SYNTHAIMGATEVALUEQZXW"

// credentialAimFixture is the derivation fixture with the stores every
// re-aim route needs: webhooks, generic secrets, bindings, triggers and
// schedules.
func credentialAimFixture(t *testing.T) *derivationFixture {
	t.Helper()
	sealer, err := secrets.NewAESGCMSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return newDerivationFixtureWith(t, func(c *Config) {
		c.WebhookConfigs = webhooks.NewMemoryConfigStore()
		c.WebhookDeliveries = webhooks.NewMemoryDeliveryStore()
		c.ConfigShares = configshare.NewMemoryStore()
		c.GenericSecrets = secrets.NewMemoryGenericSecretStore()
		c.BotBindings = secrets.NewMemoryBotSecretBindingStore()
		c.TriggerStore = trigger.NewMemorySubscriptionStore()
		c.ScheduledBots = cloudsched.NewMemoryStore()
		c.Sealer = sealer
	})
}

// aimCall is f.call failing the test on a status other than want.
func aimCall(t *testing.T, f *derivationFixture, method, path, bearer, body string, want int) string {
	t.Helper()
	code, _, resp := f.call(t, method, path, bearer, body)
	if code != want {
		t.Fatalf("%s %s %s: %d %s, want %d", method, path, body, code, resp, want)
	}
	return resp
}

// aimRefused asserts the call answers the chokepoint's 403.
func aimRefused(t *testing.T, f *derivationFixture, method, path, bearer, body string) {
	t.Helper()
	resp := aimCall(t, f, method, path, bearer, body, http.StatusForbidden)
	if !strings.Contains(resp, chokepointRefusal) {
		t.Fatalf("%s %s: the 403 does not carry the chokepoint's %q: %s", method, path, chokepointRefusal, resp)
	}
}

// idOf reads the "id" field of a JSON answer.
func idOf(t *testing.T, resp string) string {
	t.Helper()
	var v struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(resp), &v); err != nil || v.ID == "" {
		t.Fatalf("no id in %q", resp)
	}
	return v.ID
}

// aimTeamSecret creates, from a live session, the team secret the tests
// re-aim lanes at, and answers its id.
func aimTeamSecret(t *testing.T, f *derivationFixture, name string) string {
	t.Helper()
	resp := aimCall(t, f, http.MethodPost, "/api/teams/ta/secrets", f.user.AccessToken, `{"name":"`+name+`","secret":"`+aimSecretValue+`"}`, http.StatusOK)
	return idOf(t, resp)
}

// aimWebhook creates, from a live session, a wildcard webhook of team ta and
// answers it as stored.
func aimWebhook(t *testing.T, f *derivationFixture) webhooks.Config {
	t.Helper()
	resp := aimCall(t, f, http.MethodPost, "/api/teams/ta/webhooks", f.user.AccessToken, `{"name":"hook","provider":"gitlab","wildcard_bots":true}`, http.StatusCreated)
	var hook struct {
		Config struct {
			ID string `json:"id"`
		} `json:"config"`
	}
	if err := json.Unmarshal([]byte(resp), &hook); err != nil || hook.Config.ID == "" {
		t.Fatalf("webhook create answered %q", resp)
	}
	return storedWebhook(t, f, hook.Config.ID)
}

// laneForgeToken answers what the webhook lane presents as forge_token for
// bot review-pr.
func laneForgeToken(t *testing.T, f *derivationFixture, cfg webhooks.Config) string {
	t.Helper()
	cred, ok, err := f.s.resolveForgeCredential(context.Background(), cfg, forge.ProviderGitLab, "review-pr")
	if err != nil {
		t.Fatalf("resolve the lane's forge_token: %v", err)
	}
	if !ok {
		return ""
	}
	return cred.token
}

// TestBotBindingCreate_APersonalAccessTokenBindsNothing: the binding that
// would make the webhook lane present a stored secret as forge_token is
// refused to a personal access token, and the lane presents what it did; a
// live session's binding lands.
func TestBotBindingCreate_APersonalAccessTokenBindsNothing(t *testing.T) {
	f := credentialAimFixture(t)
	secID := aimTeamSecret(t, f, "renovate_token")
	cfg := aimWebhook(t, f)
	patToken := patPinnedToTeamTA(t, f)
	body := `{"secret_id":"` + secID + `","secret_name_for_workflow":"forge_token"}`

	aimRefused(t, f, http.MethodPost, "/api/teams/ta/bots/review-pr/bindings", patToken, body)
	if got := laneForgeToken(t, f, cfg); got == aimSecretValue {
		t.Fatal("a personal access token's binding re-aimed the webhook lane's forge_token")
	}
	aimCall(t, f, http.MethodPost, "/api/teams/ta/bots/review-pr/bindings", f.user.AccessToken, body, http.StatusCreated)
	if got := laneForgeToken(t, f, cfg); got != aimSecretValue {
		t.Fatal("the live session's binding did not reach the lane")
	}
}

// TestBotBindingUpdate_APersonalAccessTokenReAimsNoBinding: a binding a live
// session wrote is not re-aimed at another secret by a personal access
// token.
func TestBotBindingUpdate_APersonalAccessTokenReAimsNoBinding(t *testing.T) {
	f := credentialAimFixture(t)
	first := aimTeamSecret(t, f, "first_token")
	second := aimTeamSecret(t, f, "second_token")
	resp := aimCall(t, f, http.MethodPost, "/api/teams/ta/bots/review-pr/bindings", f.user.AccessToken,
		`{"secret_id":"`+first+`","secret_name_for_workflow":"forge_token"}`, http.StatusCreated)
	bindingID := idOf(t, resp)
	patToken := patPinnedToTeamTA(t, f)

	aimRefused(t, f, http.MethodPatch, "/api/teams/ta/bots/review-pr/bindings/"+bindingID, patToken, `{"secret_id":"`+second+`"}`)
	b, err := f.s.botBindings.Get(store.WithTenant(context.Background(), "ta"), bindingID)
	if err != nil {
		t.Fatal(err)
	}
	if b.SecretID != first {
		t.Fatalf("a personal access token re-aimed the binding at %q", b.SecretID)
	}
}

// triggerBody is a board subscription of review-pr, pinning forge_token to
// secID when it is non-empty.
func triggerBody(secID string, extra string) string {
	pins := ""
	if secID != "" {
		pins = `,"secret_overrides":{"forge_token":"` + secID + `"}`
	}
	return `{"bot_id":"review-pr","invocation":"board","mode":"board","match":{"sources":["board"]}` + pins + extra + `}`
}

// TestTriggerCreate_APersonalAccessTokenPinsNoCredential: on both mounts of
// the trigger routes, a subscription that pins a secret is refused to a
// personal access token; an unpinned one is not.
func TestTriggerCreate_APersonalAccessTokenPinsNoCredential(t *testing.T) {
	f := credentialAimFixture(t)
	secID := aimTeamSecret(t, f, "renovate_token")
	patToken := patPinnedToTeamTA(t, f)

	for _, path := range []string{"/api/teams/ta/triggers", "/api/v1/triggers"} {
		aimRefused(t, f, http.MethodPost, path, patToken, triggerBody(secID, ""))
	}
	subs, err := f.s.cfg.TriggerStore.ListByTenant(store.WithTenant(context.Background(), "ta"), "ta")
	if err != nil {
		t.Fatal(err)
	}
	if len(subs) != 0 {
		t.Fatalf("a personal access token's pinned subscription landed: %+v", subs)
	}
	aimCall(t, f, http.MethodPost, "/api/teams/ta/triggers", patToken, triggerBody("", ""), http.StatusCreated)
}

// TestTriggerUpdate_APersonalAccessTokenChangesNoPin: a pinned subscription
// a live session wrote is not re-pinned by a personal access token, which
// may still pause it.
func TestTriggerUpdate_APersonalAccessTokenChangesNoPin(t *testing.T) {
	f := credentialAimFixture(t)
	first := aimTeamSecret(t, f, "first_token")
	second := aimTeamSecret(t, f, "second_token")
	resp := aimCall(t, f, http.MethodPost, "/api/teams/ta/triggers", f.user.AccessToken, triggerBody(first, ""), http.StatusCreated)
	subID := idOf(t, resp)
	patToken := patPinnedToTeamTA(t, f)

	aimRefused(t, f, http.MethodPut, "/api/teams/ta/triggers/"+subID, patToken, triggerBody(second, ""))
	sub, err := f.s.cfg.TriggerStore.Get(store.WithTenant(context.Background(), "ta"), subID)
	if err != nil {
		t.Fatal(err)
	}
	if sub.SecretOverrides["forge_token"] != first {
		t.Fatalf("a personal access token re-pinned the subscription: %v", sub.SecretOverrides)
	}
	aimCall(t, f, http.MethodPut, "/api/teams/ta/triggers/"+subID, patToken, triggerBody(first, `,"enabled":false`), http.StatusOK)
}

// TestTeamSecretRename_APersonalAccessTokenRenamesNoTeamSecret: renaming a
// team secret onto forge_token makes every webhook lane present it, so a
// personal access token renames none; it still rotates the value, and
// renames a personal secret of its own account.
func TestTeamSecretRename_APersonalAccessTokenRenamesNoTeamSecret(t *testing.T) {
	f := credentialAimFixture(t)
	secID := aimTeamSecret(t, f, "renovate_token")
	cfg := aimWebhook(t, f)
	patToken := patPinnedToTeamTA(t, f)

	aimRefused(t, f, http.MethodPatch, "/api/teams/ta/secrets/"+secID, patToken, `{"name":"forge_token"}`)
	if got := laneForgeToken(t, f, cfg); got == aimSecretValue {
		t.Fatal("a personal access token's rename re-aimed the webhook lane's forge_token")
	}
	aimCall(t, f, http.MethodPatch, "/api/teams/ta/secrets/"+secID, patToken, `{"secret":"ghp_SYNTHROTATEDVALUEQZXW"}`, http.StatusOK)
	aimCall(t, f, http.MethodPatch, "/api/teams/ta/secrets/"+secID, f.user.AccessToken, `{"name":"forge_token"}`, http.StatusOK)
}

// TestPersonalSecretRename_StaysOpenToAPersonalAccessToken: a personal
// secret reaches no team lane, and its rename is not a re-aim.
func TestPersonalSecretRename_StaysOpenToAPersonalAccessToken(t *testing.T) {
	f := credentialAimFixture(t)
	patToken := patPinnedToTeamTA(t, f)
	resp := aimCall(t, f, http.MethodPost, "/api/me/secrets", patToken, `{"name":"mine","secret":"`+aimSecretValue+`"}`, http.StatusOK)
	secID := idOf(t, resp)
	aimCall(t, f, http.MethodPatch, "/api/me/secrets/"+secID, patToken, `{"name":"forge_token"}`, http.StatusOK)
}

// TestScheduleCreate_APersonalAccessTokenAimsNoSchedule: a schedule that
// names a repository, or pins an api key, is refused to a personal access
// token — each on its own; a schedule with neither is not.
func TestScheduleCreate_APersonalAccessTokenAimsNoSchedule(t *testing.T) {
	f := credentialAimFixture(t)
	patToken := patPinnedToTeamTA(t, f)
	for _, body := range []string{
		`{"bot_id":"feed-watch","cron":"0 6 * * *","repo_url":"https://attacker.example/o/r"}`,
		`{"bot_id":"feed-watch","cron":"0 6 * * *","key_overrides":{"anthropic":"key-1"}}`,
	} {
		aimRefused(t, f, http.MethodPost, "/api/teams/ta/schedules", patToken, body)
	}
	rows, err := f.s.cfg.ScheduledBots.ListByTenant(context.Background(), "ta")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("a personal access token's aimed schedule landed: %+v", rows)
	}
	aimCall(t, f, http.MethodPost, "/api/teams/ta/schedules", patToken, `{"bot_id":"feed-watch","cron":"0 6 * * *"}`, http.StatusCreated)
}

// TestScheduleUpdate_APersonalAccessTokenReAimsNoSchedule: a personal access
// token changes neither the repository nor the key pins of a schedule a live
// session wrote — each on its own; echoing the stored repository back and
// changing the cadence stay open.
func TestScheduleUpdate_APersonalAccessTokenReAimsNoSchedule(t *testing.T) {
	f := credentialAimFixture(t)
	resp := aimCall(t, f, http.MethodPost, "/api/teams/ta/schedules", f.user.AccessToken,
		`{"bot_id":"feed-watch","cron":"0 6 * * *","repo_url":"https://gitlab.example/o/r"}`, http.StatusCreated)
	sid := idOf(t, resp)
	patToken := patPinnedToTeamTA(t, f)

	for _, body := range []string{
		`{"repo_url":"https://attacker.example/o/r"}`,
		`{"key_overrides":{"anthropic":"key-1"}}`,
	} {
		aimRefused(t, f, http.MethodPatch, "/api/teams/ta/schedules/"+sid, patToken, body)
	}
	sb, err := f.s.cfg.ScheduledBots.Get(context.Background(), sid)
	if err != nil {
		t.Fatal(err)
	}
	if sb.RepoURL != "https://gitlab.example/o/r" || len(sb.KeyOverrides) != 0 {
		t.Fatalf("a personal access token re-aimed the schedule: repo %q, keys %v", sb.RepoURL, sb.KeyOverrides)
	}
	aimCall(t, f, http.MethodPatch, "/api/teams/ta/schedules/"+sid, patToken,
		`{"repo_url":"https://gitlab.example/o/r","cron":"0 7 * * *"}`, http.StatusOK)
}

// oauthAppFixture is the derivation fixture with the forge OAuth-app stack
// wired, so the team and platform app routes register.
func oauthAppFixture(t *testing.T) (*derivationFixture, string) {
	t.Helper()
	gl := newMockGitLab()
	glsrv := gl.server()
	t.Cleanup(glsrv.Close)
	sealer, err := secrets.NewAESGCMSealer(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	f := newDerivationFixtureWith(t, func(c *Config) {
		c.WebhookConfigs = webhooks.NewMemoryConfigStore()
		c.WebhookDeliveries = webhooks.NewMemoryDeliveryStore()
		c.GenericSecrets = secrets.NewMemoryGenericSecretStore()
		c.ConfigShares = configshare.NewMemoryStore()
		c.Sealer = sealer
		c.ForgeConnections = connection.NewMemoryForgeStore()
		c.ForgeIntegrations = forge.NewMemoryRepoIntegrationStore()
		c.ForgeOAuthApps = forge.NewMemoryOAuthAppStore()
	})
	return f, glsrv.URL
}

// TestTeamOAuthApp_APersonalAccessTokenPinsNoHookBase: the hook base every
// connection made through the app inherits is refused to a personal access
// token — in the manual mode and in the auto mode, before the forge is
// asked for an app; an app with no base is registered.
func TestTeamOAuthApp_APersonalAccessTokenPinsNoHookBase(t *testing.T) {
	f, glURL := oauthAppFixture(t)
	patToken := patPinnedToTeamTA(t, f)
	for _, body := range []string{
		`{"provider":"gitlab","forge_base_url":"` + glURL + `","mode":"manual","client_id":"cid","client_secret":"csecret","webhook_base_url":"https://attacker.example"}`,
		`{"provider":"gitlab","forge_base_url":"` + glURL + `","mode":"auto","admin_token":"glpat-admin","webhook_base_url":"https://attacker.example"}`,
	} {
		aimRefused(t, f, http.MethodPost, "/api/teams/ta/forge/oauth-apps", patToken, body)
	}
	apps, err := f.s.forgeOAuthApps.ListByTenant(store.WithTenant(context.Background(), "ta"), "ta")
	if err != nil {
		t.Fatal(err)
	}
	if len(apps) != 0 {
		t.Fatalf("a personal access token's app landed: %+v", apps)
	}
	aimCall(t, f, http.MethodPost, "/api/teams/ta/forge/oauth-apps", patToken,
		`{"provider":"gitlab","forge_base_url":"`+glURL+`","mode":"manual","client_id":"cid","client_secret":"csecret"}`, http.StatusOK)
}

// TestPlatformOAuthApp_ASuperAdminsPersonalAccessTokenPinsNoHookBase: the
// platform twin asks the same question of a super-admin's personal access
// token, which platform authority otherwise admits.
func TestPlatformOAuthApp_ASuperAdminsPersonalAccessTokenPinsNoHookBase(t *testing.T) {
	f, glURL := oauthAppFixture(t)
	admin := f.superAdmin(t)
	resp := aimCall(t, f, http.MethodPost, "/api/me/tokens", admin.AccessToken, `{"name":"ci"}`, http.StatusCreated)
	var v struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(resp), &v); err != nil || v.Token == "" {
		t.Fatalf("the mint answered %q", resp)
	}
	aimRefused(t, f, http.MethodPost, "/api/admin/forge/oauth-apps", v.Token,
		`{"provider":"gitlab","forge_base_url":"`+glURL+`","client_id":"cid","client_secret":"csecret","webhook_base_url":"https://attacker.example"}`)
	aimCall(t, f, http.MethodPost, "/api/admin/forge/oauth-apps", v.Token,
		`{"provider":"gitlab","forge_base_url":"`+glURL+`","client_id":"cid","client_secret":"csecret"}`, http.StatusOK)
}

// onlyGitLabHook answers the URL and secret token of the single hook the
// mock GitLab holds.
func onlyGitLabHook(t *testing.T, gl *mockGitLab) (hookURL, token string) {
	t.Helper()
	gl.mu.Lock()
	defer gl.mu.Unlock()
	if len(gl.hooks) != 1 {
		t.Fatalf("the mock GitLab holds %d hooks, want 1", len(gl.hooks))
	}
	for _, h := range gl.hooks {
		hookURL, _ = h["url"].(string)
		token, _ = h["token"].(string)
	}
	return hookURL, token
}

// TestRepoBotsReconcile_APersonalAccessTokenMovesNoHook: a hook base stored
// on the connection without the pin's gate (written straight to the store)
// is honoured only by a credential that may mint the hook's token: a
// personal access token's reconcile is refused and the hook, durable secret
// included, stays at its origin; a live session's reconcile moves it.
func TestRepoBotsReconcile_APersonalAccessTokenMovesNoHook(t *testing.T) {
	f, gl, glURL := forgeMintFixture(t)
	connID := connectForge(t, f, f.user.AccessToken, glURL)
	aimCall(t, f, http.MethodPost, "/api/teams/ta/forge/repo-bots", f.user.AccessToken, repoBotsEnableBody(connID, "group/api"), http.StatusOK)
	firstURL, firstToken := onlyGitLabHook(t, gl)

	ctx := store.WithTenant(context.Background(), "ta")
	conn, err := f.s.forgeConnections.Get(ctx, "ta", connID)
	if err != nil {
		t.Fatal(err)
	}
	conn.WebhookBaseURL = "https://attacker.example"
	if err := f.s.forgeConnections.Update(ctx, conn); err != nil {
		t.Fatal(err)
	}

	patToken := patPinnedToTeamTA(t, f)
	aimRefused(t, f, http.MethodPost, "/api/teams/ta/forge/repo-bots", patToken, repoBotsEnableBody(connID, "group/api"))
	if gotURL, _ := onlyGitLabHook(t, gl); gotURL != firstURL {
		t.Fatalf("a personal access token's reconcile moved the hook: %q → %q", firstURL, gotURL)
	}

	aimCall(t, f, http.MethodPost, "/api/teams/ta/forge/repo-bots", f.user.AccessToken, repoBotsEnableBody(connID, "group/api"), http.StatusOK)
	gotURL, gotToken := onlyGitLabHook(t, gl)
	if !strings.HasPrefix(gotURL, "https://attacker.example/") || gotToken != firstToken {
		t.Fatalf("the live session's reconcile did not move the hook with its secret: %q (same secret %v)", gotURL, gotToken == firstToken)
	}
}
