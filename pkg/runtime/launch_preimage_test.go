package runtime

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"reflect"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/scripthost"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// stampWrites counts, by method, the run-document writes a run store
// receives under the engine's runResolveDoc: the frame of the post-birth
// stamp.
type stampWrites struct {
	mu    sync.Mutex
	stamp map[string]int
}

func (w *stampWrites) record(method string) {
	pcs := make([]uintptr, 128)
	frames := goruntime.CallersFrames(pcs[:goruntime.Callers(2, pcs)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, ".(*Engine).runResolveDoc") {
			w.mu.Lock()
			defer w.mu.Unlock()
			if w.stamp == nil {
				w.stamp = map[string]int{}
			}
			w.stamp[method]++
			return
		}
		if !more {
			return
		}
	}
}

// fromStamp returns the writes made under runResolveDoc, by method.
func (w *stampWrites) fromStamp() map[string]int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return maps.Clone(w.stamp)
}

// reset forgets every write counted so far.
func (w *stampWrites) reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stamp = nil
}

// countingRunStore is a filesystem run store whose run-document writes are
// counted (stampWrites): the whole-document save and every granular writer.
// It embeds the concrete store, so the engine sees each capability the store
// has.
type countingRunStore struct {
	*store.FilesystemRunStore
	stampWrites
}

func newCountingRunStore(t *testing.T) *countingRunStore {
	t.Helper()
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &countingRunStore{FilesystemRunStore: fs}
}

func (s *countingRunStore) SaveRun(ctx context.Context, r *store.Run) error {
	s.record("SaveRun")
	return s.FilesystemRunStore.SaveRun(ctx, r)
}

func (s *countingRunStore) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	s.record("SaveCheckpoint")
	return s.FilesystemRunStore.SaveCheckpoint(ctx, id, cp)
}

func (s *countingRunStore) SetRunCredStamp(ctx context.Context, id string, stamp store.RunCredStamp) error {
	s.record("SetRunCredStamp")
	return s.FilesystemRunStore.SetRunCredStamp(ctx, id, stamp)
}

func (s *countingRunStore) SetRunBudgetOverrides(ctx context.Context, id string, o *store.RunBudgetOverrides) error {
	s.record("SetRunBudgetOverrides")
	return s.FilesystemRunStore.SetRunBudgetOverrides(ctx, id, o)
}

func (s *countingRunStore) SetRunRecordedSource(ctx context.Context, id, src string, files []store.WorkflowSourceFile, hash string) error {
	s.record("SetRunRecordedSource")
	return s.FilesystemRunStore.SetRunRecordedSource(ctx, id, src, files, hash)
}

func (s *countingRunStore) SetRunnerVersion(ctx context.Context, id, version string) error {
	s.record("SetRunnerVersion")
	return s.FilesystemRunStore.SetRunnerVersion(ctx, id, version)
}

func (s *countingRunStore) SetRunBudgetSnapshot(ctx context.Context, id string, b *store.RunBudget) error {
	s.record("SetRunBudgetSnapshot")
	return s.FilesystemRunStore.SetRunBudgetSnapshot(ctx, id, b)
}

func (s *countingRunStore) PatchRunSteering(ctx context.Context, id string, loops map[string]int, raises *store.RunBudgetRaises) error {
	s.record("PatchRunSteering")
	return s.FilesystemRunStore.PatchRunSteering(ctx, id, loops, raises)
}

func (s *countingRunStore) PatchRunPermissionGrants(ctx context.Context, id string, grants map[string][]string) error {
	s.record("PatchRunPermissionGrants")
	return s.FilesystemRunStore.PatchRunPermissionGrants(ctx, id, grants)
}

// stampWorkflow is a one-node workflow carrying every workflow-level fact
// stampRunMetadata reads: a public contract, a budget and a permission mode.
func stampWorkflow(budget *ir.Budget) *ir.Workflow {
	wf := pinWorkflow("stamp-launch", &ir.PublicContract{Name: "stamp-launch", Version: 1, Outputs: []*ir.PublicPort{
		{Name: "url", Type: "string", FromNode: "step", FromField: "url"},
	}})
	wf.Budget = budget
	wf.Permission = "ask"
	wf.Worktree = "none"
	return wf
}

// launchBudget is stampWorkflow's budget, every cap set.
func launchBudget() *ir.Budget {
	return &ir.Budget{MaxCostUSD: 12.5, MaxTokens: 900, WarnTokens: 700, MaxIterations: 9, MaxDuration: "30m", MaxParallelBranches: 3}
}

// everyStampOption is an option set on which every fact stampRunMetadata
// writes is stated, for a child of parent run parentID. The child's trust is
// its parent's (store.ChildTrustFromParent): parentOptions births the parent
// that way.
func everyStampOption(parentID string) []EngineOption {
	return []EngineOption{
		WithLogger(iterlog.Nop()),
		WithWorkflowHash("sha256:stamp-launch"),
		WithCompiledSources("main.bot", map[string]string{"main.bot": "workflow stamp_launch:\n", "lib/part.bot": "agent part:\n"}),
		WithFilePath("/bots/stamp/main.bot"),
		WithParentRunID(parentID),
		WithParentNodeID("spawn"),
		WithTrust(store.RunTrustFork, "0123456789abcdef"),
		WithBotSourceTier(store.BotSourceTierTeam),
		WithRunnerPool("pool-a"),
		WithContentBoundary(&store.RunContentBoundary{Kind: "gateway", KeyID: "key-1", GatewayHost: "gw.example"}),
		WithRunName("stamp-launch-run"),
		WithMergeStrategy("merge"),
		WithAutoMerge(true),
		WithPreset("fast"),
		WithExtraSkills([]string{"skill-a"}, "launch"),
		WithBundle(&bundle.Bundle{Dir: "/bots/stamp", Hash: "bundle-hash", SourcePath: "/bots/stamp.botz", Manifest: &bundle.Manifest{Name: "stamp", Version: "1.2.3", DisplayName: "Stamp", Exports: bundle.BundleExports{Workflows: []bundle.WorkflowExport{{ID: "main-flow", Path: "main.bot"}}}}}),
		WithSource(&store.RunSource{Kind: "issue", IssueID: "issue-1"}),
		WithCallback("https://cb.example/run", "cb-token", "step"),
		WithModelOverrides([]store.RunModelOverride{{Selector: "step", Model: "model-a"}}),
		WithLaunchModelOverrides([]store.RunModelOverride{{Selector: "step", Model: "model-raw"}}),
		WithLLMRoutePolicy(&store.RunLLMRoutePolicy{PairOrder: []string{"a", "b"}, Triggers: []string{"auth"}}),
		WithRoutingPolicy(&store.RoutingPolicy{Version: 1, SuccessWhen: "done"}),
		WithBudgetAsk(&ir.BudgetOverrides{MaxCostUSD: 12.5}),
		WithBotOrigin(&store.BotOrigin{Kind: "git", RepoRoot: "/repo", Commit: "c0ffee", WorkflowPath: "bots/stamp/main.bot"}),
		WithDelegation(&store.RunDelegation{SourceRunID: "source-run", Kind: "review", EpisodeFingerprint: "fp", Attempt: 2}),
		WithSandboxOverride("none"),
		WithSandboxDefaultImage("registry.example/devcontainer@sha256:0000"),
		WithSandboxHostStateOverride("none"),
		WithMergeInto("main"),
		WithBranchName("iterion/run/stamp"),
		WithPermissionOverride("deny"),
		WithCodemodeOverride("off", &scripthost.Limits{Wall: 90 * time.Second, ScriptBytes: 4096}),
		WithExecutionContext(&store.ExecutionContext{
			Policy:        store.ContextPolicyReport,
			RunStore:      store.ContextRef{ID: "runs", Kind: "filesystem"},
			Workspace:     store.WorkspaceContext{Mode: store.WorkspaceInherited},
			Workflow:      store.WorkflowContext{WorkflowRevision: "sha256:stamp-launch"},
			Lineage:       store.LineageContext{RootRunID: parentID, ParentRunID: parentID, ParentNodeID: "spawn"},
			LaunchSurface: "test",
		}),
	}
}

// parentOptions births the parent everyStampOption's child names, with the
// trust the child inherits.
func parentOptions() []EngineOption {
	return []EngineOption{WithLogger(iterlog.Nop()), WithTrust(store.RunTrustFork, "0123456789abcdef")}
}

// bornLaunch births launch from e's preimage on s, under ctx, and returns the
// birth's context: bound to the born run (store.ObserveRun), as a launcher
// hands it to the engine that starts the run.
func bornLaunch(t *testing.T, ctx context.Context, s store.RunStore, e *Engine, launch store.Run) (context.Context, *store.Run) {
	t.Helper()
	p, err := e.LaunchPreimage(ctx, launch)
	if err != nil {
		t.Fatalf("LaunchPreimage(%s): %v", launch.ID, err)
	}
	if _, err := store.PersistLaunchBirth(ctx, s, p); err != nil {
		t.Fatalf("PersistLaunchBirth(%s): %v", launch.ID, err)
	}
	bound, born, err := store.ObserveRun(store.WithoutRunDataBinding(ctx), s, launch.ID)
	if err != nil {
		t.Fatalf("ObserveRun(%s): %v", launch.ID, err)
	}
	return bound, born
}

// stampAssignedFields parses engine_run.go and names every store.Run field
// stampRunMetadata assigns through its run parameter: `run.F = …` and
// `run.F.G = …` both name F. It is the list the stamp can write, read from
// its source.
func stampAssignedFields(t *testing.T) map[string]bool {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "engine_run.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var stamp *ast.FuncDecl
	for _, d := range file.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv != nil && fn.Name.Name == "stampRunMetadata" {
			stamp = fn
		}
	}
	if stamp == nil || len(stamp.Type.Params.List) != 1 || len(stamp.Type.Params.List[0].Names) != 1 {
		t.Fatal("engine_run.go declares no stampRunMetadata(run *store.Run): the census reads its assignments")
	}
	param := stamp.Type.Params.List[0].Names[0].Name
	assigned := map[string]bool{}
	ast.Inspect(stamp.Body, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for _, lhs := range as.Lhs {
			var field string
			for expr := lhs; ; {
				sel, ok := expr.(*ast.SelectorExpr)
				if !ok {
					if id, ok := expr.(*ast.Ident); ok && id.Name == param && field != "" {
						assigned[field] = true
					}
					break
				}
				field, expr = sel.Sel.Name, sel.X
			}
		}
		return true
	})
	if len(assigned) == 0 {
		t.Fatal("stampRunMetadata assigns no run field: the census parser lost its shape")
	}
	return assigned
}

// notStampedLaunchFields are the launch fields (store.LaunchProjectionFields)
// stampRunMetadata never writes, each with who does: LaunchPreimage carries
// them from its launch argument, or phase 0 and phase 1 set them.
var notStampedLaunchFields = map[string]string{
	"ID":                 "the launch argument: the run ID",
	"WorkflowName":       "the launch argument, else the engine workflow's name",
	"Inputs":             "the launch argument: the launch inputs, compared by the stamp of an Exact run",
	"ShardIndex":         "the launcher's (the server launch, cloudpublisher): no engine option",
	"ShardCount":         "the launcher's (the server launch, cloudpublisher): no engine option",
	"ShardLabel":         "the launcher's (the server launch, cloudpublisher): no engine option",
	"Fallback":           "the launcher's (cloudpublisher): no engine option",
	"RetryPolicy":        "the launcher's (server launch, board dispatch, cloudpublisher): no engine option",
	"PoolAttachment":     "the launcher's (runview launch, pipeline, fork): no engine option",
	"PinnedProviders":    "phase 1, store.RunLaunchAdmission.PinnedProviders",
	"RepoURL":            "the launcher's (cloudpublisher, trigger, fork): no engine option",
	"RepoSHA":            "the launcher's (cloudpublisher, fork): no engine option",
	"ForkAuthorSubject":  "the launcher's (runview launch, gate admission); a child inherits it at the birth (store.ChildTrustFromParent)",
	"GitPush":            "the launcher's (the server launch decides it, decideGitPush; cloudpublisher, fork): no engine option; a child inherits it at the birth (store.ChildTrustFromParent)",
	"CloneForgeProvider": "the launcher's (forge webhooks, board dispatch, server launch, trigger; cloudpublisher, fork): no engine option; a child inherits it at the birth (store.ChildTrustFromParent)",
	"ProjectPath":        "the launcher's (forge webhooks, fork): no engine option",
	"BotID":              "the launcher's (runview launch): no engine option",
	"BotSourceTenant":    "the launcher's (cloudpublisher, fork): no engine option",
	"KeyOverrides":       "the launcher's (trigger, forge, fork): no engine option",
	"SecretOverrides":    "the launcher's (trigger, forge, fork): no engine option",
	"TenantID":           "phase 0, store.FreezeRunLaunch, from the birth context's principal when the launch names none",
	"OwnerID":            "phase 0, store.FreezeRunLaunch, from the birth context's principal when the launch names none",
	"LaunchEnv":          "phase 0, store.FreezeRunLaunch: this process's launch environment",
	"IterionVersion":     "phase 0, store.FreezeRunLaunch: this process's version",
	"ForkedFrom":         "the fork launcher's (runview fork): no engine option",
	"ForkAnchor":         "the fork launcher's (runview fork): no engine option",
	"SourceHash":         "the fork launcher's (runview fork): no engine option",
	"ForkSuppliedInputs": "the fork launcher's (runview fork): no engine option",
	"RunPolicy":          "the launcher's (cloudpublisher, fork): no engine option",
	"BirthBudget":        "the builder (LaunchPreimage, birthBudget): the effective budget the stamp writes, frozen; kept on an Exact birth only (store.LaunchResolution.Mint)",
}

// TestLaunchPreimageCarriesEveryFactTheStampWrites ties the launch preimage
// to stampRunMetadata and to the field classification of the store
// (ADR-181 D3, P5):
//   - every field stampRunMetadata assigns (read from its source) is written
//     by the fixture's engine, so the fixture states every option it reads;
//   - every launch field is written by the stamp, or listed in
//     notStampedLaunchFields with who writes it, and that list names only
//     launch fields the stamp leaves alone;
//   - a run born from LaunchPreimage carries every fact the stamp writes,
//     and the stamp of the same engine on that run changes no field: the
//     comparison an Exact run's start makes, with no save to make.
//
// It runs in every build: the birth is legacy outside a test granted the
// exact-births token, and the fields it carries are the same.
func TestLaunchPreimageCarriesEveryFactTheStampWrites(t *testing.T) {
	assigned := stampAssignedFields(t)
	s := newCountingRunStore(t)
	ctx := context.Background()
	exec := newStubExecutor()
	parentCtx, _ := bornLaunch(t, ctx, s, New(stampWorkflow(nil), s, exec, parentOptions()...), store.Run{ID: "stamp-parent"})
	engine := New(stampWorkflow(launchBudget()), s, exec, everyStampOption("stamp-parent")...)

	blank := &store.Run{}
	if err := engine.stampRunMetadata(blank); err != nil {
		t.Fatal(err)
	}
	written := reflect.ValueOf(blank).Elem()
	for field := range assigned {
		v := written.FieldByName(field)
		if !v.IsValid() {
			t.Fatalf("stampRunMetadata assigns run.%s, which store.Run does not declare", field)
		}
		if v.IsZero() {
			t.Errorf("stampRunMetadata assigns run.%s and the fixture's engine leaves it zero: everyStampOption states no option it reads", field)
		}
	}

	launchFields, err := store.LaunchProjectionFields()
	if err != nil {
		t.Fatal(err)
	}
	isLaunch := map[string]bool{}
	for _, leaf := range launchFields {
		isLaunch[leaf] = true
		top, _, _ := strings.Cut(leaf, ".")
		_, listed := notStampedLaunchFields[leaf]
		switch {
		case assigned[top] && listed:
			t.Errorf("launch field %s: stampRunMetadata writes it, and notStampedLaunchFields says it does not", leaf)
		case !assigned[top] && !listed:
			t.Errorf("launch field %s: stampRunMetadata does not write it, and notStampedLaunchFields does not say who does: the launch preimage loses it", leaf)
		}
	}
	for _, leaf := range slices.Sorted(maps.Keys(notStampedLaunchFields)) {
		if !isLaunch[leaf] {
			t.Errorf("notStampedLaunchFields lists %s, which is no launch field (store.LaunchProjectionFields)", leaf)
		}
	}

	// Strings: a legacy birth reads a number back as float64, a value class
	// the exact codec tells from an int (store.RunFieldDifferences).
	inputs := map[string]any{"target": "main", "mode": "fast"}
	_, born := bornLaunch(t, parentCtx, s, engine, store.Run{ID: "stamp-child", Inputs: inputs})
	carried := reflect.ValueOf(born).Elem()
	for field := range assigned {
		if carried.FieldByName(field).IsZero() {
			t.Errorf("run.%s: the stamp writes it, and the run born from the launch preimage does not carry it", field)
		}
	}
	want := *born
	want.Inputs = inputs
	if err := engine.stampRunMetadata(&want); err != nil {
		t.Fatal(err)
	}
	diffs, err := store.RunFieldDifferences(ctx, &want, born)
	if err != nil {
		t.Fatal(err)
	}
	if len(diffs) > 0 {
		t.Fatalf("the stamp of the engine the preimage was built from changes the born run on %+v: the preimage does not carry what the stamp writes", diffs)
	}
}

// TestLegacyRunKeepsTheStampAndItsSave: a legacy run (every run of a build
// without the iterion_exact tag, every run a legacy policy births) is stamped
// and saved at its start as before, even when born from the engine's own
// launch preimage: one whole-document save from the stamp. It is born
// without a birth budget (Run.BirthBudget, an Exact birth's), and its start
// writes none.
func TestLegacyRunKeepsTheStampAndItsSave(t *testing.T) {
	s := newCountingRunStore(t)
	ctx := context.Background()
	opts := []EngineOption{WithLogger(iterlog.Nop()), WithWorkflowHash("sha256:legacy"), WithRunName("legacy-run"), WithCodemodeOverride("off", nil)}
	inputs := map[string]any{"target": "main"}
	bound, born := bornLaunch(t, ctx, s, New(stampWorkflow(launchBudget()), s, newStubExecutor(), opts...), store.Run{ID: "legacy", Inputs: inputs})
	if bornExact(born) {
		t.Fatalf("fixture: run born format %d × protocol %d, want a legacy birth", born.FormatVersion, born.DataProtocol)
	}
	s.reset()
	e := New(stampWorkflow(launchBudget()), s, newStubExecutor(), opts...)
	if _, run, err := e.runResolveDoc(bound, "legacy", inputs); err != nil {
		t.Fatalf("runResolveDoc: %v", err)
	} else if run.Name != "legacy-run" || run.CodemodeOverride != "off" {
		t.Fatalf("legacy run stamped name %q codemode %q", run.Name, run.CodemodeOverride)
	}
	if got := s.fromStamp(); got["SaveRun"] != 1 || len(got) != 1 {
		t.Fatalf("the legacy stamp wrote %v, want today's one whole-document save", got)
	}
	_, started, err := store.ObserveRun(ctx, s, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	if born.BirthBudget != nil || started.BirthBudget != nil {
		t.Fatalf("the legacy run carries birth budget %+v at its birth and %+v after its start, want none", born.BirthBudget, started.BirthBudget)
	}
}

// TestLaunchPreimageRefusesALaunchItsOptionsContradict: a fact the launch
// states and the engine's options state otherwise is refused, naming it;
// the stamp never overwrites the launcher's value. A launch fact no option
// states, or one both state alike, is carried as stated.
func TestLaunchPreimageRefusesALaunchItsOptionsContradict(t *testing.T) {
	ctx := context.Background()
	s := newCountingRunStore(t)
	e := New(stampWorkflow(nil), s, newStubExecutor(), WithLogger(iterlog.Nop()), WithRunnerPool("pool-a"), WithRunName("engine-name"), WithAutoMerge(true))
	for name, tc := range map[string]struct {
		launch             store.Run
		field              string
		inLaunchProjection bool
	}{
		"launch field":    {launch: store.Run{ID: "pool", RunnerPool: "pool-b"}, field: "RunnerPool", inLaunchProjection: true},
		"execution field": {launch: store.Run{ID: "name", Name: "launcher-name"}, field: "Name"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := e.LaunchPreimage(ctx, tc.launch)
			var refusal *LaunchContradictionError
			if !errors.As(err, &refusal) || !refusal.Preimage || refusal.Field != tc.field || refusal.Launch != tc.inLaunchProjection {
				t.Fatalf("LaunchPreimage = %v, want the preimage's refusal naming %s", err, tc.field)
			}
		})
	}
	p, err := e.LaunchPreimage(ctx, store.Run{ID: "carried", BotID: "bot-1", RunnerPool: "pool-a"})
	if err != nil {
		t.Fatalf("a launch the options agree with: %v", err)
	}
	born, err := store.PersistLaunchBirth(ctx, s, p)
	if err != nil {
		t.Fatal(err)
	}
	if born.BotID != "bot-1" || born.RunnerPool != "pool-a" || born.Name != "engine-name" || !born.AutoMerge {
		t.Fatalf("born bot %q pool %q name %q auto-merge %v, want the launch's bot beside the options' facts", born.BotID, born.RunnerPool, born.Name, born.AutoMerge)
	}
}
