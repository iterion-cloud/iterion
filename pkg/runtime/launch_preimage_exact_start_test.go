//go:build iterion_exact

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// runnableOptions is exactBaseOptions for an engine that executes the run to
// its end: a scratch work directory and no sandbox.
func runnableOptions(t *testing.T) []EngineOption {
	t.Helper()
	return append(exactBaseOptions(), WithWorkDir(t.TempDir()), WithSandboxOverride("none"))
}

// TestExactStartRefusalWritesNothing: an engine whose facts contradict an
// Exact run's birth is refused before the pickup transition and the
// execution acquisition, through Engine.Run: a queued run stays queued, a
// running one keeps its version, and an engine with the born options then
// starts it to its end. Each acquisition path is one row: the queued
// transition (runStartQueued), and the correction protocol's acquisition
// (acquireEntryExecution) of a queued and of a running birth.
func TestExactStartRefusalWritesNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		status     store.RunStatus
		correction bool
	}{
		"queued":                         {status: store.RunStatusQueued},
		"queued, correction protocol":    {status: store.RunStatusQueued, correction: true},
		"running, correction protocol":   {status: store.RunStatusRunning, correction: true},
		"running, no acquisition writes": {status: store.RunStatusRunning},
	} {
		t.Run(name, func(t *testing.T) {
			s := exactCountingStore(t)
			ctx := context.Background()
			opts := runnableOptions(t)
			executor := func() NodeExecutor {
				if tc.correction {
					return preparedAccountingExecutor{newStubExecutor()}
				}
				return newStubExecutor()
			}
			bound, born := bornLaunch(t, ctx, s, New(stampWorkflow(launchBudget()), s, executor(), opts...), store.Run{ID: "refused-start", Status: tc.status, Inputs: exactInputs()})
			requireBornExact(t, born)
			if born.Status != tc.status {
				t.Fatalf("fixture: run born %s, want %s", born.Status, tc.status)
			}
			e := New(stampWorkflow(launchBudget()), s, executor(), append(opts, WithRunName("other"))...)
			if e.correctionProtocolCapable() != tc.correction {
				t.Fatalf("fixture: correction protocol %v, want %v", e.correctionProtocolCapable(), tc.correction)
			}
			err := e.Run(bound, "refused-start", exactInputs())
			var refusal *LaunchContradictionError
			if !errors.As(err, &refusal) || refusal.Field != "Name" {
				t.Fatalf("Run = %v, want the stamp's refusal naming Name", err)
			}
			_, stored, err := store.ObserveRun(ctx, s, "refused-start")
			if err != nil {
				t.Fatal(err)
			}
			if stored.Status != born.Status || stored.CASVersion != born.CASVersion || stored.StartedAt != nil {
				t.Fatalf("after the refusal the run reads status %s version %d started %v, want its birth's status %s version %d, never started", stored.Status, stored.CASVersion, stored.StartedAt, born.Status, born.CASVersion)
			}
			retry, _, err := store.ObserveRun(ctx, s, "refused-start")
			if err != nil {
				t.Fatal(err)
			}
			if err := New(stampWorkflow(launchBudget()), s, executor(), opts...).Run(retry, "refused-start", exactInputs()); err != nil {
				t.Fatalf("Run with the born options after a refusal: %v", err)
			}
			if _, done, err := store.ObserveRun(ctx, s, "refused-start"); err != nil || done.Status != store.RunStatusFinished {
				t.Fatalf("the run started with its born options reads %v (%v), want finished", done, err)
			}
		})
	}
}

// capsOnly is launchBudget without its warning threshold, a launch fact:
// every difference it has with another budget is an effective cap.
func capsOnly() *ir.Budget {
	b := launchBudget()
	b.WarnTokens = 0
	return b
}

// TestExactStartWritesOnlyATightenedBudgetCap: the start of an Exact run
// writes the effective budget caps a platform ceiling tightens (every cap at
// most the birth's, a cap the birth leaves unlimited taken as set), through
// SetRunBudgetSnapshot alone. A cap the engine raises, unsets, or erases with
// the whole budget is refused naming it (Loosened), and nothing is written;
// a tightened cap beside it does not hide it.
func TestExactStartWritesOnlyATightenedBudgetCap(t *testing.T) {
	with := func(edit func(*ir.Budget)) *ir.Budget {
		b := capsOnly()
		edit(b)
		return b
	}
	for name, tc := range map[string]struct {
		born, start *ir.Budget
		// refused names the refused cap; empty, the start is admitted.
		refused string
	}{
		"every cap tightened": {born: capsOnly(), start: with(func(b *ir.Budget) {
			b.MaxCostUSD, b.MaxTokens, b.MaxIterations, b.MaxDuration, b.MaxParallelBranches = 5, 400, 4, "10m", 1
		})},
		"cap set where the birth has none": {born: with(func(b *ir.Budget) { b.MaxTokens = 0 }), start: capsOnly()},
		"cost raised":                      {born: capsOnly(), start: with(func(b *ir.Budget) { b.MaxCostUSD = 20 }), refused: "Budget.MaxCostUSD"},
		"duration raised":                  {born: capsOnly(), start: with(func(b *ir.Budget) { b.MaxDuration = "1h" }), refused: "Budget.MaxDuration"},
		"iterations unset":                 {born: capsOnly(), start: with(func(b *ir.Budget) { b.MaxIterations = 0 }), refused: "Budget.MaxIterations"},
		"branches raised":                  {born: capsOnly(), start: with(func(b *ir.Budget) { b.MaxParallelBranches = 8 }), refused: "Budget.MaxParallelBranches"},
		"budget erased":                    {born: capsOnly(), start: nil, refused: "Budget.MaxCostUSD"},
		"tokens raised beside a tightened cost": {born: capsOnly(), start: with(func(b *ir.Budget) {
			b.MaxCostUSD, b.MaxTokens = 5, 2000
		}), refused: "Budget.MaxTokens"},
	} {
		t.Run(name, func(t *testing.T) {
			s := exactCountingStore(t)
			ctx := context.Background()
			exec := newStubExecutor()
			bound, born := bornLaunch(t, ctx, s, New(stampWorkflow(tc.born), s, exec, exactBaseOptions()...), store.Run{ID: "capped", Inputs: exactInputs()})
			requireBornExact(t, born)
			s.reset()
			_, run, err := New(stampWorkflow(tc.start), s, exec, exactBaseOptions()...).runResolveDoc(bound, "capped", exactInputs())
			_, stored, observeErr := store.ObserveRun(ctx, s, "capped")
			if observeErr != nil {
				t.Fatal(observeErr)
			}
			if tc.refused != "" {
				var refusal *LaunchContradictionError
				if !errors.As(err, &refusal) || refusal.Field != tc.refused || !refusal.Loosened || refusal.Launch || refusal.Preimage {
					t.Fatalf("runResolveDoc = %v, want the refusal of the loosened %s", err, tc.refused)
				}
				if got := s.fromStamp(); len(got) != 0 || !reflect.DeepEqual(stored.Budget, born.Budget) {
					t.Fatalf("the refused start wrote %v and the stored budget reads %+v, want nothing written and the born %+v", got, stored.Budget, born.Budget)
				}
				return
			}
			if err != nil {
				t.Fatalf("runResolveDoc under tightened caps: %v", err)
			}
			want := SnapshotBudgetForPersist(tc.start)
			if got := s.fromStamp(); got["SetRunBudgetSnapshot"] != 1 || len(got) != 1 {
				t.Fatalf("the stamp wrote %v, want one SetRunBudgetSnapshot and no save", got)
			}
			if !reflect.DeepEqual(stored.Budget, want) || !reflect.DeepEqual(run.Budget, want) {
				t.Fatalf("stored budget %+v, started run's %+v, want the tightened %+v", stored.Budget, run.Budget, want)
			}
		})
	}
}

// TestExactStartKeepsItsBornBotOrigin: the bot origin an Exact run is born
// with is inferred from the birth engine's file path (its repository's
// commit). An engine started later on the same file, after an unrelated
// commit and with an untracked file in the tree, infers another origin; the
// start through Engine.Run is not refused on it, writes nothing from the
// stamp, and the run keeps its born origin.
func TestExactStartKeepsItsBornBotOrigin(t *testing.T) {
	repo := initRepoForGitChokepoint(t)
	file := filepath.Join(repo, "main.bot")
	if err := os.WriteFile(file, []byte("workflow stamp_launch:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "add", "--", "main.bot")
	gittest.Run(t, repo, "commit", "-qm", "bot")
	s := exactCountingStore(t)
	ctx := context.Background()
	opts := append(runnableOptions(t), WithFilePath(file))
	bound, born := bornLaunch(t, ctx, s, New(stampWorkflow(launchBudget()), s, newStubExecutor(), opts...), store.Run{ID: "origin", Status: store.RunStatusQueued, Inputs: exactInputs()})
	requireBornExact(t, born)
	if born.BotOrigin == nil || born.BotOrigin.Commit == "" {
		t.Fatalf("fixture: run born with origin %+v, want the commit inferred from %s", born.BotOrigin, file)
	}
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("beta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "commit", "-qam", "unrelated")
	if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if moved := New(stampWorkflow(launchBudget()), s, newStubExecutor(), opts...).inferredBotOrigin(); moved == nil || moved.Commit == born.BotOrigin.Commit {
		t.Fatalf("fixture: the origin inferred after the commit reads %+v, want another commit than the birth's %s", moved, born.BotOrigin.Commit)
	}
	s.reset()
	if err := New(stampWorkflow(launchBudget()), s, newStubExecutor(), opts...).Run(bound, "origin", exactInputs()); err != nil {
		t.Fatalf("Run of an Exact run whose bot repository moved since its birth: %v", err)
	}
	if got := s.fromStamp(); len(got) != 0 {
		t.Fatalf("the start stamp wrote %v, want nothing", got)
	}
	_, stored, err := store.ObserveRun(ctx, s, "origin")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored.BotOrigin, born.BotOrigin) || stored.Status != store.RunStatusFinished {
		t.Fatalf("the run reads origin %+v status %s, want its born origin %+v, finished", stored.BotOrigin, stored.Status, born.BotOrigin)
	}
}

// TestExactStartWithoutInputsKeepsTheBornOnes: a start that passes no inputs
// is compared on the born ones, which stand in their value class (an
// integer past float64's precision, an int); nothing is written. The same
// inputs read back from JSON by encoding/json, as a queue consumer decodes a
// message's vars, are float64 numbers and refused naming Inputs: such a
// consumer passes none (compareBornExact).
func TestExactStartWithoutInputsKeepsTheBornOnes(t *testing.T) {
	s := exactCountingStore(t)
	ctx := context.Background()
	exec := newStubExecutor()
	bound, born := bornLaunch(t, ctx, s, New(stampWorkflow(launchBudget()), s, exec, exactBaseOptions()...), store.Run{ID: "no-inputs", Inputs: exactInputs()})
	requireBornExact(t, born)

	raw, err := json.Marshal(exactInputs())
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	s.reset()
	_, _, err = New(stampWorkflow(launchBudget()), s, exec, exactBaseOptions()...).runResolveDoc(bound, "no-inputs", wire)
	var refusal *LaunchContradictionError
	if !errors.As(err, &refusal) || refusal.Field != "Inputs" || !refusal.Launch {
		t.Fatalf("runResolveDoc with the inputs read back from JSON = %v, want the refusal of the launch field Inputs", err)
	}
	if got := s.fromStamp(); len(got) != 0 {
		t.Fatalf("the refused stamp wrote %v, want nothing", got)
	}

	_, run, err := New(stampWorkflow(launchBudget()), s, exec, exactBaseOptions()...).runResolveDoc(bound, "no-inputs", nil)
	if err != nil {
		t.Fatalf("runResolveDoc with no inputs: %v", err)
	}
	if got := s.fromStamp(); len(got) != 0 {
		t.Fatalf("the stamp wrote %v, want nothing", got)
	}
	if run.Inputs["big"] != json.Number("9007199254740993") || run.Inputs["count"] != 3 || run.Inputs["target"] != "main" {
		t.Fatalf("the started run's inputs read %#v, want the born ones in their value class", run.Inputs)
	}
}

// TestExactStartRefusesAStatedBotOriginItsBirthLacks: an origin an engine
// option states takes part in the comparison; only an inferred one does not
// (TestExactStartKeepsItsBornBotOrigin).
func TestExactStartRefusesAStatedBotOriginItsBirthLacks(t *testing.T) {
	s := exactCountingStore(t)
	ctx := context.Background()
	exec := newStubExecutor()
	bound, born := bornLaunch(t, ctx, s, New(stampWorkflow(launchBudget()), s, exec, exactBaseOptions()...), store.Run{ID: "stated-origin", Inputs: exactInputs()})
	requireBornExact(t, born)
	s.reset()
	e := New(stampWorkflow(launchBudget()), s, exec, append(exactBaseOptions(), WithLogger(iterlog.Nop()), WithBotOrigin(&store.BotOrigin{Kind: "git", RepoRoot: "/repo", Commit: "c0ffee"}))...)
	_, _, err := e.runResolveDoc(bound, "stated-origin", exactInputs())
	var refusal *LaunchContradictionError
	if !errors.As(err, &refusal) || refusal.Field != "BotOrigin" || !refusal.Launch {
		t.Fatalf("runResolveDoc = %v, want the stamp's refusal of the launch field BotOrigin", err)
	}
	if got := s.fromStamp(); len(got) != 0 {
		t.Fatalf("the refused stamp wrote %v, want nothing", got)
	}
}

// TestExactStartLaunchContextHoldsThroughItsFirstExecution: an Exact run
// born from a launch stating its execution context unnormalized, beside the
// engine's option or alone, runs to its end through Engine.Run, and no
// launch field moves after its birth. The first execution reconciles the
// workspace and normalizes the whole context (reconcileExecutionWorkspace);
// the birth froze it normalized already.
func TestExactStartLaunchContextHoldsThroughItsFirstExecution(t *testing.T) {
	option := &store.ExecutionContext{
		Version:       store.ExecutionContextVersion,
		Policy:        store.ContextPolicyLegacy,
		RunStore:      store.ContextRef{ID: "runs", Kind: "filesystem"},
		LaunchSurface: "test",
	}
	for name, tc := range map[string]struct{ normalized, option bool }{
		"unnormalized, beside the option": {option: true},
		"unnormalized, no option":         {},
		"normalized, beside the option":   {normalized: true, option: true},
	} {
		t.Run(name, func(t *testing.T) {
			s := exactCountingStore(t)
			ctx := context.Background()
			opts := runnableOptions(t)
			if tc.option {
				opts = append(opts, WithExecutionContext(option.Clone()))
			}
			stated := option.Clone()
			if !tc.normalized {
				stated.Version, stated.Policy = 0, ""
			}
			bound, born := bornLaunch(t, ctx, s, New(stampWorkflow(launchBudget()), s, newStubExecutor(), opts...), store.Run{ID: "context", Status: store.RunStatusQueued, Inputs: exactInputs(), ExecutionContext: stated})
			requireBornExact(t, born)
			if err := New(stampWorkflow(launchBudget()), s, newStubExecutor(), opts...).Run(bound, "context", exactInputs()); err != nil {
				t.Fatalf("Run of an Exact run born with a launch-stated context: %v", err)
			}
			_, done, err := store.ObserveRun(ctx, s, "context")
			if err != nil {
				t.Fatal(err)
			}
			if done.Status != store.RunStatusFinished || done.ExecutionContext == nil || done.ExecutionContext.Workspace.Mode == "" {
				t.Fatalf("fixture: the run reads status %s context %+v, want finished with its workspace reconciled", done.Status, done.ExecutionContext)
			}
			diffs, err := store.RunFieldDifferences(ctx, born, done)
			if err != nil {
				t.Fatal(err)
			}
			var moved []string
			for _, d := range diffs {
				if d.Launch {
					moved = append(moved, d.Field)
				}
			}
			if len(moved) != 0 {
				t.Fatalf("launch fields %v moved after the birth: born context %+v, after the first execution %+v", moved, born.ExecutionContext, done.ExecutionContext)
			}
		})
	}
}

// TestExactStartOnAReusedEngineComparesItsOptionsAlone: one engine whose
// file path lies in a git repository births an Exact run with a stated bot
// origin, then builds the launch preimage of another run stating none, which
// carries the inferred origin. The same engine then starts the first run
// through Engine.Run: the inferred origin is no option of the engine, so the
// start is not refused on it, the stamp writes nothing, and the run keeps
// its stated origin.
func TestExactStartOnAReusedEngineComparesItsOptionsAlone(t *testing.T) {
	repo := initRepoForGitChokepoint(t)
	file := filepath.Join(repo, "main.bot")
	if err := os.WriteFile(file, []byte("workflow stamp_launch:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "add", "--", "main.bot")
	gittest.Run(t, repo, "commit", "-qm", "bot")
	s := exactCountingStore(t)
	ctx := context.Background()
	stated := &store.BotOrigin{Kind: "git", RepoRoot: "/launcher/checkout", Commit: "c0ffee", WorkflowPath: "main.bot", Package: "main.bot"}
	e := New(stampWorkflow(launchBudget()), s, newStubExecutor(), append(runnableOptions(t), WithFilePath(file))...)
	bound, born := bornLaunch(t, ctx, s, e, store.Run{ID: "stated", Status: store.RunStatusQueued, Inputs: exactInputs(), BotOrigin: stated})
	requireBornExact(t, born)
	if _, err := e.LaunchPreimage(ctx, store.Run{ID: "inferred"}); err != nil {
		t.Fatalf("LaunchPreimage of a launch stating no origin: %v", err)
	}
	s.reset()
	if err := e.Run(bound, "stated", exactInputs()); err != nil {
		t.Fatalf("Run on the engine that built a launch stating no origin since the birth: %v", err)
	}
	if got := s.fromStamp(); len(got) != 0 {
		t.Fatalf("the start stamp wrote %v, want nothing", got)
	}
	_, stored, err := store.ObserveRun(ctx, s, "stated")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored.BotOrigin, stated) || stored.Status != store.RunStatusFinished {
		t.Fatalf("the run reads origin %+v status %s, want its stated origin %+v, finished", stored.BotOrigin, stored.Status, stated)
	}
}

// TestExactStartOfAnUnstartableRunIsRefusedOnItsStatus: an Exact run no
// longer queued or running (cancelled, failed, finished) is refused on its
// status through Engine.Run, whatever the engine: one whose options
// contradict the birth, and one on a store whose birth policy cannot be
// given. Neither the comparison nor the policy read answers first, and
// nothing is written.
func TestExactStartOfAnUnstartableRunIsRefusedOnItsStatus(t *testing.T) {
	for _, status := range []store.RunStatus{store.RunStatusCancelled, store.RunStatusFailed, store.RunStatusFinished} {
		for name, tc := range map[string]struct {
			opts     []EngineOption
			censused bool
		}{
			"contradicting options": {opts: []EngineOption{WithRunName("other")}},
			"no birth policy":       {censused: true},
		} {
			t.Run(string(status)+", "+name, func(t *testing.T) {
				s := exactCountingStore(t)
				ctx := context.Background()
				bound, born := bornLaunch(t, ctx, s, New(stampWorkflow(launchBudget()), s, newStubExecutor(), exactBaseOptions()...), store.Run{ID: "ended", Status: store.RunStatusQueued, Inputs: exactInputs()})
				requireBornExact(t, born)
				if ok, err := s.UpdateRunStatusIf(bound, "ended", status, "", []store.RunStatus{store.RunStatusQueued}); !ok || err != nil {
					t.Fatalf("fixture: move the run to %s: %v %v", status, ok, err)
				}
				bound, ended, err := store.ObserveRun(store.WithoutRunDataBinding(ctx), s, "ended")
				if err != nil {
					t.Fatal(err)
				}
				if tc.censused {
					storetest.SetExactBirthsLedger(t, s, store.ExactBirthsCensused)
				}
				s.reset()
				err = New(stampWorkflow(launchBudget()), s, newStubExecutor(), append(exactBaseOptions(), tc.opts...)...).Run(bound, "ended", exactInputs())
				if err == nil || errors.Is(err, ErrLaunchContradiction) || errors.Is(err, store.ErrBirthRefused) || !strings.Contains(err.Error(), "already in status "+string(status)+", refusing to restart") {
					t.Fatalf("Run of a %s Exact run = %v, want the refusal of its status", status, err)
				}
				_, stored, err := store.ObserveRun(ctx, s, "ended")
				if err != nil {
					t.Fatal(err)
				}
				if got := s.fromStamp(); len(got) != 0 || stored.Status != status || stored.CASVersion != ended.CASVersion {
					t.Fatalf("the refused start wrote %v, the run reads status %s version %d, want nothing written: %s at version %d", got, stored.Status, stored.CASVersion, status, ended.CASVersion)
				}
			})
		}
	}
}

// clampedTokens is capsOnly under a pod ceiling of 500 tokens.
func clampedTokens() *ir.Budget {
	b := capsOnly()
	b.MaxTokens = 500
	return b
}

// exactExecutor is a stub executor, wrapped for the correction protocol's
// acquisition when correction is set.
func exactExecutor(correction bool) NodeExecutor {
	if correction {
		return preparedAccountingExecutor{newStubExecutor()}
	}
	return newStubExecutor()
}

// TestExactRestartWritesItsOwnCapsWithinTheBirth: an Exact run born with
// 900 tokens is started by a pod whose ceiling clamps it to 500, which
// writes 500. A restart with the born options and no ceiling (a redelivery,
// a takeover) is judged against the birth budget, not against pod 1's
// snapshot: it is started to its end, and the run reads the caps it
// enforced, the birth's 900, through SetRunBudgetSnapshot alone; the birth
// budget never moves. The restarted engine carries no imposed ceiling, so a
// live raise_budget still raises it.
func TestExactRestartWritesItsOwnCapsWithinTheBirth(t *testing.T) {
	for name, correction := range map[string]bool{"plain": false, "correction protocol": true} {
		t.Run(name, func(t *testing.T) {
			s := exactCountingStore(t)
			ctx := context.Background()
			opts := runnableOptions(t)
			bound, born := bornLaunch(t, ctx, s, New(stampWorkflow(capsOnly()), s, exactExecutor(correction), opts...), store.Run{ID: "restart", Status: store.RunStatusQueued, Inputs: exactInputs()})
			requireBornExact(t, born)
			birth := SnapshotBudgetForPersist(capsOnly())
			if !reflect.DeepEqual(born.BirthBudget, birth) || !reflect.DeepEqual(born.Budget, birth) {
				t.Fatalf("the born run reads budget %+v and birth budget %+v, want both %+v", born.Budget, born.BirthBudget, birth)
			}
			pod1 := New(stampWorkflow(clampedTokens()), s, exactExecutor(correction), opts...)
			if _, _, err := pod1.runResolveDoc(pod1.beginCorrectionEntry(bound, nil), "restart", exactInputs()); err != nil {
				t.Fatalf("start under pod 1's ceiling: %v", err)
			}
			restart, clamped, err := store.ObserveRun(store.WithoutRunDataBinding(ctx), s, "restart")
			if err != nil {
				t.Fatal(err)
			}
			if clamped.Budget == nil || clamped.Budget.MaxTokens != 500 {
				t.Fatalf("fixture: pod 1 left budget %+v, want its 500 tokens", clamped.Budget)
			}
			s.reset()
			e := New(stampWorkflow(capsOnly()), s, exactExecutor(correction), opts...)
			if err := e.Run(restart, "restart", exactInputs()); err != nil {
				t.Fatalf("restart with the born options after a clamped start: %v", err)
			}
			if got := s.fromStamp(); got["SetRunBudgetSnapshot"] != 1 || len(got) != 1 {
				t.Fatalf("the restart's stamp wrote %v, want one SetRunBudgetSnapshot and no save", got)
			}
			_, done, err := store.ObserveRun(ctx, s, "restart")
			if err != nil {
				t.Fatal(err)
			}
			if done.Status != store.RunStatusFinished || !reflect.DeepEqual(done.Budget, birth) || !reflect.DeepEqual(done.BirthBudget, birth) {
				t.Fatalf("the restarted run reads status %s budget %+v birth budget %+v, want finished with the restart's caps %+v and the birth budget unchanged", done.Status, done.Budget, done.BirthBudget, birth)
			}
			if b := e.workflow.Budget; b.CapImposed || b.Ceiling != (ir.BudgetCeiling{}) {
				t.Fatalf("the restarted engine's budget carries ceiling %+v (imposed %v), want none", b.Ceiling, b.CapImposed)
			}
			if raised, ok := newSharedBudget(e.workflow.Budget, iterlog.Nop()).RaiseCaps(ir.BudgetOverrides{MaxTokens: 5000}); !ok || raised.MaxTokens != 5000 {
				t.Fatalf("a live raise to 5000 tokens on the restarted engine's budget gives %+v (raised %v), want 5000", raised, ok)
			}
		})
	}
}

// TestExactFirstStartLooserThanItsBirthIsRefused: an Exact run born with
// 500 tokens, first started by an engine asking 900, is refused on
// Budget.MaxTokens (Loosened), whatever its current snapshot reads; nothing
// is written and a queued run stays queued.
func TestExactFirstStartLooserThanItsBirthIsRefused(t *testing.T) {
	for name, correction := range map[string]bool{"plain": false, "correction protocol": true} {
		t.Run(name, func(t *testing.T) {
			s := exactCountingStore(t)
			ctx := context.Background()
			opts := runnableOptions(t)
			bound, born := bornLaunch(t, ctx, s, New(stampWorkflow(clampedTokens()), s, exactExecutor(correction), opts...), store.Run{ID: "looser", Status: store.RunStatusQueued, Inputs: exactInputs()})
			requireBornExact(t, born)
			s.reset()
			err := New(stampWorkflow(capsOnly()), s, exactExecutor(correction), opts...).Run(bound, "looser", exactInputs())
			var refusal *LaunchContradictionError
			if !errors.As(err, &refusal) || refusal.Field != "Budget.MaxTokens" || !refusal.Loosened {
				t.Fatalf("first start asking 900 tokens of a birth granting 500 = %v, want the refusal of the loosened Budget.MaxTokens", err)
			}
			_, stored, err := store.ObserveRun(ctx, s, "looser")
			if err != nil {
				t.Fatal(err)
			}
			if got := s.fromStamp(); len(got) != 0 || stored.Status != store.RunStatusQueued || stored.CASVersion != born.CASVersion || !reflect.DeepEqual(stored.Budget, born.Budget) {
				t.Fatalf("the refused start wrote %v, the run reads status %s version %d budget %+v, want nothing written: queued at version %d, budget %+v", got, stored.Status, stored.CASVersion, stored.Budget, born.CASVersion, born.Budget)
			}
		})
	}
}

// TestExactStartOfARecordWithoutABirthBudget: an Exact record that carries
// no birth budget (born before Run.BirthBudget existed) is read as it is.
// A start whose caps equal its effective budget has no cap to judge and is
// started; one whose caps differ is refused (ErrNoBirthBudget), the birth's
// caps never guessed, and nothing is written.
func TestExactStartOfARecordWithoutABirthBudget(t *testing.T) {
	for name, tc := range map[string]struct {
		start   *ir.Budget
		refused bool
	}{
		"same caps":     {start: capsOnly()},
		"caps clamped":  {start: clampedTokens(), refused: true},
		"caps loosened": {start: func() *ir.Budget { b := capsOnly(); b.MaxTokens = 2000; return b }(), refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			s := exactCountingStore(t)
			ctx := context.Background()
			opts := runnableOptions(t)
			_, born := bornLaunch(t, ctx, s, New(stampWorkflow(capsOnly()), s, newStubExecutor(), opts...), store.Run{ID: "older", Status: store.RunStatusQueued, Inputs: exactInputs()})
			requireBornExact(t, born)
			path := filepath.Join(s.Root(), "runs", "older", "run.json")
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var doc map[string]json.RawMessage
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatal(err)
			}
			if _, ok := doc["birth_budget"]; !ok {
				t.Fatalf("fixture: the Exact record %s carries no birth_budget to remove", path)
			}
			delete(doc, "birth_budget")
			if raw, err = json.Marshal(doc); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, raw, 0o644); err != nil {
				t.Fatal(err)
			}
			bound, older, err := store.ObserveRun(store.WithoutRunDataBinding(ctx), s, "older")
			if err != nil {
				t.Fatalf("an Exact record without a birth budget does not read: %v", err)
			}
			if older.BirthBudget != nil || !bornExact(older) {
				t.Fatalf("fixture: the record reads birth budget %+v, binding %d × %d, want none on an Exact record", older.BirthBudget, older.FormatVersion, older.DataProtocol)
			}
			s.reset()
			err = New(stampWorkflow(tc.start), s, newStubExecutor(), opts...).Run(bound, "older", exactInputs())
			_, stored, observeErr := store.ObserveRun(ctx, s, "older")
			if observeErr != nil {
				t.Fatal(observeErr)
			}
			if !tc.refused {
				if err != nil || stored.Status != store.RunStatusFinished {
					t.Fatalf("start with the record's own caps = %v, status %s, want started to its end", err, stored.Status)
				}
				return
			}
			if !errors.Is(err, ErrNoBirthBudget) {
				t.Fatalf("start with other caps = %v, want ErrNoBirthBudget", err)
			}
			if got := s.fromStamp(); len(got) != 0 || stored.Status != store.RunStatusQueued || stored.CASVersion != older.CASVersion {
				t.Fatalf("the refused start wrote %v, the run reads status %s version %d, want nothing written: queued at version %d", got, stored.Status, stored.CASVersion, older.CASVersion)
			}
		})
	}
}
