package mongo

import (
	"context"
	"maps"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// stampCountingStore is a Mongo store whose run-document writes are counted
// by method, apart those made under the engine's runResolveDoc: the frame of
// its post-birth stamp. It embeds the concrete store, so the engine sees
// each capability the store has.
type stampCountingStore struct {
	*Store
	mu    sync.Mutex
	stamp map[string]int
}

func (s *stampCountingStore) record(method string) {
	pcs := make([]uintptr, 128)
	frames := goruntime.CallersFrames(pcs[:goruntime.Callers(2, pcs)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, "pkg/runtime.(*Engine).runResolveDoc") {
			s.mu.Lock()
			if s.stamp == nil {
				s.stamp = map[string]int{}
			}
			s.stamp[method]++
			s.mu.Unlock()
			return
		}
		if !more {
			return
		}
	}
}

// fromStamp returns the writes made under runResolveDoc, by method.
func (s *stampCountingStore) fromStamp() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.stamp)
}

func (s *stampCountingStore) SaveRun(ctx context.Context, r *store.Run) error {
	s.record("SaveRun")
	return s.Store.SaveRun(ctx, r)
}

func (s *stampCountingStore) SaveParkedLaunchRun(ctx context.Context, r *store.Run, p store.CapacityPark) error {
	s.record("SaveParkedLaunchRun")
	return s.Store.SaveParkedLaunchRun(ctx, r, p)
}

func (s *stampCountingStore) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	s.record("SaveCheckpoint")
	return s.Store.SaveCheckpoint(ctx, id, cp)
}

func (s *stampCountingStore) SetRunCredStamp(ctx context.Context, id string, stamp store.RunCredStamp) error {
	s.record("SetRunCredStamp")
	return s.Store.SetRunCredStamp(ctx, id, stamp)
}

func (s *stampCountingStore) SetRunBudgetOverrides(ctx context.Context, id string, o *store.RunBudgetOverrides) error {
	s.record("SetRunBudgetOverrides")
	return s.Store.SetRunBudgetOverrides(ctx, id, o)
}

func (s *stampCountingStore) SetRunRecordedSource(ctx context.Context, id, src string, files []store.WorkflowSourceFile, hash string) error {
	s.record("SetRunRecordedSource")
	return s.Store.SetRunRecordedSource(ctx, id, src, files, hash)
}

func (s *stampCountingStore) SetRunnerVersion(ctx context.Context, id, version string) error {
	s.record("SetRunnerVersion")
	return s.Store.SetRunnerVersion(ctx, id, version)
}

func (s *stampCountingStore) SetRunBudgetSnapshot(ctx context.Context, id string, b *store.RunBudget) error {
	s.record("SetRunBudgetSnapshot")
	return s.Store.SetRunBudgetSnapshot(ctx, id, b)
}

func (s *stampCountingStore) PatchRunSteering(ctx context.Context, id string, loops map[string]int, raises *store.RunBudgetRaises) error {
	s.record("PatchRunSteering")
	return s.Store.PatchRunSteering(ctx, id, loops, raises)
}

func (s *stampCountingStore) PatchRunPermissionGrants(ctx context.Context, id string, grants map[string][]string) error {
	s.record("PatchRunPermissionGrants")
	return s.Store.PatchRunPermissionGrants(ctx, id, grants)
}

// stampLaunchWorkflow is a one-node workflow with a budget and a public
// contract, run in place.
func stampLaunchWorkflow() *ir.Workflow {
	contract := &ir.PublicContract{Name: "mongo-stamp", Version: 1, Outputs: []*ir.PublicPort{{Name: "url", Type: "string", FromNode: "probe", FromField: "url"}}}
	return &ir.Workflow{
		Name: "mongo-stamp", Entry: "probe", Worktree: "none",
		Nodes:     map[string]ir.Node{"probe": &ir.ToolNode{BaseNode: ir.BaseNode{ID: "probe"}, Command: "unused"}, "done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}}},
		Edges:     []*ir.Edge{{From: "probe", To: "done"}},
		Budget:    &ir.Budget{MaxCostUSD: 12.5, WarnTokens: 700},
		Contract:  contract,
		Contracts: map[string]*ir.PublicContract{contract.Name: contract},
	}
}

// stampLaunchOptions are the launch options of the stamp witnesses: launch
// facts and execution facts the stamp writes, and an in-place workspace.
func stampLaunchOptions(t *testing.T, codemode string) []runtime.EngineOption {
	return []runtime.EngineOption{
		runtime.WithLogger(iterlog.Nop()),
		runtime.WithWorkDir(t.TempDir()),
		runtime.WithSandboxOverride("none"),
		runtime.WithWorkflowHash("sha256:mongo-stamp"),
		runtime.WithRunName("mongo-stamp"),
		runtime.WithRunnerPool("pool-a"),
		runtime.WithPermissionOverride("deny"),
		runtime.WithCodemodeOverride(codemode, nil),
	}
}

// bornMongoLaunch births launch on s from the launch preimage of an engine
// built with opts, and returns the context the run is observed under, bound
// to it as a launcher hands it to the engine that starts it.
func bornMongoLaunch(t *testing.T, ctx context.Context, s store.RunStore, opts []runtime.EngineOption, launch store.Run) (context.Context, *store.Run) {
	t.Helper()
	p, err := runtime.New(stampLaunchWorkflow(), s, &queuedMongoExecutor{}, opts...).LaunchPreimage(ctx, launch)
	if err != nil {
		t.Fatalf("LaunchPreimage: %v", err)
	}
	if _, err := store.PersistLaunchBirth(ctx, s, p); err != nil {
		t.Fatalf("PersistLaunchBirth: %v", err)
	}
	bound, born, err := store.ObserveRun(ctx, s, launch.ID)
	if err != nil {
		t.Fatalf("ObserveRun: %v", err)
	}
	return bound, born
}

// TestMongoLegacyStartStampStillSaves: on the Mongo store, a legacy run
// born from an engine's launch preimage is stamped at its start and saved
// once, as every legacy run is.
func TestMongoLegacyStartStampStillSaves(t *testing.T) {
	t.Parallel()
	base, ctx := valueFormatMongo(t, true)
	s := &stampCountingStore{Store: base}
	opts := stampLaunchOptions(t, "off")
	bound, born := bornMongoLaunch(t, ctx, s, opts, store.Run{ID: "mongo-legacy", Inputs: map[string]any{"target": "main"}})
	if born.DataProtocol != store.HistoricalRunData {
		t.Fatalf("fixture: run born protocol %d, want a legacy birth", born.DataProtocol)
	}
	if err := runtime.New(stampLaunchWorkflow(), s, &queuedMongoExecutor{}, opts...).Run(bound, "mongo-legacy", map[string]any{"target": "main"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := s.fromStamp(); got["SaveRun"] != 1 || len(got) != 1 {
		t.Fatalf("the legacy start stamp wrote %v, want today's one whole-document save", got)
	}
}
