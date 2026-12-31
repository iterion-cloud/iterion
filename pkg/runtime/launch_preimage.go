package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// LaunchPreimage is phase 0 of a birth this engine executes (ADR-181 D3):
// launch, the launcher's own facts (its run ID, inputs, bot, repository, the
// facts no engine option states), stamped with every fact the engine's
// post-birth stamp writes (stampRunMetadata, the one list of them), frozen by
// store.FreezeRunLaunch. An empty workflow name is the engine workflow's.
// ctx is the birth's: a child's carries its parent's binding.
//
// A fact launch states and the engine's options state otherwise is refused
// with a LaunchContradictionError naming it, never overwritten: a field the
// stamp overwrites, and the execution context the stamp keeps when the run
// carries one. That context is frozen normalized (normalizeLaunchContext),
// and the effective budget the stamp writes is frozen as the birth budget
// (birthBudget). A run born from the preimage (store.PersistLaunchBirth) and
// started by an engine with the same options, on the same inputs, is found
// equal by the post-birth stamp, which then saves nothing (stampBornExact).
// A launch that states no bot origin carries the engine's: its option's, else
// the one inferred from its file path (inferredBotOrigin). An inferred origin
// never contradicts a stated one, and the builder writes no engine state: the
// next launch or start of a reused engine sees its options alone. A child's
// trust and commit pin are its parent's, which the store gives it at the
// seal: the preimage carries only what the launch states of them, and an
// engine whose options state another trust is refused at the start of an
// Exact run (compareBornExact), while a legacy start stamps it and saves, as
// it always has.
//
// The launch's inputs are read by store.FreezeRunLaunch alone, never by the
// comparisons above: a legacy birth records them as its legacy record reads
// them back, and only a birth that records them exactly refuses what the
// exact codec refuses. The engine that starts the run is handed the
// launcher's own inputs, as before the port.
func (e *Engine) LaunchPreimage(ctx context.Context, launch store.Run) (*store.RunLaunchPreimage, error) {
	if e.workflow == nil {
		return nil, fmt.Errorf("runtime: launch preimage of run %s: the engine has no workflow", launch.ID)
	}
	if launch.WorkflowName == "" {
		launch.WorkflowName = e.workflow.Name
	}
	if launch.BotOrigin == nil && e.botOrigin == nil {
		launch.BotOrigin = e.inferredBotOrigin()
	}
	stamped := launch
	if err := e.stampRunMetadata(&stamped); err != nil {
		return nil, fmt.Errorf("runtime: launch preimage of run %s: %w", launch.ID, err)
	}
	stamped.BirthBudget = birthBudget(stamped.Budget)
	if err := refuseOverwrittenLaunch(ctx, &launch, &stamped); err != nil {
		return nil, err
	}
	if err := e.refuseKeptExecutionContext(ctx, &launch); err != nil {
		return nil, err
	}
	if err := normalizeLaunchContext(&stamped); err != nil {
		return nil, err
	}
	if stamped.ParentRunID != "" {
		// A child's workspace provenance is its parent's, which the store
		// gives it at the seal (store.ChildTrustFromParent): the preimage
		// states only what the launch itself states of it.
		stamped.Trust, stamped.RepoSHAExpected = launch.Trust, launch.RepoSHAExpected
	}
	return store.FreezeRunLaunch(ctx, &stamped)
}

// LaunchPreimageOf is the launch preimage (LaunchPreimage) of the run the
// engine New(wf, s, exec, opts...) executes, for a launcher that births the
// run before that engine exists: the launcher's executor is built for its
// born run (runview.BuildExecutor reads it), and an engine takes its
// executor at construction. The preimage reads the workflow and the options
// alone, never the executor, so the engine the launcher then builds from the
// same wf, s and opts starts the run on this birth: an Exact start compares
// the two and refuses any difference (compareBornExact), a legacy start
// stamps and saves as it always has. The engine built here executes nothing
// and logs nothing.
func LaunchPreimageOf(ctx context.Context, wf *ir.Workflow, s store.RunStore, launch store.Run, opts ...EngineOption) (*store.RunLaunchPreimage, error) {
	quiet := append(slices.Clone(opts), WithLogger(nil))
	return New(wf, s, nil, quiet...).LaunchPreimage(ctx, launch)
}

// directLaunch is phase 0 of a direct Engine.Run's birth (runResolveDoc: no
// document yet, ctx bound to no run): this engine is the run's launcher, and
// the run is born from its own launch preimage (ADR-181 D3). The launch
// states the run ID, the inputs and the parent; the engine's options state
// the rest. A child's preimage shares its parent's binding, observed through
// the store's read door (store.ObserveRun): a parent that cannot be read
// refuses the birth (store.ErrChildParentUnreadable), as the store refuses a
// child whose parent it cannot read. The returned context is the one the
// birth is made under.
func (e *Engine) directLaunch(ctx context.Context, runID string, inputs map[string]any) (context.Context, *store.RunLaunchPreimage, error) {
	if e.parentRunID != "" {
		bound, _, err := store.ObserveRun(ctx, e.store, e.parentRunID)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: child run %s names parent %q: %w", store.ErrChildParentUnreadable, runID, e.parentRunID, err)
		}
		ctx = bound
	}
	p, err := e.LaunchPreimage(ctx, store.Run{ID: runID, ParentRunID: e.parentRunID, Inputs: inputs})
	if err != nil {
		return nil, nil, err
	}
	return ctx, p, nil
}

// normalizeLaunchContext freezes the normalized form of the execution
// context run carries. The first execution normalizes the whole context it
// reconciles (reconcileExecutionWorkspace), so a launch stating one
// unnormalized would see its launch sub-fields (Version, Policy,
// BusinessStores) move after the birth. The launch's own value is left
// untouched.
func normalizeLaunchContext(run *store.Run) error {
	if run.ExecutionContext == nil {
		return nil
	}
	frozen := run.ExecutionContext.Clone()
	if err := frozen.Normalize(); err != nil {
		return fmt.Errorf("runtime: launch preimage of run %s: the launch's execution context: %w", run.ID, err)
	}
	run.ExecutionContext = frozen
	return nil
}

// birthBudget is the birth budget of a launch whose effective budget is b
// (Run.BirthBudget): a copy, and an empty budget when the birth grants no
// cap, so that a record born before the field existed (nil) is told apart
// from a birth with no budget. The store keeps it on an Exact birth only.
func birthBudget(b *store.RunBudget) *store.RunBudget {
	var born store.RunBudget
	if b != nil {
		born = *b
	}
	return &born
}

// refuseOverwrittenLaunch refuses a stamp that changed a field the launch
// set: the launcher and the engine's options state two values of one fact.
// The stamp writes no input (stampRunMetadata), so every run compared here
// holds the launch's own inputs map, which store.RunFieldDifferences never
// reads: the launch's inputs are read once, by store.FreezeRunLaunch, which
// holds for a legacy birth what the exact codec refuses.
func refuseOverwrittenLaunch(ctx context.Context, launch, stamped *store.Run) error {
	changed, err := store.RunFieldDifferences(ctx, stamped, launch)
	if err != nil || len(changed) == 0 {
		return err
	}
	inputs := launch.Inputs
	set, err := store.RunFieldDifferences(ctx, &store.Run{Inputs: inputs}, launch)
	if err != nil {
		return err
	}
	stated := make(map[string]bool, len(set))
	for _, d := range set {
		stated[d.Field] = true
	}
	for _, d := range changed {
		if stated[d.Field] {
			return &LaunchContradictionError{RunID: launch.ID, Field: d.Field, Launch: d.Launch, Preimage: true}
		}
	}
	return nil
}

// refuseKeptExecutionContext refuses a launch whose execution context
// differs from the one the engine's options state. The stamp keeps a context
// the run already carries (stampRunMetadata), so refuseOverwrittenLaunch
// never sees this one. Both are compared normalized, as the stamp and phase 1
// write them; the refusal names the first differing sub-field.
func (e *Engine) refuseKeptExecutionContext(ctx context.Context, launch *store.Run) error {
	if launch.ExecutionContext == nil || e.executionContext == nil {
		return nil
	}
	stated, own := launch.ExecutionContext.Clone(), e.executionContext.Clone()
	if err := stated.Normalize(); err != nil {
		return fmt.Errorf("runtime: launch preimage of run %s: the launch's execution context: %w", launch.ID, err)
	}
	if err := own.Normalize(); err != nil {
		return fmt.Errorf("runtime: launch preimage of run %s: invalid execution context: %w", launch.ID, err)
	}
	diffs, err := store.RunFieldDifferences(ctx, &store.Run{ID: launch.ID, ExecutionContext: own}, &store.Run{ID: launch.ID, ExecutionContext: stated})
	if err != nil || len(diffs) == 0 {
		return err
	}
	return &LaunchContradictionError{RunID: launch.ID, Field: diffs[0].Field, Launch: diffs[0].Launch, Preimage: true}
}

// settleBotOrigin infers the workflow's code provenance from the engine's
// file path when no option stated one, once per engine, for a legacy start's
// stamp (runResolveDoc). A launch preimage reads the inferred origin without
// settling it (LaunchPreimage). An Exact start never settles it: its origin
// is its birth's, and an origin observed
// from the starting engine's checkout (another commit, a dirty tree, another
// path) is no launch fact.
func (e *Engine) settleBotOrigin() {
	if e.botOrigin == nil {
		e.botOrigin = e.inferredBotOrigin()
	}
}

// ErrLaunchContradiction classifies a LaunchContradictionError.
var ErrLaunchContradiction = errors.New("runtime: the engine's launch facts contradict the run's launch")

// LaunchContradictionError refuses the start of an Exact run on whose birth
// the engine's post-birth stamp disagrees (ADR-181 D3), or a launch preimage
// whose launcher and engine options disagree. Field is the first such field
// in the declaration order of store.Run (a split field's sub-field as
// "Field.SubField"). Launch says it belongs to the immutable launch
// projection; otherwise it is an execution fact the birth carries and no
// granular writer of the start writes, or an effective budget cap the
// engine loosens (Loosened). Nothing was written.
type LaunchContradictionError struct {
	RunID  string
	Field  string
	Launch bool
	// Preimage marks the builder's refusal (LaunchPreimage): the launch
	// states the field and the engine's options state another value.
	Preimage bool
	// Loosened marks an effective budget cap (Budget's execution
	// sub-fields) the engine sets looser than the birth's (Run.BirthBudget),
	// or unsets: a start writes caps a platform ceiling tightens, never one
	// the birth did not grant.
	Loosened bool
}

func (e *LaunchContradictionError) Error() string {
	if e.Preimage {
		return fmt.Sprintf("%v: run %s: the launch states %s and the engine's options state another value", ErrLaunchContradiction, e.RunID, e.Field)
	}
	if e.Loosened {
		return fmt.Sprintf("%v: run %s: the engine's %s is looser than the run's birth, and the start of an exact run writes a budget cap only when it is at most the birth's: relaunch with these options", ErrLaunchContradiction, e.RunID, e.Field)
	}
	if e.Launch {
		return fmt.Sprintf("%v: run %s: launch field %s differs from the run's birth, and an exact run's launch projection is immutable: relaunch with these options", ErrLaunchContradiction, e.RunID, e.Field)
	}
	return fmt.Sprintf("%v: run %s: %s differs from the run's birth, and the start of an exact run writes it through no granular writer: relaunch with these options", ErrLaunchContradiction, e.RunID, e.Field)
}

func (e *LaunchContradictionError) Unwrap() error { return ErrLaunchContradiction }

// ErrNoBirthBudget refuses the start of an Exact run whose effective budget
// caps differ from the engine's while its record carries no birth budget
// (Run.BirthBudget): a record born before the field existed. The caps its
// birth granted are never guessed, and nothing is written.
var ErrNoBirthBudget = errors.New("runtime: the exact run carries no birth budget")

// bornExact reports whether run is bound Exact × Incarnation, the only pair
// an exact birth policy births (store.ExactBirths). A build without the
// iterion_exact tag loads no protocol-1 run, so every run it starts is
// legacy.
func bornExact(run *store.Run) bool {
	format, protocol := store.ExactBirths.Binding()
	return store.ValueFormat(run.FormatVersion) == format && run.DataProtocol == protocol
}

// startsExact reports whether the start of run compares instead of saving
// (stampBornExact): run is bound Exact × Incarnation on a store whose birth
// policy is exact (store.BirthPolicyOf), the store whose births go through a
// launch preimage. A run bound Exact on a store that births legacy was born
// through an explicit binding (the creators of the qualification suites),
// carries no launch preimage, and keeps the stamp and its save. The policy is
// read once per start, before any write of it; a policy the store cannot
// give refuses the start of a run bound Exact.
func (e *Engine) startsExact(ctx context.Context, run *store.Run) (bool, error) {
	if !bornExact(run) {
		return false, nil
	}
	policy, err := store.BirthPolicyOf(ctx, e.store)
	if err != nil {
		return false, fmt.Errorf("runtime: run %s is bound Exact, and its store gives no birth policy: %w", run.ID, err)
	}
	return policy == store.ExactBirths, nil
}

// bornExactStart is compareBornExact's verdict on a start the birth admits.
type bornExactStart struct {
	// budget is the effective budget the engine's stamp computes.
	budget *store.RunBudget
	// writeBudget says its caps differ from the run's effective budget,
	// none looser than the birth's.
	writeBudget bool
}

// compareBornExact is the post-birth stamp of an Exact run (ADR-181 D3),
// made before any write of the start (runResolveDoc calls it before the
// pickup transition). It applies the engine's stamp (inputs, then
// stampRunMetadata) to a copy of run and compares the copy with run: the
// immutable launch projection, and every execution fact the stamp writes. It
// writes nothing.
//
//   - Equal: the run was born from this engine's options (LaunchPreimage),
//     or from the queue message that delivers it (QueuedLaunchPreimage).
//   - A host-stated launch field the birth leaves unstated
//     (hostStatedLaunchFields): the host's value is neither compared nor
//     written, and the run keeps its birth's.
//   - The engine's budget caps (Budget's execution sub-fields) differ from
//     the run's effective budget, none looser than the birth's
//     (Run.BirthBudget, never the effective budget an earlier start or a
//     pod's ceiling wrote): writeBudget, for stampBornExact, so the run
//     reads the caps this start enforces.
//   - Any other difference: a LaunchContradictionError naming the first
//     field, launch fields first: an execution fact the start has no
//     granular writer for, or a budget cap looser than the birth's
//     (tightensBudgetCap). The born value is never overwritten. A cap to
//     judge on a record that carries no birth budget is ErrNoBirthBudget.
//
// Inputs compare in their value class (store.RunFieldDifferences): a start
// re-states the born inputs exactly, or passes none and the born ones stand.
// A consumer decoding them from JSON without the exact codec reads every
// number as a float64, and passes none.
func (e *Engine) compareBornExact(ctx context.Context, run *store.Run, inputs map[string]any) (bornExactStart, error) {
	want := *run
	if len(inputs) > 0 {
		want.Inputs = inputs
	}
	if err := e.stampRunMetadata(&want); err != nil {
		return bornExactStart{}, err
	}
	diffs, err := store.RunFieldDifferences(ctx, &want, run)
	if err != nil {
		return bornExactStart{}, fmt.Errorf("runtime: compare run %s with its birth: %w", run.ID, err)
	}
	start := bornExactStart{budget: want.Budget}
	var refused error
	for _, d := range diffs {
		switch {
		case unstatedHostFact(d.Field, run):
		case d.Launch:
			return bornExactStart{}, &LaunchContradictionError{RunID: run.ID, Field: d.Field, Launch: true}
		case refused != nil:
		case !strings.HasPrefix(d.Field, "Budget."):
			refused = &LaunchContradictionError{RunID: run.ID, Field: d.Field}
		case run.BirthBudget == nil:
			refused = fmt.Errorf("%w: run %s: the engine's %s differs from the run's, and its birth budget is unknown: relaunch with these options", ErrNoBirthBudget, run.ID, d.Field)
		case !tightensBudgetCap(d.Field, run.BirthBudget, want.Budget):
			refused = &LaunchContradictionError{RunID: run.ID, Field: d.Field, Loosened: true}
		default:
			start.writeBudget = true
		}
	}
	if refused != nil {
		return bornExactStart{}, refused
	}
	return start, nil
}

// hostStatedLaunchFields are the launch fields an engine's options may state
// from the host it runs on rather than from the launch, each with whether a
// run states it: the sandbox override a runner's configuration sets, and the
// bundle a runner materializes, or resolves from its own image, with its
// pod-local path. A launch that states one (a local launch's --sandbox, its
// bundle) freezes it in its birth, compared as every launch field is. A birth
// that leaves one unstated (a cloud launch, whose runner's pod is not its
// launcher) leaves it to the host: the post-birth stamp neither compares it
// nor writes it (unstatedHostFact, ADR-181 D3).
var hostStatedLaunchFields = map[string]func(*store.Run) bool{
	"SandboxOverride":   func(r *store.Run) bool { return r.SandboxOverride != "" },
	"BundleHash":        func(r *store.Run) bool { return r.BundleHash != "" },
	"BundlePath":        func(r *store.Run) bool { return r.BundlePath != "" },
	"BundleName":        func(r *store.Run) bool { return r.BundleName != "" },
	"BundleVersion":     func(r *store.Run) bool { return r.BundleVersion != "" },
	"BundleWorkflow":    func(r *store.Run) bool { return r.BundleWorkflow != "" },
	"BundleDisplayName": func(r *store.Run) bool { return r.BundleDisplayName != "" },
}

// unstatedHostFact reports whether field is a host-stated launch field
// (hostStatedLaunchFields) the birth born leaves unstated.
func unstatedHostFact(field string, born *store.Run) bool {
	stated, ok := hostStatedLaunchFields[field]
	return ok && !stated(born)
}

// stampBornExact makes the one write of an Exact start compareBornExact
// admitted: the caps this start enforces go through SetRunBudgetSnapshot,
// the granular writer of the effective budget, never a whole-document save,
// as a resume writes its own (stampEffectiveBudget). run
// then holds the stamp's view: the launch inputs when the start passed any,
// and the effective budget.
func (e *Engine) stampBornExact(ctx context.Context, run *store.Run, inputs map[string]any, start bornExactStart) error {
	if start.writeBudget {
		if err := e.store.SetRunBudgetSnapshot(ctx, run.ID, start.budget); err != nil {
			return fmt.Errorf("runtime: write the effective budget of run %s: %w", run.ID, err)
		}
	}
	if len(inputs) > 0 {
		run.Inputs = inputs
	}
	run.Budget = start.budget
	return nil
}

// tightensBudgetCap reports whether want's value of the effective budget cap
// field (Budget's execution sub-field, "Budget.MaxCostUSD") is at most
// born's, as ir.Budget.ClampToCeiling reads a cap: a nil budget, a
// non-positive number and an unparseable duration are unlimited. A field it
// does not know is not tightened.
func tightensBudgetCap(field string, born, want *store.RunBudget) bool {
	var b, w store.RunBudget
	if born != nil {
		b = *born
	}
	if want != nil {
		w = *want
	}
	switch field {
	case "Budget.MaxCostUSD":
		return capAtMost(w.MaxCostUSD, b.MaxCostUSD)
	case "Budget.MaxTokens":
		return capAtMost(w.MaxTokens, b.MaxTokens)
	case "Budget.MaxIterations":
		return capAtMost(w.MaxIterations, b.MaxIterations)
	case "Budget.MaxParallelBranches":
		return capAtMost(w.MaxParallelBranches, b.MaxParallelBranches)
	case "Budget.MaxDuration":
		return capAtMost(capDuration(w.MaxDuration), capDuration(b.MaxDuration))
	}
	return false
}

// capAtMost reports whether cap want is at most cap born, a non-positive cap
// being unlimited.
func capAtMost[T int | float64 | time.Duration](want, born T) bool {
	return born <= 0 || (want > 0 && want <= born)
}

// capDuration reads a persisted duration cap; an unparseable one is
// unlimited (0), as ir.Budget.ClampToCeiling reads it.
func capDuration(s string) time.Duration {
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0
	}
	return d
}
