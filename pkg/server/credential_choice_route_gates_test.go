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
	"github.com/iterion-cloud/iterion/pkg/credpool"
	"github.com/iterion-cloud/iterion/pkg/forge"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/platformcfg"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/trigger"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// The writes that choose which stored credential, key or pool a lane spends
// — or which lanes may spend a stored credential — ask the derivation
// chokepoint what a webhook's update asks (auth.MintTeamToken), like the
// re-aims of credential_aim_route_gates_test.go and the fall-throughs of
// credential_fallthrough_route_gates_test.go. A personal access token is
// refused by the chokepoint (403) on each, and each test holds a
// live-session control beside it that proves the write really moves what
// the lane spends.

// choiceFixture is the re-aim fixture with the BYOK key store and the
// credential pool stores wired.
func choiceFixture(t *testing.T) *derivationFixture {
	t.Helper()
	sealer, err := secrets.NewAESGCMSealer(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	keys := secrets.NewMemoryApiKeyStore()
	pools := credpool.NewMemoryPoolStore()
	pledges := credpool.NewMemoryPledgeStore()
	leases := credpool.NewMemoryLeaseStore()
	ledger := credpool.NewMemoryLedger()
	oauth := secrets.NewMemoryOAuthStore()
	return newDerivationFixtureWith(t, func(c *Config) {
		c.WebhookConfigs = webhooks.NewMemoryConfigStore()
		c.WebhookDeliveries = webhooks.NewMemoryDeliveryStore()
		c.ConfigShares = configshare.NewMemoryStore()
		c.GenericSecrets = secrets.NewMemoryGenericSecretStore()
		c.BotBindings = secrets.NewMemoryBotSecretBindingStore()
		c.TriggerStore = trigger.NewMemorySubscriptionStore()
		c.ScheduledBots = cloudsched.NewMemoryStore()
		c.Sealer = sealer
		c.ApiKeys = keys
		c.OAuthForfait = oauth
		c.CredPoolPools = pools
		c.CredPoolPledges = pledges
		c.CredPoolLeases = leases
		c.CredPoolLedger = ledger
		c.CredPoolAttachments = credpool.NewMemoryAttachmentStore()
		c.CredPoolBroker = credpool.NewBroker(credpool.BrokerConfig{
			Pools: pools, Pledges: pledges, Leases: leases, Ledger: ledger,
			OAuth: oauth, APIKeys: keys, Sealer: sealer,
			Logger: iterlog.New(iterlog.LevelError, nil),
		})
	})
}

// myPool creates a pool owned by the fixture's user through a live session
// and answers its id.
func myPool(t *testing.T, f *derivationFixture) string {
	t.Helper()
	return idOf(t, aimCall(t, f, http.MethodPost, "/api/me/pools", f.user.AccessToken, `{"name":"lent"}`, http.StatusOK))
}

// TestPoolUpdate_APersonalAccessTokenWidensNoAudience: a pool's audience
// says which teams' lanes may draw the stored credentials it lends, so a
// personal access token widens none — it would hand the pool's keys to a
// team of its choice, whose runs receive them; a live session's lands.
func TestPoolUpdate_APersonalAccessTokenWidensNoAudience(t *testing.T) {
	f := choiceFixture(t)
	poolID := myPool(t, f)
	patToken := patPinnedToTeamTA(t, f)
	body := `{"audience":{"teams":["attacker-team"]}}`

	aimRefused(t, f, http.MethodPut, "/api/pools/"+poolID, patToken, body)
	pool, err := f.s.credPoolPools.Get(context.Background(), poolID)
	if err != nil {
		t.Fatal(err)
	}
	if len(pool.Audience.Teams) != 0 || pool.Audience.AllTeams {
		t.Fatalf("a personal access token widened the pool's audience: %+v", pool.Audience)
	}
	aimCall(t, f, http.MethodPut, "/api/pools/"+poolID, f.user.AccessToken, body, http.StatusOK)
	if pool, err = f.s.credPoolPools.Get(context.Background(), poolID); err != nil || len(pool.Audience.Teams) != 1 {
		t.Fatalf("the live session's audience did not land: %+v %v", pool.Audience, err)
	}
	// Switching the pool off lends nothing: it stays open.
	aimCall(t, f, http.MethodPut, "/api/pools/"+poolID, patToken, `{"enabled":false}`, http.StatusOK)
	aimRefused(t, f, http.MethodPut, "/api/pools/"+poolID, patToken, `{"enabled":true}`)
}

// unpinnedPAT mints, from bearer's live session, a personal access token
// pinned to no team — the shape an org-level or platform route is called
// with.
func unpinnedPAT(t *testing.T, f *derivationFixture, bearer string) string {
	t.Helper()
	resp := aimCall(t, f, http.MethodPost, "/api/me/tokens", bearer, `{"name":"ci"}`, http.StatusCreated)
	var v struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(resp), &v); err != nil || v.Token == "" {
		t.Fatalf("the mint answered %q", resp)
	}
	return v.Token
}

// TestPoolEntryPut_APersonalAccessTokenLendsNoStoredKey: an entry lends a
// stored key to every lane the pool's audience admits, so a personal access
// token lends none; a live session's lands.
func TestPoolEntryPut_APersonalAccessTokenLendsNoStoredKey(t *testing.T) {
	f := choiceFixture(t)
	poolID := myPool(t, f)
	k := secrets.ApiKey{ID: "k-lent", TenantID: "ta", ScopeTeamID: "ta", ScopeUserID: f.user.User.ID, Provider: secrets.ProviderAnthropic, Name: "lent"}
	sealed, err := secrets.SealAPIKey(f.s.sealer, k.ID, []byte("sk-ant-SYNTHLENTVALUEQZXW"))
	if err != nil {
		t.Fatal(err)
	}
	k.SealedSecret = sealed
	if err := f.s.apiKeys.Create(store.WithTenant(context.Background(), "ta"), k); err != nil {
		t.Fatal(err)
	}
	patToken := patPinnedToTeamTA(t, f)
	body := `{"source":"api_key","ref":"anthropic","key_id":"k-lent"}`
	path := "/api/pools/" + poolID + "/entries"

	aimRefused(t, f, http.MethodPut, path, patToken, body)
	if entries, err := f.s.credPoolPledges.ListByPool(context.Background(), poolID); err != nil || len(entries) != 0 {
		t.Fatalf("a personal access token's entry landed: %+v %v", entries, err)
	}
	aimCall(t, f, http.MethodPut, path, f.user.AccessToken, body, http.StatusOK)
	if entries, err := f.s.credPoolPledges.ListByPool(context.Background(), poolID); err != nil || len(entries) != 1 {
		t.Fatalf("the live session's entry did not land: %+v %v", entries, err)
	}
}

// TestOrgPoolPolicy_APersonalAccessTokenWidensNoAudience: the org pool's
// policy says which teams spend its contributors' credentials, so a
// personal access token widens none; a live session's lands.
func TestOrgPoolPolicy_APersonalAccessTokenWidensNoAudience(t *testing.T) {
	f := choiceFixture(t)
	patToken := patPinnedToTeamTA(t, f)
	body := `{"enabled":true,"audience":{"all_teams":true}}`

	aimRefused(t, f, http.MethodPut, "/api/teams/ta/pool", patToken, body)
	if _, err := f.s.credPoolPools.GetByOrg(context.Background(), "o1"); err == nil {
		t.Fatal("a personal access token's org pool policy landed")
	}
	aimCall(t, f, http.MethodPut, "/api/teams/ta/pool", f.user.AccessToken, body, http.StatusOK)
	if pool, err := f.s.credPoolPools.GetByOrg(context.Background(), "o1"); err != nil || !pool.Audience.AllTeams {
		t.Fatalf("the live session's policy did not land: %+v %v", pool, err)
	}
	// Switching the org pool off lends nothing: it stays open.
	aimCall(t, f, http.MethodPut, "/api/teams/ta/pool", patToken, `{"enabled":false}`, http.StatusOK)
	if pool, err := f.s.credPoolPools.GetByOrg(context.Background(), "o1"); err != nil || pool.Enabled {
		t.Fatalf("the personal access token's switch-off did not land: %+v %v", pool, err)
	}
}

// TestPledgePut_APersonalAccessTokenLendsNoCredential: a pledge lends the
// account's own stored credential to its org's pool, so a personal access
// token pledges none — the chokepoint refuses it before the handler reads
// anything; a live session's request, and a personal access token's pause,
// pass the chokepoint and reach the handler's own answer.
func TestPledgePut_APersonalAccessTokenLendsNoCredential(t *testing.T) {
	f := choiceFixture(t)
	patToken := patPinnedToTeamTA(t, f)
	path := "/api/me/pool/api_key/anthropic"
	body := `{"key_id":"k-none","limits":{"max_usd_per_day":1}}`

	aimRefused(t, f, http.MethodPut, path, patToken, body)
	aimRefused(t, f, http.MethodPut, path, patToken, `{"key_id":"k-none","enabled":true,"limits":{"max_usd_per_day":1}}`)
	for _, c := range []struct{ bearer, body string }{
		{f.user.AccessToken, body},
		{patToken, `{"key_id":"k-none","enabled":false,"limits":{"max_usd_per_day":1}}`},
	} {
		code, _, resp := f.call(t, http.MethodPut, path, c.bearer, c.body)
		if code == http.StatusForbidden && strings.Contains(resp, chokepointRefusal) {
			t.Fatalf("%s was refused by the chokepoint: %s", c.body, resp)
		}
	}
}

// attachmentLevel is one level of the pool attachment cascade: its route, its
// scope id, the personal access token that witnesses the gate there, and the
// live session (with a pool it owns) that writes it.
type attachmentLevel struct {
	path, scope, pat, live, poolID string
}

// TestPoolAttachment_APersonalAccessTokenAttachesNoPoolAtAnyLevel: an
// attachment opts every lane of its level into drawing a pool's stored
// credentials, and its removal makes the level inherit another — at the
// team, bot and org level a personal access token does neither; a live
// session's attachment and detachment land.
func TestPoolAttachment_APersonalAccessTokenAttachesNoPoolAtAnyLevel(t *testing.T) {
	f := choiceFixture(t)
	poolID := myPool(t, f)
	pinned := patPinnedToTeamTA(t, f)
	// At the org level the witness is a super-admin's token attaching a
	// pool the super-admin owns: the org's role check and the pool's
	// consent both admit it, so the chokepoint alone refuses it there.
	admin := f.superAdmin(t)
	adminPool := idOf(t, aimCall(t, f, http.MethodPost, "/api/me/pools", admin.AccessToken, `{"name":"admin"}`, http.StatusOK))
	superPAT := unpinnedPAT(t, f, admin.AccessToken)

	for _, lvl := range []attachmentLevel{
		{"/api/teams/ta/pool-attachment", credpool.TeamScopeID("ta"), pinned, f.user.AccessToken, poolID},
		{"/api/teams/ta/bots/review-pr/pool-attachment", credpool.BotScopeID("ta", "review-pr"), pinned, f.user.AccessToken, poolID},
		{"/api/orgs/o1/pool-attachment", credpool.OrgScopeID("o1"), superPAT, admin.AccessToken, adminPool},
	} {
		body := `{"pool_id":"` + lvl.poolID + `","enabled":true}`
		aimRefused(t, f, http.MethodPut, lvl.path, lvl.pat, body)
		if _, err := f.s.credPoolAttachments.Get(context.Background(), lvl.scope); err == nil {
			t.Fatalf("%s: a personal access token's attachment landed", lvl.path)
		}
		aimCall(t, f, http.MethodPut, lvl.path, lvl.live, body, http.StatusOK)
		aimRefused(t, f, http.MethodDelete, lvl.path, lvl.pat, "")
		if _, err := f.s.credPoolAttachments.Get(context.Background(), lvl.scope); err != nil {
			t.Fatalf("%s: a personal access token's detach removed the attachment: %v", lvl.path, err)
		}
		aimCall(t, f, http.MethodDelete, lvl.path, lvl.live, "", http.StatusOK)
		if _, err := f.s.credPoolAttachments.Get(context.Background(), lvl.scope); err == nil {
			t.Fatalf("%s: the live session's detach did not land", lvl.path)
		}
	}
}

// TestPlatformPoolAttachment_ASuperAdminsPersonalAccessTokenAttachesNone:
// the platform level asks the same of a super-admin's personal access
// token, which platform authority otherwise admits.
func TestPlatformPoolAttachment_ASuperAdminsPersonalAccessTokenAttachesNone(t *testing.T) {
	f := choiceFixture(t)
	admin := f.superAdmin(t)
	poolID := idOf(t, aimCall(t, f, http.MethodPost, "/api/me/pools", admin.AccessToken, `{"name":"floor"}`, http.StatusOK))
	patToken := unpinnedPAT(t, f, admin.AccessToken)
	body := `{"pool_id":"` + poolID + `","enabled":true}`
	path := "/api/admin/llm/pool-attachment"

	aimRefused(t, f, http.MethodPut, path, patToken, body)
	if _, err := f.s.credPoolAttachments.Get(context.Background(), credpool.ScopePlatform); err == nil {
		t.Fatal("a personal access token's platform attachment landed")
	}
	aimCall(t, f, http.MethodPut, path, admin.AccessToken, body, http.StatusOK)
	aimRefused(t, f, http.MethodDelete, path, patToken, "")
	if _, err := f.s.credPoolAttachments.Get(context.Background(), credpool.ScopePlatform); err != nil {
		t.Fatalf("a personal access token's detach removed the platform attachment: %v", err)
	}
	aimCall(t, f, http.MethodDelete, path, admin.AccessToken, "", http.StatusOK)
}

// TestRoutingPolicy_APersonalAccessTokenWritesNoTenantPolicy: a tenant's
// routing policy picks the (harness, credential) pairs and providers every
// launch of the level spends a stored key among, so a personal access token
// writes neither the team's nor the org's; a live session's lands.
func TestRoutingPolicy_APersonalAccessTokenWritesNoTenantPolicy(t *testing.T) {
	f := choiceFixture(t)
	factory, _ := routingPolicyStores()
	f.s.routingPolicyStoreFor = factory
	pinned := patPinnedToTeamTA(t, f)
	// At the org level the witness is a super-admin's token, which the
	// org's role check admits: the chokepoint alone refuses it there.
	superPAT := unpinnedPAT(t, f, f.superAdmin(t).AccessToken)
	body := `{"routing":{"providers":["anthropic"]}}`

	for _, c := range []struct{ path, doc, pat string }{
		{"/api/teams/ta/routing-policy", platformcfg.TeamRoutingPolicyID("ta"), pinned},
		{"/api/orgs/o1/routing-policy", platformcfg.OrgRoutingPolicyID("o1"), superPAT},
	} {
		aimRefused(t, f, http.MethodPut, c.path, c.pat, body)
		if rec, err := factory(c.doc).Get(context.Background()); err != nil || rec != nil {
			t.Fatalf("%s: a personal access token's policy landed: %+v %v", c.path, rec, err)
		}
		aimCall(t, f, http.MethodPut, c.path, f.user.AccessToken, body, http.StatusOK)
		if rec, err := factory(c.doc).Get(context.Background()); err != nil || rec == nil {
			t.Fatalf("%s: the live session's policy did not land: %v", c.path, err)
		}
	}
}

// TestPlatformCredentials_ASuperAdminsPersonalAccessTokenChangesNone: the
// platform credential settings decide which teams spend the platform's
// stored credentials and in which order, so a super-admin's personal access
// token changes none; the live session's change lands.
func TestPlatformCredentials_ASuperAdminsPersonalAccessTokenChangesNone(t *testing.T) {
	st := platformcfg.NewMemoryStore[platformcfg.PlatformCredentials]()
	f := newDerivationFixtureWith(t, func(c *Config) { c.PlatformCredentialsSettings = st })
	admin := f.superAdmin(t)
	patToken := unpinnedPAT(t, f, admin.AccessToken)
	body := `{"keys_first":true}`
	path := "/api/admin/settings/platform-credentials"

	aimRefused(t, f, http.MethodPut, path, patToken, body)
	if rec, err := st.Get(context.Background()); err != nil || rec != nil {
		t.Fatalf("a personal access token's platform credential settings landed: %+v %v", rec, err)
	}
	aimCall(t, f, http.MethodPut, path, admin.AccessToken, body, http.StatusOK)
	if rec, err := st.Get(context.Background()); err != nil || rec == nil || !rec.PrefersKeys() {
		t.Fatalf("the live session's settings did not land: %+v %v", rec, err)
	}
}

// synthAnthropicKey is a key value of the anthropic shape, synthetic.
const synthAnthropicKey = "sk-ant-api03-SYNTHCHOICEVALUEQZXW"

// createKeyAs creates an anthropic key through path with bearer and answers
// its id.
func createKeyAs(t *testing.T, f *derivationFixture, path, bearer, name string, isDefault bool) string {
	t.Helper()
	def := ""
	if isDefault {
		def = `,"is_default":true`
	}
	return idOf(t, aimCall(t, f, http.MethodPost, path, bearer, `{"provider":"anthropic","name":"`+name+`","secret":"`+synthAnthropicKey+`"`+def+`}`, http.StatusOK))
}

// laneKey answers the id of the stored key a team-ta lane with no user
// spends for anthropic — the first candidate of the resolution walk.
func laneKey(t *testing.T, f *derivationFixture) string {
	t.Helper()
	keys, err := f.s.apiKeys.ListByTeam(store.WithTenant(context.Background(), "ta"), "ta", "")
	if err != nil {
		t.Fatal(err)
	}
	c := secrets.OrderedAPIKeyCandidates(keys, "", []secrets.Provider{secrets.ProviderAnthropic}, nil)
	if len(c) == 0 {
		return ""
	}
	return c[0].Key.ID
}

// TestTeamApiKeyCreate_APersonalAccessTokenCreatesNoDefault: a team key
// created as the default outranks the team's other keys, so a personal
// access token creates none; a non-default one stays open and moves no lane;
// a live session's default lands and the lane spends it.
func TestTeamApiKeyCreate_APersonalAccessTokenCreatesNoDefault(t *testing.T) {
	f := choiceFixture(t)
	first := createKeyAs(t, f, "/api/teams/ta/api-keys", f.user.AccessToken, "first", false)
	patToken := patPinnedToTeamTA(t, f)

	aimRefused(t, f, http.MethodPost, "/api/teams/ta/api-keys", patToken, `{"provider":"anthropic","name":"pat","secret":"`+synthAnthropicKey+`","is_default":true}`)
	createKeyAs(t, f, "/api/teams/ta/api-keys", patToken, "pat-plain", false)
	if got := laneKey(t, f); got != first {
		t.Fatalf("after the personal access token's writes the lane spends %q, want %q", got, first)
	}
	def := createKeyAs(t, f, "/api/teams/ta/api-keys", f.user.AccessToken, "chosen", true)
	if got := laneKey(t, f); got != def {
		t.Fatalf("the live session's default is not what the lane spends: %q, want %q", got, def)
	}
}

// TestTeamApiKeyUpdate_APersonalAccessTokenMovesNoLane: on a shared key the
// default flag, the bot audience and the repo audience each decide which
// key a lane spends — each on its own is refused to a personal access token,
// through the team path and the personal one; a rename stays open; a live
// session's promotion lands.
func TestTeamApiKeyUpdate_APersonalAccessTokenMovesNoLane(t *testing.T) {
	f := choiceFixture(t)
	first := createKeyAs(t, f, "/api/teams/ta/api-keys", f.user.AccessToken, "first", true)
	second := createKeyAs(t, f, "/api/teams/ta/api-keys", f.user.AccessToken, "second", false)
	patToken := patPinnedToTeamTA(t, f)

	for _, body := range []string{`{"is_default":true}`, `{"bots":["other-bot"]}`, `{"repos":["group/other"]}`} {
		aimRefused(t, f, http.MethodPatch, "/api/teams/ta/api-keys/"+second, patToken, body)
		aimRefused(t, f, http.MethodPatch, "/api/me/api-keys/"+second, patToken, body)
	}
	for _, body := range []string{`{"bots":["other-bot"]}`, `{"repos":["group/other"]}`, `{"is_default":false}`} {
		aimRefused(t, f, http.MethodPatch, "/api/teams/ta/api-keys/"+first, patToken, body)
	}
	if got := laneKey(t, f); got != first {
		t.Fatalf("a personal access token's update moved the lane to %q", got)
	}
	aimCall(t, f, http.MethodPatch, "/api/teams/ta/api-keys/"+first, patToken, `{"name":"renamed","is_default":true}`, http.StatusOK)
	aimCall(t, f, http.MethodPatch, "/api/teams/ta/api-keys/"+second, f.user.AccessToken, `{"is_default":true}`, http.StatusOK)
	if got := laneKey(t, f); got != second {
		t.Fatalf("the live session's promotion is not what the lane spends: %q", got)
	}
}

// TestTeamApiKeyDelete_APersonalAccessTokenDeletesNoSharedKey: deleting the
// team's default moves its lanes onto the next key, so a personal access
// token deletes no shared key — team path nor personal one; its own personal
// key's delete stays open; a live session's delete lands.
func TestTeamApiKeyDelete_APersonalAccessTokenDeletesNoSharedKey(t *testing.T) {
	f := choiceFixture(t)
	first := createKeyAs(t, f, "/api/teams/ta/api-keys", f.user.AccessToken, "first", true)
	second := createKeyAs(t, f, "/api/teams/ta/api-keys", f.user.AccessToken, "second", false)
	patToken := patPinnedToTeamTA(t, f)

	aimRefused(t, f, http.MethodDelete, "/api/teams/ta/api-keys/"+first, patToken, "")
	aimRefused(t, f, http.MethodDelete, "/api/me/api-keys/"+first, patToken, "")
	if got := laneKey(t, f); got != first {
		t.Fatalf("a personal access token's delete moved the lane to %q", got)
	}
	own := createKeyAs(t, f, "/api/me/api-keys", patToken, "mine", false)
	aimCall(t, f, http.MethodDelete, "/api/me/api-keys/"+own, patToken, "", http.StatusNoContent)
	aimCall(t, f, http.MethodDelete, "/api/teams/ta/api-keys/"+first, f.user.AccessToken, "", http.StatusNoContent)
	if got := laneKey(t, f); got != second {
		t.Fatalf("after the live session's delete the lane spends %q, want %q", got, second)
	}
}

// TestOrgApiKey_ASuperAdminsPersonalAccessTokenChoosesNoOrgKey: the org
// tier's keys ride the same handlers — a default, a promotion, a delete are
// refused to the personal access token of a super-admin, which the org's
// role check otherwise admits; a live session's land.
func TestOrgApiKey_ASuperAdminsPersonalAccessTokenChoosesNoOrgKey(t *testing.T) {
	f := choiceFixture(t)
	patToken := unpinnedPAT(t, f, f.superAdmin(t).AccessToken)
	key := createKeyAs(t, f, "/api/orgs/o1/api-keys", f.user.AccessToken, "org", false)

	aimRefused(t, f, http.MethodPost, "/api/orgs/o1/api-keys", patToken, `{"provider":"anthropic","name":"pat","secret":"`+synthAnthropicKey+`","is_default":true}`)
	aimRefused(t, f, http.MethodPatch, "/api/orgs/o1/api-keys/"+key, patToken, `{"is_default":true}`)
	aimRefused(t, f, http.MethodDelete, "/api/orgs/o1/api-keys/"+key, patToken, "")
	aimCall(t, f, http.MethodPatch, "/api/orgs/o1/api-keys/"+key, f.user.AccessToken, `{"is_default":true}`, http.StatusOK)
	aimCall(t, f, http.MethodDelete, "/api/orgs/o1/api-keys/"+key, f.user.AccessToken, "", http.StatusNoContent)
}

// TestTeamSecretRotation_APersonalAccessTokenRotatesNoForgeSecret: the
// value of a team secret a lane presents to a forge — under its own forge
// name, or under a binding naming it as one — is what every such lane
// authenticates with, so a personal access token rotates neither, through
// the team path nor the personal one; a secret no lane presents to a forge
// stays open; a live session's rotation reaches the lane.
func TestTeamSecretRotation_APersonalAccessTokenRotatesNoForgeSecret(t *testing.T) {
	f, lane, boundID, _ := fallthroughFixture(t)
	named := teamSecretIDByName(t, f, "forge_token")
	plain := aimTeamSecret(t, f, "npm_token")
	patToken := patPinnedToTeamTA(t, f)
	rotate := `{"secret":"ghp_SYNTHROTATEDVALUEQZXW"}`

	for _, id := range []string{named, boundID} {
		aimRefused(t, f, http.MethodPatch, "/api/teams/ta/secrets/"+id, patToken, rotate)
		aimRefused(t, f, http.MethodPatch, "/api/me/secrets/"+id, patToken, rotate)
	}
	if got := lane(); got != aimSecretValue {
		t.Fatalf("a personal access token's rotation moved the lane's forge_token to %q", got)
	}
	aimCall(t, f, http.MethodPatch, "/api/teams/ta/secrets/"+plain, patToken, rotate, http.StatusOK)
	aimCall(t, f, http.MethodPatch, "/api/teams/ta/secrets/"+boundID, f.user.AccessToken, rotate, http.StatusOK)
	if got := lane(); got != "ghp_SYNTHROTATEDVALUEQZXW" {
		t.Fatalf("the live session's rotation did not reach the lane: %q", got)
	}
}

// TestTeamSecretRotation_ASecretPinnedAsAForgeTokenIsGatedToo: a secret
// whose name is no forge name, pinned as forge_token by a trigger
// subscription or a webhook, is presented to a forge through that pin — its
// rotation is refused to a personal access token too.
func TestTeamSecretRotation_ASecretPinnedAsAForgeTokenIsGatedToo(t *testing.T) {
	f := credentialAimFixture(t)
	rotate := `{"secret":"ghp_SYNTHROTATEDVALUEQZXW"}`
	patToken := patPinnedToTeamTA(t, f)

	viaTrigger := aimTeamSecret(t, f, "renovate_token")
	aimCall(t, f, http.MethodPost, "/api/teams/ta/triggers", f.user.AccessToken, triggerBody(viaTrigger, ""), http.StatusCreated)
	aimRefused(t, f, http.MethodPatch, "/api/teams/ta/secrets/"+viaTrigger, patToken, rotate)

	viaHook := aimTeamSecret(t, f, "deploy_key")
	cfg := aimWebhook(t, f)
	cfg.SecretOverrides = map[string]string{"forge_token": viaHook}
	if err := f.s.webhookConfigs.Update(store.WithTenant(context.Background(), "ta"), cfg); err != nil {
		t.Fatal(err)
	}
	aimRefused(t, f, http.MethodPatch, "/api/teams/ta/secrets/"+viaHook, patToken, rotate)
}

// teamSecretIDByName answers the id of team ta's secret named name.
func teamSecretIDByName(t *testing.T, f *derivationFixture, name string) string {
	t.Helper()
	recs, err := f.s.genericSecrets.ListByTeam(store.WithTenant(context.Background(), "ta"), "ta", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.Name == name && r.ScopeUserID == "" {
			return r.ID
		}
	}
	t.Fatalf("team ta holds no secret named %q", name)
	return ""
}

// repoIntegration answers team ta's integration of repo through connID.
func repoIntegration(t *testing.T, f *derivationFixture, connID, repo string) forge.RepoIntegration {
	t.Helper()
	ri, err := f.s.forgeIntegrations.GetByConnRepo(store.WithTenant(context.Background(), "ta"), "ta", connID, repo)
	if err != nil {
		t.Fatalf("read the integration of %s: %v", repo, err)
	}
	return ri
}

// TestRepoBotsEnable_APersonalAccessTokenSetsNoRouting: the routing block
// of a repo's enable picks the pairs and providers every launch of the repo
// spends a key among, so a personal access token sets none — an enable
// without one stays open; a live session's lands.
func TestRepoBotsEnable_APersonalAccessTokenSetsNoRouting(t *testing.T) {
	f, _, glURL := forgeMintFixture(t)
	connID := connectForge(t, f, f.user.AccessToken, glURL)
	aimCall(t, f, http.MethodPost, "/api/teams/ta/forge/repo-bots", f.user.AccessToken, repoBotsEnableBody(connID, "group/api"), http.StatusOK)
	patToken := patPinnedToTeamTA(t, f)
	withRouting := `{"connection_id":"` + connID + `","repo":"group/api","bot_ids":["review-pr"],"routing":{"strict":true}}`

	aimRefused(t, f, http.MethodPost, "/api/teams/ta/forge/repo-bots", patToken, withRouting)
	if ri := repoIntegration(t, f, connID, "group/api"); ri.Routing != nil {
		t.Fatalf("a personal access token's enable set the routing: %+v", ri.Routing)
	}
	aimCall(t, f, http.MethodPost, "/api/teams/ta/forge/repo-bots", f.user.AccessToken, withRouting, http.StatusOK)
	if ri := repoIntegration(t, f, connID, "group/api"); ri.Routing == nil || ri.Routing.Strict == nil || !*ri.Routing.Strict {
		t.Fatalf("the live session's routing did not land: %+v", ri.Routing)
	}
	// Echoing the stored block back is no routing write.
	aimCall(t, f, http.MethodPost, "/api/teams/ta/forge/repo-bots", patToken, withRouting, http.StatusOK)
}

// TestRepoBotsUpdate_APersonalAccessTokenChangesNoRoutingNorPool: on an
// integration's PATCH a personal access token neither sets the routing
// block nor clears the pool block — each on its own; a live session's
// routing lands.
func TestRepoBotsUpdate_APersonalAccessTokenChangesNoRoutingNorPool(t *testing.T) {
	f, _, glURL := forgeMintFixture(t)
	connID := connectForge(t, f, f.user.AccessToken, glURL)
	aimCall(t, f, http.MethodPost, "/api/teams/ta/forge/repo-bots", f.user.AccessToken, repoBotsEnableBody(connID, "group/api"), http.StatusOK)
	ri := repoIntegration(t, f, connID, "group/api")
	path := "/api/teams/ta/forge/repo-bots/" + ri.ID
	aimCall(t, f, http.MethodPatch, path, f.user.AccessToken, `{"pool":{"pool_id":"org-pool","enabled":false}}`, http.StatusOK)
	patToken := patPinnedToTeamTA(t, f)

	aimRefused(t, f, http.MethodPatch, path, patToken, `{"routing":{"strict":true}}`)
	aimRefused(t, f, http.MethodPatch, path, patToken, `{"pool":null}`)
	got := repoIntegration(t, f, connID, "group/api")
	if got.Routing != nil || got.Pool == nil || got.Pool.PoolID != "org-pool" {
		t.Fatalf("a personal access token's PATCH changed the integration: routing %+v pool %+v", got.Routing, got.Pool)
	}
	aimCall(t, f, http.MethodPatch, path, f.user.AccessToken, `{"routing":{"strict":true}}`, http.StatusOK)
	if got := repoIntegration(t, f, connID, "group/api"); got.Routing == nil {
		t.Fatal("the live session's routing did not land")
	}
}

// TestOrgCredentialAudience_APersonalAccessTokenWidensNone: the org's
// credential audience says which of its teams spend the org's stored
// credentials, so a personal access token widens it for none; a live
// session's lands.
func TestOrgCredentialAudience_APersonalAccessTokenWidensNone(t *testing.T) {
	f := choiceFixture(t)
	patToken := patPinnedToTeamTA(t, f)
	path := "/api/orgs/o1/credential-audience"

	aimRefused(t, f, http.MethodPatch, path, patToken, `{"all_teams":true}`)
	if o, err := f.s.authStore().GetOrg(context.Background(), "o1"); err != nil || o.CredentialAudience.AllTeams {
		t.Fatalf("a personal access token widened the org's credential audience: %+v %v", o.CredentialAudience, err)
	}
	aimCall(t, f, http.MethodPatch, path, f.user.AccessToken, `{"all_teams":true}`, http.StatusOK)
	if o, err := f.s.authStore().GetOrg(context.Background(), "o1"); err != nil || !o.CredentialAudience.AllTeams {
		t.Fatalf("the live session's audience did not land: %+v %v", o.CredentialAudience, err)
	}
}

// TestTeamLLMFallback_ASuperAdminsPersonalAccessTokenSetsNone: a team's
// fallback policy says whether its lanes spend the platform's stored
// credentials, so a super-admin's personal access token sets none; the live
// session's lands.
func TestTeamLLMFallback_ASuperAdminsPersonalAccessTokenSetsNone(t *testing.T) {
	f := choiceFixture(t)
	admin := f.superAdmin(t)
	patToken := unpinnedPAT(t, f, admin.AccessToken)
	path := "/api/admin/teams/ta/llm-fallback"

	aimRefused(t, f, http.MethodPut, path, patToken, `{"llm_fallback":"none"}`)
	if tm, err := f.s.authStore().GetTeam(context.Background(), "ta"); err != nil || tm.LLMFallback == "none" {
		t.Fatalf("a personal access token set the team's fallback: %q %v", tm.LLMFallback, err)
	}
	aimCall(t, f, http.MethodPut, path, admin.AccessToken, `{"llm_fallback":"none"}`, http.StatusOK)
	if tm, err := f.s.authStore().GetTeam(context.Background(), "ta"); err != nil || tm.LLMFallback != "none" {
		t.Fatalf("the live session's fallback did not land: %q %v", tm.LLMFallback, err)
	}
}
