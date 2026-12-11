package server

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/cloudsched"
	"github.com/iterion-cloud/iterion/pkg/configshare"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// The writes that make a team lane fall through to, or present, another
// stored credential ask the derivation chokepoint what a webhook's update
// asks (auth.MintTeamToken), like the re-aims of
// credential_aim_route_gates_test.go: a bot binding's delete, a team
// secret's delete, a team secret created under a forge secret name, a
// schedule's routing or pool block, and a project-board binding. A personal
// access token pinned to team ta (patPinnedToTeamTA) is refused by the
// chokepoint (403) on each, and each test holds a live-session control
// beside it that proves the write really moves the lane.

// teamForgeTokenValue is the value of the team-tier secret named
// forge_token a lane falls through to once nothing outranks it.
const teamForgeTokenValue = "ghp_SYNTHTEAMTIERVALUEQZXW"

// createTeamSecretAs creates a team secret of ta with bearer and answers its
// id, failing on a status other than 200.
func createTeamSecretAs(t *testing.T, f *derivationFixture, bearer, name, value string) string {
	t.Helper()
	resp := aimCall(t, f, http.MethodPost, "/api/teams/ta/secrets", bearer, `{"name":"`+name+`","secret":"`+value+`"}`, http.StatusOK)
	return idOf(t, resp)
}

// fallthroughFixture is the re-aim fixture holding, for bot review-pr, a
// team secret named forge_token (the team tier) and a binding, written by a
// live session, that outranks it with another secret: the webhook lane
// presents the bound value. It answers the webhook, the bound secret's id
// and the binding's id.
func fallthroughFixture(t *testing.T) (f *derivationFixture, laneCfg func() string, boundID, bindingID string) {
	t.Helper()
	f = credentialAimFixture(t)
	createTeamSecretAs(t, f, f.user.AccessToken, "forge_token", teamForgeTokenValue)
	boundID = aimTeamSecret(t, f, "renovate_token")
	resp := aimCall(t, f, http.MethodPost, "/api/teams/ta/bots/review-pr/bindings", f.user.AccessToken,
		`{"secret_id":"`+boundID+`","secret_name_for_workflow":"forge_token"}`, http.StatusCreated)
	bindingID = idOf(t, resp)
	cfg := aimWebhook(t, f)
	laneCfg = func() string { return laneForgeToken(t, f, cfg) }
	if got := laneCfg(); got != aimSecretValue {
		t.Fatalf("the fixture's lane presents %q, want the bound secret", got)
	}
	return f, laneCfg, boundID, bindingID
}

// TestBotBindingDelete_APersonalAccessTokenRemovesNoBinding: removing the
// binding makes the webhook lane present the team-tier forge_token instead
// of the bound secret, so a personal access token removes none; a live
// session's delete lands and the lane falls through.
func TestBotBindingDelete_APersonalAccessTokenRemovesNoBinding(t *testing.T) {
	f, lane, _, bindingID := fallthroughFixture(t)
	patToken := patPinnedToTeamTA(t, f)
	path := "/api/teams/ta/bots/review-pr/bindings/" + bindingID

	aimRefused(t, f, http.MethodDelete, path, patToken, "")
	if got := lane(); got != aimSecretValue {
		t.Fatalf("a personal access token's delete moved the lane's forge_token to %q", got)
	}
	aimCall(t, f, http.MethodDelete, path, f.user.AccessToken, "", http.StatusNoContent)
	if got := lane(); got != teamForgeTokenValue {
		t.Fatalf("after the live session's delete the lane presents %q, want the team tier's", got)
	}
}

// TestTeamSecretDelete_APersonalAccessTokenDeletesNoTeamSecret: deleting the
// bound secret makes the lane fall through to the team tier, so a personal
// access token deletes no team secret — through the team path nor the
// personal one; a live session's delete lands and the lane falls through.
func TestTeamSecretDelete_APersonalAccessTokenDeletesNoTeamSecret(t *testing.T) {
	f, lane, boundID, _ := fallthroughFixture(t)
	patToken := patPinnedToTeamTA(t, f)

	for _, path := range []string{"/api/teams/ta/secrets/" + boundID, "/api/me/secrets/" + boundID} {
		aimRefused(t, f, http.MethodDelete, path, patToken, "")
	}
	if _, err := f.s.genericSecrets.Get(store.WithTenant(context.Background(), "ta"), boundID); err != nil {
		t.Fatalf("a personal access token's delete removed the bound secret: %v", err)
	}
	if got := lane(); got != aimSecretValue {
		t.Fatalf("a personal access token's delete moved the lane's forge_token to %q", got)
	}
	aimCall(t, f, http.MethodDelete, "/api/teams/ta/secrets/"+boundID, f.user.AccessToken, "", http.StatusNoContent)
	if got := lane(); got != teamForgeTokenValue {
		t.Fatalf("after the live session's delete the lane presents %q, want the team tier's", got)
	}
}

// TestPersonalSecretDelete_StaysOpenToAPersonalAccessToken: a personal
// secret reaches no team lane, and its delete is not a re-aim.
func TestPersonalSecretDelete_StaysOpenToAPersonalAccessToken(t *testing.T) {
	f := credentialAimFixture(t)
	patToken := patPinnedToTeamTA(t, f)
	resp := aimCall(t, f, http.MethodPost, "/api/me/secrets", patToken, `{"name":"forge_token","secret":"`+aimSecretValue+`"}`, http.StatusOK)
	aimCall(t, f, http.MethodDelete, "/api/me/secrets/"+idOf(t, resp), patToken, "", http.StatusNoContent)
}

// TestTeamSecretCreate_APersonalAccessTokenCreatesNoForgeSecret: a team
// secret created under a name a lane presents to a forge — each name a run
// reads its forge token by — becomes what an unpinned, unbound lane
// presents, so a personal access token creates none; any other name, and a
// personal secret under a forge name, stay open; a live session's lands and
// reaches the lane.
func TestTeamSecretCreate_APersonalAccessTokenCreatesNoForgeSecret(t *testing.T) {
	f := credentialAimFixture(t)
	cfg := aimWebhook(t, f)
	patToken := patPinnedToTeamTA(t, f)

	for _, name := range []string{"forge_token", "gitlab_token", "github_token"} {
		aimRefused(t, f, http.MethodPost, "/api/teams/ta/secrets", patToken, `{"name":"`+name+`","secret":"`+aimSecretValue+`"}`)
	}
	if got := laneForgeToken(t, f, cfg); got != "" {
		t.Fatalf("a personal access token's secret reached the lane: %q", got)
	}
	createTeamSecretAs(t, f, patToken, "npm_token", aimSecretValue)
	aimCall(t, f, http.MethodPost, "/api/me/secrets", patToken, `{"name":"forge_token","secret":"`+aimSecretValue+`"}`, http.StatusOK)
	if got := laneForgeToken(t, f, cfg); got != "" {
		t.Fatalf("a personal secret reached the team lane: %q", got)
	}
	createTeamSecretAs(t, f, f.user.AccessToken, "forge_token", teamForgeTokenValue)
	if got := laneForgeToken(t, f, cfg); got != teamForgeTokenValue {
		t.Fatalf("the live session's team forge_token did not reach the lane: %q", got)
	}
}

// customForgeSecretManifest is a team bot whose forge: block binds the
// connection's token under a name of its own, not a clone credential name.
const customForgeSecretManifest = `name: deploy-bot
display_name: Deploy Bot
schema_version: 1
category: operate
forge:
  events: [pull_request]
  secret: deploy_forge_token
`

// TestTeamSecretCreate_ABotsDeclaredForgeSecretNameIsGatedToo: the names a
// lane presents to a forge are judged like forge_token. A team bot cannot
// declare a forge.secret outside the clone credential names — the bundle
// refuses the manifest, so no bot lane presents deploy_forge_token, which
// stays an ordinary name a personal access token may write — and a bot's
// forge.secret of a clone credential name is gated.
func TestTeamSecretCreate_ABotsDeclaredForgeSecretNameIsGatedToo(t *testing.T) {
	f := credentialAimFixture(t)
	f.s.botSources = botsource.NewMemoryStore()
	patToken := patPinnedToTeamTA(t, f)

	first := createTeamSecretAs(t, f, patToken, "deploy_forge_token", aimSecretValue)
	aimCall(t, f, http.MethodDelete, "/api/teams/ta/secrets/"+first, f.user.AccessToken, "", http.StatusNoContent)
	_, err := f.s.botSources.Create(store.WithTenant(context.Background(), "ta"), botsource.BotSource{
		TenantID: "ta",
		Slug:     "deploy-bot",
		Files:    map[string]string{botsource.MainBotFile: screenProbeBot, "manifest.yaml": customForgeSecretManifest},
	})
	if err == nil || !strings.Contains(err.Error(), "not a clone credential name") {
		t.Fatalf("a team bot declaring forge.secret deploy_forge_token was stored (err=%v): a lane would present that name to a forge ungated", err)
	}
	createTeamSecretAs(t, f, patToken, "deploy_forge_token", aimSecretValue)

	if _, err := f.s.botSources.Create(store.WithTenant(context.Background(), "ta"), botsource.BotSource{
		TenantID: "ta",
		Slug:     "deploy-bot",
		Files:    map[string]string{botsource.MainBotFile: screenProbeBot, "manifest.yaml": strings.Replace(customForgeSecretManifest, "deploy_forge_token", "gitlab_token", 1)},
	}); err != nil {
		t.Fatal(err)
	}
	body := `{"name":"gitlab_token","secret":"` + aimSecretValue + `"}`
	aimRefused(t, f, http.MethodPost, "/api/teams/ta/secrets", patToken, body)
	aimCall(t, f, http.MethodPost, "/api/teams/ta/secrets", f.user.AccessToken, body, http.StatusOK)
}

// TestScheduleCreate_APersonalAccessTokenSetsNoRoutingNorPool: a schedule's
// routing block and its pool block choose which stored credential every
// tick spends — each on its own is refused to a personal access token.
func TestScheduleCreate_APersonalAccessTokenSetsNoRoutingNorPool(t *testing.T) {
	f := credentialAimFixture(t)
	patToken := patPinnedToTeamTA(t, f)
	for _, body := range []string{
		`{"bot_id":"feed-watch","cron":"0 6 * * *","routing":{"strict":true}}`,
		`{"bot_id":"feed-watch","cron":"0 6 * * *","pool":{"pool_id":"org-pool","enabled":false}}`,
	} {
		aimRefused(t, f, http.MethodPost, "/api/teams/ta/schedules", patToken, body)
	}
	rows, err := f.s.cfg.ScheduledBots.ListByTenant(context.Background(), "ta")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("a personal access token's schedule landed: %+v", rows)
	}
	aimCall(t, f, http.MethodPost, "/api/teams/ta/schedules", f.user.AccessToken,
		`{"bot_id":"feed-watch","cron":"0 6 * * *","routing":{"strict":true},"pool":{"pool_id":"org-pool","enabled":false}}`, http.StatusCreated)
}

// TestScheduleUpdate_APersonalAccessTokenChangesNoRoutingNorPool: a personal
// access token neither sets, replaces nor clears the routing or the pool
// block of a schedule a live session wrote — each on its own; echoing both
// back with a new cadence stays open.
func TestScheduleUpdate_APersonalAccessTokenChangesNoRoutingNorPool(t *testing.T) {
	f := credentialAimFixture(t)
	resp := aimCall(t, f, http.MethodPost, "/api/teams/ta/schedules", f.user.AccessToken,
		`{"bot_id":"feed-watch","cron":"0 6 * * *","routing":{"strict":true},"pool":{"pool_id":"org-pool","enabled":false}}`, http.StatusCreated)
	sid := idOf(t, resp)
	patToken := patPinnedToTeamTA(t, f)

	for _, body := range []string{
		`{"routing":{"cross_harness":"restart"}}`,
		`{"routing":null}`,
		`{"pool":{"pool_id":"other-pool","enabled":false}}`,
		`{"pool":null}`,
	} {
		aimRefused(t, f, http.MethodPatch, "/api/teams/ta/schedules/"+sid, patToken, body)
	}
	sb, err := f.s.cfg.ScheduledBots.Get(context.Background(), sid)
	if err != nil {
		t.Fatal(err)
	}
	assertScheduleAim(t, sb)
	aimCall(t, f, http.MethodPatch, "/api/teams/ta/schedules/"+sid, patToken,
		`{"routing":{"strict":true},"pool":{"pool_id":"org-pool","enabled":false},"cron":"0 7 * * *"}`, http.StatusOK)
}

// assertScheduleAim fails unless the schedule still holds the routing and
// pool blocks the live session wrote.
func assertScheduleAim(t *testing.T, sb cloudsched.ScheduledBot) {
	t.Helper()
	if sb.Routing == nil || sb.Routing.Strict == nil || !*sb.Routing.Strict || sb.Routing.CrossHarness != "" {
		t.Fatalf("a personal access token changed the schedule's routing: %+v", sb.Routing)
	}
	if sb.Pool == nil || sb.Pool.PoolID != "org-pool" {
		t.Fatalf("a personal access token changed the schedule's pool: %+v", sb.Pool)
	}
}

// boardBindingFixture is the derivation fixture with the forge stack wired
// (the board-binding routes register beside the other forge routes), a
// forge connection of ta and a fake board client.
func boardBindingFixture(t *testing.T) *derivationFixture {
	t.Helper()
	sealer, err := secrets.NewAESGCMSealer(bytes.Repeat([]byte{5}, 32))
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
		c.BoardBindings = forge.NewMemoryBoardBindingStore()
	})
	if err := f.s.forgeConnections.Create(context.Background(), forge.Connection{
		ID: "conn-ta", TenantID: "ta", Provider: forge.ProviderGitHub, Kind: forge.KindPAT,
	}); err != nil {
		t.Fatal(err)
	}
	bc := &bindRouteFake{project: routeBoardProject()}
	f.s.boardClientForConnection = func(context.Context, string) (forge.BoardClient, forge.Provider, error) {
		return bc, forge.ProviderGitHub, nil
	}
	return f
}

// TestBoardBindingPut_APersonalAccessTokenBindsNoBoard: the binding chooses
// which stored connection the sync worker writes through, and to which
// board, so a personal access token binds none; a live session's lands.
func TestBoardBindingPut_APersonalAccessTokenBindsNoBoard(t *testing.T) {
	f := boardBindingFixture(t)
	patToken := patPinnedToTeamTA(t, f)
	body := `{"owner":"attacker","number":203,"connection_id":"conn-ta"}`

	aimRefused(t, f, http.MethodPut, "/api/teams/ta/board-binding", patToken, body)
	if _, err := f.s.boardBindings.GetByTenant(context.Background(), "ta"); err == nil {
		t.Fatal("a personal access token's board binding landed")
	}
	aimCall(t, f, http.MethodPut, "/api/teams/ta/board-binding", f.user.AccessToken, body, http.StatusOK)
	if _, err := f.s.boardBindings.GetByTenant(context.Background(), "ta"); err != nil {
		t.Fatalf("the live session's board binding did not land: %v", err)
	}
}
