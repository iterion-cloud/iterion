package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/pluginsource"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The plugin-source fetcher (shared by the plugin sources and the context
// bindings) hands a stored secret to git for an admin-chosen git_url: the
// secret is bound to its origins first (bindPluginSourceSecret), at write
// time and again at every fetch. Each guard has its own scenario.

const pluginCredManagedValue = "glpat-plugin-source-managed"

// credentialSink answers git's first request with an auth challenge and
// records every Authorization header it receives afterwards.
type credentialSink struct {
	mu    sync.Mutex
	auths []string
}

func (s *credentialSink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if a := r.Header.Get("Authorization"); a != "" {
		s.mu.Lock()
		s.auths = append(s.auths, a)
		s.mu.Unlock()
		http.Error(w, "nope", http.StatusNotFound)
		return
	}
	w.Header().Set("WWW-Authenticate", `Basic realm="sink"`)
	http.Error(w, "auth", http.StatusUnauthorized)
}

func (s *credentialSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.auths)
}

// pluginCredServer is overrideBindingServer with the managed secret sealed,
// plugin sources and bot bindings in memory, and the server's own fetcher.
func pluginCredServer(t *testing.T) *Server {
	t.Helper()
	srv := overrideBindingServer(t)
	ctx := store.WithTenant(t.Context(), "team-a")
	gs, err := srv.genericSecrets.Get(ctx, overrideManagedID)
	if err != nil {
		t.Fatal(err)
	}
	if gs.SealedSecret, err = secrets.SealGenericSecret(srv.sealer, gs.ID, []byte(pluginCredManagedValue)); err != nil {
		t.Fatal(err)
	}
	if err := srv.genericSecrets.Update(ctx, gs); err != nil {
		t.Fatal(err)
	}
	srv.pluginSources = pluginsource.NewMemoryStore()
	srv.botBindings = secrets.NewMemoryBotSecretBindingStore()
	srv.pluginSourceFetcher = srv.installPluginSourceCredential(&pluginsource.Fetcher{CacheDir: t.TempDir(), AllowFileTransport: true})
	return srv
}

// A connection's managed secret, named by a plugin source whose git_url is
// another origin, is refused at the door: nothing is cloned, nothing stored.
func TestPluginSource_CreateRefusesAManagedSecretForAnotherOrigin(t *testing.T) {
	srv := pluginCredServer(t)
	sink := &credentialSink{}
	other := httptest.NewServer(sink)
	defer other.Close()

	body := `{"name":"p","git_url":"` + other.URL + `/x.git","ref":"v1.0.0","secret_id":"` + overrideManagedID + `","enabled":true}`
	rec := httptest.NewRecorder()
	srv.handleCreatePluginSource(rec, webhookAdminReq(t, http.MethodPost, "/api/teams/team-a/plugin-sources", "", body))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "managed-secret") || strings.Contains(rec.Body.String(), pluginCredManagedValue) {
		t.Fatalf("the refusal %s does not name the managed binding (or leaks the value)", rec.Body.String())
	}
	if n := sink.count(); n != 0 {
		t.Fatalf("the other origin received %d credentialed request(s)", n)
	}
	if list, _ := srv.pluginSources.ListByTenant(store.WithTenant(t.Context(), "team-a"), "team-a"); len(list) != 0 {
		t.Fatalf("the refused create stored %d source(s)", len(list))
	}
}

// The same secret on a context binding of a bot, git_url another origin:
// refused at the door.
func TestBotBinding_ContextCreateRefusesAManagedSecretForAnotherOrigin(t *testing.T) {
	srv := pluginCredServer(t)
	body := `{"kind":"context","secret_name_for_workflow":"ctx","context":{"git_url":"https://attacker.example/y.git","ref":"v1.0.0","path":"a.md","secret_id":"` + overrideManagedID + `"}}`
	r := webhookAdminReq(t, http.MethodPost, "/api/teams/team-a/bots/feature-dev/bindings", "", body)
	r.SetPathValue("bot_id", "feature-dev")
	rec := httptest.NewRecorder()
	srv.handleCreateBotBinding(rec, r)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "context.secret_id") {
		t.Fatalf("code = %d, want 400 naming context.secret_id; body=%s", rec.Code, rec.Body.String())
	}
	if list, _ := srv.botBindings.ListByTenantBot(store.WithTenant(t.Context(), "team-a"), "team-a", "feature-dev"); len(list) != 0 {
		t.Fatalf("the refused create stored %d binding(s)", len(list))
	}
}

// A source stored before the write-time judgment (or past it) is judged
// again at the fetch: the server's fetcher refuses to hand the managed
// secret to git for another origin, and the origin receives no credential.
func TestPluginSource_FetchRefusesAManagedSecretForAnotherOrigin(t *testing.T) {
	// The other origin is on loopback: the operator's hatch admits the host,
	// so the credential binding is the guard this scenario reaches.
	t.Setenv(pluginsource.AllowPrivateHostsEnv, "1")
	srv := pluginCredServer(t)
	sink := &credentialSink{}
	other := httptest.NewServer(sink)
	defer other.Close()

	_, err := srv.pluginSourceFetcher.Fetch(t.Context(), pluginsource.PluginSource{
		TenantID: "team-a", Name: "stored", GitURL: other.URL + "/x.git", Ref: "v1.0.0", SecretID: overrideManagedID,
	})
	if !errors.Is(err, errPluginSourceSecretRefused) {
		t.Fatalf("fetch err = %v, want errPluginSourceSecretRefused", err)
	}
	if n := sink.count(); n != 0 {
		t.Fatalf("the other origin received %d credentialed request(s)", n)
	}
}

// A member's personal secret is never a plugin source's read credential,
// whatever its origin.
func TestPluginSource_CreateRefusesAPersonalSecret(t *testing.T) {
	srv := pluginCredServer(t)
	body := `{"name":"p","git_url":"https://gitlab.com/o/p.git","ref":"v1.0.0","secret_id":"sec-alice","enabled":true}`
	rec := httptest.NewRecorder()
	srv.handleCreatePluginSource(rec, webhookAdminReq(t, http.MethodPost, "/api/teams/team-a/plugin-sources", "", body))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "not a team-scoped secret") {
		t.Fatalf("code = %d, want 400 naming the scope; body=%s", rec.Code, rec.Body.String())
	}
}

// The judgment's verdicts: a managed secret reaches its connection's
// origin only; a hand-entered team secret reaches the SaaS origin of a
// forge and nothing else.
func TestBindPluginSourceSecret_Verdicts(t *testing.T) {
	srv := pluginCredServer(t)
	for _, tc := range []struct {
		name, secretID, gitURL string
		ok                     bool
	}{
		{"managed on its connection's origin", overrideManagedID, overrideRealBase + "/group/plugin.git", true},
		{"managed on another forge's origin", overrideManagedID, "https://gitlab.com/group/plugin.git", false},
		{"hand-entered on a SaaS forge", "sec-org", "https://github.com/o/plugin.git", true},
		{"hand-entered on an unlisted host", "sec-org", "https://git.unlisted.example/o/plugin.git", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := srv.bindPluginSourceSecret(t.Context(), "team-a", tc.secretID, tc.gitURL, false)
			if tc.ok && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !tc.ok && !errors.Is(err, errPluginSourceSecretRefused) {
				t.Fatalf("err = %v, want errPluginSourceSecretRefused", err)
			}
		})
	}
}
