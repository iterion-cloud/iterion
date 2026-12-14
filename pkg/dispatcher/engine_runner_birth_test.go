package dispatcher

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runtime/recovery"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// dispatchBirthBot is a bot of one compute node and one declared var: it
// runs to its end with no backend.
const dispatchBirthBot = `vars:
  target: string = "main"

schema checked:
  ok: bool

compute check:
  output: checked
  expr:
    ok: "true"

workflow dispatch_birth:
  worktree: none
  sandbox: none
  entry: check
  check -> done
`

// dispatchBirthSpec is the fresh dispatch of run "run" into storeDir.
func dispatchBirthSpec(storeDir, workspace string) DispatchSpec {
	return DispatchSpec{
		RunID:         "run",
		StoreDir:      storeDir,
		WorkspacePath: workspace,
		Vars:          map[string]any{"target": "prod"},
		Issue:         &IssueRef{ID: "native:birth", Identifier: "birth", Title: "birth"},
	}
}

// newDispatchBirthRunner is an engine runner of dispatchBirthBot.
func newDispatchBirthRunner(t *testing.T) *EngineRunner {
	t.Helper()
	bot := filepath.Join(t.TempDir(), "birth.bot")
	if err := os.WriteFile(bot, []byte(dispatchBirthBot), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := NewEngineRunner(bot, iterlog.Nop())
	if err != nil {
		t.Fatalf("NewEngineRunner: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

// observeDispatchRun reads run id from the filesystem store at dir through
// the read door.
func observeDispatchRun(t *testing.T, dir, id string) *store.Run {
	t.Helper()
	_, r, err := store.ObserveRun(context.Background(), store.Open(dir), id)
	if err != nil {
		t.Fatalf("ObserveRun(%s, %s): %v", dir, id, err)
	}
	return r
}

// TestDispatchFreshRunKeepsTheLegacyRecord is the default build's half of
// the dispatcher's move to the launch preimage port (ADR-181 D3, Exact P6):
// a fresh dispatch births its run from the preimage of the engine it runs,
// and on a store whose policy births legacy the finished run is the record
// today's path gives, field by field: the creation spec's legacy birth
// (store.NewLegacyRunInvocation), then an engine started on it, which
// stamps and saves. That engine's options are written out as Dispatch
// states them for this fixture, never read from the helper under test
// (dispatchEngineOptions): an option the helper drops is missing from the
// fresh run alone. Both runs live in the same store directory in turn.
func TestDispatchFreshRunKeepsTheLegacyRecord(t *testing.T) {
	r := newDispatchBirthRunner(t)
	dir := t.TempDir()
	state, workspace := filepath.Join(dir, "state"), t.TempDir()
	spec := dispatchBirthSpec(state, workspace)
	if err := r.Dispatch(t.Context(), spec); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	fresh := filepath.Join(dir, "fresh")
	if err := os.Rename(state, fresh); err != nil {
		t.Fatal(err)
	}

	st, err := store.New(state)
	if err != nil {
		t.Fatal(err)
	}
	runWf, runHash, err := r.compileForDispatch(workspace)
	if err != nil {
		t.Fatal(err)
	}
	invocation, err := store.PrepareRunInvocation(t.Context(), st, store.NewLegacyRunInvocation{Spec: store.RunCreateSpec{ID: spec.RunID, WorkflowName: runWf.Name, Inputs: spec.Vars}})
	if err != nil {
		t.Fatalf("the creation spec's legacy birth: %v", err)
	}
	exec, err := runview.BuildExecutor(runview.ExecutorSpec{Ctx: invocation.Context, Workflow: runWf, Store: st, SandboxTiersKnown: true, RunID: spec.RunID, Vars: stringifyVars(spec.Vars), Logger: iterlog.Nop(), StoreDir: state, WorkDir: workspace, BotID: runview.ResolveBotID("", r.bundleName(), r.workflowPath)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exec.Close() })
	if r.bundle != nil || spec.DailyCap != nil || len(r.runEnv) > 0 {
		t.Fatalf("the fixture states a bundle, a daily cap or a run env, which the options below leave out")
	}
	opts := []runtime.EngineOption{
		runtime.WithLogger(iterlog.Nop()),
		runtime.WithWorkflowHash(runHash),
		runtime.WithFilePath(r.workflowPath),
		runtime.WithRunName(store.GenerateRunName(r.workflowPath + ":" + spec.RunID)),
		runtime.WithRecoveryDispatch(recovery.Dispatch(recovery.DefaultRecipes())),
		runtime.WithSource(&store.RunSource{Kind: store.RunSourceKindDispatcher, IssueID: spec.Issue.ID, IssueIdentifier: spec.Issue.Identifier, IssueTitle: spec.Issue.Title}),
		runtime.WithWorkDir(workspace),
	}
	if err := runtime.New(runWf, st, exec, opts...).RunPrepared(invocation.Context, spec.RunID, spec.Vars, invocation); err != nil {
		t.Fatalf("today's start of the legacy birth: %v", err)
	}

	got := observeDispatchRun(t, fresh, "run")
	if got.Status != store.RunStatusFinished || got.FormatVersion != int(store.LegacyValueFormat) || got.BirthBudget != nil {
		t.Fatalf("the dispatched run reads status %s format %d birth budget %+v, want a finished legacy run", got.Status, got.FormatVersion, got.BirthBudget)
	}
	storetest.RequireSameRunRecord(t, observeDispatchRun(t, state, "run"), got)
}
