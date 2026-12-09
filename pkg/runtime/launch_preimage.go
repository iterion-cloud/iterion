package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"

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
// with a LaunchContradictionError naming it, never overwritten. A run born
// from the preimage (store.PersistLaunchBirth) and started by an engine with
// the same options, on the same inputs, is found equal by the post-birth
// stamp, which then saves nothing (stampBornExact). The engine's bot origin
// is settled here as an entry settles it, so both read the same one.
func (e *Engine) LaunchPreimage(ctx context.Context, launch store.Run) (*store.RunLaunchPreimage, error) {
	if e.workflow == nil {
		return nil, fmt.Errorf("runtime: launch preimage of run %s: the engine has no workflow", launch.ID)
	}
	if launch.WorkflowName == "" {
		launch.WorkflowName = e.workflow.Name
	}
	e.settleBotOrigin()
	stamped := launch
	if err := e.stampRunMetadata(&stamped); err != nil {
		return nil, fmt.Errorf("runtime: launch preimage of run %s: %w", launch.ID, err)
	}
	if err := refuseOverwrittenLaunch(ctx, &launch, &stamped); err != nil {
		return nil, err
	}
	return store.FreezeRunLaunch(ctx, &stamped)
}

// refuseOverwrittenLaunch refuses a stamp that changed a field the launch
// set: the launcher and the engine's options state two values of one fact.
func refuseOverwrittenLaunch(ctx context.Context, launch, stamped *store.Run) error {
	changed, err := store.RunFieldDifferences(ctx, stamped, launch)
	if err != nil || len(changed) == 0 {
		return err
	}
	set, err := store.RunFieldDifferences(ctx, &store.Run{}, launch)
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

// settleBotOrigin infers the workflow's code provenance from the engine's
// file path when no option stated one. An entry and LaunchPreimage settle it
// alike, once per engine.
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
// granular writer of the start writes. Nothing was written.
type LaunchContradictionError struct {
	RunID  string
	Field  string
	Launch bool
	// Preimage marks the builder's refusal (LaunchPreimage): the launch
	// states the field and the engine's options state another value.
	Preimage bool
}

func (e *LaunchContradictionError) Error() string {
	if e.Preimage {
		return fmt.Sprintf("%v: run %s: the launch states %s and the engine's options state another value", ErrLaunchContradiction, e.RunID, e.Field)
	}
	if e.Launch {
		return fmt.Sprintf("%v: run %s: launch field %s differs from the run's birth, and an exact run's launch projection is immutable: relaunch with these options", ErrLaunchContradiction, e.RunID, e.Field)
	}
	return fmt.Sprintf("%v: run %s: %s differs from the run's birth, and the start of an exact run writes it through no granular writer: relaunch with these options", ErrLaunchContradiction, e.RunID, e.Field)
}

func (e *LaunchContradictionError) Unwrap() error { return ErrLaunchContradiction }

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

// stampBornExact is the post-birth stamp of an Exact run (ADR-181 D3). It
// applies the engine's stamp (inputs, then stampRunMetadata) to a copy of
// run and compares the copy with run: the immutable launch projection, and
// every execution fact the stamp writes.
//
//   - Equal: nothing is written. The run was born from this engine's options
//     (LaunchPreimage).
//   - The effective budget's caps differ (Budget's execution sub-fields: a
//     pod's platform ceiling clamps them after the launch): they are written
//     through SetRunBudgetSnapshot, the granular writer of the effective
//     budget, never by a whole-document save.
//   - Any other field differs: a LaunchContradictionError naming the first,
//     launch fields first. The born value is never overwritten.
//
// On success run holds the stamp's view: inputs and the effective budget.
func (e *Engine) stampBornExact(ctx context.Context, run *store.Run, inputs map[string]any) error {
	want := *run
	if len(inputs) > 0 {
		want.Inputs = inputs
	}
	if err := e.stampRunMetadata(&want); err != nil {
		return err
	}
	diffs, err := store.RunFieldDifferences(ctx, &want, run)
	if err != nil {
		return fmt.Errorf("runtime: compare run %s with its birth: %w", run.ID, err)
	}
	budget := false
	var execution string
	for _, d := range diffs {
		switch {
		case d.Launch:
			return &LaunchContradictionError{RunID: run.ID, Field: d.Field, Launch: true}
		case strings.HasPrefix(d.Field, "Budget."):
			budget = true
		case execution == "":
			execution = d.Field
		}
	}
	if execution != "" {
		return &LaunchContradictionError{RunID: run.ID, Field: execution}
	}
	if budget {
		if err := e.store.SetRunBudgetSnapshot(ctx, run.ID, want.Budget); err != nil {
			return fmt.Errorf("runtime: write the effective budget of run %s: %w", run.ID, err)
		}
	}
	if len(inputs) > 0 {
		run.Inputs = inputs
	}
	run.Budget = want.Budget
	return nil
}
