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

	"github.com/SocialGouv/iterion/pkg/audit"
	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/cloudsched"
	"github.com/SocialGouv/iterion/pkg/identity"
	"github.com/SocialGouv/iterion/pkg/pluginsource"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/trigger"
	"github.com/SocialGouv/iterion/pkg/webhooks"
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

func TestAuditPluginSource_RecordsSecretAndCloneURL(t *testing.T) {
	s := newOrgTestServer(t)
	auditStore := audit.NewMemoryStore()
	s.auditStore = auditStore
	s.pluginSources = pluginsource.NewMemoryStore()
	do := func(method, body string, h http.HandlerFunc, sourceID string) *httptest.ResponseRecorder {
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

	w := do("POST", `{"name":"deploy","git_url":"https://user:pass@git.example/o/r.git","ref":"v1","secret_id":"sec-1","enabled":true}`, s.handleCreatePluginSource, "")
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

func TestAuditConfigShareCreated_CarriesTheRepoOrigin(t *testing.T) {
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
	adminCtx := auth.WithIdentity(ctx, auth.Identity{UserID: "op", TeamID: "t1", Role: identity.RoleAdmin})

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
	srv, spy, _, auditStore := newPinSweepServer(t)
	srv.botBindings = secrets.NewMemoryBotSecretBindingStore()
	const secretValue = "glpat-SYNTHAUDITPROBESECRETVALUEQZXW"
	const keyValue = "sk-ant-api03-SYNTHAUDITPROBEKEYVALUEVKJP"

	adminCtx := store.WithTenant(auth.WithIdentity(context.Background(),
		auth.Identity{UserID: "u1", IsSuperAdmin: true, TeamID: "team-a"}), "team-a")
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
	events, err := auditStore.ListByTenant(context.Background(), "team-a", audit.Page{Limit: 500})
	if err != nil {
		t.Fatal(err)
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
