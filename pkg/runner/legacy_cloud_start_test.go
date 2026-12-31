package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/dsl/ast"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/server/cloudpublisher"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// updateLegacyCloudStartGolden regenerates testdata/legacy_cloud_start.golden.json.
// Only ever run on a tree whose publisher and runner are the reference: the
// golden states what a legacy cloud run's launch and its runner's start
// write, so any move of them is reviewed as a diff.
var updateLegacyCloudStartGolden = flag.Bool("update-legacy-cloud-start-golden", false, "rewrite the legacy cloud-start golden")

// legacyStartVolatile are the values of a run document that differ on every
// launch and start, by path: the instants, the birth identity, the execution
// epoch and grant, this build's version and environment, the run store's
// identity, and what derives from the test's temporary directories. They are
// masked, so their presence stays compared.
var legacyStartVolatile = [][]string{
	{"created_at"}, {"updated_at"}, {"queued_at"}, {"started_at"}, {"finished_at"}, {"submission_attempt_at"},
	{"birth_id"}, {"execution_epoch"}, {"execution_grant_epoch"}, {"iterion_version"}, {"runner_version"}, {"launch_env"}, {"work_dir"},
	{"execution_context", "run_store", "id"}, {"execution_context", "run_store", "namespace"},
	{"execution_context", "workflow", "workflow_root"}, {"execution_context", "workspace", "workspace_id"},
	{"admission", "checked_at"}, {"attempts", "*", "id"}, {"attempts", "*", "started_at"},
}

// maskVolatile replaces the value at path in v, every element of a list at a
// "*", with "<volatile>" where it is present.
func maskVolatile(v any, path []string) {
	if len(path) == 0 {
		return
	}
	switch node := v.(type) {
	case map[string]any:
		child, ok := node[path[0]]
		if !ok {
			return
		}
		if len(path) == 1 {
			node[path[0]] = "<volatile>"
			return
		}
		maskVolatile(child, path[1:])
	case []any:
		if path[0] != "*" {
			return
		}
		for _, el := range node {
			maskVolatile(el, path[1:])
		}
	}
}

// runWritesStore is a filesystem store that records the run-document writes
// it receives, in order, each with whether its context carried the store's
// run data binding. It embeds the concrete store, so the publisher, the
// runner and the engine see each capability the store has.
type runWritesStore struct {
	*store.FilesystemRunStore
	mu     sync.Mutex
	writes []string
	bound  []string
}

func (s *runWritesStore) record(ctx context.Context, method string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes = append(s.writes, method)
	if _, ok := store.RunDataBindingFrom(ctx); ok {
		s.bound = append(s.bound, method)
	}
}

func (s *runWritesStore) recorded() (writes, bound []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.writes...), append([]string(nil), s.bound...)
}

func (s *runWritesStore) SaveRun(ctx context.Context, r *store.Run) error {
	s.record(ctx, "SaveRun")
	return s.FilesystemRunStore.SaveRun(ctx, r)
}

func (s *runWritesStore) SetRunnerVersion(ctx context.Context, id, version string) error {
	s.record(ctx, "SetRunnerVersion")
	return s.FilesystemRunStore.SetRunnerVersion(ctx, id, version)
}

func (s *runWritesStore) UpdateRunStatusIf(ctx context.Context, id string, status store.RunStatus, runErr string, from []store.RunStatus) (bool, error) {
	s.record(ctx, "UpdateRunStatusIf")
	return s.FilesystemRunStore.UpdateRunStatusIf(ctx, id, status, runErr, from)
}

func (s *runWritesStore) UpdateRunStatus(ctx context.Context, id string, status store.RunStatus, runErr string) error {
	s.record(ctx, "UpdateRunStatus")
	return s.FilesystemRunStore.UpdateRunStatus(ctx, id, status, runErr)
}

func (s *runWritesStore) UpdateRunOutcomeIf(ctx context.Context, id string, expected store.RunOutcomeExpectation, status store.RunStatus, runErr string, meta store.RunOutcomeMeta, from []store.RunStatus) (bool, string, error) {
	s.record(ctx, "UpdateRunOutcomeIf")
	return s.FilesystemRunStore.UpdateRunOutcomeIf(ctx, id, expected, status, runErr, meta, from)
}

func (s *runWritesStore) SetRunBudgetSnapshot(ctx context.Context, id string, b *store.RunBudget) error {
	s.record(ctx, "SetRunBudgetSnapshot")
	return s.FilesystemRunStore.SetRunBudgetSnapshot(ctx, id, b)
}

func (s *runWritesStore) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	s.record(ctx, "SaveCheckpoint")
	return s.FilesystemRunStore.SaveCheckpoint(ctx, id, cp)
}

func (s *runWritesStore) AppendEvent(ctx context.Context, id string, evt store.Event) (*store.Event, error) {
	s.record(ctx, "AppendEvent:"+string(evt.Type))
	return s.FilesystemRunStore.AppendEvent(ctx, id, evt)
}

// transportWorkflow compiles source as a launcher compiles it and as the
// runner decodes the queue message's IR.
func transportWorkflow(t *testing.T, source string) (*ir.Workflow, []byte) {
	t.Helper()
	pr := parsertest.Parse("main.bot", source)
	body, err := ast.MarshalFile(pr.File)
	if err != nil {
		t.Fatal(err)
	}
	wf, err := runview.DecodeTransportWorkflow(body)
	if err != nil {
		t.Fatalf("compile %q: %v", source, err)
	}
	return wf, body
}

// legacyCloudStart is what a legacy cloud run's launch and its runner's
// start leave: the run document, its volatile values masked, the types of
// its events, and the run-document writes in the order the store received
// them.
type legacyCloudStart struct {
	Record json.RawMessage `json:"record"`
	Events []string        `json:"events"`
	Writes []string        `json:"writes"`
}

// TestALegacyCloudRunStartsAsOnMain is the legacy half of Exact P8d: a run
// the real publisher births legacy (the filesystem store births legacy in
// every release build), picked up and started by the real runner through
// processOne's binding (bindPickedDelivery) and executeHoldingLease, writes
// the document, the events and the writes the golden states, which was
// generated on the tree before the change. No write of its execution carries
// the store's run data binding: only a protocol-1 run's delivery binds it.
// The launch states every fact the runner's engine stamps from the queue
// message (the shared projection, runtime.QueuedLaunchOptions), a budget ask,
// a public contract and a sandboxed workflow on a runner whose configuration
// overrides the sandbox. Its finished write compares the execution epoch.
func TestALegacyCloudRunStartsAsOnMain(t *testing.T) {
	t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st := &runWritesStore{FilesystemRunStore: fs}
	ctx := store.WithIdentity(context.Background(), "team-1", "u1")
	var delivery queue.RunMessage
	const image = "registry.example/sandbox@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	publisher := cloudpublisher.NewForTesting(cloudpublisher.Config{Store: st, Logger: iterlog.Nop(), SandboxImage: func(context.Context) string { return image }},
		func(_ context.Context, msg *queue.RunMessage) error {
			if err := msg.Validate(); err != nil {
				return err
			}
			body, err := json.Marshal(msg)
			if err != nil {
				return err
			}
			return json.Unmarshal(body, &delivery)
		})
	const source = "contract probe:\n  version: 1\n  effects:\n    writes_nothing:\n      description: \"Writes nothing\"\n\nworkflow main:\n  contract: probe\n  sandbox: auto\n  entry: done\n  budget:\n    max_cost_usd: 10\n    max_tokens: 400000\n    warn_tokens: 300000\n    max_iterations: 100\n"
	wf, _ := transportWorkflow(t, source)
	spec := runview.LaunchSpec{FilePath: "main.bot", Source: source, Permission: "auto", Budget: &ir.BudgetOverrides{MaxIterations: 50}}
	const id = "cloud-legacy"
	if _, err := publisher.SubmitLaunch(ctx, id, spec, wf, &runview.CompiledSource{Hash: "hash"}); err != nil {
		t.Fatalf("launch: %v", err)
	}
	r := &Runner{cfg: Config{Store: st, WorkDir: t.TempDir(), HeartbeatInterval: time.Minute, Logger: iterlog.Nop(), SandboxOverride: "none"}}
	pre := r.resolveDeliveryPreconditions(context.Background(), &delivery)
	if !pre.proceed {
		t.Fatalf("the pickup did not proceed: %+v", pre)
	}
	if pre.picked.Header().Protocol != store.HistoricalRunData {
		t.Fatalf("fixture: run picked under protocol %d, want a legacy birth", pre.picked.Header().Protocol)
	}
	runCtx, err := bindPickedDelivery(context.Background(), pre)
	if err != nil {
		t.Fatalf("processOne's binding of the delivery: %v", err)
	}
	leaseCtx, cancel := context.WithCancelCause(runCtx)
	defer cancel(nil)
	if err := r.executeHoldingLease(leaseCtx, cancel, &delivery, pre.preRun, &countingLease{}, nopProgress{}, nil); err != nil {
		t.Fatalf("the runner's start of a legacy cloud run: %v", err)
	}
	writes, bound := st.recorded()
	if len(bound) != 0 {
		t.Fatalf("a legacy run's writes carried the store's run data binding: %v", bound)
	}
	compareLegacyCloudStart(t, fs.Root(), id, writes)
}

// compareLegacyCloudStart compares what run id left on the filesystem store
// rooted at root, and the writes it received, with the golden, or rewrites
// it.
func compareLegacyCloudStart(t *testing.T, root, id string, writes []string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "runs", id, "run.json"))
	if err != nil {
		t.Fatalf("read the run document of %s: %v", id, err)
	}
	var record map[string]any
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatalf("decode the run document of %s: %v", id, err)
	}
	for _, path := range legacyStartVolatile {
		maskVolatile(record, path)
	}
	masked, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	events, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	evs, err := events.LoadEvents(store.WithIdentity(context.Background(), "team-1", "u1"), id)
	if err != nil {
		t.Fatalf("read the events of %s: %v", id, err)
	}
	got := legacyCloudStart{Record: json.RawMessage(masked), Writes: writes}
	for _, ev := range evs {
		got.Events = append(got.Events, string(ev.Type))
	}
	body, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	body = append(body, '\n')
	golden := filepath.Join("testdata", "legacy_cloud_start.golden.json")
	if *updateLegacyCloudStartGolden {
		if err := os.WriteFile(golden, body, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	if !bytes.Equal(body, want) {
		t.Fatalf("the legacy cloud run's launch and start left another document, events or writes than %s (-update-legacy-cloud-start-golden only on a reference tree):\n got: %s\nwant: %s", golden, body, want)
	}
}
