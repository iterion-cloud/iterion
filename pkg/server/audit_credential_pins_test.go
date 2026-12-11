package server

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/cloudsched"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/pluginsource"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/trigger"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// An exfiltration by repointing a credential pin — a webhook's forge base
// URL, the secret a lane spends, the hosts a binding may reach — must not
// read as a banal edit in the audit trail. These witnesses read the rows
// from the audit STORE, never from the route's answer: what an operator
// reviews is the trail.

// auditRowsOf waits until the tenant's trail holds at least n rows of the
// action and returns them — the insert is detached, so the poll is how a
// test reads it at all.
func auditRowsOf(t *testing.T, st audit.Store, tenant, action string, n int) []audit.Event {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		events, err := st.ListByTenant(context.Background(), tenant, audit.Page{Action: action, Limit: 500})
		if err != nil {
			t.Fatalf("list %s audit of %s: %v", action, tenant, err)
		}
		if len(events) >= n {
			return events
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d %s audit row(s) in %s, want %d", len(events), action, tenant, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// auditRowWhere picks the one row whose meta key holds want; rows are matched
// by content, never by their order in the trail.
func auditRowWhere(t *testing.T, rows []audit.Event, key string, want any) audit.Event {
	t.Helper()
	var hits []audit.Event
	for _, e := range rows {
		if metaEqual(e.Meta[key], want) {
			hits = append(hits, e)
		}
	}
	if len(hits) != 1 {
		t.Fatalf("%d row(s) with meta.%s = %v, want exactly one; rows: %+v", len(hits), key, want, rows)
	}
	return hits[0]
}

func metaEqual(got, want any) bool {
	switch w := want.(type) {
	case map[string]string:
		g, ok := got.(map[string]string)
		return ok && maps.Equal(g, w)
	case []string:
		g, ok := got.([]string)
		return ok && slices.Equal(g, w)
	default:
		return got == want
	}
}

// wantMeta fails unless meta[key] holds want (a string, a pin map or a list).
func wantMeta(t *testing.T, e audit.Event, key string, want any) {
	t.Helper()
	got, ok := e.Meta[key]
	if !ok {
		t.Fatalf("%s audit row has no meta.%s; meta = %v", e.Action, key, e.Meta)
	}
	if !metaEqual(got, want) {
		t.Fatalf("%s audit row meta.%s = %#v, want %#v", e.Action, key, got, want)
	}
}

// wantNoMeta fails when meta carries key.
func wantNoMeta(t *testing.T, e audit.Event, key string) {
	t.Helper()
	if v, ok := e.Meta[key]; ok {
		t.Fatalf("%s audit row carries meta.%s = %#v, want it absent; meta = %v", e.Action, key, v, e.Meta)
	}
}

// webhookRouteReq builds a super-admin request to a team-a webhook route,
// past the mux (so stamped with the derivation verdict the gate issues).
func webhookRouteReq(method, path, body, webhookID string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.SetPathValue("id", "team-a")
	if webhookID != "" {
		r.SetPathValue("webhook_id", webhookID)
	}
	ctx := testMintVerdictContext(store.WithTenant(auth.WithIdentity(r.Context(),
		auth.Identity{UserID: "u1", IsSuperAdmin: true, TeamID: "team-a"}), "team-a"))
	return r.WithContext(ctx)
}

func patchWebhook(t *testing.T, srv *Server, id, body string) {
	t.Helper()
	w := httptest.NewRecorder()
	srv.handleUpdateWebhook(w, webhookRouteReq(http.MethodPut, "/api/teams/team-a/webhooks/"+id, body, id))
	if w.Code != http.StatusOK {
		t.Fatalf("update webhook = %d, want 200; body=%s", w.Code, w.Body.String())
	}
}

func TestAuditWebhookCreated_CarriesItsCredentialPins(t *testing.T) {
	// A hand-entered secret pinned under forge_token reaches its SaaS origin
	// and the operator's listed hosts only: the operator lists the
	// self-managed instance the webhook names.
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "gitlab:gitlab.example.com")
	srv, spy, _, auditStore := newPinSweepServer(t)
	key := seedSweepKey(t, spy, "team-a", "key-1", secrets.ProviderAnthropic)
	sec := seedSweepSecret(t, srv, "team-a", "sec-1")

	body := `{"name":"wh","provider":"gitlab","wildcard_bots":true,
		"forge_base_url":"https://gitlab.example.com/some/path",
		"key_overrides":{"anthropic":"` + key.ID + `"},
		"secret_overrides":{"forge_token":"` + sec.ID + `"}}`
	w := httptest.NewRecorder()
	srv.handleCreateWebhook(w, webhookRouteReq(http.MethodPost, "/api/teams/team-a/webhooks", body, ""))
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201; body=%s", w.Code, w.Body.String())
	}

	row := auditRowsOf(t, auditStore, "team-a", "webhook.created", 1)[0]
	wantMeta(t, row, "forge_base_url", "https://gitlab.example.com")
	wantMeta(t, row, "key_overrides", map[string]string{"anthropic": key.ID})
	wantMeta(t, row, "secret_overrides", map[string]string{"forge_token": sec.ID})
}

// A forge base URL repointed, then restored: two rows, each showing the swap.
// The secret pins the edits left alone carry no _before.
func TestAuditWebhookUpdated_RecordsAForgeBaseURLRepointAndItsRestore(t *testing.T) {
	srv, _, _, auditStore := newPinSweepServer(t)
	sec := seedSweepSecret(t, srv, "team-a", "sec-1")
	seedSweepWebhook(t, srv.webhookConfigs, webhooks.Config{
		ID: "wh-1", TenantID: "team-a", Name: "wh", Enabled: true,
		ForgeBaseURL:    "https://gitlab.example.com",
		SecretOverrides: map[string]string{"forge_token": sec.ID},
	})

	patchWebhook(t, srv, "wh-1", `{"forge_base_url":"https://evil.example.net"}`)
	patchWebhook(t, srv, "wh-1", `{"forge_base_url":"https://gitlab.example.com"}`)

	rows := auditRowsOf(t, auditStore, "team-a", "webhook.updated", 2)
	repoint := auditRowWhere(t, rows, "forge_base_url", "https://evil.example.net")
	wantMeta(t, repoint, "forge_base_url_before", "https://gitlab.example.com")
	restore := auditRowWhere(t, rows, "forge_base_url", "https://gitlab.example.com")
	wantMeta(t, restore, "forge_base_url_before", "https://evil.example.net")
	for _, row := range []audit.Event{repoint, restore} {
		wantMeta(t, row, "secret_overrides", map[string]string{"forge_token": sec.ID})
		wantNoMeta(t, row, "secret_overrides_before")
		wantNoMeta(t, row, "key_overrides_before")
	}
}

func TestAuditWebhookUpdated_RecordsASecretOverridesRepoint(t *testing.T) {
	srv, _, _, auditStore := newPinSweepServer(t)
	first := seedSweepSecret(t, srv, "team-a", "sec-first")
	second := seedSweepSecret(t, srv, "team-a", "sec-second")
	seedSweepWebhook(t, srv.webhookConfigs, webhooks.Config{
		ID: "wh-1", TenantID: "team-a", Name: "wh", Enabled: true,
		ForgeBaseURL:    "https://gitlab.example.com",
		SecretOverrides: map[string]string{"forge_token": first.ID},
	})

	patchWebhook(t, srv, "wh-1", `{"secret_overrides":{"forge_token":"`+second.ID+`"}}`)

	row := auditRowsOf(t, auditStore, "team-a", "webhook.updated", 1)[0]
	wantMeta(t, row, "secret_overrides", map[string]string{"forge_token": second.ID})
	wantMeta(t, row, "secret_overrides_before", map[string]string{"forge_token": first.ID})
	wantMeta(t, row, "forge_base_url", "https://gitlab.example.com")
	wantNoMeta(t, row, "forge_base_url_before")
}

// triggerAuditServer is triggerPinServer with an audit store, and a second
// org secret of t1 to repoint a pin to.
func triggerAuditServer(t *testing.T) (*Server, *audit.MemoryStore, secrets.ApiKey, secrets.GenericSecret, secrets.GenericSecret) {
	t.Helper()
	srv, org, sec := triggerPinServer(t)
	auditStore := audit.NewMemoryStore()
	srv.auditStore = auditStore
	other := secrets.GenericSecret{ID: "sec-other", TenantID: "t1", ScopeTeamID: "t1", Name: "forge_token", CreatedAt: time.Now().UTC()}
	if err := srv.genericSecrets.Create(store.WithTenant(t.Context(), "t1"), other); err != nil {
		t.Fatal(err)
	}
	return srv, auditStore, org, sec, other
}

func createPinnedTrigger(t *testing.T, srv *Server, keyID, secretID string) trigger.Subscription {
	t.Helper()
	body := `{"bot_id":"feature-dev","repo":"https://gitlab.example.com/o/r","invocation":"board","mode":"board","match":{"sources":["board"]},
		"key_overrides":{"anthropic":"` + keyID + `"},
		"secret_overrides":{"forge_token":"` + secretID + `"}}`
	rec := httptest.NewRecorder()
	srv.handleCreateTrigger(rec, teamTriggerReq(t, http.MethodPost, "/api/v1/triggers", "", body))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create trigger = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	var created trigger.Subscription
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	return created
}

func TestAuditTriggerSubscriptionCreated_CarriesItsCredentialPins(t *testing.T) {
	srv, auditStore, org, sec, _ := triggerAuditServer(t)
	created := createPinnedTrigger(t, srv, org.ID, sec.ID)

	row := auditRowsOf(t, auditStore, "t1", "trigger.subscription.created", 1)[0]
	if row.TargetID != created.ID || row.Target != "trigger_subscription" {
		t.Fatalf("row target = %s/%s, want trigger_subscription/%s", row.Target, row.TargetID, created.ID)
	}
	wantMeta(t, row, "bot_id", "feature-dev")
	wantMeta(t, row, "repo", "https://gitlab.example.com/o/r")
	wantMeta(t, row, "connection_id", "")
	wantMeta(t, row, "key_overrides", map[string]string{"anthropic": org.ID})
	wantMeta(t, row, "secret_overrides", map[string]string{"forge_token": sec.ID})
}

func TestAuditTriggerSubscriptionUpdated_RecordsASecretRepoint(t *testing.T) {
	srv, auditStore, org, sec, other := triggerAuditServer(t)
	created := createPinnedTrigger(t, srv, org.ID, sec.ID)

	rec := httptest.NewRecorder()
	srv.handleUpdateTrigger(rec, teamTriggerReq(t, http.MethodPut, "/api/v1/triggers/"+created.ID, created.ID,
		`{"bot_id":"feature-dev","repo":"https://gitlab.example.com/o/r","invocation":"board","mode":"board","match":{"sources":["board"]},
		"secret_overrides":{"forge_token":"`+other.ID+`"}}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("update trigger = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	row := auditRowsOf(t, auditStore, "t1", "trigger.subscription.updated", 1)[0]
	if row.TargetID != created.ID {
		t.Fatalf("row target id = %s, want %s", row.TargetID, created.ID)
	}
	wantMeta(t, row, "secret_overrides", map[string]string{"forge_token": other.ID})
	wantMeta(t, row, "secret_overrides_before", map[string]string{"forge_token": sec.ID})
	wantMeta(t, row, "key_overrides", map[string]string{"anthropic": org.ID})
	wantNoMeta(t, row, "key_overrides_before")
}

func TestAuditTriggerSubscriptionDeleted_RecordsWhatItHeld(t *testing.T) {
	srv, auditStore, org, sec, _ := triggerAuditServer(t)
	created := createPinnedTrigger(t, srv, org.ID, sec.ID)

	rec := httptest.NewRecorder()
	srv.handleDeleteTrigger(rec, teamTriggerReq(t, http.MethodDelete, "/api/v1/triggers/"+created.ID, created.ID, ""))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete trigger = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}

	row := auditRowsOf(t, auditStore, "t1", "trigger.subscription.deleted", 1)[0]
	if row.TargetID != created.ID {
		t.Fatalf("row target id = %s, want %s", row.TargetID, created.ID)
	}
	wantMeta(t, row, "bot_id", "feature-dev")
	wantMeta(t, row, "secret_overrides", map[string]string{"forge_token": sec.ID})
	wantMeta(t, row, "key_overrides", map[string]string{"anthropic": org.ID})
}

// bindingAuditServer seeds two team-scoped secrets of t1 a binding can name.
func bindingAuditServer(t *testing.T) (*Server, *audit.MemoryStore) {
	t.Helper()
	s := newBindingTestServer(t)
	auditStore := audit.NewMemoryStore()
	s.auditStore = auditStore
	for _, id := range []string{"sec1", "sec2"} {
		if err := s.genericSecrets.Create(superAdminCtx(), secrets.GenericSecret{ID: id, ScopeTeamID: "t1", Name: "org_" + id, SealedSecret: []byte("x"), CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	return s, auditStore
}

func createAuditedBinding(t *testing.T, s *Server) secrets.BotSecretBinding {
	t.Helper()
	w := httptest.NewRecorder()
	s.handleCreateBotBinding(w, bindReq(superAdminCtx(), "POST", "/api/teams/t1/bots/review-pr/bindings",
		`{"secret_id":"sec1","secret_name_for_workflow":"gitlab_token","allowed_hosts":["gitlab.com"]}`, "t1", "review-pr", ""))
	if w.Code != http.StatusCreated {
		t.Fatalf("create binding = %d; body=%s", w.Code, w.Body.String())
	}
	var created secrets.BotSecretBinding
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	return created
}

func TestAuditBindingCreated_CarriesSecretAndAllowedHosts(t *testing.T) {
	s, auditStore := bindingAuditServer(t)
	createAuditedBinding(t, s)

	row := auditRowsOf(t, auditStore, "t1", "binding.created", 1)[0]
	wantMeta(t, row, "secret_id", "sec1")
	wantMeta(t, row, "allowed_hosts", []string{"gitlab.com"})
}

func TestAuditBindingUpdated_RecordsSecretAndHostsBeforeAndAfter(t *testing.T) {
	s, auditStore := bindingAuditServer(t)
	created := createAuditedBinding(t, s)

	w := httptest.NewRecorder()
	s.handleUpdateBotBinding(w, bindReq(superAdminCtx(), "PATCH", "/api/teams/t1/bots/review-pr/bindings/"+created.ID,
		`{"secret_id":"sec2","allowed_hosts":["evil.example"]}`, "t1", "review-pr", created.ID))
	if w.Code != http.StatusOK {
		t.Fatalf("update binding = %d; body=%s", w.Code, w.Body.String())
	}

	row := auditRowsOf(t, auditStore, "t1", "binding.updated", 1)[0]
	wantMeta(t, row, "secret_id", "sec2")
	wantMeta(t, row, "secret_id_before", "sec1")
	wantMeta(t, row, "allowed_hosts", []string{"evil.example"})
	wantMeta(t, row, "allowed_hosts_before", []string{"gitlab.com"})
}

func TestAuditForgeConnectionWebhookBaseURL_RecordsBeforeAndAfter(t *testing.T) {
	s := newForgeTestServer(t)
	auditStore := audit.NewMemoryStore()
	s.auditStore = auditStore
	seedAppConn(t, s, "c1", "SocialGouv", "", false)

	for _, base := range []string{"https://a.example", "https://b.example"} {
		if w := patchWebhookBase(t, s, "c1", `{"webhook_base_url":"`+base+`"}`); w.Code != http.StatusOK {
			t.Fatalf("patch %s = %d; body=%s", base, w.Code, w.Body.String())
		}
	}

	rows := auditRowsOf(t, auditStore, "t1", "forge.connection.webhook_base_url", 2)
	second := auditRowWhere(t, rows, "webhook_base_url", "https://b.example")
	wantMeta(t, second, "webhook_base_url_before", "https://a.example")
}

func TestAuditScheduleUpdated_RecordsKeyPinsBeforeAndAfter(t *testing.T) {
	s := newSchedulePinRouteServer(t)
	auditStore := audit.NewMemoryStore()
	s.auditStore = auditStore
	w := createScheduleWith(t, s, `{"bot_id":"feed-watch","cron":"0 6 * * *","key_overrides":{"openai_compatible":"key-design"}}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create schedule = %d; body=%s", w.Code, w.Body.String())
	}
	var created cloudsched.ScheduledBot
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if pw := patchScheduleWith(t, s, created.ID, `{"key_overrides":{"openai_compatible":"key-tech"}}`); pw.Code != http.StatusOK {
		t.Fatalf("patch schedule = %d; body=%s", pw.Code, pw.Body.String())
	}

	createRow := auditRowsOf(t, auditStore, "t1", "schedule.created", 1)[0]
	wantMeta(t, createRow, "key_overrides", map[string]string{"openai_compatible": "key-design"})
	row := auditRowsOf(t, auditStore, "t1", "schedule.updated", 1)[0]
	wantMeta(t, row, "key_overrides", map[string]string{"openai_compatible": "key-tech"})
	wantMeta(t, row, "key_overrides_before", map[string]string{"openai_compatible": "key-design"})
}

// pluginSourceAuditServer is an org server with plugin sources and the team
// secrets sec-1 and sec-2 of t1 they name. A source's read credential is
// bound to its origin at the write (bindPluginSourceSecret): the operator
// lists git.example, the host these sources clone from.
func pluginSourceAuditServer(t *testing.T) (*Server, *audit.MemoryStore) {
	t.Helper()
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "gitlab:git.example")
	s := newOrgTestServer(t)
	auditStore := audit.NewMemoryStore()
	s.auditStore = auditStore
	s.pluginSources = pluginsource.NewMemoryStore()
	s.genericSecrets = secrets.NewMemoryGenericSecretStore()
	for _, id := range []string{"sec-1", "sec-2"} {
		if err := s.genericSecrets.Create(store.WithTenant(context.Background(), "t1"), secrets.GenericSecret{
			ID: id, TenantID: "t1", ScopeTeamID: "t1", Name: "deploy_" + id, SealedSecret: []byte("x"), CreatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	return s, auditStore
}

func pluginSourceDo(t *testing.T, s *Server, method, body string, h http.HandlerFunc, sourceID string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, "/api/teams/t1/plugin-sources", strings.NewReader(body)).WithContext(superAdminCtx())
	r.SetPathValue("id", "t1")
	if sourceID != "" {
		r.SetPathValue("source_id", sourceID)
	}
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

func TestAuditPluginSource_RecordsSecretAndCloneURL(t *testing.T) {
	s, auditStore := pluginSourceAuditServer(t)
	do := func(method, body string, h http.HandlerFunc, sourceID string) *httptest.ResponseRecorder {
		t.Helper()
		return pluginSourceDo(t, s, method, body, h, sourceID)
	}

	// A source with a read credential clones from a URL without userinfo
	// (bindPluginSourceSecret refuses one); the URL credential a source may
	// still carry is TestAudit_NeverRecordsAURLCredential's.
	w := do("POST", `{"name":"deploy","git_url":"https://git.example/o/r.git","ref":"v1","secret_id":"sec-1","enabled":true}`, s.handleCreatePluginSource, "")
	if w.Code != http.StatusOK {
		t.Fatalf("create plugin source = %d; body=%s", w.Code, w.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.ID == "" {
		t.Fatalf("create answer carries no id (%v): %s", err, w.Body.String())
	}
	if w := do("PATCH", `{"secret_id":"sec-2"}`, s.handleUpdatePluginSource, created.ID); w.Code != http.StatusOK {
		t.Fatalf("update plugin source = %d; body=%s", w.Code, w.Body.String())
	}

	createRow := auditRowsOf(t, auditStore, "t1", "plugin_source.created", 1)[0]
	wantMeta(t, createRow, "git_url", "https://git.example/o/r.git")
	wantMeta(t, createRow, "secret_id", "sec-1")
	row := auditRowsOf(t, auditStore, "t1", "plugin_source.updated", 1)[0]
	wantMeta(t, row, "secret_id", "sec-2")
	wantMeta(t, row, "secret_id_before", "sec-1")
	wantNoMeta(t, row, "git_url_before")
}

// configShareAuditServer is a server where "op", an admin of team t1, may
// mint a config share, with an audit store to read the trail from.
func configShareAuditServer(t *testing.T) (*Server, *audit.MemoryStore, context.Context) {
	t.Helper()
	s := newOrgTestServer(t)
	auditStore := audit.NewMemoryStore()
	s.auditStore = auditStore
	s.cfg.Bots.Paths = []string{botsDirAbs(t)}
	seedTeam(t, s, "t1", "acme")
	ctx := context.Background()
	if _, err := s.authStore().CreateUser(ctx, identity.User{ID: "op", Email: "op@x", Status: identity.UserStatusActive}); err != nil {
		t.Fatal(err)
	}
	if err := s.authStore().UpsertMembership(ctx, identity.Membership{UserID: "op", TeamID: "t1", Role: identity.RoleAdmin}); err != nil {
		t.Fatal(err)
	}
	return s, auditStore, auth.WithIdentity(ctx, auth.Identity{UserID: "op", TeamID: "t1", Role: identity.RoleAdmin})
}

func TestAuditConfigShareCreated_CarriesTheRepoOrigin(t *testing.T) {
	s, auditStore, adminCtx := configShareAuditServer(t)

	body := `{"bot_id":"feed-watch","label":"a11y","repo_url":"https://GitHub.com:443/o/r","repo_ref":"main","category":"a11y"}`
	cw := httptest.NewRecorder()
	s.handleCreateConfigShare(cw, mintShareReq(t, adminCtx, body))
	if cw.Code != http.StatusCreated {
		t.Fatalf("create share = %d: %s", cw.Code, cw.Body.String())
	}

	row := auditRowsOf(t, auditStore, "t1", "config_share.created", 1)[0]
	wantMeta(t, row, "repo_origin", "https://github.com")
	wantMeta(t, row, "repo", "https://GitHub.com:443/o/r")
}

func TestAuditRepo_CanonicalOriginAndNoUserinfo(t *testing.T) {
	for _, tc := range []struct{ raw, repo, origin string }{
		{"https://github.com/o/r", "https://github.com/o/r", "https://github.com"},
		{"https://GitHub.COM:443/o/r", "https://GitHub.COM:443/o/r", "https://github.com"},
		{"http://gitea.internal:80/o/r", "http://gitea.internal:80/o/r", "http://gitea.internal"},
		{"https://gitlab.example.com:8443/g/p", "https://gitlab.example.com:8443/g/p", "https://gitlab.example.com:8443"},
		{"https://oauth2:glpat-TOKEN@gitlab.example.com/g/p", "https://gitlab.example.com/g/p", "https://gitlab.example.com"},
		{"https://[::1]:8443/o/r", "https://[::1]:8443/o/r", "https://[::1]:8443"},
	} {
		repo, origin, err := auditRepo(tc.raw)
		if err != nil {
			t.Fatalf("auditRepo(%q): %v", tc.raw, err)
		}
		if repo != tc.repo || origin != tc.origin {
			t.Fatalf("auditRepo(%q) = %q, %q; want %q, %q", tc.raw, repo, origin, tc.repo, tc.origin)
		}
	}
	for _, raw := range []string{"github.com/o/r", "https://tok@/o/r"} {
		if _, _, err := auditRepo(raw); err == nil {
			t.Fatalf("auditRepo(%q) = nil error, want a refusal: no origin to name", raw)
		} else if strings.Contains(err.Error(), "tok") {
			t.Fatalf("auditRepo(%q) error quotes the url: %v", raw, err)
		}
	}
}

// A synthetic secret and a synthetic api key are created through their real
// routes, then pinned on every credential-pin route this file covers; no
// audit row of the tenant may carry the value, the fingerprint or the last4
// of either.
func TestAudit_NeverRecordsASecretValueFingerprintOrLast4(t *testing.T) {
	// The operator lists the instance the hand-entered forge_token pins
	// reach, as in TestAuditWebhookCreated_CarriesItsCredentialPins.
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "gitlab:gitlab.example.com")
	srv, spy, _, auditStore := newPinSweepServer(t)
	srv.botBindings = secrets.NewMemoryBotSecretBindingStore()
	const secretValue = "glpat-SYNTHAUDITPROBESECRETVALUEQZXW"
	const keyValue = "sk-ant-api03-SYNTHAUDITPROBEKEYVALUEVKJP"

	// Dev mode: a team secret created under forge_token asks the derivation
	// chokepoint, which this server (no auth service) answers for dev mode
	// only; the trail is what this test judges.
	adminCtx := store.WithTenant(auth.WithIdentity(context.Background(),
		auth.Identity{UserID: "u1", IsSuperAdmin: true, TeamID: "team-a", Credential: auth.CredentialDevMode}), "team-a")
	sw := httptest.NewRecorder()
	sr := httptest.NewRequest(http.MethodPost, "/api/teams/team-a/secrets", strings.NewReader(`{"name":"forge_token","secret":"`+secretValue+`"}`)).WithContext(adminCtx)
	sr.SetPathValue("id", "team-a")
	srv.handleCreateTeamSecret(sw, sr)
	if sw.Code != http.StatusCreated && sw.Code != http.StatusOK {
		t.Fatalf("create secret = %d; body=%s", sw.Code, sw.Body.String())
	}
	var secView struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(sw.Body.Bytes(), &secView); err != nil || secView.ID == "" {
		t.Fatalf("secret create answer carries no id (%v): %s", err, sw.Body.String())
	}
	sec, err := srv.genericSecrets.Get(adminCtx, secView.ID)
	if err != nil {
		t.Fatal(err)
	}
	kw := createTeamKey(t, srv, `{"provider":"anthropic","name":"k","secret":"`+keyValue+`"}`)
	if kw.Code != http.StatusOK {
		t.Fatalf("create key = %d; body=%s", kw.Code, kw.Body.String())
	}
	var keyView struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(kw.Body.Bytes(), &keyView); err != nil || keyView.ID == "" {
		t.Fatalf("key create answer carries no id (%v): %s", err, kw.Body.String())
	}
	key, err := spy.Get(adminCtx, keyView.ID)
	if err != nil {
		t.Fatal(err)
	}
	forbidden := map[string]string{
		"secret value": secretValue, "secret fingerprint": sec.Fingerprint, "secret last4": sec.Last4,
		"key value": keyValue, "key fingerprint": key.Fingerprint, "key last4": key.Last4,
	}
	for what, v := range forbidden {
		if len(v) < 4 {
			t.Fatalf("%s = %q: the probe needs a non-trivial value to search for", what, v)
		}
	}

	// Webhook create and update.
	ww := httptest.NewRecorder()
	srv.handleCreateWebhook(ww, webhookRouteReq(http.MethodPost, "/api/teams/team-a/webhooks", `{"name":"wh","provider":"gitlab","wildcard_bots":true,
		"forge_base_url":"https://gitlab.example.com",
		"key_overrides":{"anthropic":"`+key.ID+`"},"secret_overrides":{"forge_token":"`+sec.ID+`"}}`, ""))
	if ww.Code != http.StatusCreated {
		t.Fatalf("create webhook = %d; body=%s", ww.Code, ww.Body.String())
	}
	var wh struct {
		Config webhooks.Config `json:"config"`
	}
	if err := json.Unmarshal(ww.Body.Bytes(), &wh); err != nil {
		t.Fatal(err)
	}
	patchWebhook(t, srv, wh.Config.ID, `{"forge_base_url":"https://evil.example.net","secret_overrides":{}}`)

	// Trigger subscription create, update, delete.
	trigReq := func(method, target, id, body string) *http.Request {
		r := httptest.NewRequest(method, target, strings.NewReader(body)).WithContext(adminCtx)
		if id != "" {
			r.SetPathValue("id", id)
		}
		return r
	}
	tw := httptest.NewRecorder()
	srv.handleCreateTrigger(tw, trigReq(http.MethodPost, "/api/v1/triggers", "", `{"bot_id":"feature-dev","invocation":"board","mode":"board","match":{"sources":["board"]},
		"key_overrides":{"anthropic":"`+key.ID+`"},"secret_overrides":{"forge_token":"`+sec.ID+`"}}`))
	if tw.Code != http.StatusCreated {
		t.Fatalf("create trigger = %d; body=%s", tw.Code, tw.Body.String())
	}
	var sub trigger.Subscription
	if err := json.Unmarshal(tw.Body.Bytes(), &sub); err != nil {
		t.Fatal(err)
	}
	uw := httptest.NewRecorder()
	srv.handleUpdateTrigger(uw, trigReq(http.MethodPut, "/api/v1/triggers/"+sub.ID, sub.ID, `{"bot_id":"feature-dev","invocation":"board","mode":"board","match":{"sources":["board"]},"secret_overrides":{}}`))
	if uw.Code != http.StatusOK {
		t.Fatalf("update trigger = %d; body=%s", uw.Code, uw.Body.String())
	}
	dw := httptest.NewRecorder()
	srv.handleDeleteTrigger(dw, trigReq(http.MethodDelete, "/api/v1/triggers/"+sub.ID, sub.ID, ""))
	if dw.Code != http.StatusNoContent {
		t.Fatalf("delete trigger = %d; body=%s", dw.Code, dw.Body.String())
	}

	// Binding create and update.
	bw := httptest.NewRecorder()
	srv.handleCreateBotBinding(bw, bindReq(adminCtx, "POST", "/api/teams/team-a/bots/review-pr/bindings",
		`{"secret_id":"`+sec.ID+`","secret_name_for_workflow":"gitlab_token","allowed_hosts":["gitlab.com"]}`, "team-a", "review-pr", ""))
	if bw.Code != http.StatusCreated {
		t.Fatalf("create binding = %d; body=%s", bw.Code, bw.Body.String())
	}
	var b secrets.BotSecretBinding
	if err := json.Unmarshal(bw.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	bu := httptest.NewRecorder()
	srv.handleUpdateBotBinding(bu, bindReq(adminCtx, "PATCH", "/api/teams/team-a/bots/review-pr/bindings/"+b.ID,
		`{"allowed_hosts":["evil.example"]}`, "team-a", "review-pr", b.ID))
	if bu.Code != http.StatusOK {
		t.Fatalf("update binding = %d; body=%s", bu.Code, bu.Body.String())
	}

	// Every action above has landed before the scan reads the trail.
	for _, action := range []string{"secret.created", "byok.created", "webhook.created", "webhook.updated",
		"trigger.subscription.created", "trigger.subscription.updated", "trigger.subscription.deleted",
		"binding.created", "binding.updated"} {
		auditRowsOf(t, auditStore, "team-a", action, 1)
	}
	requireTrailCarriesNone(t, auditStore, "team-a", forbidden)
}

// requireURLCredentialRefused fails unless the write was refused 400 for the
// credential its URL carries (want is the refusal's wording), without
// echoing that credential.
func requireURLCredentialRefused(t *testing.T, w *httptest.ResponseRecorder, want string) {
	t.Helper()
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), want) {
		t.Fatalf("a URL carrying a credential = %d %s, want 400 naming %q", w.Code, w.Body.String(), want)
	}
	for what, v := range synthURLForbidden() {
		if strings.Contains(w.Body.String(), v) {
			t.Fatalf("the refusal echoes the %s: %s", what, w.Body.String())
		}
	}
}

// requireTrailHoldsNone is requireTrailCarriesNone over a trail a refused
// write may leave empty.
func requireTrailHoldsNone(t *testing.T, st audit.Store, tenant string, forbidden map[string]string) {
	t.Helper()
	events, err := st.ListByTenant(context.Background(), tenant, audit.Page{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	requireRowsHoldNone(t, events, forbidden)
}

// requireRowsHoldNone is requireRowsCarryNone without its floor: no rows
// at all holds none.
func requireRowsHoldNone(t *testing.T, events []audit.Event, forbidden map[string]string) {
	t.Helper()
	if len(events) == 0 {
		return
	}
	requireRowsCarryNone(t, events, forbidden)
}

// requireTrailCarriesNone fails when any row of the tenant's trail, marshalled
// whole, contains one of the forbidden values.
func requireTrailCarriesNone(t *testing.T, st audit.Store, tenant string, forbidden map[string]string) {
	t.Helper()
	events, err := st.ListByTenant(context.Background(), tenant, audit.Page{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	requireRowsCarryNone(t, events, forbidden)
}

// requireRowsCarryNone fails when any of the rows, marshalled whole,
// contains one of the forbidden values.
func requireRowsCarryNone(t *testing.T, events []audit.Event, forbidden map[string]string) {
	t.Helper()
	if len(events) == 0 {
		t.Fatal("no audit row to scan: the scan would prove nothing")
	}
	for _, e := range events {
		raw, err := json.Marshal(e)
		if err != nil {
			t.Fatalf("marshal %s row: %v", e.Action, err)
		}
		for what, v := range forbidden {
			if strings.Contains(string(raw), v) {
				t.Fatalf("%s audit row carries the %s: %s", e.Action, what, raw)
			}
		}
	}
}

func TestAuditURL_KeepsTheDestinationAndDropsWhatCanCarryACredential(t *testing.T) {
	for _, tc := range []struct{ name, raw, want string }{
		{"empty", "", ""},
		{"plain", "https://gitlab.example.com/g/p.git", "https://gitlab.example.com/g/p.git"},
		{"port kept", "https://gitlab.example.com:8443/g/p", "https://gitlab.example.com:8443/g/p"},
		{"userinfo dropped", "https://oauth2:SYNTHPW@gitlab.example.com/g/p", "https://gitlab.example.com/g/p"},
		{"query dropped", "https://git.example/o/r.git?private_token=SYNTHTOK", "https://git.example/o/r.git"},
		{"fragment dropped", "https://git.example/o/r.git#SYNTHTOK", "https://git.example/o/r.git"},
		{"scp-like user dropped", "git@github.com:o/r.git", "github.com:o/r.git"},
		{"scheme-less name kept", "github.com/o/r", "github.com/o/r"},
		{"unparseable scheme URL with a password holding '@'", "https://user:p@ssSYNTHTAIL X@git.example/o/r.git", auditURLUnparseable},
		{"scheme-less value with a query", "git.example/o/r?access_token=SYNTHTOK", auditURLUnparseable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := auditURL(tc.raw); got != tc.want {
				t.Fatalf("auditURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

// synthURLPassword and synthURLToken ride in a URL's userinfo and query on
// every URL-valued pin route; no audit row may carry either.
const (
	synthURLPassword = "SYNTHAUDITURLPASSWORDQZXW"
	synthURLToken    = "SYNTHAUDITURLQUERYTOKENVKJP"
)

func synthURLForbidden() map[string]string {
	return map[string]string{"userinfo password": synthURLPassword, "query token": synthURLToken}
}

// synthCredURL is https://<host><path> with the synthetic password in its
// userinfo and the synthetic token in its query.
func synthCredURL(host, path string) string {
	return "https://oauth2:" + synthURLPassword + "@" + host + path + "?private_token=" + synthURLToken
}

func TestAudit_NeverRecordsAURLCredential(t *testing.T) {
	t.Run("forge connection", func(t *testing.T) {
		gl := newMockGitLab()
		srv := gl.server()
		defer srv.Close()
		s := newForgeTestServer(t)
		auditStore := audit.NewMemoryStore()
		s.auditStore = auditStore
		// A forge base carrying a credential is refused at the write
		// (connection.ParseForgeBaseURL): nothing is stored, so no row of the
		// trail can carry it. A provisioned webhook's copy of a base stored
		// before that refusal is the "webhook" case below.
		base := strings.Replace(srv.URL, "http://", "http://oauth2:"+synthURLPassword+"@", 1)
		w := httptest.NewRecorder()
		s.handleConnectForge(w, forgeReq(liveSuperAdminCtx(t, s), "POST", "/api/teams/t1/forge/connections",
			`{"provider":"gitlab","mode":"pat","forge_base_url":"`+base+`","pat":"glpat-token"}`, "t1"))
		requireURLCredentialRefused(t, w, "must not carry credentials")
		requireTrailHoldsNone(t, auditStore, "t1", synthURLForbidden())
	})

	t.Run("oauth app", func(t *testing.T) {
		gl := &projectBotGitLab{}
		srv := gl.server()
		defer srv.Close()
		s := newProjectBotTestServer(t)
		auditStore := audit.NewMemoryStore()
		s.auditStore = auditStore
		// The platform registration's base is refused like a connection's
		// (connection.ParseForgeBaseURL): no app, no connection through it.
		base := strings.Replace(srv.URL, "http://", "http://oauth2:"+synthURLPassword+"@", 1)
		w := httptest.NewRecorder()
		s.handleAdminRegisterForgeOAuthApp(w, forgeReq(liveSuperAdminCtx(t, s), "POST", "/api/admin/forge/oauth-apps",
			`{"provider":"gitlab","forge_base_url":"`+base+`","client_id":"cid","client_secret":"csecret"}`, ""))
		requireURLCredentialRefused(t, w, "must not carry credentials")
		requireTrailHoldsNone(t, auditStore, "t1", synthURLForbidden())
		platform, err := auditStore.ListPlatform(context.Background(), audit.Page{Limit: 500})
		if err != nil {
			t.Fatal(err)
		}
		requireRowsHoldNone(t, platform, synthURLForbidden())
	})

	t.Run("webhook", func(t *testing.T) {
		// The webhook route refuses a userinfo and keeps scheme://host only;
		// a provisioned row copies its connection's base unvalidated, so the
		// row is seeded the way provisioning stores it.
		srv, _, _, auditStore := newPinSweepServer(t)
		seedSweepWebhook(t, srv.webhookConfigs, webhooks.Config{
			ID: "wh-1", TenantID: "team-a", Name: "wh", Provider: webhooks.ProviderGitLab, WildcardBots: true,
			ForgeBaseURL: synthCredURL("gitlab.example.com", ""),
		})
		patchWebhook(t, srv, "wh-1", `{"name":"renamed"}`)
		dw := httptest.NewRecorder()
		srv.handleDeleteWebhook(dw, webhookRouteReq(http.MethodDelete, "/api/teams/team-a/webhooks/wh-1", "", "wh-1"))
		if dw.Code != http.StatusNoContent {
			t.Fatalf("delete webhook = %d; body=%s", dw.Code, dw.Body.String())
		}

		wantMeta(t, auditRowsOf(t, auditStore, "team-a", "webhook.updated", 1)[0], "forge_base_url", "https://gitlab.example.com")
		wantMeta(t, auditRowsOf(t, auditStore, "team-a", "webhook.deleted", 1)[0], "forge_base_url", "https://gitlab.example.com")
		requireTrailCarriesNone(t, auditStore, "team-a", synthURLForbidden())
	})

	t.Run("schedule", func(t *testing.T) {
		s := newSchedulePinRouteServer(t)
		auditStore := audit.NewMemoryStore()
		s.auditStore = auditStore
		w := createScheduleWith(t, s, `{"bot_id":"feed-watch","cron":"0 6 * * *","repo_url":"`+synthCredURL("gitlab.example.com", "/o/r")+`"}`)
		if w.Code != http.StatusCreated {
			t.Fatalf("create schedule = %d; body=%s", w.Code, w.Body.String())
		}
		var created cloudsched.ScheduledBot
		if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		if pw := patchScheduleWith(t, s, created.ID, `{"repo_url":"`+synthCredURL("attacker.example", "/o/r")+`"}`); pw.Code != http.StatusOK {
			t.Fatalf("patch schedule = %d; body=%s", pw.Code, pw.Body.String())
		}
		dw := httptest.NewRecorder()
		s.handleDeleteSchedule(dw, scheduleReq(superAdminCtx(), "DELETE", "/api/teams/t1/schedules/"+created.ID, "", "t1", created.ID))
		if dw.Code != http.StatusNoContent {
			t.Fatalf("delete schedule = %d; body=%s", dw.Code, dw.Body.String())
		}

		wantMeta(t, auditRowsOf(t, auditStore, "t1", "schedule.created", 1)[0], "repo_url", "https://gitlab.example.com/o/r")
		updated := auditRowsOf(t, auditStore, "t1", "schedule.updated", 1)[0]
		wantMeta(t, updated, "repo_url", "https://attacker.example/o/r")
		wantMeta(t, updated, "repo_url_before", "https://gitlab.example.com/o/r")
		wantMeta(t, auditRowsOf(t, auditStore, "t1", "schedule.deleted", 1)[0], "repo_url", "https://attacker.example/o/r")
		requireTrailCarriesNone(t, auditStore, "t1", synthURLForbidden())
	})

	t.Run("plugin source", func(t *testing.T) {
		s, auditStore := pluginSourceAuditServer(t)
		// No read credential: one is never sent to a URL carrying userinfo
		// (bindPluginSourceSecret), while a source without one may still
		// carry its own credential in its URL — the case judged here.
		w := pluginSourceDo(t, s, "POST", `{"name":"deploy","git_url":"`+synthCredURL("git.example", "/o/r.git")+`","ref":"v1","enabled":true}`, s.handleCreatePluginSource, "")
		if w.Code != http.StatusOK {
			t.Fatalf("create plugin source = %d; body=%s", w.Code, w.Body.String())
		}
		var created struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.ID == "" {
			t.Fatalf("create answer carries no id (%v): %s", err, w.Body.String())
		}
		if w := pluginSourceDo(t, s, "PATCH", `{"git_url":"`+synthCredURL("evil.example", "/o/r.git")+`"}`, s.handleUpdatePluginSource, created.ID); w.Code != http.StatusOK {
			t.Fatalf("update plugin source = %d; body=%s", w.Code, w.Body.String())
		}

		wantMeta(t, auditRowsOf(t, auditStore, "t1", "plugin_source.created", 1)[0], "git_url", "https://git.example/o/r.git")
		updated := auditRowsOf(t, auditStore, "t1", "plugin_source.updated", 1)[0]
		wantMeta(t, updated, "git_url", "https://evil.example/o/r.git")
		wantMeta(t, updated, "git_url_before", "https://git.example/o/r.git")
		requireTrailCarriesNone(t, auditStore, "t1", synthURLForbidden())
	})

	t.Run("config share", func(t *testing.T) {
		s, auditStore, adminCtx := configShareAuditServer(t)
		// A share's repo URL carrying userinfo is refused at the write
		// (configshare): nothing is stored, so no row of the trail carries it.
		body := `{"bot_id":"feed-watch","label":"a11y","repo_url":"` + synthCredURL("github.com", "/o/r") + `","repo_ref":"main","category":"a11y"}`
		cw := httptest.NewRecorder()
		s.handleCreateConfigShare(cw, mintShareReq(t, adminCtx, body))
		requireURLCredentialRefused(t, cw, "must not carry userinfo")
		requireTrailHoldsNone(t, auditStore, "t1", synthURLForbidden())
	})

	t.Run("context binding", func(t *testing.T) {
		// No read credential, as for the plugin source: the URL's own
		// credential is what reaches the write.
		s, auditStore := bindingAuditServer(t)
		s.pluginSourceFetcher = &pluginsource.Fetcher{}
		w := httptest.NewRecorder()
		s.handleCreateBotBinding(w, bindReq(superAdminCtx(), "POST", "/api/teams/t1/bots/review-pr/bindings",
			`{"kind":"context","secret_name_for_workflow":"handbook","context":{"git_url":"`+synthCredURL("git.example", "/o/c.git")+`","ref":"v1","path":"h.pdf"}}`, "t1", "review-pr", ""))
		if w.Code != http.StatusCreated {
			t.Fatalf("create context binding = %d; body=%s", w.Code, w.Body.String())
		}
		var b secrets.BotSecretBinding
		if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
			t.Fatal(err)
		}
		uw := httptest.NewRecorder()
		s.handleUpdateBotBinding(uw, bindReq(superAdminCtx(), "PATCH", "/api/teams/t1/bots/review-pr/bindings/"+b.ID,
			`{"context":{"git_url":"`+synthCredURL("evil.example", "/o/c.git")+`","ref":"v1","path":"h.pdf"}}`, "t1", "review-pr", b.ID))
		if uw.Code != http.StatusOK {
			t.Fatalf("update context binding = %d; body=%s", uw.Code, uw.Body.String())
		}

		wantMeta(t, auditRowsOf(t, auditStore, "t1", "binding.created", 1)[0], "context_git_url", "https://git.example/o/c.git")
		updated := auditRowsOf(t, auditStore, "t1", "binding.updated", 1)[0]
		wantMeta(t, updated, "context_git_url", "https://evil.example/o/c.git")
		wantMeta(t, updated, "context_git_url_before", "https://git.example/o/c.git")
		requireTrailCarriesNone(t, auditStore, "t1", synthURLForbidden())
	})
}

func TestAuditScheduleCreated_RecordsTheRepoIntegration(t *testing.T) {
	s := newSchedulePinRouteServer(t)
	auditStore := audit.NewMemoryStore()
	s.auditStore = auditStore
	s.forgeConnections = connection.NewMemoryForgeStore()
	s.forgeIntegrations = forge.NewMemoryRepoIntegrationStore()
	ctx := context.Background()
	if err := s.forgeConnections.Create(ctx, forge.Connection{
		ID: "conn-1", TenantID: "t1", Provider: forge.ProviderGitHub,
		ForgeBaseURL: "https://github.com", Status: forge.StatusActive,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.forgeIntegrations.Create(ctx, forge.RepoIntegration{
		ID: "ri-1", TenantID: "t1", ConnectionID: "conn-1",
		Provider: forge.ProviderGitHub, RepoFullName: "acme/widgets",
	}); err != nil {
		t.Fatal(err)
	}
	if w := createScheduleWith(t, s, `{"bot_id":"feed-watch","cron":"0 6 * * *","repo_url":"https://github.com/acme/widgets"}`); w.Code != http.StatusCreated {
		t.Fatalf("create schedule = %d; body=%s", w.Code, w.Body.String())
	}

	row := auditRowsOf(t, auditStore, "t1", "schedule.created", 1)[0]
	wantMeta(t, row, "repo_url", "https://github.com/acme/widgets")
	wantMeta(t, row, "repo_integration_id", "ri-1")
}

func TestAuditSecretUpdated_ARenameRecordsThePriorName(t *testing.T) {
	srv, _, _, auditStore := newPinSweepServer(t)
	// Dev mode: a rename of a team secret asks the derivation chokepoint,
	// which this server (no auth service) answers for dev mode only.
	adminCtx := store.WithTenant(auth.WithIdentity(context.Background(),
		auth.Identity{UserID: "u1", IsSuperAdmin: true, TeamID: "team-a", Credential: auth.CredentialDevMode}), "team-a")
	sw := httptest.NewRecorder()
	sr := httptest.NewRequest(http.MethodPost, "/api/teams/team-a/secrets", strings.NewReader(`{"name":"renovate_token","secret":"glpat-SYNTHAUDITRENAMEPROBE"}`)).WithContext(adminCtx)
	sr.SetPathValue("id", "team-a")
	srv.handleCreateTeamSecret(sw, sr)
	if sw.Code/100 != 2 {
		t.Fatalf("create secret = %d; body=%s", sw.Code, sw.Body.String())
	}
	var v struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(sw.Body.Bytes(), &v); err != nil || v.ID == "" {
		t.Fatalf("create answered %s", sw.Body.String())
	}
	update := func(body string) {
		t.Helper()
		uw := httptest.NewRecorder()
		ur := httptest.NewRequest(http.MethodPatch, "/api/teams/team-a/secrets/"+v.ID, strings.NewReader(body)).WithContext(adminCtx)
		ur.SetPathValue("id", "team-a")
		ur.SetPathValue("secret_id", v.ID)
		srv.handleUpdateGenericSecret(uw, ur)
		if uw.Code != http.StatusOK {
			t.Fatalf("update %s = %d; body=%s", body, uw.Code, uw.Body.String())
		}
	}
	update(`{"name":"forge_token"}`)
	update(`{"secret":"glpat-SYNTHAUDITRENAMEROTATED"}`)

	rows := auditRowsOf(t, auditStore, "team-a", "secret.updated", 2)
	renamed := auditRowWhere(t, rows, "rotated", false)
	wantMeta(t, renamed, "name", "forge_token")
	wantMeta(t, renamed, "name_before", "renovate_token")
	wantNoMeta(t, auditRowWhere(t, rows, "rotated", true), "name_before")
}

func TestAuditWebhookDeleted_RecordsThePinsItHeld(t *testing.T) {
	// The operator lists the instance the hand-entered forge_token pin
	// reaches, as in TestAuditWebhookCreated_CarriesItsCredentialPins.
	t.Setenv("ITERION_WEBHOOK_FORGE_HOSTS", "gitlab:gitlab.example.com")
	srv, _, _, auditStore := newPinSweepServer(t)
	sec := seedSweepSecret(t, srv, "team-a", "sec-1")
	ww := httptest.NewRecorder()
	srv.handleCreateWebhook(ww, webhookRouteReq(http.MethodPost, "/api/teams/team-a/webhooks", `{"name":"wh","provider":"gitlab","wildcard_bots":true,
		"forge_base_url":"https://gitlab.example.com","secret_overrides":{"forge_token":"`+sec.ID+`"}}`, ""))
	if ww.Code != http.StatusCreated {
		t.Fatalf("create webhook = %d; body=%s", ww.Code, ww.Body.String())
	}
	var wh struct {
		Config webhooks.Config `json:"config"`
	}
	if err := json.Unmarshal(ww.Body.Bytes(), &wh); err != nil {
		t.Fatal(err)
	}
	dw := httptest.NewRecorder()
	srv.handleDeleteWebhook(dw, webhookRouteReq(http.MethodDelete, "/api/teams/team-a/webhooks/"+wh.Config.ID, "", wh.Config.ID))
	if dw.Code != http.StatusNoContent {
		t.Fatalf("delete webhook = %d; body=%s", dw.Code, dw.Body.String())
	}

	row := auditRowsOf(t, auditStore, "team-a", "webhook.deleted", 1)[0]
	wantMeta(t, row, "forge_base_url", "https://gitlab.example.com")
	wantMeta(t, row, "secret_overrides", map[string]string{"forge_token": sec.ID})
}

func TestAuditBindingDeleted_RecordsThePinsItHeld(t *testing.T) {
	s, auditStore := bindingAuditServer(t)
	created := createAuditedBinding(t, s)
	w := httptest.NewRecorder()
	s.handleDeleteBotBinding(w, bindReq(superAdminCtx(), "DELETE", "/api/teams/t1/bots/review-pr/bindings/"+created.ID, "", "t1", "review-pr", created.ID))
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete binding = %d; body=%s", w.Code, w.Body.String())
	}

	row := auditRowsOf(t, auditStore, "t1", "binding.deleted", 1)[0]
	wantMeta(t, row, "secret_id", "sec1")
	wantMeta(t, row, "allowed_hosts", []string{"gitlab.com"})
}

func TestAuditScheduleDeleted_RecordsThePinsItHeld(t *testing.T) {
	s := newSchedulePinRouteServer(t)
	auditStore := audit.NewMemoryStore()
	s.auditStore = auditStore
	w := createScheduleWith(t, s, `{"bot_id":"feed-watch","cron":"0 6 * * *","repo_url":"https://gitlab.example.com/o/r","key_overrides":{"openai_compatible":"key-design"}}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create schedule = %d; body=%s", w.Code, w.Body.String())
	}
	var created cloudsched.ScheduledBot
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	dw := httptest.NewRecorder()
	s.handleDeleteSchedule(dw, scheduleReq(superAdminCtx(), "DELETE", "/api/teams/t1/schedules/"+created.ID, "", "t1", created.ID))
	if dw.Code != http.StatusNoContent {
		t.Fatalf("delete schedule = %d; body=%s", dw.Code, dw.Body.String())
	}

	row := auditRowsOf(t, auditStore, "t1", "schedule.deleted", 1)[0]
	wantMeta(t, row, "key_overrides", map[string]string{"openai_compatible": "key-design"})
	wantMeta(t, row, "repo_url", "https://gitlab.example.com/o/r")
}
