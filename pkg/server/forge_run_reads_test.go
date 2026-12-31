package server

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	forgegithub "github.com/iterion-cloud/iterion/pkg/forge/github"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The run-read witnesses (step 10, slice S2a). Each drives the real handler
// behind the production route and auth exemption, the real grant registry,
// the real GitHub App mint and the real provider clients, against a fake
// forge as strict as the API it stands for: a GitHub token minted without
// the endpoint's permission, or for another repository, is refused.

const readsSHA = "0123456789abcdef0123456789abcdef01234567"

// readsForge is that forge: GitHub (/api/v3, /api/graphql), GitLab
// (/api/v4) and Forgejo (/api/v1) on one origin, and elsewhere, another
// origin that records whatever reaches it.
type readsForge struct {
	srv, elsewhere *httptest.Server

	mu       sync.Mutex
	tokens   map[string]mintedTokenRecord
	mints    []mintedTokenRecord
	requests []string
	leaked   []string
	// redirect answers every repository read with a 302 to elsewhere.
	redirect bool
	// issueBody is the body every GitHub issue carries ("" = a short one).
	issueBody string
	// convComments is how many conversation comments the pull request has.
	convComments int
	// reviewPages is how many pages of one review the GraphQL review list
	// serves.
	reviewPages int
}

func newReadsForge(t *testing.T) *readsForge {
	t.Helper()
	f := &readsForge{tokens: map[string]mintedTokenRecord{}, convComments: 3, reviewPages: 1}
	reply := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	tokenOf := func(r *http.Request) (mintedTokenRecord, bool) {
		f.mu.Lock()
		defer f.mu.Unlock()
		rec, ok := f.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		return rec, ok
	}
	// gate answers the checks a GitHub repository endpoint makes: a token
	// it minted, reaching the repository, holding perm at read: false means
	// it answered.
	gate := func(w http.ResponseWriter, r *http.Request, repo string, perms ...string) bool {
		rec, ok := tokenOf(r)
		if !ok {
			reply(w, http.StatusUnauthorized, map[string]any{"message": "Bad credentials"})
			return false
		}
		if repo != "" && len(rec.Repositories) > 0 && !slices.Contains(rec.Repositories, repo) {
			reply(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
			return false
		}
		for _, p := range perms {
			if permRankTest(rec.Permissions[p]) < permRankTest("read") {
				reply(w, http.StatusForbidden, map[string]any{"message": "Resource not accessible by integration"})
				return false
			}
		}
		return true
	}
	record := func(r *http.Request) bool {
		f.mu.Lock()
		f.requests = append(f.requests, r.Method+" "+r.URL.RequestURI())
		redirect := f.redirect
		f.mu.Unlock()
		return redirect
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v3/app/installations/{id}/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		var body struct {
			Permissions  map[string]string `json:"permissions"`
			Repositories []string          `json:"repositories"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		rec := mintedTokenRecord{Permissions: body.Permissions, Repositories: body.Repositories}
		f.mu.Lock()
		f.mints = append(f.mints, rec)
		tok := fmt.Sprintf("ghs_read_%d", len(f.mints))
		f.tokens[tok] = rec
		f.mu.Unlock()
		reply(w, http.StatusCreated, map[string]any{"token": tok, "expires_at": "2099-01-01T00:00:00Z", "permissions": rec.Permissions})
	})
	repoRead := func(pattern string, h func(w http.ResponseWriter, r *http.Request)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if record(r) {
				http.Redirect(w, r, f.elsewhere.URL+r.URL.RequestURI(), http.StatusFound)
				return
			}
			h(w, r)
		})
	}
	repoRead("GET /api/v3/repos/{owner}/{repo}/issues/{n}", func(w http.ResponseWriter, r *http.Request) {
		if !gate(w, r, r.PathValue("repo"), "issues", "pull_requests") {
			return
		}
		n, _ := strconv.Atoi(r.PathValue("n"))
		if n == 404 {
			reply(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
			return
		}
		f.mu.Lock()
		body := f.issueBody
		f.mu.Unlock()
		if body == "" {
			body = fmt.Sprintf("the body of #%d", n)
		}
		reply(w, http.StatusOK, map[string]any{
			"number": n, "title": fmt.Sprintf("issue %d", n), "body": body, "state": "open",
			"html_url": fmt.Sprintf("https://github.example/acme/%s/issues/%d", r.PathValue("repo"), n),
			"labels":   []map[string]any{{"name": "bug"}},
		})
	})
	repoRead("GET /api/v3/repos/{owner}/{repo}/issues/{n}/comments", func(w http.ResponseWriter, r *http.Request) {
		if !gate(w, r, r.PathValue("repo"), "pull_requests") {
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		f.mu.Lock()
		total := f.convComments
		f.mu.Unlock()
		out := []map[string]any{}
		for i := (page - 1) * per; i < min(page*per, total); i++ {
			out = append(out, map[string]any{"id": 1000 + i, "body": fmt.Sprintf("comment %d", i), "created_at": "2026-12-01T00:00:00Z", "user": map[string]any{"login": "dev"}})
		}
		reply(w, http.StatusOK, out)
	})
	repoRead("GET /api/v3/repos/{owner}/{repo}/pulls/{n}/comments", func(w http.ResponseWriter, r *http.Request) {
		if !gate(w, r, r.PathValue("repo"), "pull_requests") {
			return
		}
		reply(w, http.StatusOK, []map[string]any{
			{"id": 100, "body": "root", "path": "a.go", "user": map[string]any{"login": "revi[bot]"}},
			{"id": 101, "in_reply_to_id": 100, "body": "why?", "path": "a.go", "user": map[string]any{"login": "dev"}},
			{"id": 200, "body": "another thread", "path": "b.go", "user": map[string]any{"login": "dev"}},
		})
	})
	repoRead("GET /api/v3/repos/{owner}/{repo}/commits/{sha}/status", func(w http.ResponseWriter, r *http.Request) {
		if !gate(w, r, r.PathValue("repo"), "statuses") {
			return
		}
		reply(w, http.StatusOK, map[string]any{"state": "success", "total_count": 1, "statuses": []map[string]any{
			{"id": 1, "context": "vetty/deps", "state": "success", "description": "ok", "target_url": "https://x/r/1"},
		}})
	})
	repoRead("GET /api/v3/repos/{owner}/{repo}/commits/{sha}/statuses", func(w http.ResponseWriter, r *http.Request) {
		if !gate(w, r, r.PathValue("repo"), "statuses") {
			return
		}
		out := []map[string]any{}
		if r.URL.Query().Get("page") == "1" {
			out = append(out, map[string]any{"id": 1, "context": "vetty/deps", "state": "success", "target_url": "https://x/r/1", "creator": map[string]any{"id": 4242}})
		}
		reply(w, http.StatusOK, out)
	})
	mux.HandleFunc("POST /api/graphql", func(w http.ResponseWriter, r *http.Request) {
		if record(r) {
			http.Redirect(w, r, f.elsewhere.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
			return
		}
		var q struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&q)
		repo, _ := q.Variables["name"].(string)
		data := func(v any) { reply(w, http.StatusOK, map[string]any{"data": v}) }
		switch {
		case strings.Contains(q.Query, "viewer"):
			if gate(w, r, "", "metadata") {
				data(map[string]any{"viewer": map[string]any{"login": "iterion-forge-x[bot]", "databaseId": 4242}})
			}
		case strings.Contains(q.Query, "closingIssuesReferences"):
			if gate(w, r, repo, "issues", "pull_requests") {
				data(map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"closingIssuesReferences": map[string]any{
					"totalCount": 2, "nodes": []map[string]any{
						{"number": 3, "repository": map[string]any{"nameWithOwner": "acme/widgets"}},
						{"number": 9, "repository": map[string]any{"nameWithOwner": "other/repo"}},
					}}}}})
			}
		case strings.Contains(q.Query, "reviews("):
			if !gate(w, r, repo, "pull_requests") {
				return
			}
			page := 1
			if a, ok := q.Variables["after"].(string); ok {
				page, _ = strconv.Atoi(strings.TrimPrefix(a, "c"))
				page++
			}
			f.mu.Lock()
			pages := f.reviewPages
			f.mu.Unlock()
			data(map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"reviews": map[string]any{
				"pageInfo": map[string]any{"hasNextPage": page < pages, "endCursor": "c" + strconv.Itoa(page)},
				"nodes": []map[string]any{{
					"url": fmt.Sprintf("https://github.example/acme/widgets/pull/7#review-%d", page), "body": "verdict\n<!-- marker -->",
					"lastEditedAt": nil, "editor": nil, "author": map[string]any{"login": "iterion-forge-x", "databaseId": 4242},
				}},
			}}}})
		case strings.Contains(q.Query, "statusCheckRollup"):
			if gate(w, r, repo, "checks", "statuses", "pull_requests") {
				data(map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"commits": map[string]any{"nodes": []map[string]any{{
					"commit": map[string]any{"oid": readsSHA, "statusCheckRollup": map[string]any{"contexts": map[string]any{
						"totalCount": 2, "pageInfo": map[string]any{"hasNextPage": false, "endCursor": "x"},
						"nodes": []map[string]any{
							{"__typename": "StatusContext", "context": "vetty/deps", "state": "SUCCESS", "isRequired": true},
							{"__typename": "CheckRun", "name": "build", "status": "COMPLETED", "conclusion": "SUCCESS", "databaseId": 77, "isRequired": true, "checkSuite": map[string]any{"app": map[string]any{"databaseId": 15368}}},
						},
					}}},
				}}}}}})
			}
		default:
			reply(w, http.StatusOK, map[string]any{"errors": []map[string]any{{"message": "unknown query"}}})
		}
	})
	// GitLab and Forgejo, read with the connection's own token.
	repoRead("GET /api/v4/projects/{id}/merge_requests/{iid}/notes", func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, []map[string]any{
			{"id": 1, "body": "please explain", "author": map[string]any{"username": "dev"}, "created_at": "2026-12-01T00:00:00Z"},
			{"id": 2, "body": "added 1 commit", "system": true, "author": map[string]any{"username": "dev"}},
			{"id": 3, "type": "DiffNote", "body": "inline", "author": map[string]any{"username": "revi"}, "position": map[string]any{"new_path": "a.go"}},
		})
	})
	repoRead("GET /api/v4/projects/{id}/merge_requests/{iid}/discussions/{did}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, map[string]any{"id": r.PathValue("did"), "notes": []map[string]any{
			{"id": 10, "body": "thread root", "author": map[string]any{"username": "revi"}},
			{"id": 11, "body": "resolved", "system": true, "author": map[string]any{"username": "dev"}},
		}})
	})
	repoRead("GET /api/v4/projects/{id}/merge_requests/{iid}/closes_issues", func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, []map[string]any{
			{"iid": 3, "web_url": f.srv.URL + "/acme/widgets/-/issues/3"},
			{"iid": 5, "web_url": f.srv.URL + "/other/thing/-/issues/5"},
		})
	})
	repoRead("GET /api/v1/repos/{owner}/{repo}/issues/{n}/comments", func(w http.ResponseWriter, r *http.Request) {
		out := []map[string]any{}
		if r.URL.Query().Get("page") == "1" {
			out = append(out, map[string]any{"id": 5, "body": "lgtm", "user": map[string]any{"login": "dev"}, "created_at": "2026-12-01T00:00:00Z"})
		}
		reply(w, http.StatusOK, out)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		reply(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	f.elsewhere = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.leaked = append(f.leaked, r.Method+" "+r.URL.Path+" auth="+r.Header.Get("Authorization"))
		f.mu.Unlock()
		reply(w, http.StatusOK, map[string]any{"number": 1, "title": "elsewhere"})
	}))
	t.Cleanup(f.elsewhere.Close)
	return f
}

func (f *readsForge) snapshot() (mints []mintedTokenRecord, requests, leaked []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.mints), slices.Clone(f.requests), slices.Clone(f.leaked)
}

func (f *readsForge) set(fn func(f *readsForge)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// readsWorld is a cloud-shaped server built through New (the production
// routes and auth exemption): team1's GitHub App connection conn1, and its
// GitLab (conn-gl) and Forgejo (conn-fj) token connections, all on the fake
// forge, with a run store and a public URL.
type readsWorld struct {
	s    *Server
	f    *readsForge
	runs store.RunStore
}

func newReadsWorld(t *testing.T) *readsWorld {
	t.Helper()
	f := newReadsForge(t)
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
	return &readsWorld{s: s, f: f, runs: rs}
}

// grant registers g under a fresh token, bound to run runID (unless g names
// its runs), and records run runID holding it, trusted, of g's tenant. It
// returns the token.
func (w *readsWorld) grant(t *testing.T, runID string, g ForgePublishGrant) string {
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
	if g.RunIDs == nil {
		g.RunIDs = []string{runID}
	}
	token := "grant-" + runID
	if err := w.s.forgePublishTokens.Register(token, g); err != nil {
		t.Fatal(err)
	}
	run, err := w.runs.CreateRun(context.Background(), runID, "reader", map[string]any{forgePublishVarToken: token})
	if err != nil {
		t.Fatal(err)
	}
	run.Trust = store.RunTrustDefault
	if err := w.runs.SaveRun(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	return token
}

// prGrant is a pull-request lane's grant on acme/widgets#7 carrying caps.
func prGrant(caps ...string) ForgePublishGrant {
	return ForgePublishGrant{Capabilities: caps, PullNumber: 7}
}

// post sends body to path through the server's FULL handler.
func (w *readsWorld) post(t *testing.T, path, token string, body any) (int, map[string]any, string) {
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

// codeOf is the typed code of an answer: `code` below 500, `error_code` at
// or above.
func codeOf(out map[string]any) string {
	if c, ok := out["code"].(string); ok && c != "" {
		return c
	}
	c, _ := out["error_code"].(string)
	return c
}

// readCall is one call of a run-read surface, for the table tests.
type readCall struct {
	name, path, capability string
	body                   func(runID string) map[string]any
}

var readCalls = []readCall{
	{"issues", forgeReadIssuesPath, publishCapIssuesRead, func(id string) map[string]any {
		return map[string]any{"run_id": id, "repo": "acme/widgets", "numbers": []int{1}}
	}},
	{"thread", forgePRThreadPath, publishCapPRThreadRead, func(id string) map[string]any {
		return map[string]any{"run_id": id, "repo": "acme/widgets", "number": 7}
	}},
	{"gate-history", forgeGateHistoryPath, publishCapGateHistoryRead, func(id string) map[string]any {
		return map[string]any{"run_id": id, "repo": "acme/widgets", "number": 7, "kind": "commit_status", "sha": readsSHA}
	}},
}

func (w *readsWorld) assertForgeUntouched(t *testing.T) {
	t.Helper()
	if _, requests, leaked := w.f.snapshot(); len(requests) != 0 || len(leaked) != 0 {
		t.Fatalf("the forge was called %v (elsewhere %v); the refusal must come before any forge call", requests, leaked)
	}
}

// ---------------------------------------------------------------------------
// The vocabulary and the mint.

// Every run read is a READ: mutatingCapability answers false, and the
// operator's kill switch strips the gestures and keeps the reads.
//
// Mutation witnessed: publishCapGateHistoryRead dropped from
// readCapabilities → red (it is counted a mutation and stripped).
func TestRunReads_TheReadCapabilitiesAreReadsTheKillSwitchKeeps(t *testing.T) {
	for _, c := range []string{publishCapIssuesRead, publishCapPRThreadRead, publishCapGateHistoryRead} {
		if mutatingCapability(c) {
			t.Fatalf("%s is counted a mutation: the kill switch would strip a read", c)
		}
	}
	w := newReadsWorld(t)
	vars, minted, err := w.s.registerRunGrant(context.Background(), ForgePublishGrant{
		TeamID: "team1", ConnectionID: "conn1", Repo: "acme/widgets", PullNumber: 7,
		Capabilities: []string{publishCapApprove, publishCapGateHistoryRead, publishCapIssuesRead, publishCapPRThreadRead},
	}, "github.example", forge.ProviderGitHub, map[string]string{publishMutationKillSwitchVar: "false"}, "https://iterion.example")
	if err != nil || minted == "" {
		t.Fatalf("registerRunGrant = (%q, %v)", minted, err)
	}
	g, _ := w.s.forgePublishTokens.lookup(string(minted))
	if want := []string{publishCapGateHistoryRead, publishCapIssuesRead, publishCapPRThreadRead}; !slices.Equal(g.Capabilities, want) {
		t.Fatalf("a disarmed repository's grant carries %v, want the reads %v and no gesture", g.Capabilities, want)
	}
	for name, want := range map[string]string{
		forgePublishVarReadIssues:  "https://iterion.example" + forgeReadIssuesPath,
		forgePublishVarPRThread:    "https://iterion.example" + forgePRThreadPath,
		forgePublishVarGateHistory: "https://iterion.example" + forgeGateHistoryPath,
		forgePublishVarProvider:    "github",
	} {
		if vars[name] != want {
			t.Fatalf("var %s = %q, want %q", name, vars[name], want)
		}
	}
}

// The manifest maps onto the reads: issues at read → issues_read on every
// lane; pull_requests at read → pr_thread_read, and with statuses →
// gate_history_read, on a pull-request lane only. The catalogue's three
// readers get what their reads need.
//
// Mutation witnessed: readCapabilitiesOf minting pr_thread_read without
// the pull-request lane → red (a grant bound to no pull request would carry
// a pull-request read).
func TestRunReads_TheManifestMapsOntoTheReads(t *testing.T) {
	m := func(scopes map[string]string) *bundle.Manifest {
		return &bundle.Manifest{Forge: &bundle.ForgeRequirements{TokenScopes: scopes}}
	}
	for _, tc := range []struct {
		name   string
		scopes map[string]string
		pull   bool
		want   []string
	}{
		{"issues read, pull lane", map[string]string{"issues": "read"}, true, []string{publishCapIssuesRead}},
		{"pull_requests write, pull lane", map[string]string{"pull_requests": "write"}, true, []string{publishCapPRThreadRead}},
		{"statuses and pull_requests, pull lane", map[string]string{"pull_requests": "write", "statuses": "write"}, true, []string{publishCapGateHistoryRead, publishCapPRThreadRead}},
		{"statuses alone, pull lane", map[string]string{"statuses": "write"}, true, nil},
		{"everything, repo lane", map[string]string{"issues": "write", "pull_requests": "write", "statuses": "write"}, false, []string{publishCapIssuesRead}},
		{"pull_requests, repo lane", map[string]string{"pull_requests": "write"}, false, nil},
	} {
		if got := readCapabilitiesOf(m(tc.scopes), tc.pull); !slices.Equal(got, tc.want) {
			t.Fatalf("%s: readCapabilitiesOf = %v, want %v", tc.name, got, tc.want)
		}
	}
	if got := readCapabilitiesOf(nil, true); got != nil {
		t.Fatalf("a nil manifest mints %v", got)
	}
	dw := newDispatchWorld(t)
	for bot, want := range map[string]string{
		"review-pr":        publishCapIssuesRead,
		"revi-converse":    publishCapPRThreadRead,
		"dep-update-guard": publishCapGateHistoryRead,
	} {
		if caps := dw.s.pullRequestGrantCapabilitiesFor(context.Background(), "team1", bot); !slices.Contains(caps, want) {
			t.Fatalf("the catalogue's %s mints %v on a pull-request lane, want %s among them", bot, caps, want)
		}
	}
}

// The supply-shield bots call one forge surface, publish-review, which every
// pull-request grant serves: a pull-request launch of either mints a grant
// with no capability and no pull-request thread endpoint, and still names
// the publish endpoint the review rides.
//
// Mutation witnessed: re-declaring `pull_requests: write` in
// bots/supply-shield/manifest.yaml → red (pr_thread_read and
// pr_thread_reply minted).
func TestRunGrant_TheSupplyShieldBotsMintNoPullRequestThread(t *testing.T) {
	dw := newDispatchWorld(t)
	for _, bot := range []string{"supply-shield", "supply-shield-cve"} {
		// The bot must resolve to its catalogue manifest: an unresolvable
		// bot mints nothing too, and would pass this test for the wrong
		// reason.
		m, err := dw.s.servingBotManifest(context.Background(), "team1", bot)
		if err != nil || m == nil || m.Forge == nil {
			t.Fatalf("%s: catalogue manifest = (%v, %v), want one with a forge block", bot, m, err)
		}
		if caps := dw.s.pullRequestGrantCapabilitiesFor(context.Background(), "team1", bot); len(caps) != 0 {
			t.Fatalf("%s mints %v on a pull-request lane, want no capability: it calls publish-review alone", bot, caps)
		}
		vars, minted, err := dw.s.injectForgePublishVars(context.Background(), "team1", "conn1", bot,
			map[string]string{"pr_url": dw.f.srv.URL + "/acme/widgets/pull/7"}, nil, store.RunTrustDefault)
		if err != nil || minted == "" {
			t.Fatalf("%s: PR grant = (%q, %v), want one minted", bot, minted, err)
		}
		if vars[forgePublishVarURL] == "" || vars[forgePublishVarPRThread] != "" || vars[forgePublishVarPRThreadReply] != "" {
			t.Fatalf("%s: vars %v, want the publish endpoint and no pull-request thread endpoint", bot, vars)
		}
	}
}

// A pull-request launch's grant is bound to its pull request (PullNumber)
// and names the read endpoints its capabilities serve.
//
// Mutation witnessed: injectForgePublishVars minting without PullNumber →
// red.
func TestRunReads_APullRequestGrantIsBoundToItsPullRequest(t *testing.T) {
	dw := newDispatchWorld(t)
	vars, minted, err := dw.s.injectForgePublishVars(context.Background(), "team1", "conn1", "review-pr",
		map[string]string{"pr_url": dw.f.srv.URL + "/acme/widgets/pull/7"}, nil, store.RunTrustDefault)
	if err != nil || minted == "" {
		t.Fatalf("PR grant = (%q, %v)", minted, err)
	}
	g, _ := dw.s.forgePublishTokens.lookup(string(minted))
	if g.PullNumber != 7 || g.NoPullRequest || g.Repo != "acme/widgets" {
		t.Fatalf("grant = %+v, want bound to acme/widgets#7", g)
	}
	if vars[forgePublishVarReadIssues] == "" || vars[forgePublishVarProvider] != "github" {
		t.Fatalf("vars %v: want the read-issues endpoint and forge_provider=github", vars)
	}
}

// A repo-targeted launch naming no pull request gets a grant confined to
// its repository, bound to no pull request, carrying the reads such a grant
// may carry; an untrusted launch gets none and loses any minted var; a
// launch naming a pull request is the pull-request lane's.
//
// Mutation witnessed: injectRepoGrant minting with NoPullRequest false
// → red.
func TestRunReads_TheRepoLaneMintsAGrantBoundToNoPullRequest(t *testing.T) {
	dw := newDispatchWorld(t)
	host := hostOfURL(dw.f.srv.URL)
	vars, minted, err := dw.s.injectRepoGrant(context.Background(), "team1", "", "security-posture", host, "acme/widgets",
		map[string]string{}, nil, store.RunTrustDefault)
	if err != nil || minted == "" {
		t.Fatalf("repo read grant = (%q, %v), want one minted (security-posture declares issues)", minted, err)
	}
	g, _ := dw.s.forgePublishTokens.lookup(string(minted))
	// security-posture declares issues at write: the repo lane also carries
	// its run writes (forge_run_writes.go).
	if want := []string{publishCapIssueComment, publishCapIssueUpsert, publishCapIssuesRead}; !g.NoPullRequest || g.PullNumber != 0 || g.Repo != "acme/widgets" || !slices.Equal(g.Capabilities, want) {
		t.Fatalf("grant = %+v, want acme/widgets, bound to no pull request, %v", g, want)
	}
	if vars[forgePublishVarReadIssues] == "" || vars[forgePublishVarPRThread] != "" || vars[forgePublishVarGateHistory] != "" {
		t.Fatalf("vars %v: want the read-issues endpoint alone", vars)
	}

	untrusted := map[string]string{forgePublishVarToken: "smuggled", forgePublishVarReadIssues: "https://evil.example/x"}
	out, minted, err := dw.s.injectRepoGrant(context.Background(), "team1", "", "security-posture", host, "acme/widgets",
		untrusted, nil, store.RunTrustFork)
	if err != nil || minted != "" || out[forgePublishVarToken] != "" || out[forgePublishVarReadIssues] != "" {
		t.Fatalf("untrusted launch = (%v, %q, %v), want no grant and the minted vars withdrawn", out, minted, err)
	}
	_, minted, err = dw.s.injectRepoGrant(context.Background(), "team1", "", "security-posture", host, "acme/widgets",
		map[string]string{"pr_url": dw.f.srv.URL + "/acme/widgets/pull/7"}, nil, store.RunTrustDefault)
	if err != nil || minted != "" {
		t.Fatalf("a launch naming a pull request = (%q, %v), want the repo lane to stand aside", minted, err)
	}
}

// ---------------------------------------------------------------------------
// The refusals, each before any forge call.

// A grant without the surface's capability is refused, on every surface.
//
// Mutation witnessed: the capability check removed from
// authorizeScheduleGrantCall → red on every surface.
func TestRunReads_AMissingCapabilityIsRefused(t *testing.T) {
	for _, c := range readCalls {
		t.Run(c.name, func(t *testing.T) {
			w := newReadsWorld(t)
			others := slices.DeleteFunc([]string{publishCapIssuesRead, publishCapPRThreadRead, publishCapGateHistoryRead, publishCapSecurityAlertsRead},
				func(x string) bool { return x == c.capability })
			tok := w.grant(t, "run-1", prGrant(others...))
			code, out, raw := w.post(t, c.path, tok, c.body("run-1"))
			if code != http.StatusForbidden || codeOf(out) != runReadRefusedNoCapability {
				t.Fatalf("%s without %s = %d %s, want 403 %s", c.name, c.capability, code, raw, runReadRefusedNoCapability)
			}
			w.assertForgeUntouched(t)
		})
	}
}

// A grant reads its own repository only.
//
// Mutation witnessed: the repo check removed from
// authorizeScheduleGrantCall → red on every surface.
func TestRunReads_AnotherRepositoryIsRefused(t *testing.T) {
	for _, c := range readCalls {
		t.Run(c.name, func(t *testing.T) {
			w := newReadsWorld(t)
			tok := w.grant(t, "run-1", prGrant(c.capability))
			body := c.body("run-1")
			body["repo"] = "acme/gadgets"
			code, out, raw := w.post(t, c.path, tok, body)
			if code != http.StatusForbidden || codeOf(out) != runReadRefusedRepo {
				t.Fatalf("%s on another repository = %d %s, want 403 %s", c.name, code, raw, runReadRefusedRepo)
			}
			w.assertForgeUntouched(t)
		})
	}
}

// The pull-request reads are confined to the grant's pull request: another
// number is refused, and so is a grant a pre-binding record left at zero.
//
// Mutation witnessed: the PullNumber comparison removed from
// authorizeRunRead → red.
func TestRunReads_AnotherPullRequestIsRefused(t *testing.T) {
	calls := []readCall{readCalls[1], readCalls[2], {"closing", forgeReadIssuesPath, publishCapIssuesRead, func(id string) map[string]any {
		return map[string]any{"run_id": id, "repo": "acme/widgets", "closing_of": 7}
	}}}
	for _, c := range calls {
		for _, pull := range []int{8, 0} {
			t.Run(fmt.Sprintf("%s/grant-on-%d", c.name, pull), func(t *testing.T) {
				w := newReadsWorld(t)
				g := prGrant(c.capability)
				g.PullNumber = pull
				tok := w.grant(t, "run-1", g)
				code, out, raw := w.post(t, c.path, tok, c.body("run-1"))
				if code != http.StatusForbidden || codeOf(out) != runReadRefusedPull {
					t.Fatalf("%s of #7 with a grant on #%d = %d %s, want 403 %s", c.name, pull, code, raw, runReadRefusedPull)
				}
				w.assertForgeUntouched(t)
			})
		}
	}
}

// A grant bound to no pull request reads no pull request, whatever number
// its record carries: the binding is pullRequestGrant's.
//
// Mutation witnessed: authorizeRunRead taking the grant as bound instead of
// asking pullRequestGrant → red.
func TestRunReads_AGrantBoundToNoPullRequestReadsNone(t *testing.T) {
	calls := []readCall{readCalls[1], readCalls[2]}
	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			w := newReadsWorld(t)
			g := prGrant(c.capability)
			g.NoPullRequest = true
			tok := w.grant(t, "run-1", g)
			code, out, raw := w.post(t, c.path, tok, c.body("run-1"))
			if code != http.StatusForbidden || codeOf(out) != grantNoPullRequestReason {
				t.Fatalf("%s with a grant bound to no pull request = %d %s, want 403 %s", c.name, code, raw, grantNoPullRequestReason)
			}
			w.assertForgeUntouched(t)
		})
	}
}

// An expired grant answers 401, on every surface.
//
// Mutation witnessed: the expiry check removed from the registry's lookup
// → red on every surface.
func TestRunReads_AnExpiredGrantIs401(t *testing.T) {
	for _, c := range readCalls {
		t.Run(c.name, func(t *testing.T) {
			w := newReadsWorld(t)
			reg, ok := w.s.forgePublishTokens.(*ForgePublishTokenRegistry)
			if !ok {
				t.Fatalf("the server's grant store is %T, not the in-memory registry", w.s.forgePublishTokens)
			}
			var clock atomic.Int64
			clock.Store(time.Now().UnixNano())
			reg.now = func() time.Time { return time.Unix(0, clock.Load()) }
			tok := w.grant(t, "run-1", prGrant(c.capability))
			clock.Add(int64(forgePublishDefaultTTL + time.Hour))
			code, out, raw := w.post(t, c.path, tok, c.body("run-1"))
			if code != http.StatusUnauthorized || codeOf(out) != runReadRefusedUnknownGrant {
				t.Fatalf("%s with an expired grant = %d %s, want 401 %s", c.name, code, raw, runReadRefusedUnknownGrant)
			}
			w.assertForgeUntouched(t)
		})
	}
}

// A run whose deletion has begun holds no grant: the grant surfaces read the
// presenting run through the door (store.ObserveRun), which refuses a record
// lying beside its deletion marker, and the refusal is the run's (403), not
// an unreadable store (503).
//
// Mutation witnessed: authorizeScheduleGrantCall reading the run bare
// (s.cfg.Store.LoadRun) → red (the read goes ahead); the ErrRunDeleted
// clause dropped → red (503 forge_read_unavailable).
func TestRunReads_ARunBeingDeletedHoldsNoGrant(t *testing.T) {
	for _, c := range readCalls {
		t.Run(c.name, func(t *testing.T) {
			w := newReadsWorld(t)
			tok := w.grant(t, "run-1", prGrant(c.capability))
			fs, ok := w.runs.(*store.FilesystemRunStore)
			if !ok {
				t.Fatalf("the world's run store is %T, not the filesystem store", w.runs)
			}
			if err := os.WriteFile(filepath.Join(fs.Root(), "runs", "run-1", ".deleted"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			code, out, raw := w.post(t, c.path, tok, c.body("run-1"))
			if code != http.StatusForbidden || codeOf(out) != runReadRefusedRun {
				t.Fatalf("%s by a run being deleted = %d %s, want 403 %s", c.name, code, raw, runReadRefusedRun)
			}
			w.assertForgeUntouched(t)
		})
	}
}

// ---------------------------------------------------------------------------
// The read itself.

// Every read leaves through the credential's egress client: a forge that
// redirects the read to another origin sends it nowhere, and the bearer
// never reaches that origin.
//
// Mutation witnessed: runGrantClientFor building its client on the plain
// forge client (s.forgeHTTPClient()) instead of forgeEgressClient(cred) →
// red on every surface (elsewhere receives the read).
func TestRunReads_AReadGoesThroughTheEgressClient(t *testing.T) {
	for _, c := range readCalls {
		t.Run(c.name, func(t *testing.T) {
			w := newReadsWorld(t)
			tok := w.grant(t, "run-1", prGrant(c.capability))
			w.f.set(func(f *readsForge) { f.redirect = true })
			code, _, raw := w.post(t, c.path, tok, c.body("run-1"))
			if _, _, leaked := w.f.snapshot(); len(leaked) != 0 {
				t.Fatalf("%s: another origin received %v — a run read left the connection's origins", c.name, leaked)
			}
			if code == http.StatusOK && c.name != "issues" {
				t.Fatalf("%s through a redirect off the forge = 200 %s, want a failure", c.name, raw)
			}
			if c.name == "issues" && !strings.Contains(raw, runReadForgeError) {
				t.Fatalf("issues through a redirect off the forge = %d %s, want the item refused %s", code, raw, runReadForgeError)
			}
		})
	}
}

// Each read mints a token for the one call, narrowed to the grant's one
// repository and to the read permissions its endpoint is gated on.
//
// Mutation witnessed: mintRunGrantToken minting without Repositories → red.
func TestRunReads_EachReadMintsANarrowTokenForTheOneRepository(t *testing.T) {
	for _, tc := range []struct {
		name, path, capability string
		body                   map[string]any
		perms                  map[string]string
	}{
		{"issues", forgeReadIssuesPath, publishCapIssuesRead, map[string]any{"numbers": []int{1}}, forgegithub.IssueReadOrPullInstallationPermissions()},
		{"thread", forgePRThreadPath, publishCapPRThreadRead, map[string]any{"number": 7}, forgegithub.IssueReadOrPullInstallationPermissions()},
		{"review-thread", forgePRThreadPath, publishCapPRThreadRead, map[string]any{"number": 7, "discussion_id": "100"}, forgegithub.PRReviewCommentsInstallationPermissions()},
		{"viewer", forgeGateHistoryPath, publishCapGateHistoryRead, map[string]any{"number": 7, "kind": "viewer"}, map[string]string{"metadata": "read"}},
		{"reviews", forgeGateHistoryPath, publishCapGateHistoryRead, map[string]any{"number": 7, "kind": "reviews"}, forgegithub.PullListInstallationPermissions()},
		{"statuses", forgeGateHistoryPath, publishCapGateHistoryRead, map[string]any{"number": 7, "kind": "commit_statuses", "sha": readsSHA}, map[string]string{"statuses": "read", "metadata": "read"}},
		{"rollup", forgeGateHistoryPath, publishCapGateHistoryRead, map[string]any{"number": 7, "kind": "check_rollup"}, map[string]string{"checks": "read", "statuses": "read", "pull_requests": "read", "metadata": "read"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newReadsWorld(t)
			tok := w.grant(t, "run-1", prGrant(tc.capability))
			body := map[string]any{"run_id": "run-1", "repo": "acme/widgets"}
			maps.Copy(body, tc.body)
			if code, _, raw := w.post(t, tc.path, tok, body); code != http.StatusOK {
				t.Fatalf("%s = %d %s, want 200", tc.name, code, raw)
			}
			mints, _, _ := w.f.snapshot()
			if len(mints) != 1 || !slices.Equal(mints[0].Repositories, []string{"widgets"}) || !maps.Equal(mints[0].Permissions, tc.perms) {
				t.Fatalf("mints = %+v, want one, %v on [widgets]", mints, tc.perms)
			}
		})
	}
}

// The issue read answers each issue bounded (a body past its bound is cut on
// a rune boundary and flagged), an issue the forge does not serve typed on
// its own item, and on a pull-request grant the issues its pull request
// closes in this repository only.
//
// Mutations witnessed: the body bound removed → red; the closing read's
// repository filter removed → red (other/repo#9 named).
func TestRunReads_TheIssueReadIsBounded(t *testing.T) {
	w := newReadsWorld(t)
	w.f.set(func(f *readsForge) { f.issueBody = strings.Repeat("é", maxIssueBodyBytes) })
	tok := w.grant(t, "run-1", prGrant(publishCapIssuesRead))
	code, _, raw := w.post(t, forgeReadIssuesPath, tok, map[string]any{"run_id": "run-1", "repo": "acme/widgets", "numbers": []int{1, 404}, "closing_of": 7})
	if code != http.StatusOK {
		t.Fatalf("read = %d %s", code, raw)
	}
	var out runReadIssuesResponse
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	if out.Closing == nil || !slices.Equal(*out.Closing, []int{3}) || out.ClosingComplete == nil || *out.ClosingComplete != true {
		t.Fatalf("closing = %v (complete %v), want [3] — the issue of another repository is not this grant's", out.Closing, out.ClosingComplete)
	}
	byNum := map[int]runReadIssue{}
	for _, is := range out.Issues {
		byNum[is.Number] = is
	}
	one := byNum[1]
	if len(one.Body) > maxIssueBodyBytes || !one.BodyTruncated || !utf8.ValidString(one.Body) || one.Title != "issue 1" || !slices.Equal(one.Labels, []string{"bug"}) {
		t.Fatalf("issue 1 = body %d bytes (truncated %v, valid %v), title %q, labels %v: want the body cut to %d bytes on a rune boundary and flagged",
			len(one.Body), one.BodyTruncated, utf8.ValidString(one.Body), one.Title, one.Labels, maxIssueBodyBytes)
	}
	if byNum[404].Code != runReadNotFound || byNum[3].Title != "issue 3" {
		t.Fatalf("items = %+v, want #404 typed %s and the closing #3 read", out.Issues, runReadNotFound)
	}
}

// The thread read is bounded in comments, says it is incomplete past the
// bound, and narrows to one review thread by its root.
//
// Mutation witnessed: the handler reading with twice maxThreadComments → red.
func TestRunReads_TheThreadReadIsBounded(t *testing.T) {
	w := newReadsWorld(t)
	w.f.set(func(f *readsForge) { f.convComments = maxThreadComments + 50 })
	tok := w.grant(t, "run-1", prGrant(publishCapPRThreadRead))
	code, _, raw := w.post(t, forgePRThreadPath, tok, map[string]any{"run_id": "run-1", "repo": "acme/widgets", "number": 7})
	var out runReadThreadResponse
	_ = json.Unmarshal([]byte(raw), &out)
	if code != http.StatusOK || out.Count == nil || *out.Count != maxThreadComments || out.Complete == nil || *out.Complete {
		t.Fatalf("thread of %d comments = %d count %v complete %v, want %d comments and complete=false", maxThreadComments+50, code, out.Count, out.Complete, maxThreadComments)
	}
	code, _, raw = w.post(t, forgePRThreadPath, tok, map[string]any{"run_id": "run-1", "repo": "acme/widgets", "number": 7, "discussion_id": "100"})
	out = runReadThreadResponse{}
	_ = json.Unmarshal([]byte(raw), &out)
	var ids []string
	for _, c := range out.Comments {
		ids = append(ids, c.ID)
	}
	if code != http.StatusOK || !slices.Equal(ids, []string{"100", "101"}) || out.Comments[1].InReplyTo != "100" || out.Comments[0].Kind != forge.ThreadKindReview {
		t.Fatalf("review thread 100 = %d %s, want comments 100 and its reply 101", code, raw)
	}
}

// The gate history is served whole, each kind, and refused rather than
// truncated past its page bound.
//
// Mutation witnessed: the reviews read with maxGateReviewPages+5 → red (an
// 11-page history is served).
func TestRunReads_TheGateHistoryIsWholeOrRefused(t *testing.T) {
	w := newReadsWorld(t)
	tok := w.grant(t, "run-1", prGrant(publishCapGateHistoryRead))
	read := func(kind string, extra map[string]any) (int, runReadGateHistoryResponse, string) {
		body := map[string]any{"run_id": "run-1", "repo": "acme/widgets", "number": 7, "kind": kind}
		maps.Copy(body, extra)
		code, _, raw := w.post(t, forgeGateHistoryPath, tok, body)
		var out runReadGateHistoryResponse
		_ = json.Unmarshal([]byte(raw), &out)
		return code, out, raw
	}
	if code, out, raw := read("viewer", nil); code != http.StatusOK || out.Viewer == nil || out.Viewer.ID == nil || *out.Viewer.ID != 4242 {
		t.Fatalf("viewer = %d %s, want id 4242", code, raw)
	}
	if code, out, raw := read("reviews", nil); code != http.StatusOK || out.Reviews == nil || len(*out.Reviews) != 1 || (*out.Reviews)[0].LastEditedAt != nil || *(*out.Reviews)[0].AuthorID != 4242 {
		t.Fatalf("reviews = %d %s, want the one unedited review of 4242", code, raw)
	}
	if code, out, raw := read("commit_status", map[string]any{"sha": readsSHA}); code != http.StatusOK || out.CombinedStatus == nil || out.CombinedStatus.TotalCount != 1 {
		t.Fatalf("commit_status = %d %s", code, raw)
	}
	if code, out, raw := read("commit_statuses", map[string]any{"sha": readsSHA}); code != http.StatusOK || out.Statuses == nil || len(*out.Statuses) != 1 || *(*out.Statuses)[0].CreatorID != 4242 {
		t.Fatalf("commit_statuses = %d %s, want one status written by 4242", code, raw)
	}
	if code, out, raw := read("check_rollup", nil); code != http.StatusOK || out.CheckRollup == nil || out.CheckRollup.OID != readsSHA || len(out.CheckRollup.Contexts) != 2 {
		t.Fatalf("check_rollup = %d %s", code, raw)
	}
	if code, _, raw := read("commit_status", map[string]any{"sha": "main"}); code != http.StatusBadRequest {
		t.Fatalf("a ref for a sha = %d %s, want 400", code, raw)
	}
	w.f.set(func(f *readsForge) { f.reviewPages = maxGateReviewPages + 1 })
	code, _, raw := read("reviews", nil)
	var refused map[string]any
	_ = json.Unmarshal([]byte(raw), &refused)
	if code != http.StatusBadGateway || codeOf(refused) != runReadIncomplete {
		t.Fatalf("a review history of %d pages = %d %s, want 502 %s, never a truncated history", maxGateReviewPages+1, code, raw, runReadIncomplete)
	}
}

// ---------------------------------------------------------------------------
// Providers.

// GitLab and Forgejo serve what they can, read with the connection's own
// credential; what a provider cannot serve answers a typed 501.
//
// Mutations witnessed: the gate history's unsupported answer replaced by a
// 502 → red; GitLab's system-note filter removed → red; GitLab's closing
// project filter removed → red.
func TestRunReads_EachProviderServesWhatItCan(t *testing.T) {
	w := newReadsWorld(t)
	gl := w.grant(t, "run-gl", ForgePublishGrant{ConnectionID: "conn-gl", PullNumber: 7,
		Capabilities: []string{publishCapIssuesRead, publishCapPRThreadRead, publishCapGateHistoryRead}})
	code, out, raw := w.post(t, forgeGateHistoryPath, gl, map[string]any{"run_id": "run-gl", "repo": "acme/widgets", "number": 7, "kind": "viewer"})
	if code != http.StatusNotImplemented || codeOf(out) != runReadUnsupported {
		t.Fatalf("GitLab gate history = %d %s, want 501 %s", code, raw, runReadUnsupported)
	}
	code, _, raw = w.post(t, forgePRThreadPath, gl, map[string]any{"run_id": "run-gl", "repo": "acme/widgets", "number": 7})
	var th runReadThreadResponse
	_ = json.Unmarshal([]byte(raw), &th)
	if code != http.StatusOK || len(th.Comments) != 2 || th.Comments[1].Kind != forge.ThreadKindReview || th.Comments[1].Path != "a.go" {
		t.Fatalf("GitLab notes = %d %s, want the two non-system notes, the diff note a review comment on a.go", code, raw)
	}
	code, _, raw = w.post(t, forgeReadIssuesPath, gl, map[string]any{"run_id": "run-gl", "repo": "acme/widgets", "closing_of": 7})
	var is runReadIssuesResponse
	_ = json.Unmarshal([]byte(raw), &is)
	if code != http.StatusOK || is.Closing == nil || !slices.Equal(*is.Closing, []int{3}) {
		t.Fatalf("GitLab closing issues = %d %s, want [3] (other/thing#5 is another project's)", code, raw)
	}

	fj := w.grant(t, "run-fj", ForgePublishGrant{ConnectionID: "conn-fj", PullNumber: 7,
		Capabilities: []string{publishCapIssuesRead, publishCapPRThreadRead}})
	code, out, raw = w.post(t, forgeReadIssuesPath, fj, map[string]any{"run_id": "run-fj", "repo": "acme/widgets", "closing_of": 7})
	if code != http.StatusNotImplemented || codeOf(out) != runReadUnsupported {
		t.Fatalf("Forgejo closing issues = %d %s, want 501 %s", code, raw, runReadUnsupported)
	}
	code, out, raw = w.post(t, forgePRThreadPath, fj, map[string]any{"run_id": "run-fj", "repo": "acme/widgets", "number": 7, "discussion_id": "9"})
	if code != http.StatusNotImplemented || codeOf(out) != runReadUnsupported {
		t.Fatalf("Forgejo review thread = %d %s, want 501 %s", code, raw, runReadUnsupported)
	}
	code, _, raw = w.post(t, forgePRThreadPath, fj, map[string]any{"run_id": "run-fj", "repo": "acme/widgets", "number": 7})
	th = runReadThreadResponse{}
	_ = json.Unmarshal([]byte(raw), &th)
	if code != http.StatusOK || len(th.Comments) != 1 || th.Comments[0].Body != "lgtm" {
		t.Fatalf("Forgejo conversation = %d %s, want its one comment", code, raw)
	}
}
