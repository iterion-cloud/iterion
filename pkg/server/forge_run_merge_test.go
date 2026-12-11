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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The merge-gesture witnesses (step 10, slice S2c). Each drives the real
// handler behind the production route and auth exemption, the real grant
// registry, the real GitHub App mint and the real provider clients, against a
// fake forge as strict as the API it stands for: a GitHub token minted without
// the permission an operation needs, or for another repository, is refused; a
// pinned mutation on a moved head is refused; mergeStateStatus is served only
// under its preview media type.

// mergeSHA is the head the fake pull request #7 carries by default.
const mergeSHA = "89abcdef0123456789abcdef0123456789abcdef"

// mergeForge is that forge: GitHub (/api/v3 REST for the mint, /api/graphql)
// and GitLab (/api/v4) on one origin, and elsewhere, another origin that
// records whatever reaches it.
type mergeForge struct {
	srv, elsewhere *httptest.Server

	mu     sync.Mutex
	tokens map[string]mintedTokenRecord
	mints  []mintedTokenRecord
	// requests are every forge request but the mint; mutations the ones that
	// change the forge, with what they carried.
	requests, mutations, leaked []string
	redirect                    bool

	// The pull request #7 of acme/widgets.
	head, state, mergeable, status string
	armed, queued, queueBase       bool
	// methods are the repository's allowed merge methods.
	methods []string
}

func newMergeForge(t *testing.T) *mergeForge {
	t.Helper()
	f := &mergeForge{tokens: map[string]mintedTokenRecord{}, head: mergeSHA, state: "OPEN", mergeable: "MERGEABLE",
		status: "CLEAN", methods: []string{"merge", "squash"}}
	reply := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	gqlErr := func(w http.ResponseWriter, typ, msg string) {
		reply(w, http.StatusOK, map[string]any{"data": nil, "errors": []map[string]any{{"type": typ, "message": msg}}})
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
		tok := fmt.Sprintf("ghs_merge_%d", len(f.mints))
		f.tokens[tok] = rec
		f.mu.Unlock()
		reply(w, http.StatusCreated, map[string]any{"token": tok, "expires_at": "2099-01-01T00:00:00Z", "permissions": rec.Permissions})
	})
	// record notes the request and, in redirect mode, sends it elsewhere;
	// false means it answered.
	record := func(w http.ResponseWriter, r *http.Request) bool {
		f.mu.Lock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		redirect := f.redirect
		f.mu.Unlock()
		if redirect {
			// 302: a client follows it for a POST too (as a GET), where a
			// 307 on a body it cannot replay would stop at the forge.
			http.Redirect(w, r, f.elsewhere.URL+r.URL.RequestURI(), http.StatusFound)
			return false
		}
		return true
	}
	mux.HandleFunc("POST /api/graphql", func(w http.ResponseWriter, r *http.Request) {
		if !record(w, r) {
			return
		}
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		q := req.Query
		var perms []string
		switch {
		case strings.Contains(q, "mergePullRequest("):
			perms = []string{"contents:write", "pull_requests:write"}
		case strings.Contains(q, "enqueuePullRequest("), strings.Contains(q, "dequeuePullRequest("), strings.Contains(q, "disablePullRequestAutoMerge("):
			perms = []string{"pull_requests:write"}
		case strings.Contains(q, "mergeQueue("):
			perms = []string{"contents:read"}
		default:
			perms = []string{"pull_requests:read"}
		}
		f.mu.Lock()
		rec, ok := f.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		f.mu.Unlock()
		if !ok {
			reply(w, http.StatusUnauthorized, map[string]any{"message": "Bad credentials"})
			return
		}
		if name, _ := req.Variables["name"].(string); name != "" && !slices.Contains(rec.Repositories, name) {
			gqlErr(w, "NOT_FOUND", "Could not resolve to a Repository with the name 'acme/"+name+"'.")
			return
		}
		for _, p := range perms {
			pn, level, _ := strings.Cut(p, ":")
			if permRankTest(rec.Permissions[pn]) < permRankTest(level) {
				gqlErr(w, "FORBIDDEN", "Resource not accessible by integration")
				return
			}
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		mutate := func(op string) {
			f.mutations = append(f.mutations, fmt.Sprintf("%s id=%v method=%v oid=%v", op, req.Variables["id"], req.Variables["method"], req.Variables["oid"]))
		}
		stale := func() bool {
			if oid, _ := req.Variables["oid"].(string); oid != f.head {
				gqlErr(w, "UNPROCESSABLE", "Head sha was not equal to expected head oid")
				return true
			}
			return false
		}
		switch {
		case strings.Contains(q, "mergeStateStatus"):
			if r.Header.Get("Accept") != "application/vnd.github.merge-info-preview+json" {
				gqlErr(w, "", "The field `mergeStateStatus` is only available as part of the merge-info preview")
				return
			}
			pr := map[string]any{"id": "PR_7", "state": f.state, "isDraft": false, "headRefOid": f.head, "baseRefName": "main",
				"mergeable": f.mergeable, "mergeStateStatus": f.status, "autoMergeRequest": nil, "mergeQueueEntry": nil}
			if f.armed {
				pr["autoMergeRequest"] = map[string]any{"enabledAt": "2026-12-08T00:00:00Z", "mergeMethod": "SQUASH", "enabledBy": map[string]any{"login": "iterion-forge-x[bot]"}}
			}
			if f.queued {
				pr["mergeQueueEntry"] = map[string]any{"position": 2, "state": "QUEUED"}
			}
			reply(w, http.StatusOK, map[string]any{"data": map[string]any{"repository": map[string]any{
				"mergeCommitAllowed": slices.Contains(f.methods, "merge"), "squashMergeAllowed": slices.Contains(f.methods, "squash"),
				"rebaseMergeAllowed": slices.Contains(f.methods, "rebase"), "pullRequest": pr}}})
		case strings.Contains(q, "mergeQueue("):
			var mq any
			if f.queueBase {
				mq = map[string]any{"id": "MQ_main"}
			}
			reply(w, http.StatusOK, map[string]any{"data": map[string]any{"repository": map[string]any{"mergeQueue": mq}}})
		case strings.Contains(q, "mergePullRequest("):
			if stale() {
				return
			}
			mutate("mergePullRequest")
			f.state = "MERGED"
			reply(w, http.StatusOK, map[string]any{"data": map[string]any{"mergePullRequest": map[string]any{"clientMutationId": nil}}})
		case strings.Contains(q, "enqueuePullRequest("):
			if stale() {
				return
			}
			mutate("enqueuePullRequest")
			f.queued = true
			reply(w, http.StatusOK, map[string]any{"data": map[string]any{"enqueuePullRequest": map[string]any{"clientMutationId": nil}}})
		case strings.Contains(q, "dequeuePullRequest("):
			mutate("dequeuePullRequest")
			f.queued = false
			reply(w, http.StatusOK, map[string]any{"data": map[string]any{"dequeuePullRequest": map[string]any{"clientMutationId": nil}}})
		case strings.Contains(q, "disablePullRequestAutoMerge("):
			mutate("disablePullRequestAutoMerge")
			f.armed = false
			reply(w, http.StatusOK, map[string]any{"data": map[string]any{"disablePullRequestAutoMerge": map[string]any{"clientMutationId": nil}}})
		default:
			reply(w, http.StatusOK, map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"id": "PR_7"}}}})
		}
	})
	// GitLab, called with the connection's own token.
	gl := func(pattern string, h func(w http.ResponseWriter, r *http.Request, body map[string]any)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if !record(w, r) {
				return
			}
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			f.mu.Lock()
			defer f.mu.Unlock()
			if r.Method != http.MethodGet {
				f.mutations = append(f.mutations, r.Method+" "+r.URL.Path+" "+string(raw))
			}
			h(w, r, body)
		})
	}
	gl("GET /api/v4/projects/{id}/merge_requests/{iid}", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		detailed := "not_approved"
		if f.status == "CLEAN" {
			detailed = "mergeable"
		}
		state := "opened"
		if f.state == "MERGED" {
			state = "merged"
		}
		reply(w, http.StatusOK, map[string]any{"state": state, "sha": f.head, "target_branch": "main", "detailed_merge_status": detailed,
			"merge_when_pipeline_succeeds": f.armed, "merge_user": map[string]any{"username": "iterion"}})
	})
	gl("GET /api/v4/projects/{id}", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		reply(w, http.StatusOK, map[string]any{"squash_option": "default_off", "merge_trains_enabled": f.queueBase})
	})
	gl("GET /api/v4/projects/{id}/merge_trains/merge_requests/{iid}", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		if !f.queued {
			reply(w, http.StatusNotFound, map[string]any{"message": "404 Not found"})
			return
		}
		reply(w, http.StatusOK, map[string]any{"status": "fresh"})
	})
	gl("PUT /api/v4/projects/{id}/merge_requests/{iid}/merge", func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		if body["sha"] != f.head {
			reply(w, http.StatusConflict, map[string]any{"message": "SHA does not match HEAD of source branch"})
			return
		}
		f.state = "MERGED"
		reply(w, http.StatusOK, map[string]any{"state": "merged"})
	})
	gl("POST /api/v4/projects/{id}/merge_trains/merge_requests/{iid}", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		f.queued = true
		reply(w, http.StatusCreated, map[string]any{"status": "idle"})
	})
	gl("POST /api/v4/projects/{id}/merge_requests/{iid}/cancel_merge_when_pipeline_succeeds", func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		f.armed, f.queued = false, false
		reply(w, http.StatusCreated, map[string]any{"state": "opened"})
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
		reply(w, http.StatusOK, map[string]any{"data": map[string]any{}})
	}))
	t.Cleanup(f.elsewhere.Close)
	return f
}

func (f *mergeForge) set(fn func(f *mergeForge)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *mergeForge) snapshot() (mints []mintedTokenRecord, requests, mutations, leaked []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.mints), slices.Clone(f.requests), slices.Clone(f.mutations), slices.Clone(f.leaked)
}

// mergeWorld is a cloud-shaped server built through New: team1's GitHub App
// connection conn1, its GitLab (conn-gl) and Forgejo (conn-fj) token
// connections, on the fake forge, with a run store and a public URL.
type mergeWorld struct {
	s    *Server
	f    *mergeForge
	runs store.RunStore
}

func newMergeWorld(t *testing.T) *mergeWorld {
	t.Helper()
	f := newMergeForge(t)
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
	return &mergeWorld{s: s, f: f, runs: rs}
}

// greenVerdict is the gate verdict publish-review records on a grant whose
// gate posted success on sha.
func greenVerdict(sha string) *gateVerdict {
	return &gateVerdict{SHA: sha, Context: "vetty/dependency-guard", State: string(forge.CommitStateSuccess), At: time.Now().UTC()}
}

// grant registers g (defaults: team1, conn1, acme/widgets, pull request #7,
// a green verdict on mergeSHA) under a fresh token bound to run runID, and
// records run runID holding it with trust.
func (w *mergeWorld) grant(t *testing.T, runID string, trust store.RunTrust, g ForgePublishGrant) string {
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
		g.Bot = "dep-update-guard"
	}
	if g.PullNumber == 0 && !g.NoPullRequest {
		g.PullNumber = 7
	}
	if g.RunIDs == nil {
		g.RunIDs = []string{runID}
	}
	token := "grant-" + runID
	if err := w.s.forgePublishTokens.Register(token, g); err != nil {
		t.Fatal(err)
	}
	run, err := w.runs.CreateRun(context.Background(), runID, "merger", map[string]any{forgePublishVarToken: token})
	if err != nil {
		t.Fatal(err)
	}
	run.Trust = trust
	if err := w.runs.SaveRun(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	return token
}

func (w *mergeWorld) post(t *testing.T, path, token string, body any) (int, map[string]any, string) {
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

func (w *mergeWorld) assertForgeUntouched(t *testing.T) {
	t.Helper()
	if mints, requests, _, leaked := w.f.snapshot(); len(mints) != 0 || len(requests) != 0 || len(leaked) != 0 {
		t.Fatalf("the forge was called (mints %v, requests %v, elsewhere %v); the refusal must come before any forge call", mints, requests, leaked)
	}
}

func (w *mergeWorld) assertNoMutation(t *testing.T) {
	t.Helper()
	if _, _, mutations, leaked := w.f.snapshot(); len(mutations) != 0 || len(leaked) != 0 {
		t.Fatalf("the forge was changed (%v, elsewhere %v); the refusal must come before any mutation", mutations, leaked)
	}
}

// mergeCall is one gesture, for the table tests.
type mergeCall struct {
	name, path, capability string
	// prepare puts the fake forge in the state the gesture acts on.
	prepare func(f *mergeForge)
	// mutation is the GraphQL mutation the gesture lands as.
	mutation string
	perms    map[string]string
}

var mergeCalls = []mergeCall{
	{"merge-now", forgeMergeNowPath, publishCapMergeNow, func(*mergeForge) {}, "mergePullRequest",
		map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read"}},
	{"merge-enqueue", forgeMergeEnqueuePath, publishCapMergeEnqueue, func(f *mergeForge) { f.queueBase = true }, "enqueuePullRequest",
		map[string]string{"contents": "read", "pull_requests": "write", "metadata": "read"}},
	{"merge-dequeue", forgeMergeDequeuePath, publishCapMergeDequeue, func(f *mergeForge) { f.queueBase, f.queued = true, true }, "dequeuePullRequest",
		map[string]string{"contents": "read", "pull_requests": "write", "metadata": "read"}},
	{"merge-disarm", forgeMergeDisarmPath, publishCapMergeDisarm, func(f *mergeForge) { f.armed = true }, "disablePullRequestAutoMerge",
		map[string]string{"contents": "read", "pull_requests": "write", "metadata": "read"}},
}

func mergeBody(extra map[string]any) map[string]any {
	b := map[string]any{"repo": "acme/widgets", "number": 7, "sha": mergeSHA}
	maps.Copy(b, extra)
	return b
}

// ---------------------------------------------------------------------------
// The vocabulary and the mint.

// Every gesture is a MUTATION the kill switch strips, and a run write a grant
// loses once its runs are over; an armed grant names each gesture's endpoint.
//
// Mutation witnessed: publishCapMergeNow added to readCapabilities → red.
// Mutation witnessed: publishCapMergeDisarm dropped from runWriteCapabilities
// → red.
func TestRunMerge_TheGesturesAreMutationsTheKillSwitchStrips(t *testing.T) {
	for _, c := range mergeGestureCapabilities {
		if !mutatingCapability(c) {
			t.Fatalf("%s is counted a read: the kill switch would keep a merge gesture", c)
		}
		if !slices.Contains(runWriteCapabilities, c) {
			t.Fatalf("%s is not a run write: a grant would keep it after its runs are over", c)
		}
	}
	w := newMergeWorld(t)
	caps := append(slices.Clone(mergeGestureCapabilities), publishCapGateHistoryRead)
	vars, minted, err := w.s.registerRunGrant(context.Background(), ForgePublishGrant{TeamID: "team1", ConnectionID: "conn1", Repo: "acme/widgets", PullNumber: 7,
		Capabilities: caps}, "github.example", forge.ProviderGitHub, map[string]string{publishMutationKillSwitchVar: "false"}, "https://iterion.example")
	if err != nil || minted == "" {
		t.Fatalf("registerRunGrant = (%q, %v)", minted, err)
	}
	if g, _ := w.s.forgePublishTokens.lookup(string(minted)); !slices.Equal(g.Capabilities, []string{publishCapGateHistoryRead}) {
		t.Fatalf("a disarmed repository's grant carries %v, want the read alone", g.Capabilities)
	}
	names := []string{forgePublishVarMergeNow, forgePublishVarMergeEnqueue, forgePublishVarMergeDequeue, forgePublishVarMergeDisarm}
	for _, name := range names {
		if vars[name] != "" {
			t.Fatalf("var %s = %q on a disarmed grant", name, vars[name])
		}
	}
	vars, _, _ = w.s.registerRunGrant(context.Background(), ForgePublishGrant{TeamID: "team1", ConnectionID: "conn1", Repo: "acme/widgets", PullNumber: 7,
		Capabilities: caps}, "github.example", forge.ProviderGitHub, map[string]string{}, "https://iterion.example")
	for i, name := range names {
		if want := "https://iterion.example" + mergeCalls[i].path; vars[name] != want {
			t.Fatalf("var %s = %q on an armed grant, want %q", name, vars[name], want)
		}
	}
}

// The merge scope at write mints the gestures, on a pull-request lane only:
// a grant bound to no pull request has nothing to merge.
//
// Mutation witnessed: the pull-request lane check removed from
// mergeGestureCapabilitiesOf → red.
// Mutation witnessed: mergeGestureCapabilitiesOf left out of
// pullRequestGrantCapabilitiesFor → red.
func TestRunMerge_TheMergeScopeMintsTheGesturesOnThePullRequestLaneOnly(t *testing.T) {
	m := func(scopes map[string]string) *bundle.Manifest {
		return &bundle.Manifest{Forge: &bundle.ForgeRequirements{TokenScopes: scopes}}
	}
	all := slices.Sorted(slices.Values(mergeGestureCapabilities))
	for _, tc := range []struct {
		name   string
		scopes map[string]string
		pull   bool
		want   []string
	}{
		{"merge write, pull lane", map[string]string{"merge": "write"}, true, all},
		{"merge write, repo lane", map[string]string{"merge": "write"}, false, nil},
		{"merge read, pull lane", map[string]string{"merge": "read"}, true, nil},
		{"no merge, pull lane", map[string]string{"pull_requests": "write", "repository": "write"}, true, nil},
	} {
		if got := mergeGestureCapabilitiesOf(m(tc.scopes), tc.pull); !slices.Equal(got, tc.want) {
			t.Fatalf("%s: mergeGestureCapabilitiesOf = %v, want %v", tc.name, got, tc.want)
		}
	}
	if got := mergeGestureCapabilitiesOf(nil, true); got != nil {
		t.Fatalf("a nil manifest mints %v", got)
	}
	// The catalogue's gitops-warden declares merge at write.
	dw := newDispatchWorld(t)
	got := dw.s.pullRequestGrantCapabilitiesFor(context.Background(), "team1", "gitops-warden")
	for _, c := range mergeGestureCapabilities {
		if !slices.Contains(got, c) {
			t.Fatalf("a pull-request launch of gitops-warden (merge at write) carries %v, missing %s", got, c)
		}
	}
	_, minted, err := dw.s.injectRepoGrant(context.Background(), "team1", "", "gitops-warden", hostOfURL(dw.f.srv.URL), "acme/widgets", map[string]string{}, nil, store.RunTrustDefault)
	if err != nil {
		t.Fatal(err)
	}
	if g, ok := dw.s.forgePublishTokens.lookup(string(minted)); ok && slices.ContainsFunc(g.Capabilities, func(c string) bool { return slices.Contains(mergeGestureCapabilities, c) }) {
		t.Fatalf("a repo-lane grant of gitops-warden carries %v: a grant bound to no pull request has nothing to merge", g.Capabilities)
	}
}

// ---------------------------------------------------------------------------
// The refusals, each before any forge call.

// A grant without the gesture's capability is refused, on every gesture —
// the publish verdict's merge (arming) capability included.
//
// Mutation witnessed: the capability check removed from
// authorizeScheduleGrantCall → red on every gesture.
func TestRunMerge_AMissingCapabilityIsRefused(t *testing.T) {
	for _, c := range mergeCalls {
		t.Run(c.name, func(t *testing.T) {
			w := newMergeWorld(t)
			others := slices.DeleteFunc(slices.Clone(mergeGestureCapabilities), func(x string) bool { return x == c.capability })
			tok := w.grant(t, "run-1", store.RunTrustDefault, ForgePublishGrant{Capabilities: append(others, publishCapMerge), Verdict: greenVerdict(mergeSHA)})
			code, out, raw := w.post(t, c.path, tok, mergeBody(nil))
			if code != http.StatusForbidden || codeOf(out) != runWriteRefusedNoCapability {
				t.Fatalf("%s without %s = %d %s, want 403 %s", c.name, c.capability, code, raw, runWriteRefusedNoCapability)
			}
			w.assertForgeUntouched(t)
		})
	}
}

// A gesture acts on the grant's pull request only: another number is refused,
// and so is a grant a pre-binding record left at zero.
//
// Mutation witnessed: serveMergeGesture binding the call to no pull request
// (number func returning 0) → red on every gesture.
func TestRunMerge_AnotherPullRequestIsRefused(t *testing.T) {
	for _, c := range mergeCalls {
		t.Run(c.name, func(t *testing.T) {
			w := newMergeWorld(t)
			tok := w.grant(t, "run-1", store.RunTrustDefault, ForgePublishGrant{Capabilities: []string{c.capability}, Verdict: greenVerdict(mergeSHA)})
			code, out, raw := w.post(t, c.path, tok, mergeBody(map[string]any{"number": 8}))
			if code != http.StatusForbidden || codeOf(out) != runWriteRefusedPull {
				t.Fatalf("%s on #8 with a grant on #7 = %d %s, want 403 %s", c.name, code, raw, runWriteRefusedPull)
			}
			w.assertForgeUntouched(t)
		})
	}
}

// An untrusted run never acts through a grant, whatever the grant carries.
//
// Mutation witnessed: the runOwnsGrant check removed from
// authorizeScheduleGrantCall → red on every gesture.
func TestRunMerge_AnUntrustedRunIsRefused(t *testing.T) {
	for _, c := range mergeCalls {
		t.Run(c.name, func(t *testing.T) {
			w := newMergeWorld(t)
			tok := w.grant(t, "run-u", store.RunTrustFork, ForgePublishGrant{Capabilities: []string{c.capability}, Verdict: greenVerdict(mergeSHA)})
			code, out, raw := w.post(t, c.path, tok, mergeBody(nil))
			if code != http.StatusForbidden || codeOf(out) != grantUntrustedRunReason {
				t.Fatalf("%s by an untrusted run = %d %s, want 403 %s", c.name, code, raw, grantUntrustedRunReason)
			}
			w.assertForgeUntouched(t)
		})
	}
}

// A run that is over acts no more through its grant.
//
// Mutation witnessed: the runIsOver check removed from
// authorizeScheduleGrantCall → red on every gesture.
func TestRunMerge_ARunThatIsOverIsRefused(t *testing.T) {
	for _, c := range mergeCalls {
		t.Run(c.name, func(t *testing.T) {
			w := newMergeWorld(t)
			tok := w.grant(t, "run-1", store.RunTrustDefault, ForgePublishGrant{Capabilities: []string{c.capability}, Verdict: greenVerdict(mergeSHA)})
			run, err := w.runs.LoadRun(context.Background(), "run-1")
			if err != nil {
				t.Fatal(err)
			}
			run.Status = store.RunStatusFinished
			if err := w.runs.SaveRun(context.Background(), run); err != nil {
				t.Fatal(err)
			}
			code, out, raw := w.post(t, c.path, tok, mergeBody(nil))
			if code != http.StatusForbidden || codeOf(out) != runWriteRefusedRunOver {
				t.Fatalf("%s by a finished run = %d %s, want 403 %s", c.name, code, raw, runWriteRefusedRunOver)
			}
			w.assertForgeUntouched(t)
		})
	}
}

// A gesture names the full head it was decided on.
//
// Mutation witnessed: the full-sha check removed from serveMergeGesture → red.
func TestRunMerge_AGestureNamesAFullHeadSHA(t *testing.T) {
	for _, c := range mergeCalls {
		t.Run(c.name, func(t *testing.T) {
			w := newMergeWorld(t)
			tok := w.grant(t, "run-1", store.RunTrustDefault, ForgePublishGrant{Capabilities: []string{c.capability}, Verdict: greenVerdict(mergeSHA[:12])})
			code, out, raw := w.post(t, c.path, tok, mergeBody(map[string]any{"sha": mergeSHA[:12]}))
			if code != http.StatusBadRequest || codeOf(out) != runWriteRefusedBadRequest {
				t.Fatalf("%s with a short sha = %d %s, want 400 %s", c.name, code, raw, runWriteRefusedBadRequest)
			}
			w.assertForgeUntouched(t)
		})
	}
}

// A gesture runs on the head it was decided on: a pull request whose head
// moved is refused before any mutation, never retargeted.
//
// Mutation witnessed: the head comparison removed from serveMergeGesture →
// red on every gesture (the fake forge's own pin refuses merge-now and
// enqueue later, typed the same, so those two are witnessed by the absence
// of any mutation request).
func TestRunMerge_AMovedHeadIsRefused(t *testing.T) {
	for _, c := range mergeCalls {
		t.Run(c.name, func(t *testing.T) {
			w := newMergeWorld(t)
			w.f.set(c.prepare)
			w.f.set(func(f *mergeForge) { f.head = strings.Repeat("f", 40) })
			tok := w.grant(t, "run-1", store.RunTrustDefault, ForgePublishGrant{Capabilities: []string{c.capability}, Verdict: greenVerdict(mergeSHA)})
			code, out, raw := w.post(t, c.path, tok, mergeBody(nil))
			if code != http.StatusConflict || codeOf(out) != runMergeHeadMoved {
				t.Fatalf("%s on a moved head = %d %s, want 409 %s", c.name, code, raw, runMergeHeadMoved)
			}
			_, requests, _, _ := w.f.snapshot()
			w.assertNoMutation(t)
			if n := len(requests); n > 2 {
				t.Fatalf("%s on a moved head reached the forge %d times (%v): the state read alone is allowed", c.name, n, requests)
			}
		})
	}
}

// merge-now and merge-enqueue follow the gate verdict this grant posted: none,
// one on another head, or one not green is refused before any forge call.
// dequeue and disarm take a commitment down and need none.
//
// Mutations witnessed: needsGreenVerdict false on mergeNowGesture → red
// (merge-now cases); false on mergeEnqueueGesture → red (enqueue cases); the
// verdict sha comparison removed → red ("another head"); the verdict state
// check removed → red ("red verdict").
func TestRunMerge_AMergeFollowsTheGrantsGreenVerdictOnTheHead(t *testing.T) {
	for _, c := range mergeCalls[:2] {
		for _, tc := range []struct {
			name    string
			verdict *gateVerdict
		}{
			{"no verdict", nil},
			{"another head", greenVerdict(strings.Repeat("e", 40))},
			{"red verdict", &gateVerdict{SHA: mergeSHA, Context: "vetty/dependency-guard", State: string(forge.CommitStateFailure)}},
		} {
			t.Run(c.name+"/"+tc.name, func(t *testing.T) {
				w := newMergeWorld(t)
				w.f.set(c.prepare)
				tok := w.grant(t, "run-1", store.RunTrustDefault, ForgePublishGrant{Capabilities: []string{c.capability}, Verdict: tc.verdict})
				code, out, raw := w.post(t, c.path, tok, mergeBody(nil))
				if code != http.StatusConflict || codeOf(out) != runMergeNoGreenVerdict {
					t.Fatalf("%s with %s = %d %s, want 409 %s", c.name, tc.name, code, raw, runMergeNoGreenVerdict)
				}
				w.assertForgeUntouched(t)
			})
		}
	}
	for _, c := range mergeCalls[2:] {
		t.Run(c.name+"/no verdict needed", func(t *testing.T) {
			w := newMergeWorld(t)
			w.f.set(c.prepare)
			tok := w.grant(t, "run-1", store.RunTrustDefault, ForgePublishGrant{Capabilities: []string{c.capability}})
			if code, _, raw := w.post(t, c.path, tok, mergeBody(nil)); code != http.StatusOK {
				t.Fatalf("%s without a verdict = %d %s, want 200: a take-down needs no green gate", c.name, code, raw)
			}
		})
	}
}

// merge-now merges what the forge would merge now and nothing else: a pull
// request the forge still blocks, a base behind a merge queue, a method the
// repository does not allow, a closed pull request — each refused before any
// mutation.
//
// Mutations witnessed (one per case): the mergeable check removed → red
// ("blocked"); the merge-queue check removed → red ("queue base"); a named
// method not checked against the allowed ones → red ("method not allowed");
// the open-state check removed → red ("merged").
func TestRunMerge_MergeNowRefusesWhatTheForgeWouldNotMergeNow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		state  func(f *mergeForge)
		method string
		code   string
	}{
		{"blocked", func(f *mergeForge) { f.status = "BLOCKED" }, "", runMergeNotMergeable},
		{"queue base", func(f *mergeForge) { f.queueBase = true }, "", runMergeQueueRequired},
		{"method not allowed", func(*mergeForge) {}, "rebase", runMergeMethodRefused},
		{"merged", func(f *mergeForge) { f.state = "MERGED" }, "", runMergePullNotOpen},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newMergeWorld(t)
			w.f.set(tc.state)
			tok := w.grant(t, "run-1", store.RunTrustDefault, ForgePublishGrant{Capabilities: []string{publishCapMergeNow}, Verdict: greenVerdict(mergeSHA)})
			code, out, raw := w.post(t, forgeMergeNowPath, tok, mergeBody(map[string]any{"method": tc.method}))
			if code != http.StatusConflict || codeOf(out) != tc.code {
				t.Fatalf("merge-now, %s = %d %s, want 409 %s", tc.name, code, raw, tc.code)
			}
			w.assertNoMutation(t)
		})
	}
}

// merge-now merges pinned to the sha, with the method named or the first the
// repository allows of squash, merge, rebase.
//
// Mutation witnessed: MergePullNow sending no expectedHeadOid → red (the
// forge refuses the unpinned merge).
func TestRunMerge_MergeNowMergesPinnedWithAnAllowedMethod(t *testing.T) {
	for _, tc := range []struct {
		named, want string
	}{
		{"", "SQUASH"},
		{"merge", "MERGE"},
	} {
		t.Run("method="+tc.named, func(t *testing.T) {
			w := newMergeWorld(t)
			tok := w.grant(t, "run-1", store.RunTrustDefault, ForgePublishGrant{Capabilities: []string{publishCapMergeNow}, Verdict: greenVerdict(mergeSHA)})
			code, out, raw := w.post(t, forgeMergeNowPath, tok, mergeBody(map[string]any{"method": tc.named}))
			if code != http.StatusOK || out["done"] != true {
				t.Fatalf("merge-now = %d %s, want 200 done", code, raw)
			}
			_, _, mutations, _ := w.f.snapshot()
			want := "mergePullRequest id=PR_7 method=" + tc.want + " oid=" + mergeSHA
			if !slices.Equal(mutations, []string{want}) {
				t.Fatalf("mutations = %v, want [%s]", mutations, want)
			}
		})
	}
}

// Each gesture mints a token for the one call, narrowed to the grant's one
// repository: contents write for the merge alone, pull_requests write for
// every gesture.
//
// Mutation witnessed: merge-enqueue minting mergeNowPermissions → red.
// Mutation witnessed: merge-now minting mergeGesturePermissions → red (the
// forge refuses the merge, and the mint is not the merge set).
func TestRunMerge_EachGestureMintsANarrowTokenForTheOneRepository(t *testing.T) {
	for _, c := range mergeCalls {
		t.Run(c.name, func(t *testing.T) {
			w := newMergeWorld(t)
			w.f.set(c.prepare)
			tok := w.grant(t, "run-1", store.RunTrustDefault, ForgePublishGrant{Capabilities: []string{c.capability}, Verdict: greenVerdict(mergeSHA)})
			if code, _, raw := w.post(t, c.path, tok, mergeBody(nil)); code != http.StatusOK {
				t.Fatalf("%s = %d %s, want 200", c.name, code, raw)
			}
			mints, _, mutations, _ := w.f.snapshot()
			if len(mints) != 1 || !slices.Equal(mints[0].Repositories, []string{"widgets"}) || !maps.Equal(mints[0].Permissions, c.perms) {
				t.Fatalf("mints = %+v, want one, %v on [widgets]", mints, c.perms)
			}
			if len(mutations) != 1 || !strings.HasPrefix(mutations[0], c.mutation+" ") {
				t.Fatalf("mutations = %v, want one %s", mutations, c.mutation)
			}
		})
	}
}

// No gesture follows a forge redirect to another origin.
//
// Every GitHub call of a gesture is a GraphQL POST, which the forge transport
// never redirects (forge.DoHTTP), so this test does not tell the egress
// client from the plain one on that path: runGrantClientFor's egress client
// is witnessed by the run reads' and writes' GET hops
// (TestRunWrites_AWriteGoesThroughTheEgressClient), and the gestures share it.
func TestRunMerge_AGestureGoesThroughTheEgressClient(t *testing.T) {
	for _, c := range mergeCalls {
		t.Run(c.name, func(t *testing.T) {
			w := newMergeWorld(t)
			w.f.set(c.prepare)
			tok := w.grant(t, "run-1", store.RunTrustDefault, ForgePublishGrant{Capabilities: []string{c.capability}, Verdict: greenVerdict(mergeSHA)})
			w.f.set(func(f *mergeForge) { f.redirect = true })
			code, _, raw := w.post(t, c.path, tok, mergeBody(nil))
			if _, _, _, leaked := w.f.snapshot(); len(leaked) != 0 {
				t.Fatalf("%s: another origin received %v — a gesture left the connection's origins", c.name, leaked)
			}
			if code == http.StatusOK {
				t.Fatalf("%s through a redirect off the forge = 200 %s, want a failure", c.name, raw)
			}
		})
	}
}

// A take-down with nothing to take down answers done=false and changes
// nothing; an enqueue on a base without a queue is refused.
//
// Mutations witnessed: the not-armed short-circuit removed from
// mergeDisarmGesture → red (a disarm is sent); the not-queued short-circuit
// removed from mergeDequeueGesture → red; the no-queue check removed from
// mergeEnqueueGesture → red.
func TestRunMerge_TheQueueAndTheArmingAreReadBeforeTheyAreChanged(t *testing.T) {
	w := newMergeWorld(t)
	tok := w.grant(t, "run-1", store.RunTrustDefault, ForgePublishGrant{Capabilities: slices.Clone(mergeGestureCapabilities), Verdict: greenVerdict(mergeSHA)})
	for _, path := range []string{forgeMergeDisarmPath, forgeMergeDequeuePath} {
		code, out, raw := w.post(t, path, tok, mergeBody(nil))
		if code != http.StatusOK || out["done"] != false {
			t.Fatalf("%s with nothing to take down = %d %s, want 200 done=false", path, code, raw)
		}
	}
	code, out, raw := w.post(t, forgeMergeEnqueuePath, tok, mergeBody(nil))
	if code != http.StatusConflict || codeOf(out) != runMergeNoQueue {
		t.Fatalf("merge-enqueue on a base without a queue = %d %s, want 409 %s", code, raw, runMergeNoQueue)
	}
	w.assertNoMutation(t)
}

// The merge state is a read of the gate history, served under the preview
// media type its mergeStateStatus needs, on GitHub and GitLab alike, with a
// read-only token.
//
// Mutation witnessed: PullMergeState asking with the default media type → red
// (GitHub refuses mergeStateStatus). Mutation witnessed: serveMergeStateRead
// asserting forge.GateHistoryReader → red on GitLab (501).
func TestRunMerge_TheMergeStateIsAGateHistoryRead(t *testing.T) {
	for _, conn := range []string{"conn1", "conn-gl"} {
		t.Run(conn, func(t *testing.T) {
			w := newMergeWorld(t)
			w.f.set(func(f *mergeForge) { f.armed, f.queueBase, f.queued = true, true, true })
			tok := w.grant(t, "run-1", store.RunTrustDefault, ForgePublishGrant{ConnectionID: conn, Capabilities: []string{publishCapGateHistoryRead}})
			code, out, raw := w.post(t, forgeGateHistoryPath, tok, map[string]any{"repo": "acme/widgets", "number": 7, "kind": gateHistoryMergeState})
			if code != http.StatusOK {
				t.Fatalf("merge_state = %d %s, want 200", code, raw)
			}
			st, _ := out["merge_state"].(map[string]any)
			if st["head_sha"] != mergeSHA || st["state"] != "open" || st["mergeable"] != forge.MergeabilityMergeable ||
				st["auto_merge"] == nil || st["merge_queue"] != true || st["queue_entry"] == nil {
				t.Fatalf("merge_state = %s, want open, head %s, mergeable, armed, queued on a queue base", raw, mergeSHA)
			}
			if conn == "conn1" {
				mints, _, _, _ := w.f.snapshot()
				want := map[string]string{"contents": "read", "pull_requests": "read", "metadata": "read"}
				if len(mints) != 1 || !maps.Equal(mints[0].Permissions, want) {
					t.Fatalf("mints = %+v, want one read-only %v", mints, want)
				}
			}
			w.assertNoMutation(t)
		})
	}
}

// GitLab speaks the gestures with its merge endpoint pinned to the sha, its
// merge train, and the one cancel; Forgejo has none and answers 501.
//
// Mutation witnessed: gitlab MergePullNow omitting the sha → red.
func TestRunMerge_EachProviderGesturesWhereItCan(t *testing.T) {
	for _, c := range mergeCalls {
		t.Run("gitlab/"+c.name, func(t *testing.T) {
			w := newMergeWorld(t)
			w.f.set(c.prepare)
			tok := w.grant(t, "run-1", store.RunTrustDefault, ForgePublishGrant{ConnectionID: "conn-gl", Capabilities: []string{c.capability}, Verdict: greenVerdict(mergeSHA)})
			code, _, raw := w.post(t, c.path, tok, mergeBody(map[string]any{"method": map[bool]string{true: "merge"}[c.capability == publishCapMergeNow]}))
			if code != http.StatusOK {
				t.Fatalf("gitlab %s = %d %s, want 200", c.name, code, raw)
			}
			_, _, mutations, _ := w.f.snapshot()
			want := map[string]string{
				publishCapMergeNow:     "PUT /api/v4/projects/acme/widgets/merge_requests/7/merge " + `{"sha":"` + mergeSHA + `","squash":false}`,
				publishCapMergeEnqueue: "POST /api/v4/projects/acme/widgets/merge_trains/merge_requests/7 " + `{"sha":"` + mergeSHA + `"}`,
				publishCapMergeDequeue: "POST /api/v4/projects/acme/widgets/merge_requests/7/cancel_merge_when_pipeline_succeeds ",
				publishCapMergeDisarm:  "POST /api/v4/projects/acme/widgets/merge_requests/7/cancel_merge_when_pipeline_succeeds ",
			}[c.capability]
			if len(mutations) != 1 || !strings.HasPrefix(mutations[0], strings.TrimSpace(want)) {
				t.Fatalf("gitlab %s mutations = %v, want [%s]", c.name, mutations, want)
			}
		})
		t.Run("forgejo/"+c.name, func(t *testing.T) {
			w := newMergeWorld(t)
			tok := w.grant(t, "run-1", store.RunTrustDefault, ForgePublishGrant{ConnectionID: "conn-fj", Capabilities: []string{c.capability}, Verdict: greenVerdict(mergeSHA)})
			code, out, raw := w.post(t, c.path, tok, mergeBody(nil))
			if code != http.StatusNotImplemented || codeOf(out) != runWriteUnsupported {
				t.Fatalf("forgejo %s = %d %s, want 501 %s", c.name, code, raw, runWriteUnsupported)
			}
			w.assertNoMutation(t)
		})
	}
}
