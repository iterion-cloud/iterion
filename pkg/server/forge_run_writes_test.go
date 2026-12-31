package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The run-write witnesses (step 10, slice S2b). Each drives the real handler
// behind the production route and auth exemption, the real grant registry,
// the real GitHub App mint and the real provider clients, against a fake
// forge as strict as the API it stands for: a GitHub token minted without the
// endpoint's write, or for another repository, is refused.

// writesIssue is one issue the fake forge holds.
type writesIssue struct {
	Number int
	Title  string
	Body   string
	Labels []string
	// Author is the login that opened the issue.
	Author string
}

// writesForge is that forge: GitHub (/api/v3), GitLab (/api/v4) and
// Forgejo (/api/v1) on one origin, and elsewhere, another origin that
// records whatever reaches it.
type writesForge struct {
	srv, elsewhere *httptest.Server

	mu     sync.Mutex
	tokens map[string]mintedTokenRecord
	mints  []mintedTokenRecord
	// requests are every request but the mint; writes the mutating ones,
	// with their body.
	requests, writes, leaked []string
	redirect                 bool
	// issues are the repository's open issues, labelled.
	issues []writesIssue
	// pulls are the open pull requests by head branch.
	pulls map[string]int
	// nextNumber numbers what the forge creates.
	nextNumber int
}

func newWritesForge(t *testing.T) *writesForge {
	t.Helper()
	f := &writesForge{tokens: map[string]mintedTokenRecord{}, pulls: map[string]int{}, nextNumber: 100}
	reply := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	// gate answers the checks a GitHub repository endpoint makes: a token it
	// minted, reaching the repository, holding each perm at its level
	// ("issues:write"); false means it answered.
	gate := func(w http.ResponseWriter, r *http.Request, perms ...string) bool {
		f.mu.Lock()
		rec, ok := f.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		f.mu.Unlock()
		if !ok {
			reply(w, http.StatusUnauthorized, map[string]any{"message": "Bad credentials"})
			return false
		}
		if repo := r.PathValue("repo"); repo != "" && !slices.Contains(rec.Repositories, repo) {
			reply(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
			return false
		}
		for _, p := range perms {
			name, level, _ := strings.Cut(p, ":")
			if permRankTest(rec.Permissions[name]) < permRankTest(level) {
				reply(w, http.StatusForbidden, map[string]any{"message": "Resource not accessible by integration"})
				return false
			}
		}
		return true
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v3/app/installations/{id}/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Permissions  map[string]string `json:"permissions"`
			Repositories []string          `json:"repositories"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		rec := mintedTokenRecord{Permissions: body.Permissions, Repositories: body.Repositories}
		f.mu.Lock()
		f.mints = append(f.mints, rec)
		tok := fmt.Sprintf("ghs_write_%d", len(f.mints))
		f.tokens[tok] = rec
		f.mu.Unlock()
		reply(w, http.StatusCreated, map[string]any{"token": tok, "expires_at": "2099-01-01T00:00:00Z", "permissions": rec.Permissions})
	})
	// route records the request (and its body, for a write) and, in
	// redirect mode, sends it to elsewhere instead.
	route := func(pattern string, h func(w http.ResponseWriter, r *http.Request, body map[string]any)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			f.mu.Lock()
			f.requests = append(f.requests, r.Method+" "+r.URL.Path)
			if r.Method != http.MethodGet {
				f.writes = append(f.writes, r.Method+" "+r.URL.Path+" "+string(raw))
			}
			redirect := f.redirect
			f.mu.Unlock()
			if redirect {
				http.Redirect(w, r, f.elsewhere.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
				return
			}
			h(w, r, body)
		})
	}
	comment := func(w http.ResponseWriter, body map[string]any) {
		reply(w, http.StatusCreated, map[string]any{"id": 900, "html_url": "https://github.example/c/900", "body": body["body"], "user": map[string]any{"login": "iterion-forge-x[bot]"}})
	}
	route("POST /api/v3/repos/{owner}/{repo}/issues/{n}/comments", func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		// GitHub gates the shared path on the resource: #7 is the pull
		// request, every other number an issue.
		perm := "issues:write"
		if r.PathValue("n") == "7" {
			perm = "pull_requests:write"
		}
		if gate(w, r, perm) {
			comment(w, body)
		}
	})
	route("POST /api/v3/repos/{owner}/{repo}/pulls/{n}/comments/{id}/replies", func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		if gate(w, r, "pull_requests:write") {
			comment(w, body)
		}
	})
	route("GET /api/v3/repos/{owner}/{repo}/issues", func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if !gate(w, r, "issues:read") {
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		label := r.URL.Query().Get("labels")
		f.mu.Lock()
		var all []map[string]any
		for _, is := range f.issues {
			if slices.Contains(is.Labels, label) {
				all = append(all, map[string]any{"number": is.Number, "title": is.Title, "body": is.Body, "state": "open", "user": map[string]any{"login": is.Author}})
			}
		}
		f.mu.Unlock()
		out := []map[string]any{}
		for i := (page - 1) * per; i < min(page*per, len(all)); i++ {
			out = append(out, all[i])
		}
		reply(w, http.StatusOK, out)
	})
	route("PATCH /api/v3/repos/{owner}/{repo}/issues/{n}", func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		if gate(w, r, "issues:write") {
			n, _ := strconv.Atoi(r.PathValue("n"))
			reply(w, http.StatusOK, map[string]any{"number": n, "title": body["title"], "body": body["body"], "state": "open", "html_url": fmt.Sprintf("https://github.example/i/%d", n)})
		}
	})
	route("POST /api/v3/repos/{owner}/{repo}/issues", func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		if gate(w, r, "issues:write") {
			f.mu.Lock()
			f.nextNumber++
			n := f.nextNumber
			f.mu.Unlock()
			reply(w, http.StatusCreated, map[string]any{"number": n, "title": body["title"], "body": body["body"], "state": "open", "html_url": fmt.Sprintf("https://github.example/i/%d", n)})
		}
	})
	route("GET /api/v3/repos/{owner}/{repo}", func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if gate(w, r, "metadata:read") {
			reply(w, http.StatusOK, map[string]any{"full_name": "acme/" + r.PathValue("repo"), "default_branch": "main"})
		}
	})
	pull := func(n int, head, base string) map[string]any {
		return map[string]any{"number": n, "state": "open", "html_url": fmt.Sprintf("https://github.example/acme/widgets/pull/%d", n),
			"head": map[string]any{"ref": head, "sha": readsSHA, "repo": map[string]any{"full_name": "acme/widgets"}},
			"base": map[string]any{"ref": base, "repo": map[string]any{"full_name": "acme/widgets"}}}
	}
	route("GET /api/v3/repos/{owner}/{repo}/pulls", func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if !gate(w, r, "pull_requests:read") {
			return
		}
		_, head, _ := strings.Cut(r.URL.Query().Get("head"), ":")
		f.mu.Lock()
		n, ok := f.pulls[head]
		f.mu.Unlock()
		out := []map[string]any{}
		if ok {
			out = append(out, pull(n, head, r.URL.Query().Get("base")))
		}
		reply(w, http.StatusOK, out)
	})
	route("POST /api/v3/repos/{owner}/{repo}/pulls", func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		if !gate(w, r, "pull_requests:write") {
			return
		}
		head, _ := body["head"].(string)
		base, _ := body["base"].(string)
		f.mu.Lock()
		f.nextNumber++
		n := f.nextNumber
		f.pulls[head] = n
		f.mu.Unlock()
		reply(w, http.StatusCreated, pull(n, head, base))
	})
	// GitLab and Forgejo, written with the connection's own token.
	route("POST /api/v4/projects/{id}/merge_requests/{iid}/discussions/{did}/notes", func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		reply(w, http.StatusCreated, map[string]any{"id": 31, "body": body["body"], "author": map[string]any{"username": "iterion"}})
	})
	route("POST /api/v4/projects/{id}/merge_requests/{iid}/notes", func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		reply(w, http.StatusCreated, map[string]any{"id": 32, "body": body["body"], "author": map[string]any{"username": "iterion"}})
	})
	route("POST /api/v1/repos/{owner}/{repo}/issues/{n}/comments", func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		reply(w, http.StatusCreated, map[string]any{"id": 33, "body": body["body"]})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		reply(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	f.elsewhere = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.leaked = append(f.leaked, r.Method+" "+r.URL.Path+" auth="+r.Header.Get("Authorization"))
		f.mu.Unlock()
		reply(w, http.StatusCreated, map[string]any{"id": 1, "number": 1})
	}))
	t.Cleanup(f.elsewhere.Close)
	return f
}

func (f *writesForge) snapshot() (mints []mintedTokenRecord, requests, writes, leaked []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.mints), slices.Clone(f.requests), slices.Clone(f.writes), slices.Clone(f.leaked)
}

func (f *writesForge) set(fn func(f *writesForge)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// writesWorld is a cloud-shaped server built through New: team1's GitHub App
// connection conn1, its GitLab (conn-gl) and Forgejo (conn-fj) token
// connections, on the fake forge, with a run store and a public URL.
type writesWorld struct {
	s    *Server
	f    *writesForge
	runs store.RunStore
}

func newWritesWorld(t *testing.T) *writesWorld {
	t.Helper()
	f := newWritesForge(t)
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	conns := connection.NewMemoryForgeStore()
	s := New(Config{ForgeConnections: conns, Store: rs, PublicURL: "https://iterion.example"}, iterlog.New(iterlog.LevelError, nil))
	t.Cleanup(s.hub.Stop)
	if s.outboundStrict() {
		t.Fatal("the test server is in strict outbound mode: the loopback fake forge is unreachable")
	}
	s.forgeGitHubApp = ForgeGitHubAppConfig{AppID: 42, PrivateKey: testAppKeyPEM(t), AppSlug: "iterion-forge-x"}
	s.forgeIntegrations = forge.NewMemoryRepoIntegrationStore()
	sealer, err := secrets.NewAESGCMSealer([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	s.sealer = sealer
	now := time.Now().UTC()
	for _, c := range []forge.Connection{
		{ID: "conn1", Provider: forge.ProviderGitHub, Kind: forge.KindGitHubApp, InstallationID: 42, InstallationAccount: "acme",
			AccountLogin: "iterion-forge-x[bot]", AppSlug: "iterion-forge-x"},
		{ID: "conn-gl", Provider: forge.ProviderGitLab, Kind: forge.KindPAT},
		{ID: "conn-fj", Provider: forge.ProviderForgejo, Kind: forge.KindPAT},
	} {
		c.TenantID, c.Status, c.ForgeBaseURL, c.Purpose, c.CreatedAt = "team1", forge.StatusActive, f.srv.URL, forge.PurposeRuntime, now
		if c.Kind == forge.KindPAT {
			sealed, err := connection.SealForgePAT(s.sealer, c.ID, "pat-"+c.ID)
			if err != nil {
				t.Fatal(err)
			}
			c.SealedPayload = sealed
		}
		if err := conns.Create(context.Background(), c); err != nil {
			t.Fatal(err)
		}
	}
	return &writesWorld{s: s, f: f, runs: rs}
}

// grant registers g under a fresh token bound to run runID (unless g names
// its runs) and records run runID holding it, trusted, of g's tenant, with
// the branches push allowance a writing run is launched with.
func (w *writesWorld) grant(t *testing.T, runID string, g ForgePublishGrant) string {
	t.Helper()
	if g.TeamID == "" {
		g.TeamID = "team1"
	}
	if g.ConnectionID == "" {
		g.ConnectionID = "conn1"
	}
	if g.Repo == "" {
		g.Repo = "acme/widgets"
	}
	if g.Bot == "" {
		g.Bot = "security-posture"
	}
	if g.RunIDs == nil {
		g.RunIDs = []string{runID}
	}
	token := "grant-" + runID
	if err := w.s.forgePublishTokens.Register(token, g); err != nil {
		t.Fatal(err)
	}
	w.runWithPush(t, runID, token, store.RunTrustDefault, &store.RunGitPush{Mode: string(secrets.GitPushBranches), DefaultBranch: "main"})
	return token
}

// run records run runID holding token, with trust and no push allowance.
func (w *writesWorld) run(t *testing.T, runID, token string, trust store.RunTrust) *store.Run {
	t.Helper()
	return w.runWithPush(t, runID, token, trust, nil)
}

// runWithPush records run runID holding token, with trust and the sealed
// push allowance gp (write-once in the store: set on the first save).
func (w *writesWorld) runWithPush(t *testing.T, runID, token string, trust store.RunTrust, gp *store.RunGitPush) *store.Run {
	t.Helper()
	run, err := w.runs.CreateRun(context.Background(), runID, "writer", map[string]any{forgePublishVarToken: token})
	if err != nil {
		t.Fatal(err)
	}
	run.Trust = trust
	run.GitPush = gp
	if err := w.runs.SaveRun(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	return run
}

func (w *writesWorld) post(t *testing.T, path, token string, body any) (int, map[string]any, string) {
	t.Helper()
	raw, _ := json.Marshal(body)
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(raw)))
	if token != "" {
		r.Header.Set("X-Iterion-Run", token)
	}
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	w.s.Handler().ServeHTTP(rec, r)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out, rec.Body.String()
}

func (w *writesWorld) assertForgeUntouched(t *testing.T) {
	t.Helper()
	if mints, requests, _, leaked := w.f.snapshot(); len(mints) != 0 || len(requests) != 0 || len(leaked) != 0 {
		t.Fatalf("the forge was called (mints %v, requests %v, elsewhere %v); the refusal must come before any forge call", mints, requests, leaked)
	}
}

// writeCall is one call of a run-write surface, for the table tests. A
// pull-request lane's grant on acme/widgets#7 carries capability.
type writeCall struct {
	name, path, capability string
	repoLane               bool
	body                   func() map[string]any
}

var writeCalls = []writeCall{
	{"issue-comment", forgeIssueCommentPath, publishCapIssueComment, false, func() map[string]any {
		return map[string]any{"repo": "acme/widgets", "number": 7, "body": "hello"}
	}},
	{"pr-thread-reply", forgePRThreadReplyPath, publishCapPRThreadReply, false, func() map[string]any {
		return map[string]any{"repo": "acme/widgets", "number": 7, "discussion_id": "100", "body": "answer"}
	}},
	{"issue-upsert", forgeIssueUpsertPath, publishCapIssueUpsert, true, func() map[string]any {
		return map[string]any{"repo": "acme/widgets", "key": "posture", "title": "Security posture", "body": "all good", "labels": []string{"yellow-card"}}
	}},
	{"pull-open", forgePullOpenPath, publishCapPullOpen, true, func() map[string]any {
		return map[string]any{"repo": "acme/widgets", "head": "feat/x", "title": "Add x"}
	}},
}

// grantFor is the grant a call's lane mints carrying caps.
func (c writeCall) grantFor(caps ...string) ForgePublishGrant {
	if c.repoLane {
		return ForgePublishGrant{Capabilities: caps, NoPullRequest: true}
	}
	return ForgePublishGrant{Capabilities: caps, PullNumber: 7}
}

// ---------------------------------------------------------------------------
// The vocabulary and the mint.

// Every run write is a MUTATION: mutatingCapability answers true, and the
// operator's kill switch strips them and their endpoints.
//
// Mutation witnessed: publishCapIssueComment added to readCapabilities → red.
func TestRunWrites_TheWriteCapabilitiesAreMutationsTheKillSwitchStrips(t *testing.T) {
	for _, c := range runWriteCapabilities {
		if !mutatingCapability(c) {
			t.Fatalf("%s is counted a read: the kill switch would keep a write", c)
		}
	}
	w := newWritesWorld(t)
	vars, minted, err := w.s.registerRunGrant(context.Background(), ForgePublishGrant{
		TeamID: "team1", ConnectionID: "conn1", Repo: "acme/widgets", NoPullRequest: true,
		Capabilities: []string{publishCapIssueComment, publishCapIssueUpsert, publishCapIssuesRead, publishCapPullOpen},
	}, "github.example", forge.ProviderGitHub, map[string]string{publishMutationKillSwitchVar: "false"}, "https://iterion.example")
	if err != nil || minted == "" {
		t.Fatalf("registerRunGrant = (%q, %v)", minted, err)
	}
	g, _ := w.s.forgePublishTokens.lookup(string(minted))
	if !slices.Equal(g.Capabilities, []string{publishCapIssuesRead}) {
		t.Fatalf("a disarmed repository's grant carries %v, want the read alone", g.Capabilities)
	}
	for _, name := range []string{forgePublishVarIssueComment, forgePublishVarIssueUpsert, forgePublishVarPullOpen, forgePublishVarPRThreadReply} {
		if vars[name] != "" {
			t.Fatalf("var %s = %q on a disarmed grant", name, vars[name])
		}
	}
	_, minted, _ = w.s.registerRunGrant(context.Background(), ForgePublishGrant{TeamID: "team1", ConnectionID: "conn1", Repo: "acme/widgets", PullNumber: 7,
		Capabilities: []string{publishCapIssueComment, publishCapPRThreadReply}}, "github.example", forge.ProviderGitHub, map[string]string{}, "https://iterion.example")
	if g, _ := w.s.forgePublishTokens.lookup(string(minted)); len(g.Capabilities) != 2 {
		t.Fatalf("an armed repository's grant carries %v, want both writes", g.Capabilities)
	}
}

// The manifest maps onto the writes: issues at write → issue_comment on every
// lane and issue_upsert off the pull-request lane; pull_requests at write →
// pr_thread_reply on the pull-request lane, and with repository at write
// pull_open off it. The catalogue's writers get what their writes need.
//
// Mutation witnessed: writeCapabilitiesOf minting pull_open without the
// repository scope → red.
func TestRunWrites_TheManifestMapsOntoTheWrites(t *testing.T) {
	m := func(scopes map[string]string) *bundle.Manifest {
		return &bundle.Manifest{Forge: &bundle.ForgeRequirements{TokenScopes: scopes}}
	}
	for _, tc := range []struct {
		name   string
		scopes map[string]string
		pull   bool
		want   []string
	}{
		{"issues write, pull lane", map[string]string{"issues": "write"}, true, []string{publishCapIssueComment}},
		{"issues write, repo lane", map[string]string{"issues": "write"}, false, []string{publishCapIssueComment, publishCapIssueUpsert}},
		{"issues read", map[string]string{"issues": "read"}, false, nil},
		{"pull_requests write, pull lane", map[string]string{"pull_requests": "write", "repository": "write"}, true, []string{publishCapPRThreadReply}},
		{"pull_requests and repository write, repo lane", map[string]string{"pull_requests": "write", "repository": "write"}, false, []string{publishCapPullOpen}},
		{"pull_requests write, repository read, repo lane", map[string]string{"pull_requests": "write", "repository": "read"}, false, nil},
	} {
		if got := writeCapabilitiesOf(m(tc.scopes), tc.pull); !slices.Equal(got, tc.want) {
			t.Fatalf("%s: writeCapabilitiesOf = %v, want %v", tc.name, got, tc.want)
		}
	}
	if got := writeCapabilitiesOf(nil, true); got != nil {
		t.Fatalf("a nil manifest mints %v", got)
	}
	dw := newDispatchWorld(t)
	for bot, want := range map[string]string{
		"revi-converse":    publishCapPRThreadReply,
		"dep-update-guard": publishCapPRThreadReply,
	} {
		if caps := dw.s.pullRequestGrantCapabilitiesFor(context.Background(), "team1", bot); !slices.Contains(caps, want) {
			t.Fatalf("the catalogue's %s mints %v on a pull-request lane, want %s among them", bot, caps, want)
		}
	}
	host := hostOfURL(dw.f.srv.URL)
	for bot, want := range map[string][]string{
		"feature-dev":      {publishCapIssueComment, publishCapIssueUpsert, publishCapPullOpen},
		"security-posture": {publishCapIssueComment, publishCapIssueUpsert},
	} {
		_, minted, err := dw.s.injectRepoGrant(context.Background(), "team1", "", bot, host, "acme/widgets", map[string]string{}, nil, store.RunTrustDefault)
		if err != nil || minted == "" {
			t.Fatalf("%s repo grant = (%q, %v)", bot, minted, err)
		}
		g, _ := dw.s.forgePublishTokens.lookup(string(minted))
		for _, c := range want {
			if !slices.Contains(g.Capabilities, c) {
				t.Fatalf("the catalogue's %s mints %v on the repo lane, want %v among them", bot, g.Capabilities, want)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// The refusals, each before any forge call.

// A grant without the surface's capability is refused, on every surface.
//
// Mutation witnessed: the capability check removed from
// authorizeScheduleGrantCall → red on every surface.
func TestRunWrites_AMissingCapabilityIsRefused(t *testing.T) {
	for _, c := range writeCalls {
		t.Run(c.name, func(t *testing.T) {
			w := newWritesWorld(t)
			others := slices.DeleteFunc(slices.Clone(runWriteCapabilities), func(x string) bool { return x == c.capability })
			tok := w.grant(t, "run-1", c.grantFor(append(others, publishCapIssuesRead)...))
			code, out, raw := w.post(t, c.path, tok, c.body())
			if code != http.StatusForbidden || codeOf(out) != runWriteRefusedNoCapability {
				t.Fatalf("%s without %s = %d %s, want 403 %s", c.name, c.capability, code, raw, runWriteRefusedNoCapability)
			}
			w.assertForgeUntouched(t)
		})
	}
}

// A grant writes on its own repository only.
//
// Mutation witnessed: the repo check removed from authorizeScheduleGrantCall
// → red on every surface.
func TestRunWrites_AnotherRepositoryIsRefused(t *testing.T) {
	for _, c := range writeCalls {
		t.Run(c.name, func(t *testing.T) {
			w := newWritesWorld(t)
			tok := w.grant(t, "run-1", c.grantFor(c.capability))
			body := c.body()
			body["repo"] = "acme/gadgets"
			code, out, raw := w.post(t, c.path, tok, body)
			if code != http.StatusForbidden || codeOf(out) != runWriteRefusedRepo {
				t.Fatalf("%s on another repository = %d %s, want 403 %s", c.name, code, raw, runWriteRefusedRepo)
			}
			w.assertForgeUntouched(t)
		})
	}
}

// The thread reply is confined to the grant's pull request: another number is
// refused, and so is a grant a pre-binding record left at zero.
//
// Mutation witnessed: the PullNumber comparison removed from
// authorizeBoundCall → red.
func TestRunWrites_TheThreadReplyIsBoundToTheGrantsPullRequest(t *testing.T) {
	for _, pull := range []int{8, 0} {
		t.Run(fmt.Sprintf("grant-on-%d", pull), func(t *testing.T) {
			w := newWritesWorld(t)
			tok := w.grant(t, "run-1", ForgePublishGrant{Capabilities: []string{publishCapPRThreadReply}, PullNumber: pull})
			code, out, raw := w.post(t, forgePRThreadReplyPath, tok, writeCalls[1].body())
			if code != http.StatusForbidden || codeOf(out) != runWriteRefusedPull {
				t.Fatalf("a reply on #7 with a grant on #%d = %d %s, want 403 %s", pull, code, raw, runWriteRefusedPull)
			}
			w.assertForgeUntouched(t)
		})
	}
}

// On a pull-request lane the comment goes on the grant's pull request only;
// on a repo lane it goes on any issue of the repository.
//
// Mutation witnessed: the pull-request binding removed from
// handleForgeIssueComment → red.
func TestRunWrites_APullRequestGrantCommentsOnItsPullRequestOnly(t *testing.T) {
	w := newWritesWorld(t)
	tok := w.grant(t, "run-1", ForgePublishGrant{Capabilities: []string{publishCapIssueComment}, PullNumber: 7})
	code, out, raw := w.post(t, forgeIssueCommentPath, tok, map[string]any{"repo": "acme/widgets", "number": 3, "body": "elsewhere"})
	if code != http.StatusForbidden || codeOf(out) != runWriteRefusedPull {
		t.Fatalf("a comment on #3 with a grant on #7 = %d %s, want 403 %s", code, raw, runWriteRefusedPull)
	}
	w.assertForgeUntouched(t)
	repo := w.grant(t, "run-2", ForgePublishGrant{Capabilities: []string{publishCapIssueComment}, NoPullRequest: true})
	if code, _, raw := w.post(t, forgeIssueCommentPath, repo, map[string]any{"repo": "acme/widgets", "number": 3, "body": "Opened: #101"}); code != http.StatusOK {
		t.Fatalf("a repo lane's comment on issue #3 = %d %s, want 200", code, raw)
	}
}

// An expired grant answers 401, on every surface.
//
// Mutation witnessed: the expiry check removed from the registry's lookup →
// red on every surface.
func TestRunWrites_AnExpiredGrantIs401(t *testing.T) {
	for _, c := range writeCalls {
		t.Run(c.name, func(t *testing.T) {
			w := newWritesWorld(t)
			reg, ok := w.s.forgePublishTokens.(*ForgePublishTokenRegistry)
			if !ok {
				t.Fatalf("the server's grant store is %T, not the in-memory registry", w.s.forgePublishTokens)
			}
			var clock atomic.Int64
			clock.Store(time.Now().UnixNano())
			reg.now = func() time.Time { return time.Unix(0, clock.Load()) }
			tok := w.grant(t, "run-1", c.grantFor(c.capability))
			clock.Add(int64(forgePublishDefaultTTL + time.Hour))
			code, out, raw := w.post(t, c.path, tok, c.body())
			if code != http.StatusUnauthorized || codeOf(out) != runWriteRefusedUnknownGrant {
				t.Fatalf("%s with an expired grant = %d %s, want 401 %s", c.name, code, raw, runWriteRefusedUnknownGrant)
			}
			w.assertForgeUntouched(t)
		})
	}
}

// An untrusted run never writes through a grant, whatever the grant carries.
//
// Mutation witnessed: the runOwnsGrant check removed from
// authorizeScheduleGrantCall → red on every surface.
func TestRunWrites_AnUntrustedRunIsRefused(t *testing.T) {
	for _, c := range writeCalls {
		t.Run(c.name, func(t *testing.T) {
			w := newWritesWorld(t)
			g := c.grantFor(c.capability)
			g.TeamID, g.ConnectionID, g.Repo, g.Bot, g.RunIDs = "team1", "conn1", "acme/widgets", "security-posture", []string{"run-u"}
			if err := w.s.forgePublishTokens.Register("grant-u", g); err != nil {
				t.Fatal(err)
			}
			w.run(t, "run-u", "grant-u", store.RunTrustFork)
			code, out, raw := w.post(t, c.path, "grant-u", c.body())
			if code != http.StatusForbidden || codeOf(out) != grantUntrustedRunReason {
				t.Fatalf("%s by an untrusted run = %d %s, want 403 %s", c.name, code, raw, grantUntrustedRunReason)
			}
			w.assertForgeUntouched(t)
		})
	}
}

// ---------------------------------------------------------------------------
// The write itself.

// Every write leaves through the credential's egress client: a forge that
// redirects the write to another origin sends it nowhere.
//
// Mutation witnessed: runGrantClientFor building its client on the plain
// forge client (s.forgeHTTPClient()) instead of forgeEgressClient(cred) → red
// on every surface (elsewhere receives the write).
func TestRunWrites_AWriteGoesThroughTheEgressClient(t *testing.T) {
	for _, c := range writeCalls {
		t.Run(c.name, func(t *testing.T) {
			w := newWritesWorld(t)
			tok := w.grant(t, "run-1", c.grantFor(c.capability))
			w.f.set(func(f *writesForge) { f.redirect = true })
			code, _, raw := w.post(t, c.path, tok, c.body())
			if _, _, _, leaked := w.f.snapshot(); len(leaked) != 0 {
				t.Fatalf("%s: another origin received %v — a run write left the connection's origins", c.name, leaked)
			}
			if code == http.StatusOK {
				t.Fatalf("%s through a redirect off the forge = 200 %s, want a failure", c.name, raw)
			}
		})
	}
}

// Each write mints a token for the one call, narrowed to the grant's one
// repository and to the write its endpoint is gated on; a comment on a pull
// request is gated on pull_requests, on an issue on issues.
//
// Mutation witnessed: handleForgeIssueComment minting issueWritePermissions
// for a pull request → red (the forge refuses the comment, and the mint is
// not the narrow set).
func TestRunWrites_EachWriteMintsANarrowTokenForTheOneRepository(t *testing.T) {
	for _, tc := range []struct {
		name  string
		call  writeCall
		body  map[string]any
		perms map[string]string
	}{
		{"comment on the pull request", writeCalls[0], nil, map[string]string{"pull_requests": "write", "metadata": "read"}},
		{"comment on an issue", writeCall{"issue", forgeIssueCommentPath, publishCapIssueComment, true, writeCalls[0].body},
			map[string]any{"number": 3}, map[string]string{"issues": "write", "metadata": "read"}},
		{"thread reply", writeCalls[1], nil, map[string]string{"pull_requests": "write", "metadata": "read"}},
		{"issue upsert", writeCalls[2], nil, map[string]string{"issues": "write", "metadata": "read"}},
		{"pull open", writeCalls[3], nil, map[string]string{"pull_requests": "write", "metadata": "read"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWritesWorld(t)
			tok := w.grant(t, "run-1", tc.call.grantFor(tc.call.capability))
			body := tc.call.body()
			maps.Copy(body, tc.body)
			if code, _, raw := w.post(t, tc.call.path, tok, body); code != http.StatusOK {
				t.Fatalf("%s = %d %s, want 200", tc.name, code, raw)
			}
			mints, _, _, _ := w.f.snapshot()
			if len(mints) != 1 || !slices.Equal(mints[0].Repositories, []string{"widgets"}) || !maps.Equal(mints[0].Permissions, tc.perms) {
				t.Fatalf("mints = %+v, want one, %v on [widgets]", mints, tc.perms)
			}
		})
	}
}

// pull_open opens from a branch the push allowance permits onto the default
// branch, answers the open pull request of that head rather than opening a
// second, and refuses the default branch and the engine's namespaces before
// anything is written.
//
// Mutations witnessed: the default-branch check removed from
// pullOpenHeadAllowed → red; the open pull request search skipped → red (a
// second pull request is opened).
func TestRunWrites_PullOpenOpensFromAnAllowedHeadOrAnswersTheOpenOne(t *testing.T) {
	w := newWritesWorld(t)
	tok := w.grant(t, "run-1", ForgePublishGrant{Capabilities: []string{publishCapPullOpen}, NoPullRequest: true})
	open := func(head string) (int, runPullOpenResponse, map[string]any, string) {
		code, out, raw := w.post(t, forgePullOpenPath, tok, map[string]any{"repo": "acme/widgets", "head": head, "title": "Add x", "body": "Closes #3"})
		var resp runPullOpenResponse
		_ = json.Unmarshal([]byte(raw), &resp)
		return code, resp, out, raw
	}
	for _, head := range []string{"main", "iterion/state/feed-watch", "iterion/run-abc", "refs/heads/x", "bad..name"} {
		before := len(func() []string { _, _, wr, _ := w.f.snapshot(); return wr }())
		code, _, out, raw := open(head)
		if code != http.StatusForbidden || codeOf(out) != runWriteRefusedHead {
			t.Fatalf("a pull request from %q = %d %s, want 403 %s", head, code, raw, runWriteRefusedHead)
		}
		if _, _, wr, _ := w.f.snapshot(); len(wr) != before {
			t.Fatalf("a refused head %q wrote %v", head, wr[before:])
		}
	}
	code, first, _, raw := open("feat/x")
	if code != http.StatusOK || !first.Created || first.Base != "main" || first.Head != "feat/x" || first.Number == 0 {
		t.Fatalf("the first open of feat/x = %d %s, want a created pull request onto main", code, raw)
	}
	code, second, _, raw := open("feat/x")
	if code != http.StatusOK || second.Created || second.Number != first.Number {
		t.Fatalf("the second open of feat/x = %d %s, want the open #%d answered, nothing created", code, raw, first.Number)
	}
	var creates int
	_, _, writes, _ := w.f.snapshot()
	for _, wr := range writes {
		if strings.HasPrefix(wr, "POST /api/v3/repos/acme/widgets/pulls ") {
			creates++
		}
	}
	if creates != 1 {
		t.Fatalf("the forge was asked to open %d pull requests (%v), want 1", creates, writes)
	}
}

// pull_open is refused, before any forge call, for a run whose sealed push
// allowance is not branches: the capability comes from the manifest, the
// allowance from the launch (slice c), and a run that may push no branch has
// no branch to open a pull request from.
//
// Mutation witnessed: the pullOpenPushAllowed call removed from
// handleForgePullOpen → red (the none run opens a pull request).
func TestRunWrites_PullOpenRequiresTheRunsBranchesPushAllowance(t *testing.T) {
	for _, tc := range []struct {
		name string
		gp   *store.RunGitPush
	}{
		{"no allowance", nil},
		{"none", &store.RunGitPush{Mode: string(secrets.GitPushNone)}},
		{"pr_head", &store.RunGitPush{Mode: string(secrets.GitPushPRHead), Ref: "refs/heads/feat/x"}},
		{"state_ref", &store.RunGitPush{Mode: string(secrets.GitPushStateRef), Ref: "refs/heads/iterion/state/feature-dev"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWritesWorld(t)
			tok := "grant-run-1"
			if err := w.s.forgePublishTokens.Register(tok, ForgePublishGrant{
				TeamID: "team1", ConnectionID: "conn1", Repo: "acme/widgets", Bot: "feature-dev", RunIDs: []string{"run-1"},
				Capabilities: []string{publishCapPullOpen}, NoPullRequest: true,
			}); err != nil {
				t.Fatal(err)
			}
			w.runWithPush(t, "run-1", tok, store.RunTrustDefault, tc.gp)
			code, out, raw := w.post(t, forgePullOpenPath, tok, map[string]any{"repo": "acme/widgets", "head": "feat/x", "title": "Add x"})
			if code != http.StatusForbidden || codeOf(out) != runWriteRefusedPushMode {
				t.Fatalf("a pull request from a run whose push allowance is %s = %d %s, want 403 %s", tc.name, code, raw, runWriteRefusedPushMode)
			}
			w.assertForgeUntouched(t)
		})
	}
}

// issue_upsert finds the bot's own issue by the marker the server wrote into
// it, on an issue the grant's own identity opened — never by a title or a
// label a human shares, nor by a marker an outsider copied —, updates the
// lowest one,
// creates one when none is found, refuses a text carrying a marker, and
// refuses a search it could not finish rather than duplicate the issue.
//
// Mutations witnessed: findOwnIssues matching by label alone (the marker test
// dropped) → red (the human's issue #5 is overwritten); the author test
// dropped → red (the outsider's #4 is overwritten); the search bound
// check removed (a partial search creates) → red.
func TestRunWrites_IssueUpsertFindsTheBotsOwnIssueByItsMarker(t *testing.T) {
	w := newWritesWorld(t)
	tok := w.grant(t, "run-1", ForgePublishGrant{Capabilities: []string{publishCapIssueUpsert}, NoPullRequest: true})
	marker := upsertMarker("security-posture", "posture")
	w.f.set(func(f *writesForge) {
		f.issues = []writesIssue{
			{Number: 5, Title: "Security posture", Body: "a human's issue", Labels: []string{"yellow-card"}, Author: "alice"},
			{Number: 4, Title: "Security posture", Body: "an outsider's copy\n\n" + marker, Labels: []string{"yellow-card"}, Author: "mallory"},
			{Number: 12, Title: "old", Body: "x\n\n" + marker, Labels: []string{"yellow-card"}, Author: "iterion-forge-x[bot]"},
			{Number: 9, Title: "older", Body: "y\n\n" + marker, Labels: []string{"yellow-card"}, Author: "iterion-forge-x[bot]"},
		}
	})
	upsert := func(body map[string]any) (int, runIssueUpsertResponse, map[string]any, string) {
		code, out, raw := w.post(t, forgeIssueUpsertPath, tok, body)
		var resp runIssueUpsertResponse
		_ = json.Unmarshal([]byte(raw), &resp)
		return code, resp, out, raw
	}
	code, resp, _, raw := upsert(writeCalls[2].body())
	if code != http.StatusOK || resp.Action != "updated" || resp.Number != 9 || !slices.Equal(resp.Duplicates, []int{12}) {
		t.Fatalf("upsert = %d %s, want #9 updated and #12 reported a duplicate", code, raw)
	}
	_, _, writes, _ := w.f.snapshot()
	if len(writes) != 1 || !strings.HasPrefix(writes[0], "PATCH /api/v3/repos/acme/widgets/issues/9 ") || !strings.Contains(writes[0], "iterion:issue-upsert bot=security-posture key=posture") {
		t.Fatalf("writes = %v, want one PATCH of #9 carrying the marker", writes)
	}
	code, resp, _, raw = upsert(map[string]any{"repo": "acme/widgets", "key": "other", "title": "Security posture", "body": "b", "labels": []string{"yellow-card"}})
	if code != http.StatusOK || resp.Action != "created" || resp.Number <= 100 {
		t.Fatalf("an upsert of a key with no issue = %d %s, want one created", code, raw)
	}
	if code, _, out, raw := upsert(map[string]any{"repo": "acme/widgets", "key": "posture", "title": "t", "body": "hijack " + upsertMarker("feed-watch", "x"), "labels": []string{"yellow-card"}}); code != http.StatusBadRequest || codeOf(out) != runWriteRefusedBadRequest {
		t.Fatalf("a body carrying a marker = %d %s, want 400", code, raw)
	}
	var many []writesIssue
	for i := 0; i < maxUpsertPages*upsertPerPage; i++ {
		many = append(many, writesIssue{Number: 1000 + i, Title: "noise", Body: "n", Labels: []string{"yellow-card"}})
	}
	w.f.set(func(f *writesForge) { f.issues = many })
	_, _, before, _ := w.f.snapshot()
	code, _, out, raw := upsert(writeCalls[2].body())
	if code != http.StatusBadGateway || codeOf(out) != runWriteIncomplete {
		t.Fatalf("an upsert over %d labelled issues = %d %s, want 502 %s", len(many), code, raw, runWriteIncomplete)
	}
	if _, _, after, _ := w.f.snapshot(); len(after) != len(before) {
		t.Fatalf("an incomplete search wrote %v", after[len(before):])
	}
}

// GitLab replies in the discussion or on the merge request, Forgejo on the
// conversation only: a Forgejo reply in a review thread answers a typed 501.
//
// Mutation witnessed: the Forgejo discussion refusal removed (the reply
// posted on the conversation) → red.
func TestRunWrites_EachProviderRepliesWhereItCan(t *testing.T) {
	w := newWritesWorld(t)
	gl := w.grant(t, "run-gl", ForgePublishGrant{ConnectionID: "conn-gl", PullNumber: 7, Capabilities: []string{publishCapPRThreadReply}})
	for _, disc := range []string{"abc123", ""} {
		code, _, raw := w.post(t, forgePRThreadReplyPath, gl, map[string]any{"repo": "acme/widgets", "number": 7, "discussion_id": disc, "body": "answer"})
		if code != http.StatusOK {
			t.Fatalf("GitLab reply (discussion %q) = %d %s", disc, code, raw)
		}
	}
	_, _, writes, _ := w.f.snapshot()
	if len(writes) != 2 || !strings.Contains(writes[0], "/merge_requests/7/discussions/abc123/notes") || !strings.Contains(writes[1], "/merge_requests/7/notes") {
		t.Fatalf("GitLab writes = %v, want the discussion note then the merge-request note", writes)
	}
	fj := w.grant(t, "run-fj", ForgePublishGrant{ConnectionID: "conn-fj", PullNumber: 7, Capabilities: []string{publishCapPRThreadReply}})
	code, out, raw := w.post(t, forgePRThreadReplyPath, fj, map[string]any{"repo": "acme/widgets", "number": 7, "discussion_id": "9", "body": "answer"})
	if code != http.StatusNotImplemented || codeOf(out) != runWriteUnsupported {
		t.Fatalf("Forgejo review-thread reply = %d %s, want 501 %s", code, raw, runWriteUnsupported)
	}
	if code, _, raw := w.post(t, forgePRThreadReplyPath, fj, map[string]any{"repo": "acme/widgets", "number": 7, "body": "answer"}); code != http.StatusOK {
		t.Fatalf("Forgejo conversation reply = %d %s", code, raw)
	}
}

// ---------------------------------------------------------------------------
// Q9: a write grant ends with its runs.

// A grant carrying a run write loses its writes the moment the last run
// holding it is over, and expires forgeWriteGrantPostRunGrace later; while a
// second run holding it is still alive, it keeps them.
//
// Mutation witnessed: retireRunWrites answering false at once (the ordinary
// post-run grace applies) → red.
func TestRunWrites_AWriteGrantExpiresAtItsRunsEndPlusAShortGrace(t *testing.T) {
	w := newWritesWorld(t)
	reg := w.s.forgePublishTokens.(*ForgePublishTokenRegistry)
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	reg.now = func() time.Time { return time.Unix(0, clock.Load()) }
	tok := w.grant(t, "run-1", ForgePublishGrant{Capabilities: []string{publishCapIssueComment, publishCapIssuesRead}, NoPullRequest: true,
		RunIDs: []string{"run-1", "run-2"}})
	finish := func(id string) {
		r, err := w.runs.LoadRun(context.Background(), id)
		if err != nil {
			r = w.run(t, id, tok, store.RunTrustDefault)
		}
		r.Status = store.RunStatusFinished
		if err := w.runs.SaveRun(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	w.run(t, "run-2", tok, store.RunTrustDefault)
	finish("run-1")
	if err := w.s.expireForgePublishGrantForRun(context.Background(), "run-1"); err != nil {
		t.Fatal(err)
	}
	if g, ok := w.s.forgePublishTokens.lookup(tok); !ok || !slices.Contains(g.Capabilities, publishCapIssueComment) {
		t.Fatalf("the grant after run-1's end, run-2 still running = %+v (live %v), want its writes kept", g, ok)
	}
	finish("run-2")
	if err := w.s.expireForgePublishGrantForRun(context.Background(), "run-2"); err != nil {
		t.Fatal(err)
	}
	g, ok := w.s.forgePublishTokens.lookup(tok)
	if !ok || !slices.Equal(g.Capabilities, []string{publishCapIssuesRead}) {
		t.Fatalf("the grant once both runs are over = %+v (live %v), want the read alone", g, ok)
	}
	clock.Add(int64(forgeWriteGrantPostRunGrace - time.Second))
	if _, ok := w.s.forgePublishTokens.lookup(tok); !ok {
		t.Fatal("the grant expired before its write grace")
	}
	clock.Add(int64(2 * time.Second))
	if _, ok := w.s.forgePublishTokens.lookup(tok); ok {
		t.Fatalf("the grant outlives its runs by more than %s", forgeWriteGrantPostRunGrace)
	}
}

// ---------------------------------------------------------------------------
// The grant is bound to its runs (every grant surface).

// prLaneSurfaces are the pull-request surfaces presented a grant on
// acme/widgets#7 by run run-1.
func prLaneSurfaces(w *writesWorld) []struct {
	name string
	call func(t *testing.T, token, runID string) (int, string)
} {
	prURL := w.f.srv.URL + "/acme/widgets/pull/7"
	send := func(t *testing.T, method, path, token string, body any) (int, string) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rd = strings.NewReader(string(raw))
		}
		r := httptest.NewRequest(method, path, rd)
		r.Header.Set("X-Iterion-Run", token)
		rec := httptest.NewRecorder()
		w.s.Handler().ServeHTTP(rec, r)
		return rec.Code, rec.Body.String()
	}
	return []struct {
		name string
		call func(t *testing.T, token, runID string) (int, string)
	}{
		{"publish-review", func(t *testing.T, token, runID string) (int, string) {
			return send(t, http.MethodPost, "/api/v1/forge/publish-review", token, map[string]any{"run_id": runID, "pr_url": prURL, "summary": "s"})
		}},
		{"pull-request", func(t *testing.T, token, runID string) (int, string) {
			return send(t, http.MethodGet, "/api/v1/forge/pull-request?pr_url="+prURL+"&run_id="+runID, token, nil)
		}},
		{"delivery-preflight", func(t *testing.T, token, runID string) (int, string) {
			return send(t, http.MethodPost, "/api/v1/forge/delivery-preflight", token, map[string]any{"run_id": runID, "pr_url": prURL, "credential_sha256": strings.Repeat("ab", 32)})
		}},
	}
}

// A request naming a run the grant is not bound to is refused, on the
// pull-request surfaces and the run writes alike.
//
// Mutation witnessed: grantRunFor accepting any named run → red.
func TestRunGrant_ARunTheGrantIsNotBoundToIsRefused(t *testing.T) {
	w := newWritesWorld(t)
	tok := w.grant(t, "run-1", ForgePublishGrant{PullNumber: 7, Capabilities: []string{publishCapIssueComment}})
	w.run(t, "run-x", tok, store.RunTrustDefault)
	for _, sf := range prLaneSurfaces(w) {
		if code, raw := sf.call(t, tok, "run-x"); code != http.StatusForbidden || !strings.Contains(raw, pullRequestGrantCodes.run) {
			t.Fatalf("%s by run-x, not bound to the grant = %d %s, want 403 %s", sf.name, code, raw, pullRequestGrantCodes.run)
		}
	}
	code, out, raw := w.post(t, forgeIssueCommentPath, tok, map[string]any{"run_id": "run-x", "repo": "acme/widgets", "number": 7, "body": "b"})
	if code != http.StatusForbidden || codeOf(out) != runWriteRefusedRun {
		t.Fatalf("a write by run-x = %d %s, want 403 %s", code, raw, runWriteRefusedRun)
	}
	w.assertForgeUntouched(t)
}

// A request naming no run acts for the grant's one run, and is refused when
// that run is over or untrusted — on every pull-request surface, which used
// to check none of it.
//
// Mutation witnessed: the authorizePullRequestCall call removed from each
// surface (one at a time) → red on that surface.
func TestRunGrant_APullRequestSurfaceChecksTheGrantsRun(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status store.RunStatus
		trust  store.RunTrust
		code   string
	}{
		{"over", store.RunStatusFinished, store.RunTrustDefault, pullRequestGrantCodes.runOver},
		{"untrusted", store.RunStatusRunning, store.RunTrustFork, grantUntrustedRunReason},
	} {
		w := newWritesWorld(t)
		if err := w.s.forgePublishTokens.Register("grant-1", ForgePublishGrant{TeamID: "team1", ConnectionID: "conn1", Repo: "acme/widgets", PullNumber: 7, RunIDs: []string{"run-1"}}); err != nil {
			t.Fatal(err)
		}
		r := w.run(t, "run-1", "grant-1", tc.trust)
		r.Status = tc.status
		if err := w.runs.SaveRun(context.Background(), r); err != nil {
			t.Fatal(err)
		}
		for _, sf := range prLaneSurfaces(w) {
			if code, raw := sf.call(t, "grant-1", ""); code != http.StatusForbidden || !strings.Contains(raw, tc.code) {
				t.Fatalf("%s for a run %s = %d %s, want 403 %s", sf.name, tc.name, code, raw, tc.code)
			}
		}
		w.assertForgeUntouched(t)
	}
}

// A grant bound to no run — minted before the binding, or by a launch that
// started none — is refused at every surface; a grant on another pull request
// is refused on the pull-request surfaces.
//
// Mutations witnessed: grantRunFor accepting a grant with no run → red;
// the PullNumber comparison removed from authorizeBoundCall → red.
func TestRunGrant_AGrantBoundToNoRunOrAnotherPullRequestIsRefused(t *testing.T) {
	w := newWritesWorld(t)
	if err := w.s.forgePublishTokens.Register("grant-0", ForgePublishGrant{TeamID: "team1", ConnectionID: "conn1", Repo: "acme/widgets", PullNumber: 7,
		Capabilities: []string{publishCapIssueComment}}); err != nil {
		t.Fatal(err)
	}
	w.run(t, "run-0", "grant-0", store.RunTrustDefault)
	for _, sf := range prLaneSurfaces(w) {
		if code, raw := sf.call(t, "grant-0", "run-0"); code != http.StatusForbidden || !strings.Contains(raw, grantBoundToNoRunReason) {
			t.Fatalf("%s with a grant bound to no run = %d %s, want 403 %s", sf.name, code, raw, grantBoundToNoRunReason)
		}
	}
	if code, out, raw := w.post(t, forgeIssueCommentPath, "grant-0", map[string]any{"repo": "acme/widgets", "number": 7, "body": "b"}); code != http.StatusForbidden || codeOf(out) != grantBoundToNoRunReason {
		t.Fatalf("a write with a grant bound to no run = %d %s, want 403 %s", code, raw, grantBoundToNoRunReason)
	}
	tok := w.grant(t, "run-8", ForgePublishGrant{PullNumber: 8})
	for _, sf := range prLaneSurfaces(w) {
		if code, raw := sf.call(t, tok, ""); code != http.StatusForbidden || !strings.Contains(raw, pullRequestGrantCodes.pull) {
			t.Fatalf("%s of #7 with a grant on #8 = %d %s, want 403 %s", sf.name, code, raw, pullRequestGrantCodes.pull)
		}
	}
	w.assertForgeUntouched(t)
}

// The launch chokepoint binds the grant a launch carries to the run it is
// about to create — the id it decides, or the one a keyed submission derives
// — before the run exists; a fork is bound to the grant it inherits.
//
// Mutations witnessed: the bindLaunchGrant call removed from launchRunWith →
// red; the bindGrantRun call removed from shareForkGrant → red.
func TestRunGrant_TheLaunchAndTheForkBindTheirRun(t *testing.T) {
	w := newWritesWorld(t)
	if err := w.s.forgePublishTokens.Register("grant-l", ForgePublishGrant{TeamID: "team1", ConnectionID: "conn1", Repo: "acme/widgets", PullNumber: 7}); err != nil {
		t.Fatal(err)
	}
	// The launch itself fails (it names no workflow); the grant is bound
	// before the run service is asked.
	_, _ = w.s.launchRunWith(context.Background(), w.s.runs, systemLaunch("test"), runview.LaunchSpec{Vars: map[string]string{forgePublishVarToken: "grant-l"}})
	g, _ := w.s.forgePublishTokens.lookup("grant-l")
	if len(g.RunIDs) != 1 || g.RunIDs[0] == "" {
		t.Fatalf("the grant after a launch = %+v, want bound to the launch's run", g)
	}
	spec := runview.LaunchSpec{Vars: map[string]string{forgePublishVarToken: "grant-l"}, SubmissionKey: "k1"}
	if err := w.s.bindLaunchGrant(store.WithTenant(context.Background(), "team1"), &spec); err != nil {
		t.Fatal(err)
	}
	g, _ = w.s.forgePublishTokens.lookup("grant-l")
	if want := runview.SubmissionRunID("team1", "k1"); !slices.Contains(g.RunIDs, want) {
		t.Fatalf("a keyed launch bound %v, want its submission run %s", g.RunIDs, want)
	}
	w.run(t, "child-1", "grant-l", store.RunTrustDefault)
	w.s.shareForkGrant(context.Background(), "child-1")
	g, _ = w.s.forgePublishTokens.lookup("grant-l")
	if !slices.Contains(g.RunIDs, "child-1") || !g.Shared {
		t.Fatalf("the grant after a fork = %+v, want child-1 bound and the grant shared", g)
	}
}

// The dispatch, which checks its run inline, acts only for a run the grant is
// bound to: a run that holds the token without being bound to the grant is
// refused before the forge is asked.
//
// Mutation witnessed: the grantRunFor check removed from
// handleForgeDispatchWorkflow → red (the unbound run dispatches).
func TestRunGrant_ADispatchByARunTheGrantIsNotBoundToIsRefused(t *testing.T) {
	w := newDispatchWorld(t)
	token, _ := w.scheduleGrant(t, "workflow-kick", "run-kick", store.RunTrustDefault)
	run, err := w.runs.CreateRun(context.Background(), "run-stray", "workflow_kick", map[string]any{forgePublishVarToken: token})
	if err != nil || run == nil {
		t.Fatalf("CreateRun: %v", err)
	}
	code, out, raw := w.dispatch(t, token, "run-stray", "acme/widgets", "renovate.yml")
	if code != http.StatusForbidden || out.Code != dispatchRefusedRun {
		t.Fatalf("a dispatch by a run not bound to the grant = %d %s, want 403 %s", code, raw, dispatchRefusedRun)
	}
	if _, dispatches, _ := w.f.snapshot(); len(dispatches) != 0 {
		t.Fatalf("the forge dispatched %v", dispatches)
	}
}
