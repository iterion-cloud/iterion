package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/cli"
	"github.com/iterion-cloud/iterion/pkg/dsl/ast"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/server"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Q05: a canary secret reaches the authorised executions and no persisted
// projection of an ACP run — the frames the peer reads, the store tree, the
// runner's working directory and its own log, the Studio API's run routes
// and run socket, `iterion report` — through a pause, a resume and a second
// visit replaying the node's persisted conversation.
func TestQ05ACPCanaryAbsentFromEveryPersistedProjection(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "success"
		if fail {
			name = "failure"
		}
		t.Run(name, func(t *testing.T) { checkQ05Projections(t, fail) })
	}
}

func checkQ05Projections(t *testing.T, fail bool) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	const tenant, owner, runID = "team-q05", "owner-q05", "run-q05"
	q := acptest.NewQ05(t, fail)
	q.CheckSearch(t)
	// ws gathers what each delivery leaves in its workspace.
	root, ws := t.TempDir(), t.TempDir()
	st, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := store.WithLeaseIdentity(store.WithIdentity(t.Context(), tenant, owner), tenant, "")
	body, err := ast.MarshalFile(parsertest.Parse("q05.bot", acptest.Q05Bot).File)
	if err != nil {
		t.Fatal(err)
	}
	// The canary is a tenant secret, sealed in a bundle each delivery opens.
	// The runner deletes the launch's bundle once the run pauses; the resume
	// carries one sealed afresh, as the server publishes it.
	bundles := secrets.NewMemoryRunSecretsStore()
	seal := func(ref string) []byte {
		sealed, dek := sealDekFixture(t, tenant, runID, secrets.RunBundle{GenericSecrets: map[string]string{"db": q.Canary}})
		if err := bundles.Put(ctx, secrets.RunSecretsRecord{ID: ref, TenantID: tenant, RunID: runID, KeyID: secrets.DEKKeyID, SealedBundle: sealed, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		return dek
	}
	pod := &q05PodLog{}
	r := &Runner{cfg: Config{Store: st, WorkDir: t.TempDir(), RunSecrets: bundles, SandboxOverride: "none", Logger: iterlog.New(iterlog.LevelDebug, pod),
		ACPProvidersFor: func(tenantID, id string) ([]acp.TurnProvider, error) {
			if tenantID != tenant || id != runID {
				t.Errorf("ACP resolver called for %q/%q", tenantID, id)
				return nil, nil
			}
			return []acp.TurnProvider{*q.Provider()}, nil
		}}, runWorkspaceSeam: gatherWorkspaces(t, ws)}
	preparedRunnerFixture(t, ctx, r, runID)

	// Each delivery goes through the runner's own executeRun, as a runner
	// pod takes a queued message: credentials, run log, executor, engine.
	launch := &queue.RunMessage{RunID: runID, TenantID: tenant, OwnerID: owner, WorkflowName: "wf", IRCompiled: body, SecretsRef: "q05-launch", BundleDEK: seal("q05-launch")}
	if err := r.executeRun(ctx, launch, nil, nil); !errors.Is(err, runtime.ErrRunPaused) {
		t.Fatalf("scenario broken: want a pause on the question, got %v", err)
	}
	paused, err := st.LoadRun(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	if paused.Status != store.RunStatusPausedWaitingHuman || paused.Checkpoint == nil || len(paused.Checkpoint.BackendConversation) == 0 {
		t.Fatalf("scenario broken: paused run status %s without its conversation", paused.Status)
	}
	atPause := scanQ05Tree(t, q, root, "at the pause")
	atPause.Require(t, "events.jsonl", "run.json", "run.json backend_conversation", "turn messages", "tool output blob", "interactions", "run.log")
	sweepQ05Studio(t, q, st, root, runID, "at the pause", false, q05RequiredRoutes[:len(q05RequiredRoutes)-1]...)
	resume := *launch
	resume.SecretsRef, resume.BundleDEK = "q05-resume", seal("q05-resume")
	resume.Resume = &queue.ResumeSpec{Answers: map[string]any{delegate.AskUserQuestionKey: acptest.Q05Answer}}
	if err := r.executeRun(ctx, &resume, nil, nil); err != nil {
		t.Fatalf("resume: %v", err)
	}
	done, err := st.LoadRun(t.Context(), runID)
	if err != nil || done.Status != store.RunStatusFinished {
		t.Fatalf("scenario broken: the run did not finish: %v", err)
	}
	atEnd := scanQ05Tree(t, q, root, "at the end")
	atEnd.Require(t, "events.jsonl", "run.json", "turn messages", "tool output blob", "interactions", "artifacts", "backend-sessions", "run.log")
	sweepQ05Studio(t, q, st, root, runID, "at the end", true, q05RequiredRoutes...)
	runLog, err := os.ReadFile(filepath.Join(root, "runs", runID, "run.log"))
	if err != nil {
		t.Fatal(err)
	}
	q.CheckRunLog(t, runLog)
	if found := q.Leak(pod.Bytes()); found != "" {
		t.Errorf("the runner's own log carries the canary (%s) at %v", found, q.LeakPaths(pod.Bytes()))
	}
	q.CheckWorkspace(t, ws)
	q.CheckPeerRequests(t)
	q.CheckQuotes(t, store.WithIdentity(t.Context(), tenant, owner), st, runID)
	events, err := st.LoadEvents(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	q.CheckToolErrors(t, events)
	reportPath := filepath.Join(t.TempDir(), "report.md")
	if err := cli.RunReport(cli.ReportOptions{StoreDir: root, RunID: runID, Output: reportPath}, &cli.Printer{W: io.Discard}); err != nil {
		t.Fatal(err)
	}
	var reportJSON bytes.Buffer
	if err := cli.RunReport(cli.ReportOptions{StoreDir: root, RunID: runID}, &cli.Printer{W: &reportJSON, Format: cli.OutputJSON}); err != nil {
		t.Fatal(err)
	}
	report, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string][]byte{"markdown": report, "json": reportJSON.Bytes()} {
		if !bytes.Contains(body, []byte("work")) {
			t.Fatalf("scenario broken: the %s report names no node", name)
		}
		if found := q.Leak(body); found != "" {
			t.Errorf("the %s report carries the canary (%s)", name, found)
		}
	}
}

// q05PodLog is the runner's own log, as a pod's stdout collects it.
type q05PodLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (p *q05PodLog) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.buf.Write(b)
}

func (p *q05PodLog) Bytes() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]byte(nil), p.buf.Bytes()...)
}

// scanQ05Tree reads every file under the store root, not only the run's
// directory, and returns the projection kinds it read.
func scanQ05Tree(t *testing.T, q *acptest.Q05, root, when string) acptest.Q05Coverage {
	t.Helper()
	seen := acptest.Q05Coverage{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		kind := q05Kind(filepath.ToSlash(rel))
		seen[kind]++
		if kind == "run.json" && bytes.Contains(body, []byte(`"backend_conversation"`)) {
			seen["run.json backend_conversation"]++
		}
		if found := q.Leak(body); found != "" {
			t.Errorf("%s: store file %s (%s) carries the canary (%s) at %v", when, rel, kind, found, q.LeakPaths(body))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return seen
}

var q05RunFile = regexp.MustCompile(`^runs/[^/]+/(.*)$`)

func q05Kind(rel string) string {
	m := q05RunFile.FindStringSubmatch(rel)
	if m == nil {
		return "store root"
	}
	p := m[1]
	switch {
	case p == "events.jsonl", p == "run.json", p == "run.log":
		return p
	case strings.HasPrefix(p, "turns/") && strings.HasSuffix(p, ".messages.json"):
		return "turn messages"
	case strings.HasPrefix(p, "turns/"):
		return "turns"
	case strings.HasPrefix(p, "tools/") && strings.HasSuffix(p, "/output"):
		return "tool output blob"
	case strings.HasPrefix(p, "tools/"):
		return "tool blob"
	case strings.HasPrefix(p, "interactions/"):
		return "interactions"
	case strings.HasPrefix(p, "artifacts/work/"):
		return "artifacts"
	case strings.HasPrefix(p, "backend-sessions/"):
		return "backend-sessions"
	}
	dir, _, _ := strings.Cut(p, "/")
	return dir
}

// q05SkippedRoutes are the run routes the sweep does not read, each with
// its reason: most serve the workspace an authorised effect wrote, or a live
// session, rather than a persisted projection, and by contract show what
// the effect produced.
var q05SkippedRoutes = map[string]string{
	"/api/runs/{id}/files":                     "workspace listing",
	"/api/runs/{id}/files/content":             "workspace file content",
	"/api/runs/{id}/files/diff":                "workspace diff",
	"/api/runs/{id}/workspace-files/{path...}": "workspace file content",
	"/api/runs/{id}/artifact-files":            "deliverable files the node wrote",
	"/api/runs/{id}/artifact-files/{path...}":  "deliverable file content",
	"/api/runs/{id}/commits":                   "repository commits",
	"/api/runs/{id}/commits/{sha}":             "repository commit",
	"/api/runs/{id}/commits/{sha}/diff":        "repository diff",
	"/api/runs/{id}/review/diff":               "repository diff",
	"/api/runs/{id}/nodes/{node}/diff":         "workspace diff of a node",
	"/api/runs/{id}/browser/cdp":               "live browser session",
	"/api/ws/runs/{id}/shell":                  "live shell in the run's workspace",
	"/api/admin/runs":                          "panics on a nil team store (pkg/server/admin_runs_routes.go:235) on a DisableAuth file-store server, a defect outside this witness",
}

// q05SocketRoute is the run socket: swept by sweepQ05RunSocket, not by GET.
const q05SocketRoute = "/api/ws/runs/{id}"

// q05RequiredRoutes must answer 200: they serve the projections the store
// scan reads from disk. The last one has no record before the node ends.
var q05RequiredRoutes = []string{
	"/api/runs/{id}",
	"/api/runs/{id}/events",
	"/api/runs/{id}/artifacts",
	"/api/runs/{id}/log",
	"/api/runs/{id}/tools/{toolUseID}/{kind}",
	"/api/runs/{id}/artifacts/{node}/{version}",
}

var q05RouteParam = regexp.MustCompile(`\{([^}]+)\}`)

// q05RunRoute reports whether a route is a run route: one with a `runs`
// path segment. Every route of one run (`…/runs/{id}…`) has one under any
// prefix, and so does a run collection (`/api/runs`, `/api/v1/runs/stats`);
// a segment that only contains the word does not.
func q05RunRoute(pattern string) bool {
	return slices.Contains(strings.Split(pattern, "/"), "runs")
}

// sweepQ05Studio reads every GET run route the server's live inventory
// (/api/routes) lists, filled from the store's own records, and scans each
// body; the run socket is opened and every frame scanned. What it enforces:
// each listed run route is swept, opened as the run socket, or skipped with
// a reason; a route with a parameter the sweep cannot fill, another socket
// under /api/ws/, a skipped route or the socket no longer listed, each
// fails the test. A route the inventory does not list, or one that serves a
// run without a `runs` path segment, is outside the sweep.
func sweepQ05Studio(t *testing.T, q *acptest.Q05, st *store.FilesystemRunStore, root, runID, when string, terminal bool, required ...string) {
	t.Helper()
	srv := server.New(server.Config{StoreDir: root, WorkDir: t.TempDir(), Bind: "127.0.0.1", SkipProjectRegistration: true, DisableAuth: true, RecoveryPassive: true}, iterlog.Nop())
	hs := httptest.NewServer(srv.Handler())
	defer func() {
		hs.Close()
		stop, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(stop)
	}()
	var inv struct {
		Routes []server.RouteInfo `json:"routes"`
	}
	if status, body := q05Get(t, hs.URL+"/api/routes"); status != http.StatusOK || json.Unmarshal(body, &inv) != nil {
		t.Fatalf("route inventory: HTTP %d", status)
	}
	values := q05RouteValues(t, st, runID)
	statuses := map[string]int{}
	served := map[string]bool{}
	for _, rt := range inv.Routes {
		if rt.Method != http.MethodGet && rt.Method != "" || !q05RunRoute(rt.Pattern) {
			continue
		}
		served[rt.Pattern] = true
		if _, skip := q05SkippedRoutes[rt.Pattern]; skip {
			continue
		}
		if rt.Pattern == q05SocketRoute {
			statuses[rt.Pattern] = sweepQ05RunSocket(t, q, hs.URL, st, root, runID, when, terminal)
			continue
		}
		if strings.HasPrefix(rt.Pattern, "/api/ws/") {
			t.Errorf("run socket %s is not opened by the sweep: open it with a websocket client or skip it with a reason", rt.Pattern)
			continue
		}
		urls := []string{rt.Pattern}
		for _, name := range q05RouteParam.FindAllStringSubmatch(rt.Pattern, -1) {
			fill, ok := values[name[1]]
			if !ok {
				t.Errorf("run route %s has a parameter {%s} the sweep cannot fill: sweep it or skip it with a reason", rt.Pattern, name[1])
				urls = nil
				break
			}
			var next []string
			for _, u := range urls {
				for _, v := range fill {
					next = append(next, strings.Replace(u, name[0], v, 1))
				}
			}
			urls = next
		}
		for _, u := range urls {
			status, body := q05Get(t, hs.URL+u)
			if prev, ok := statuses[rt.Pattern]; !ok || status == http.StatusOK || prev != http.StatusOK {
				statuses[rt.Pattern] = status
			}
			if found := q.Leak(body); found != "" {
				t.Errorf("%s: GET %s (HTTP %d) carries the canary (%s) at %v", when, u, status, found, q.LeakPaths(body))
			}
		}
	}
	for p := range q05SkippedRoutes {
		if !served[p] {
			t.Errorf("skipped run route %s is no longer served: drop it from the skip list", p)
		}
	}
	if !served[q05SocketRoute] {
		t.Errorf("the run socket %s is no longer served: update the sweep", q05SocketRoute)
	}
	for _, p := range required {
		if statuses[p] != http.StatusOK {
			t.Errorf("scenario broken %s: GET %s answered %d, want 200", when, p, statuses[p])
		}
	}
	var lines []string
	for p, s := range statuses {
		lines = append(lines, fmt.Sprintf("%d %s", s, p))
	}
	sort.Strings(lines)
	t.Logf("%s: swept %d run routes: %s", when, len(lines), strings.Join(lines, "; "))
}

// sweepQ05RunSocket opens the run socket as the Studio's run view does —
// subscribe with history replay, subscribe to the log from its start — and
// scans every frame until the socket has sent the snapshot, every stored
// event and the whole run log, and at the end the close of both streams.
// It returns 101, the upgrade's status.
func sweepQ05RunSocket(t *testing.T, q *acptest.Q05, base string, st *store.FilesystemRunStore, root, runID, when string, terminal bool) int {
	t.Helper()
	stored, err := st.LoadEvents(t.Context(), runID)
	if err != nil || len(stored) == 0 {
		t.Fatalf("scenario broken: %d stored events: %v", len(stored), err)
	}
	logInfo, err := os.Stat(filepath.Join(root, "runs", runID, "run.log"))
	if err != nil {
		t.Fatal(err)
	}
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(base, "http")+"/api/ws/runs/"+runID, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("%s: open the run socket: %v", when, err)
	}
	defer func() { _ = conn.Close() }()
	for _, sub := range []map[string]any{
		{"type": "subscribe", "payload": map[string]any{"replay_history": true}},
		{"type": "subscribe_logs", "payload": map[string]any{"from_offset": 0}},
	} {
		if err := conn.WriteJSON(sub); err != nil {
			t.Fatal(err)
		}
	}
	frames := map[string]int{}
	seqs := map[int64]bool{}
	var logEnd int64
	complete := func() bool {
		return frames["snapshot"] > 0 && len(seqs) >= len(stored) && logEnd >= logInfo.Size() &&
			(!terminal || frames["terminated"] > 0 && frames["log_terminated"] > 0)
	}
	// The deadline only bounds a broken scenario: the loop ends on the
	// condition, not on a quiet socket.
	deadline := time.Now().Add(30 * time.Second)
	for !complete() {
		if err := conn.SetReadDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("scenario broken %s: the run socket stopped before it sent the whole run (frames %v, %d of %d events, log %d of %d bytes): %v",
				when, frames, len(seqs), len(stored), logEnd, logInfo.Size(), err)
		}
		var env struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatalf("run socket frame is not JSON: %v", err)
		}
		frames[env.Type]++
		if found := q.Leak(raw); found != "" {
			t.Errorf("%s: a %s frame of the run socket carries the canary (%s) at %v", when, env.Type, found, q.LeakPaths(raw))
		}
		var events []q05Seq
		switch env.Type {
		case "event":
			events = make([]q05Seq, 1)
			_ = json.Unmarshal(env.Payload, &events[0])
		case "event_batch":
			_ = json.Unmarshal(env.Payload, &events)
		case "log_chunk":
			var chunk struct {
				Total int64 `json:"total"`
			}
			_ = json.Unmarshal(env.Payload, &chunk)
			logEnd = max(logEnd, chunk.Total)
		case "error":
			t.Errorf("%s: the run socket sent an error: %s", when, strings.ReplaceAll(string(env.Payload), q.Canary, "<canary>"))
		}
		for _, e := range events {
			seqs[e.Seq] = true
		}
	}
	t.Logf("%s: run socket frames %v, %d events, %d log bytes", when, frames, len(seqs), logEnd)
	return http.StatusSwitchingProtocols
}

// q05Seq is the sequence number of a run socket's event.
type q05Seq struct {
	Seq int64 `json:"seq"`
}

// q05RouteValues fills each route parameter from what the store recorded.
// A parameter with no record yet is filled with a value no record holds, so
// its handler still answers and is scanned.
func q05RouteValues(t *testing.T, st *store.FilesystemRunStore, runID string) map[string][]string {
	t.Helper()
	values := map[string][]string{
		"id":        {runID},
		"node":      {"work"},
		"name":      {"q05-none"},
		"missionID": {"q05-none"},
	}
	versions, err := st.ListArtifactVersions(t.Context(), runID, "work")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range versions {
		values["version"] = append(values["version"], fmt.Sprint(v.Version))
	}
	if len(versions) == 0 {
		values["version"] = []string{"0"}
	}
	events, err := st.LoadEvents(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	ids, kinds := map[string]bool{}, map[string]bool{}
	for _, e := range events {
		for k, v := range e.Data {
			ref, ok := v.(string)
			if kind, isRef := strings.CutSuffix(k, "_ref"); ok && isRef && (kind == "input" || kind == "output") {
				ids[ref], kinds[kind] = true, true
			}
		}
	}
	for id := range ids {
		values["toolUseID"] = append(values["toolUseID"], id)
	}
	for kind := range kinds {
		values["kind"] = append(values["kind"], kind)
	}
	for k, v := range values {
		if len(v) == 0 {
			delete(values, k)
		}
	}
	return values
}

func q05Get(t *testing.T, url string) (int, []byte) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, body
}
