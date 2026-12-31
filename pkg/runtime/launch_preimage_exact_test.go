//go:build iterion_exact

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// exactCountingStore is a countingRunStore that births Exact × Incarnation
// for the rest of the test (exactPolicy).
func exactCountingStore(t *testing.T) *countingRunStore {
	t.Helper()
	storetest.RequireIncarnation(t)
	s := newCountingRunStore(t)
	exactPolicy(t, s, store.ExactBirthsApplied)
	return s
}

// exactPolicy grants the exact-births token and sets s's ledger to state on
// both handles the birth policy is read through: the filesystem store, which
// its creation boundary reads (its own receiver), and the counting wrapper,
// which the engine's start reads (startsExact).
func exactPolicy(t *testing.T, s *countingRunStore, state store.ExactBirthsLedgerState) {
	t.Helper()
	storetest.GrantExactBirths(t)
	storetest.SetExactBirthsLedger(t, s.FilesystemRunStore, state)
	storetest.SetExactBirthsLedger(t, s, state)
}

// exactInputs are launch inputs an Exact birth keeps exact: an integer past
// float64's precision, an int and a string.
func exactInputs() map[string]any {
	return map[string]any{"big": json.Number("9007199254740993"), "count": 3, "target": "main"}
}

// requireBornExact fails unless run is bound Exact × Incarnation.
func requireBornExact(t *testing.T, run *store.Run) {
	t.Helper()
	if !bornExact(run) {
		t.Fatalf("fixture: run %s born format %d × protocol %d, want Exact × Incarnation", run.ID, run.FormatVersion, run.DataProtocol)
	}
}

// TestExactStartStampSavesNothing is ADR-181 D3's post-birth stamp on the
// filesystem store: a child run born Exact by store.PersistLaunchBirth from
// the launch preimage of an engine stating every option the stamp reads
// (everyStampOption), then started by an engine with the same options on the
// same inputs, is found equal: the stamp writes nothing, neither a
// whole-document save nor a granular write, and the run keeps every field
// it was born with.
func TestExactStartStampSavesNothing(t *testing.T) {
	s := exactCountingStore(t)
	ctx := context.Background()
	exec := newStubExecutor()
	parentCtx, parent := bornLaunch(t, ctx, s, New(stampWorkflow(nil), s, exec, parentOptions()...), store.Run{ID: "exact-parent"})
	requireBornExact(t, parent)
	bound, born := bornLaunch(t, parentCtx, s, New(stampWorkflow(launchBudget()), s, exec, everyStampOption("exact-parent")...), store.Run{ID: "exact-child", Inputs: exactInputs()})
	requireBornExact(t, born)

	s.reset()
	e := New(stampWorkflow(launchBudget()), s, exec, everyStampOption("exact-parent")...)
	_, run, err := e.runResolveDoc(bound, "exact-child", exactInputs())
	if err != nil {
		t.Fatalf("runResolveDoc of a run born from this engine's options: %v", err)
	}
	if got := s.fromStamp(); len(got) != 0 {
		t.Fatalf("the stamp of an Exact run born from the same options wrote %v, want nothing", got)
	}
	_, stored, err := store.ObserveRun(ctx, s, "exact-child")
	if err != nil {
		t.Fatal(err)
	}
	diffs, err := store.RunFieldDifferences(ctx, born, stored)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range diffs {
		if d.Launch {
			t.Errorf("launch field %s moved after the birth", d.Field)
		}
	}
	if run.Name != born.Name || run.Inputs["big"] != json.Number("9007199254740993") {
		t.Fatalf("the started run reads name %q inputs %v, want the born facts", run.Name, run.Inputs)
	}
}

// uncontracted is stampWorkflow without its public contract.
func uncontracted(budget *ir.Budget) *ir.Workflow {
	wf := stampWorkflow(budget)
	wf.Contract, wf.Contracts = nil, nil
	return wf
}

// exactBaseOptions is the option set of the contradiction table's births.
func exactBaseOptions() []EngineOption {
	return []EngineOption{
		WithLogger(iterlog.Nop()),
		WithWorkflowHash("sha256:exact-base"),
		WithRunName("exact-base"),
		WithRunnerPool("pool-a"),
		WithPermissionOverride("deny"),
		WithCodemodeOverride("off", nil),
	}
}

// TestExactStartStampRefusesWhatItsBirthContradicts: an engine whose launch
// facts differ from the Exact run's birth is refused at the stamp, the first
// differing field named, launch fields first; nothing is written and the
// born value stands. A resume re-statement of a launch override reaching
// the start is one of them: a run's launch overrides are its birth's.
func TestExactStartStampRefusesWhatItsBirthContradicts(t *testing.T) {
	budget := launchBudget()
	warned := *budget
	warned.WarnTokens = 50
	for name, tc := range map[string]struct {
		wf     *ir.Workflow
		opts   []EngineOption
		inputs map[string]any
		field  string
		launch bool
	}{
		"codemode re-statement":   {opts: []EngineOption{WithCodemodeOverride("on", nil)}, field: "CodemodeOverride", launch: true},
		"permission re-statement": {opts: []EngineOption{WithPermissionOverride("ask")}, field: "PermissionOverride", launch: true},
		"runner pool":             {opts: []EngineOption{WithRunnerPool("pool-b")}, field: "RunnerPool", launch: true},
		"input value":             {inputs: map[string]any{"big": json.Number("9007199254740993"), "count": 4, "target": "main"}, field: "Inputs", launch: true},
		"input precision":         {inputs: map[string]any{"big": float64(9007199254740993), "count": 3, "target": "main"}, field: "Inputs", launch: true},
		"public contract":         {wf: uncontracted(budget), field: "PublicContract", launch: true},
		"budget warning":          {wf: stampWorkflow(&warned), field: "Budget.WarnTokens", launch: true},
		"execution fact":          {opts: []EngineOption{WithRunName("other")}, field: "Name"},
	} {
		t.Run(name, func(t *testing.T) {
			s := exactCountingStore(t)
			ctx := context.Background()
			exec := newStubExecutor()
			bound, born := bornLaunch(t, ctx, s, New(stampWorkflow(budget), s, exec, exactBaseOptions()...), store.Run{ID: "contradicted", Inputs: exactInputs()})
			requireBornExact(t, born)
			wf, inputs := tc.wf, tc.inputs
			if wf == nil {
				wf = stampWorkflow(budget)
			}
			if inputs == nil {
				inputs = exactInputs()
			}
			s.reset()
			e := New(wf, s, exec, append(exactBaseOptions(), tc.opts...)...)
			_, _, err := e.runResolveDoc(bound, "contradicted", inputs)
			var refusal *LaunchContradictionError
			if !errors.As(err, &refusal) || !errors.Is(err, ErrLaunchContradiction) || refusal.Field != tc.field || refusal.Launch != tc.launch || refusal.Preimage {
				t.Fatalf("runResolveDoc = %v, want the stamp's refusal naming %s (launch %v)", err, tc.field, tc.launch)
			}
			if got := s.fromStamp(); len(got) != 0 {
				t.Fatalf("the refused stamp wrote %v, want nothing", got)
			}
			_, stored, err := store.ObserveRun(ctx, s, "contradicted")
			if err != nil {
				t.Fatal(err)
			}
			diffs, err := store.RunFieldDifferences(ctx, born, stored)
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range diffs {
				if d.Field == tc.field {
					t.Fatalf("the refused stamp overwrote %s", d.Field)
				}
			}
		})
	}
}

// TestExactStartStampWritesTheEffectiveBudgetGranularly: a pod's platform
// ceiling clamps the budget caps after the launch. The start of an Exact run
// writes the clamped caps through SetRunBudgetSnapshot, the effective
// budget's granular writer, and saves no document.
func TestExactStartStampWritesTheEffectiveBudgetGranularly(t *testing.T) {
	s := exactCountingStore(t)
	ctx := context.Background()
	exec := newStubExecutor()
	bound, born := bornLaunch(t, ctx, s, New(stampWorkflow(launchBudget()), s, exec, exactBaseOptions()...), store.Run{ID: "clamped", Inputs: exactInputs()})
	requireBornExact(t, born)
	clamped := launchBudget()
	clamped.MaxCostUSD = 5
	s.reset()
	e := New(stampWorkflow(clamped), s, exec, exactBaseOptions()...)
	_, run, err := e.runResolveDoc(bound, "clamped", exactInputs())
	if err != nil {
		t.Fatalf("runResolveDoc under a clamped budget: %v", err)
	}
	if got := s.fromStamp(); got["SetRunBudgetSnapshot"] != 1 || len(got) != 1 {
		t.Fatalf("the stamp wrote %v, want one SetRunBudgetSnapshot and no save", got)
	}
	_, stored, err := store.ObserveRun(ctx, s, "clamped")
	if err != nil {
		t.Fatal(err)
	}
	if stored.Budget == nil || stored.Budget.MaxCostUSD != 5 || stored.Budget.WarnTokens != born.Budget.WarnTokens || run.Budget.MaxCostUSD != 5 {
		t.Fatalf("stored budget %+v, started run's %+v: want the clamped cost beside the born warning", stored.Budget, run.Budget)
	}
}

// TestExactRunExecutesAndResumesThroughItsBirth: an Exact run born from an
// engine's launch preimage runs to its human gate through Engine.Run with
// no write from the stamp, and resumes to its end. The resume carries a
// re-stated codemode override: a resume never reaches the start stamp, so it
// runs, and the run keeps its born override, which no writer changes after
// the birth.
func TestExactRunExecutesAndResumesThroughItsBirth(t *testing.T) {
	s := exactCountingStore(t)
	ctx := context.Background()
	exec := newStubExecutor()
	exec.on("analyze", func(map[string]any) (map[string]any, error) {
		return map[string]any{"summary": "needs review"}, nil
	})
	work := t.TempDir()
	opts := func(codemode string) []EngineOption {
		return []EngineOption{WithLogger(iterlog.Nop()), WithWorkflowHash("sha256:human"), WithRunName("human"), WithWorkDir(work), WithSandboxOverride("none"), WithCodemodeOverride(codemode, nil)}
	}
	bound, born := bornLaunch(t, ctx, s, New(humanWorkflow(), s, exec, opts("off")...), store.Run{ID: "exact-human", Inputs: exactInputs()})
	requireBornExact(t, born)
	s.reset()
	if err := New(humanWorkflow(), s, exec, opts("off")...).Run(bound, "exact-human", exactInputs()); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run = %v, want the human gate's pause", err)
	}
	if got := s.fromStamp(); len(got) != 0 {
		t.Fatalf("the start stamp of an Exact run wrote %v, want nothing", got)
	}
	resumeCtx, _, err := store.ObserveRun(ctx, s, "exact-human")
	if err != nil {
		t.Fatal(err)
	}
	if err := New(humanWorkflow(), s, exec, opts("on")...).ResumeWithHostInputs(resumeCtx, "exact-human", map[string]any{"approve": true}, nil); err != nil {
		t.Fatalf("resume of an Exact run with a re-stated override: %v", err)
	}
	_, done, err := store.ObserveRun(ctx, s, "exact-human")
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != store.RunStatusFinished || done.CodemodeOverride != "off" {
		t.Fatalf("resumed run status %s codemode %q, want finished with its born override", done.Status, done.CodemodeOverride)
	}
}

// TestExactBindingStartsAsItsStorePolicySays: the start compares only on a
// store whose births go through a launch preimage (startsExact). A run bound
// Exact by an explicit binding on a store that births legacy (the creators of
// the qualification suites) carries no preimage and keeps the stamp and its
// save. The same explicit birth on a store that births Exact is started by
// the compare, refused when the engine states facts its birth does not
// carry. A store whose policy cannot be given (its exact-births step
// censused) refuses the start before any write.
func TestExactBindingStartsAsItsStorePolicySays(t *testing.T) {
	storetest.RequireIncarnation(t)
	ctx := context.Background()
	opts := exactBaseOptions()
	explicit := func(t *testing.T, s *countingRunStore, id string) context.Context {
		t.Helper()
		created, err := store.CreateRunWithValueFormat(ctx, s, store.RunCreateSpec{ID: id, WorkflowName: "stamp-launch", Format: store.ExactValueFormat, DataProtocol: store.IncarnationRunData})
		if err != nil {
			t.Fatal(err)
		}
		requireBornExact(t, created)
		bound, _, err := store.ObserveRun(ctx, s, id)
		if err != nil {
			t.Fatal(err)
		}
		s.reset()
		return bound
	}
	t.Run("legacy policy", func(t *testing.T) {
		s := newCountingRunStore(t)
		bound := explicit(t, s, "explicit-legacy")
		_, run, err := New(stampWorkflow(launchBudget()), s, newStubExecutor(), opts...).runResolveDoc(bound, "explicit-legacy", nil)
		if err != nil {
			t.Fatalf("runResolveDoc of an explicit Exact binding on a legacy store: %v", err)
		}
		if got := s.fromStamp(); got["SaveRun"] != 1 || len(got) != 1 || run.Name != "exact-base" {
			t.Fatalf("the stamp wrote %v and named the run %q, want today's one save of the engine's facts", got, run.Name)
		}
	})
	t.Run("exact policy", func(t *testing.T) {
		s := newCountingRunStore(t)
		exactPolicy(t, s, store.ExactBirthsApplied)
		bound := explicit(t, s, "explicit-exact")
		_, _, err := New(stampWorkflow(launchBudget()), s, newStubExecutor(), opts...).runResolveDoc(bound, "explicit-exact", nil)
		var refusal *LaunchContradictionError
		if !errors.As(err, &refusal) || !refusal.Launch {
			t.Fatalf("runResolveDoc of an explicit Exact birth on an Exact store = %v, want the stamp's refusal of a launch field", err)
		}
		if got := s.fromStamp(); len(got) != 0 {
			t.Fatalf("the refused stamp wrote %v, want nothing", got)
		}
	})
	t.Run("no policy", func(t *testing.T) {
		s := newCountingRunStore(t)
		exactPolicy(t, s, store.ExactBirthsApplied)
		bound := explicit(t, s, "explicit-censused")
		storetest.SetExactBirthsLedger(t, s, store.ExactBirthsCensused)
		_, _, err := New(stampWorkflow(launchBudget()), s, newStubExecutor(), opts...).runResolveDoc(bound, "explicit-censused", nil)
		if !errors.Is(err, store.ErrBirthRefused) {
			t.Fatalf("runResolveDoc on a censused store = %v, want the policy's refusal", err)
		}
		_, stored, err := store.ObserveRun(ctx, s, "explicit-censused")
		if err != nil {
			t.Fatal(err)
		}
		if got := s.fromStamp(); len(got) != 0 || stored.Status != store.RunStatusRunning || stored.CASVersion != 1 {
			t.Fatalf("the refused start wrote %v, run status %s version %d, want nothing written", got, stored.Status, stored.CASVersion)
		}
	})
}
