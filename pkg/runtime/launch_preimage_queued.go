package runtime

import (
	"context"
	"fmt"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// QueuedLaunchOptions are the engine options a queue message states of its
// run's launch (ADR-181 D3): the facts the engine that executes msg stamps
// on the run from the message (stampRunMetadata) — the workflow hash, the
// runner pool, the bot-source tier, the workspace's trust and admitted
// commit, the content boundary, the `sandbox: auto` fallback image, the
// launch's permission and codemode choices, and the execution context. A
// message that carries no override feeds no override option: an absence
// stays an absence, never a stamped zero.
//
// It is the one projection of a queued launch: the runner builds the engine
// that executes a delivery with it, and the cloud publisher builds the launch
// preimage of the run it births with it (QueuedLaunchPreimage), so the
// post-birth stamp of an Exact run a runner starts reads the facts its birth
// carries.
func QueuedLaunchOptions(msg *queue.RunMessage) []EngineOption {
	if msg == nil {
		return nil
	}
	opts := []EngineOption{
		WithWorkflowHash(msg.WorkflowHash),
		WithRunnerPool(msg.RunnerPool),
		WithBotSourceTier(msg.BotSourceTier),
		WithTrust(msg.Trust, msg.RepoSHAExpected),
		WithContentBoundary(msg.ContentBoundary),
		WithSandboxDefaultImage(msg.SandboxImage),
	}
	if msg.Permission != "" {
		opts = append(opts, WithPermissionOverride(msg.Permission))
	}
	if msg.Codemode != "" || msg.CodemodeBounds != nil {
		opts = append(opts, WithCodemodeOverride(msg.Codemode, msg.CodemodeBounds))
	}
	if msg.ExecutionContext != nil {
		opts = append(opts, WithExecutionContext(msg.ExecutionContext))
	}
	return opts
}

// ApplyQueuedBudget applies the budget ask a queue message carries (b, the
// message's Budget) to wf's budget: the effective budget the engine that
// executes the message enforces and stamps, before any ceiling of its pod.
// It returns the ask it applied, nil when the message carries none; an ask
// that does not validate is refused and wf is left untouched.
func ApplyQueuedBudget(wf *ir.Workflow, b *queue.BudgetOverrides) (*ir.BudgetOverrides, error) {
	if wf == nil || b == nil {
		return nil, nil
	}
	o := BudgetOverridesFromWire(b)
	if o.IsZero() {
		return nil, nil
	}
	if err := o.Validate(); err != nil {
		return nil, err
	}
	ir.ApplyBudgetOverrides(wf, *o)
	return o, nil
}

// QueuedLaunchPreimage is the launch preimage (LaunchPreimage) of the run the
// queue message msg delivers, for the launcher that births the run before it
// publishes msg (the cloud publisher): the preimage of the engine a runner
// builds for msg — wf with the message's budget ask applied
// (ApplyQueuedBudget) and the options the message states
// (QueuedLaunchOptions) — on b, the bundle the runner materializes from the
// message's frozen snapshot, nil when the message carries none. wf is left
// untouched.
//
// The facts only the runner's pod states are left to it: its sandbox
// override, where its bundle lies (b's SourcePath is not read), a bundle it
// resolves from its own image, and the caps a ceiling of its pod or a donor's
// allowance tightens. The post-birth stamp compares the first three only
// where the birth states them (hostStatedLaunchFields), and writes the caps
// within the birth budget (compareBornExact).
func QueuedLaunchPreimage(ctx context.Context, wf *ir.Workflow, s store.RunStore, launch store.Run, msg *queue.RunMessage, b *bundle.Bundle) (*store.RunLaunchPreimage, error) {
	if wf == nil || msg == nil {
		return nil, fmt.Errorf("runtime: launch preimage of run %s: a queued launch needs its workflow and its queue message", launch.ID)
	}
	queued := *wf
	if wf.Budget != nil {
		budget := *wf.Budget
		queued.Budget = &budget
	}
	if _, err := ApplyQueuedBudget(&queued, msg.Budget); err != nil {
		return nil, fmt.Errorf("runtime: launch preimage of run %s: the launch's budget: %w", launch.ID, err)
	}
	opts := QueuedLaunchOptions(msg)
	if b != nil {
		born := *b
		born.SourcePath = ""
		opts = append(opts, WithBundle(&born))
	}
	return LaunchPreimageOf(ctx, &queued, s, launch, opts...)
}
