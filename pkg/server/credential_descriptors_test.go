package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/configshare"
	"github.com/iterion-cloud/iterion/pkg/credusage"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// A credential's last4 and fingerprint let anyone who holds a token elsewhere
// confirm that this very token is stored here. Every view a viewer can list
// serves them to the credential scope's administrators only. Each route has
// its own scenario, so a site that skips credentialDescriptorsFor reddens
// exactly one test; each scenario asks the admin on the same route first, so
// an answer that carries no descriptor at all cannot pass for a redaction.

// credentialDescriptorKeys are the JSON keys a descriptor travels under.
var credentialDescriptorKeys = []string{"last4", "token_last4", "fingerprint", "cred_fingerprints", "credential_fingerprint"}

// descriptorValues walks a decoded JSON answer and collects every value found
// under one of keys, at any depth.
func descriptorValues(t *testing.T, body []byte, keys []string) []string {
	t.Helper()
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				if slices.Contains(keys, k) {
					switch s := val.(type) {
					case string:
						out = append(out, s)
					case []any:
						for _, e := range s {
							out = append(out, e.(string))
						}
					default:
						out = append(out, "<non-string>")
					}
					continue
				}
				walk(val)
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(v)
	slices.Sort(out)
	return out
}

// newDescriptorsTestServer is newOrgCredsTestServer (org o1 with team t1, a
// t1 team admin "teamadmin", an o1 org admin "orgadmin") plus a t1 VIEWER, an
// o1 org MEMBER, and every store a credential view reads.
func newDescriptorsTestServer(t *testing.T) *Server {
	t.Helper()
	s := newOrgCredsTestServer(t)
	ctx := context.Background()
	if err := s.authStore().UpsertMembership(ctx, identity.Membership{UserID: "teamviewer", TeamID: "t1", Role: identity.RoleViewer}); err != nil {
		t.Fatal(err)
	}
	if err := s.authStore().UpsertOrgMembership(ctx, identity.OrgMembership{UserID: "orgmember", OrgID: "o1", Role: identity.OrgRoleMember}); err != nil {
		t.Fatal(err)
	}
	s.genericSecrets = secrets.NewMemoryGenericSecretStore()
	s.oauthStore = secrets.NewMemoryOAuthStore()
	s.webhookConfigs = webhooks.NewMemoryConfigStore()
	s.configShares = configshare.NewMemoryStore()
	s.credUsage = credusage.NewMemoryCounter()
	return s
}

func teamViewerCtx() context.Context { return memberCtx("teamviewer") }

// callAs runs handler as the caller of ctx, with the path values given in
// pairs, and answers the 200 body.
func callAs(t *testing.T, ctx context.Context, handler http.HandlerFunc, path string, pathValues ...string) []byte {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	for i := 0; i+1 < len(pathValues); i += 2 {
		r.SetPathValue(pathValues[i], pathValues[i+1])
	}
	r = r.WithContext(ctx)
	w := httptest.NewRecorder()
	handler(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: status %d body %s", path, w.Code, w.Body.String())
	}
	return w.Body.Bytes()
}

// wantDescriptors fails unless body carries exactly want under the descriptor
// keys.
func wantDescriptors(t *testing.T, who string, body []byte, want ...string) {
	t.Helper()
	got := descriptorValues(t, body, credentialDescriptorKeys)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("%s reads descriptors %q, want %q (body %s)", who, got, want, body)
	}
}

// wantListed fails unless body names the record: a hidden descriptor hides
// the record's identity, never the record.
func wantListed(t *testing.T, who string, body []byte, recordID string) {
	t.Helper()
	if !strings.Contains(string(body), recordID) {
		t.Fatalf("%s no longer lists %s: %s", who, recordID, body)
	}
}

func TestCredentialDescriptors_TeamSecretsList(t *testing.T) {
	s := newDescriptorsTestServer(t)
	if err := s.genericSecrets.Create(teamTenantCtx(context.Background(), "t1"), secrets.GenericSecret{
		ID: "sec-team", ScopeTeamID: "t1", Name: "forge_token", Last4: "WXYZ", Fingerprint: "fp-secret", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	path := "/api/teams/t1/secrets"
	wantDescriptors(t, "the team admin", callAs(t, teamAdminCtx(), s.handleListTeamSecrets, path, "id", "t1"), "WXYZ", "fp-secret")
	body := callAs(t, teamViewerCtx(), s.handleListTeamSecrets, path, "id", "t1")
	wantListed(t, "the viewer", body, "sec-team")
	wantDescriptors(t, "the viewer", body)
}

func TestCredentialDescriptors_TeamApiKeysList(t *testing.T) {
	s := newDescriptorsTestServer(t)
	if err := s.apiKeys.Create(withTenantCtx("t1"), secrets.ApiKey{
		ID: "key-team", ScopeTeamID: "t1", Provider: secrets.ProviderAnthropic, Name: "team key", Last4: "K3Y4", Fingerprint: "fp-key", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	path := "/api/teams/t1/api-keys"
	wantDescriptors(t, "the team admin", callAs(t, teamAdminCtx(), s.handleListTeamApiKeys, path, "id", "t1"), "K3Y4", "fp-key")
	body := callAs(t, teamViewerCtx(), s.handleListTeamApiKeys, path, "id", "t1")
	wantListed(t, "the viewer", body, "key-team")
	wantDescriptors(t, "the viewer", body)
}

// The org tier is administered by the org's admins: a team admin of the org
// is a reader there like any org member.
func TestCredentialDescriptors_OrgApiKeysList(t *testing.T) {
	s := newDescriptorsTestServer(t)
	scope := secrets.OrgTierTenantID("o1")
	if err := s.apiKeys.Create(withTenantCtx(scope), secrets.ApiKey{
		ID: "key-org", ScopeTeamID: scope, Provider: secrets.ProviderAnthropic, Name: "org key", Last4: "0RG4", Fingerprint: "fp-org-key", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	path := "/api/orgs/o1/api-keys"
	wantDescriptors(t, "the org admin", callAs(t, orgAdminCtx(), s.handleListOrgApiKeys, path, "id", "o1"), "0RG4", "fp-org-key")
	body := callAs(t, memberCtx("orgmember"), s.handleListOrgApiKeys, path, "id", "o1")
	wantListed(t, "the org member", body, "key-org")
	wantDescriptors(t, "the org member", body)
}

func TestCredentialDescriptors_TeamOAuthConnections(t *testing.T) {
	s := newDescriptorsTestServer(t)
	if err := s.oauthStore.Upsert(context.Background(), secrets.OAuthRecord{
		ID: "oauth-team", UserID: secrets.OrgOwnerKey("t1"), Kind: secrets.OAuthKindClaudeCode, Fingerprint: "fp-oauth-team",
		AccountLabel: "team-sub", CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	path := "/api/teams/t1/oauth/connections"
	wantDescriptors(t, "the team admin", callAs(t, teamAdminCtx(), s.handleTeamListOAuth, path, "id", "t1"), "fp-oauth-team")
	body := callAs(t, teamViewerCtx(), s.handleTeamListOAuth, path, "id", "t1")
	wantListed(t, "the viewer", body, "team-sub")
	wantDescriptors(t, "the viewer", body)
}

func TestCredentialDescriptors_OrgOAuthConnections(t *testing.T) {
	s := newDescriptorsTestServer(t)
	if err := s.oauthStore.Upsert(context.Background(), secrets.OAuthRecord{
		ID: "oauth-org", UserID: secrets.OrgTierOwnerKey("o1"), Kind: secrets.OAuthKindClaudeCode, Fingerprint: "fp-oauth-org",
		AccountLabel: "org-sub", CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	path := "/api/orgs/o1/oauth/connections"
	wantDescriptors(t, "the org admin", callAs(t, orgAdminCtx(), s.handleOrgListOAuth, path, "id", "o1"), "fp-oauth-org")
	body := callAs(t, memberCtx("orgmember"), s.handleOrgListOAuth, path, "id", "o1")
	wantListed(t, "the org member", body, "org-sub")
	wantDescriptors(t, "the org member", body)
}

func seedDescriptorWebhook(t *testing.T, s *Server) {
	t.Helper()
	if err := s.webhookConfigs.Create(context.Background(), webhooks.Config{
		ID: "wh-team", TenantID: "t1", Name: "gitlab hook", Provider: webhooks.ProviderGitLab, Enabled: true,
		TokenLast4: "H00K", Fingerprint: "fp-webhook",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCredentialDescriptors_WebhooksList(t *testing.T) {
	s := newDescriptorsTestServer(t)
	seedDescriptorWebhook(t, s)
	path := "/api/teams/t1/webhooks"
	wantDescriptors(t, "the team admin", callAs(t, teamAdminCtx(), s.handleListWebhooks, path, "id", "t1"), "H00K", "fp-webhook")
	body := callAs(t, teamViewerCtx(), s.handleListWebhooks, path, "id", "t1")
	wantListed(t, "the viewer", body, "wh-team")
	wantDescriptors(t, "the viewer", body)
}

func TestCredentialDescriptors_WebhookGet(t *testing.T) {
	s := newDescriptorsTestServer(t)
	seedDescriptorWebhook(t, s)
	path := "/api/teams/t1/webhooks/wh-team"
	wantDescriptors(t, "the team admin", callAs(t, teamAdminCtx(), s.handleGetWebhook, path, "id", "t1", "webhook_id", "wh-team"), "H00K", "fp-webhook")
	body := callAs(t, teamViewerCtx(), s.handleGetWebhook, path, "id", "t1", "webhook_id", "wh-team")
	wantListed(t, "the viewer", body, "wh-team")
	wantDescriptors(t, "the viewer", body)
}

func TestCredentialDescriptors_ConfigSharesList(t *testing.T) {
	s := newDescriptorsTestServer(t)
	if err := s.configShares.Create(context.Background(), &configshare.Share{
		ID: "share-team", TenantID: "t1", BotID: "bot", TokenLast4: "SH4R", Fingerprint: "fp-share", Enabled: true,
		CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	path := "/api/teams/t1/config-shares"
	wantDescriptors(t, "the team admin", callAs(t, teamAdminCtx(), s.handleListConfigShares, path, "id", "t1"), "SH4R", "fp-share")
	body := callAs(t, teamViewerCtx(), s.handleListConfigShares, path, "id", "t1")
	wantListed(t, "the viewer", body, "share-team")
	wantDescriptors(t, "the viewer", body)
}

func TestCredentialDescriptors_TeamCredentialUsage(t *testing.T) {
	s := newDescriptorsTestServer(t)
	seedCredUsage(t, s.credUsage, time.Now().UTC(), "fp-usage", "anthropic", credusage.TierTeam, "t1", credusage.NatureMetered, "claw", 2.5)
	path := "/api/teams/t1/credentials/usage"
	wantDescriptors(t, "the team admin", callAs(t, teamAdminCtx(), s.handleTeamCredentialUsage, path, "id", "t1"), "fp-usage")
	body := callAs(t, teamViewerCtx(), s.handleTeamCredentialUsage, path, "id", "t1")
	var view credentialUsageListView
	if err := json.Unmarshal(body, &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Credentials) != 1 || view.Credentials[0].CostUSD != 2.5 {
		t.Fatalf("the viewer no longer reads the team's spend: %s", body)
	}
	wantDescriptors(t, "the viewer", body)
}

// ---- runs: the snapshot header and the events, REST and WebSocket ----

// runStampFingerprints is the stamp of newDescriptorRunServer's run: the
// credentials its latest resolution sealed, the ones its event spends among
// them.
var runStampFingerprints = []string{"fp-run-event", "fp-run-fold", "fp-run-stamp"}

// newDescriptorRunServer is a run-console server with an identity service
// (the descriptors server's) and one run of team t1 funded by the team's own
// keys (tier byok) and stamped with their fingerprints, whose event carries
// the spend keys at the top level and in a folded slice.
func newDescriptorRunServer(t *testing.T) *Server {
	t.Helper()
	srv, _ := newTestServer(t)
	srv.authSvc = newDescriptorsTestServer(t).authSvc
	st, err := store.New(srv.cfg.StoreDir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := st.CreateRun(ctx, "run-cred", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := st.SetRunCredStamp(ctx, "run-cred", store.RunCredStamp{Fingerprints: runStampFingerprints, Tiers: []string{store.CredentialTierBYOK}}); err != nil {
		t.Fatal(err)
	}
	run, err := st.LoadRun(ctx, "run-cred")
	if err != nil {
		t.Fatal(err)
	}
	run.TenantID = "t1"
	if err := st.SaveRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendEvent(ctx, "run-cred", store.Event{
		Type: store.EventNodeFinished, RunID: "run-cred", NodeID: "n-cred",
		Data: map[string]any{
			"credential_channel": "run slot", "credential_slot": "anthropic", "credential_fingerprint": "fp-run-event",
			"folded_spend": []any{map[string]any{"backend": "claw", "credential_channel": "run slot", "credential_fingerprint": "fp-run-fold"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	return srv
}

// runCallerCtx is the identity the run-scope choke point serves a run route
// under: re-scoped to the run's team, with the caller's standing there.
func runCallerCtx(userID string, role identity.Role) context.Context {
	ctx := auth.WithIdentity(context.Background(), auth.Identity{UserID: userID, TeamID: "t1", Role: role, Via: "membership"})
	return store.WithIdentity(ctx, "t1", userID)
}

func TestCredentialDescriptors_RunSnapshot(t *testing.T) {
	srv := newDescriptorRunServer(t)
	path := "/api/runs/run-cred"
	admin := callAs(t, runCallerCtx("teamadmin", identity.RoleAdmin), srv.handleGetRun, path, "id", "run-cred")
	if got := descriptorValues(t, admin, []string{"cred_fingerprints"}); !slices.Equal(got, runStampFingerprints) {
		t.Fatalf("the team admin reads cred_fingerprints %q, want %q (body %s)", got, runStampFingerprints, admin)
	}
	viewer := callAs(t, runCallerCtx("teamviewer", identity.RoleViewer), srv.handleGetRun, path, "id", "run-cred")
	wantListed(t, "the viewer", viewer, `"id":"run-cred"`)
	if got := descriptorValues(t, viewer, []string{"cred_fingerprints"}); len(got) != 0 {
		t.Fatalf("the viewer reads cred_fingerprints %q", got)
	}
}

func TestCredentialDescriptors_RunEvents(t *testing.T) {
	srv := newDescriptorRunServer(t)
	path := "/api/runs/run-cred/events"
	admin := callAs(t, runCallerCtx("teamadmin", identity.RoleAdmin), srv.handleGetRunEvents, path, "id", "run-cred")
	if got := descriptorValues(t, admin, []string{"credential_fingerprint"}); !slices.Equal(got, []string{"fp-run-event", "fp-run-fold"}) {
		t.Fatalf("the team admin reads %q, want both event fingerprints (body %s)", got, admin)
	}
	viewer := callAs(t, runCallerCtx("teamviewer", identity.RoleViewer), srv.handleGetRunEvents, path, "id", "run-cred")
	wantListed(t, "the viewer", viewer, "n-cred")
	if got := descriptorValues(t, viewer, []string{"credential_fingerprint"}); len(got) != 0 {
		t.Fatalf("the viewer reads %q", got)
	}
	// The rest of the spend stays: only the identity goes.
	if !strings.Contains(string(viewer), `"credential_slot":"anthropic"`) {
		t.Fatalf("the viewer lost the rest of the spend: %s", viewer)
	}
}

// wsRunFrames subscribes to run-cred as the caller of ctx, with history
// replay, and answers the snapshot payload and the first event frame naming
// node n-cred.
func wsRunFrames(t *testing.T, srv *Server, ctx context.Context) (snapshot, events []byte) {
	t.Helper()
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("id", "run-cred")
		id, _ := auth.FromContext(ctx)
		r = r.WithContext(store.WithIdentity(auth.WithIdentity(r.Context(), id), "t1", id.UserID))
		srv.handleRunWebSocket(w, r)
	}))
	t.Cleanup(hs.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(hs.URL, "http")+"/api/ws/runs/run-cred", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.WriteJSON(map[string]any{"type": wsTypeSubscribe, "ack_id": "s1", "payload": map[string]any{"replay_history": true}}); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for snapshot == nil || events == nil {
		var env runWSEnvelope
		if err := conn.ReadJSON(&env); err != nil {
			t.Fatalf("read (snapshot seen: %v, events seen: %v): %v", snapshot != nil, events != nil, err)
		}
		switch env.Type {
		case wsTypeSnapshot:
			snapshot = env.Payload
		case wsTypeEvent, wsTypeEventBatch:
			if strings.Contains(string(env.Payload), "n-cred") {
				events = env.Payload
			}
		case wsTypeError:
			t.Fatalf("socket error: %s", env.Payload)
		}
	}
	return snapshot, events
}

func TestCredentialDescriptors_RunWebSocketSnapshot(t *testing.T) {
	srv := newDescriptorRunServer(t)
	admin, _ := wsRunFrames(t, srv, runCallerCtx("teamadmin", identity.RoleAdmin))
	if got := descriptorValues(t, admin, []string{"cred_fingerprints"}); !slices.Equal(got, runStampFingerprints) {
		t.Fatalf("the team admin's snapshot carries %q, want %q", got, runStampFingerprints)
	}
	viewer, _ := wsRunFrames(t, srv, runCallerCtx("teamviewer", identity.RoleViewer))
	wantListed(t, "the viewer's snapshot", viewer, `"id":"run-cred"`)
	if got := descriptorValues(t, viewer, []string{"cred_fingerprints"}); len(got) != 0 {
		t.Fatalf("the viewer's snapshot carries %q", got)
	}
}

func TestCredentialDescriptors_RunWebSocketEvents(t *testing.T) {
	srv := newDescriptorRunServer(t)
	_, admin := wsRunFrames(t, srv, runCallerCtx("teamadmin", identity.RoleAdmin))
	if got := descriptorValues(t, admin, []string{"credential_fingerprint"}); !slices.Equal(got, []string{"fp-run-event", "fp-run-fold"}) {
		t.Fatalf("the team admin's events carry %q, want both event fingerprints", got)
	}
	_, viewer := wsRunFrames(t, srv, runCallerCtx("teamviewer", identity.RoleViewer))
	if got := descriptorValues(t, viewer, []string{"credential_fingerprint"}); len(got) != 0 {
		t.Fatalf("the viewer's events carry %q", got)
	}
}

// ---- the decision and the event filter themselves ----

func TestCredentialDescriptorsFor_Arms(t *testing.T) {
	s := newDescriptorsTestServer(t)
	ctx := context.Background()
	super := auth.Identity{UserID: "admin", IsSuperAdmin: true}
	cases := []struct {
		name  string
		id    auth.Identity
		scope string
		owner string
		want  bool
	}{
		{"team viewer on the team", auth.Identity{UserID: "teamviewer"}, "t1", "", false},
		{"team admin on the team", auth.Identity{UserID: "teamadmin"}, "t1", "", true},
		{"org admin on a team of the org", auth.Identity{UserID: "orgadmin"}, "t2", "", true},
		{"team admin on the org tier", auth.Identity{UserID: "teamadmin"}, secrets.OrgTierTenantID("o1"), "", false},
		{"org admin on the org tier", auth.Identity{UserID: "orgadmin"}, secrets.OrgTierTenantID("o1"), "", true},
		{"org admin on the platform scope", auth.Identity{UserID: "orgadmin"}, secrets.PlatformTenantID, "", false},
		{"super-admin on the platform scope", super, secrets.PlatformTenantID, "", true},
		{"owner of a personal record", auth.Identity{UserID: "teamviewer"}, "", "teamviewer", true},
		{"another member on a personal record", auth.Identity{UserID: "teamadmin"}, "", "teamviewer", false},
		{"viewer owning a personal record in the team", auth.Identity{UserID: "teamviewer"}, "t1", "teamviewer", true},
	}
	for _, c := range cases {
		if got := s.credentialDescriptorsFor(ctx, c.id, c.scope).visible(c.owner); got != c.want {
			t.Errorf("%s: visible = %v, want %v", c.name, got, c.want)
		}
	}
	local := &Server{}
	if !local.credentialDescriptorsFor(ctx, auth.Identity{}, "").visible("") {
		t.Errorf("a local server with no identity service hides its operator's own descriptors")
	}
	cloud := &Server{}
	cloud.cfg.Mode = "cloud"
	if cloud.credentialDescriptorsFor(ctx, auth.Identity{}, "t1").visible("") {
		t.Errorf("a cloud server with no identity service serves descriptors")
	}
}

func TestWithoutCredentialFingerprints_CopiesAndStripsNested(t *testing.T) {
	plain := &store.Event{Seq: 1, Type: store.EventNodeStarted, Data: map[string]any{"kind": "agent"}}
	folded := map[string]any{"backend": "claw", "credential_fingerprint": "fp-fold"}
	spend := &store.Event{Seq: 2, Type: store.EventNodeFinished, Data: map[string]any{
		"credential_slot": "anthropic", "credential_fingerprint": "fp-top",
		"folded_spend": []any{folded},
		"slices":       []map[string]any{{"credential_fingerprint": "fp-typed"}},
	}}
	in := []*store.Event{plain, spend}
	out := withoutCredentialFingerprints(in)

	body, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if got := descriptorValues(t, body, []string{"credential_fingerprint"}); len(got) != 0 {
		t.Fatalf("stripped events still carry %q: %s", got, body)
	}
	if out[0] != plain {
		t.Errorf("an event with no fingerprint was copied")
	}
	if out[1] == spend {
		t.Fatalf("an event with a fingerprint was edited in place, not copied")
	}
	if spend.Data["credential_fingerprint"] != "fp-top" || folded["credential_fingerprint"] != "fp-fold" {
		t.Fatalf("the shared event was mutated: %+v", spend.Data)
	}
	if out[1].Data["credential_slot"] != "anthropic" {
		t.Errorf("the rest of the spend was dropped: %+v", out[1].Data)
	}
	if same := withoutCredentialFingerprints([]*store.Event{plain}); len(same) != 1 || same[0] != plain {
		t.Errorf("a batch with no fingerprint was rebuilt")
	}
}
