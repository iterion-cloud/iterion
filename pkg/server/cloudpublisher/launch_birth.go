package cloudpublisher

import (
	"context"
	"fmt"
	"time"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// launchBirth is the Exact arm of a fresh launch's persistence (ADR-181 D3):
// the run is born once, through the birth port, from the launch frozen
// before any admission effect.
//
//   - phase 0, freezeLaunchBirth: the launch document, its store-minted
//     fields and its admission outputs left out, stamped with what the
//     runner's engine stamps from the queue message (the launch facts of
//     runtime.QueuedLaunchOptions, the budget ask, the public contract, the
//     bundle of the frozen snapshot) through runtime.QueuedLaunchPreimage,
//     the one projection the runner builds its engine with;
//   - phase 1, admit: the admission outputs join the preimage once each:
//     the execution context, the pinned providers, the credential stamp,
//     the content boundary, the launch map as the admission's injections
//     left it and, for a launch the credential-slot admission parks on a
//     store that hosts the capacity park, the park;
//   - phase 2, birth: store.PersistLaunchBirth under the launch's
//     persistence guard, the receipt adopted only once it returned nil;
//   - phase 3: the publisher's granular writers (attachment promotion, the
//     park of a store without a capacity park, the queue's own) and never a
//     second save of the preimage.
//
// A completion of a keyed launch born Exact × Incarnation (its run still
// queued by its own attempt) takes phases 0 and 1 the same way, and its phase
// 2 writes the launch over the incarnation it read (complete), never a birth.
//
// A legacy launch keeps its whole-document save (PersistLaunchRun), byte for
// byte, and so does the completion of a legacy run.
type launchBirth struct {
	preimage *store.RunLaunchPreimage
}

// launchBirthsExact reports whether a fresh launch on p's store is born
// through the birth port: the store's birth policy is exact. This read only
// chooses the arm. The store reads its policy again inside the birth, and a
// policy that moves in between is refused by either arm: the whole-document
// save of a legacy launch refuses an exact policy (store.RequireLegacyBirth),
// and the birth port births what the policy says at the insert.
func (p *Publisher) launchBirthsExact(ctx context.Context) (bool, error) {
	policy, err := store.BirthPolicyOf(ctx, p.store)
	if err != nil {
		return false, fmt.Errorf("cloudpublisher: read the birth policy of the run store: %w", err)
	}
	return policy == store.ExactBirths, nil
}

// freezeLaunchBirth is phase 0 of an Exact launch: r is the launch document
// as the publisher built it so far, facts the queue message's launch facts as
// phase 0 knows them (queuedLaunchFacts), b the bundle of the launch's frozen
// snapshot (launchBundle). The copy it freezes leaves out the fields the store
// mints (format, instants, version) and the execution context, an admission
// output that joins in phase 1, and is stamped as the engine a runner builds
// for the message stamps its run (runtime.QueuedLaunchPreimage): the post-birth
// stamp of that engine finds the birth equal. r is left untouched. A
// submission key records the launch's queued attempt as its submission
// attempt.
func freezeLaunchBirth(ctx context.Context, wf *ir.Workflow, runs store.RunStore, r *store.Run, facts *queue.RunMessage, b *bundle.Bundle, submission bool) (*launchBirth, error) {
	launch := *r
	launch.FormatVersion = 0
	launch.CreatedAt, launch.UpdatedAt = time.Time{}, time.Time{}
	launch.QueuedAt, launch.SubmissionAttemptAt = nil, nil
	launch.CASVersion = 0
	launch.ExecutionContext = nil
	preimage, err := runtime.QueuedLaunchPreimage(ctx, wf, runs, launch, facts, b)
	if err != nil {
		return nil, fmt.Errorf("cloudpublisher: freeze the launch of run %s: %w", r.ID, err)
	}
	if submission {
		if err := preimage.RecordSubmissionAttempt(); err != nil {
			return nil, fmt.Errorf("cloudpublisher: freeze the launch of run %s: %w", r.ID, err)
		}
	}
	return &launchBirth{preimage: preimage}, nil
}

// queuedLaunchFacts is the queue message of a fresh launch as phase 0 knows
// it: the launch facts the runner's engine stamps from the message
// (runtime.QueuedLaunchOptions) and the launch's budget ask. Every field holds
// the value SubmitLaunch's message carries, from the same source: hash and
// runnerPool as resolved, sandboxImage as read once (effectiveSandboxImage),
// the rest from spec. The message's budget is that ask as a donor's allowance
// clamps it at admission (clampBudgetToGrant): a cap the runner's engine
// tightens below the birth budget, never above it. The content boundary and
// the execution context are admission outputs, which join the preimage in
// phase 1 (admit).
func queuedLaunchFacts(hash, runnerPool, sandboxImage string, spec runview.LaunchSpec) *queue.RunMessage {
	return &queue.RunMessage{
		WorkflowHash:    hash,
		RunnerPool:      runnerPool,
		BotSourceTier:   spec.BotSourceTier,
		Trust:           spec.Trust,
		RepoSHAExpected: spec.RepoSHAExpected,
		SandboxImage:    sandboxImage,
		Permission:      spec.Permission,
		Codemode:        spec.Codemode,
		CodemodeBounds:  spec.CodemodeBounds,
		Budget:          budgetForWire(spec.Budget),
	}
}

// launchBundle is the bundle a runner materializes from the snapshot the
// launch froze (spec.BotBundle), opened as the runner opens its own
// materialization: the launch's materialization of the same snapshot
// (spec.BundleDir) at its entry (spec.BundleEntry). nil for a launch that
// froze no snapshot or holds no materialization of it: its birth states no
// bundle, and a bundle the runner resolves from its own image is the pod's.
func launchBundle(spec runview.LaunchSpec) (*bundle.Bundle, error) {
	ref := spec.BotBundle
	if ref == nil || (ref.SnapshotDigest == "" && len(ref.Snapshot) == 0) || spec.BundleDir == "" {
		return nil, nil
	}
	b, err := bundle.OpenDirEntry(spec.BundleDir, spec.BundleEntry)
	if err != nil {
		return nil, fmt.Errorf("cloudpublisher: open the bundle of bot %s the launch froze: %w", ref.Slug, err)
	}
	return b, nil
}

// admit is phase 1 of an Exact launch: the admission outputs r carries join
// the preimage, each once (store.RunLaunchPreimage.Admit). inputs is the
// launch map as the admission's injections left it (the review mode,
// plan_review, llm_families), the map the queue message carries: the run is
// born with it. park, when set, parks the launch: its retry is armed by the
// birth's own insert.
func (b *launchBirth) admit(ctx context.Context, r *store.Run, inputs map[string]any, stamp store.RunCredStamp, park *store.CapacityPark) error {
	admission := store.RunLaunchAdmission{
		PinnedProviders:  r.PinnedProviders,
		CredStamp:        &stamp,
		ContentBoundary:  r.ContentBoundary,
		ExecutionContext: r.ExecutionContext,
		Park:             park,
	}
	// Assigned from the launch map itself, as every writer of a run's
	// inputs is (TestARunsLaunchInputsAreWrittenOnlyFromTheLaunchMap).
	admission.Inputs = inputs
	if err := b.preimage.Admit(ctx, admission); err != nil {
		return fmt.Errorf("cloudpublisher: admit the launch of run %s: %w", r.ID, err)
	}
	return nil
}

// birth is phase 2 of an Exact launch: one insert of the sealed preimage
// under the launch's persistence guard (store.PersistLaunchBirth). The born
// run is returned only once the guard returned nil; on any error no run is
// adopted and the caller's state is unchanged.
func (b *launchBirth) birth(ctx context.Context, runs store.RunStore, runID string) (*store.Run, error) {
	born, err := store.PersistLaunchBirth(ctx, runs, b.preimage)
	if err != nil {
		return nil, fmt.Errorf("cloudpublisher: birth run %s: %w", runID, err)
	}
	return born, nil
}

// complete is phase 2 of the completion of prior, a keyed launch's run born
// Exact × Incarnation and still queued by its own attempt, as the caller read
// it (ADR-181 D3, a completion never mints): one write of the sealed preimage
// over prior's incarnation under the launch's persistence guard
// (store.PersistLaunchCompletion), conditional on the version the caller
// read, made under ctx bound to that incarnation (bornContext). The run
// keeps its birth identity, format, protocol, epoch and creation instant. A
// run written since that read refuses the completion with
// store.ErrRunConflict, and nothing is written. The completed run is returned
// only once the guard returned nil.
func (b *launchBirth) complete(ctx context.Context, runs store.RunStore, prior *store.Run) (*store.Run, error) {
	bound, err := bornContext(ctx, prior)
	if err != nil {
		return nil, fmt.Errorf("cloudpublisher: bind the completion of run %s to its incarnation: %w", prior.ID, err)
	}
	completed, err := store.PersistLaunchCompletion(bound, runs, b.preimage, prior)
	if err != nil {
		return nil, fmt.Errorf("cloudpublisher: complete run %s: %w", prior.ID, err)
	}
	return completed, nil
}

// bornContexts are ctx bound to the run a birth committed (bornContext):
// bound, for the launch's later writes (phase 3), and rollback, the same
// binding over ctx without its cancellation, for the rollback that ends the
// committed row once a later step failed. Both carry ctx's values, so any
// refusal other than ctx's own cancellation is the same for both: rollback
// is bound first, and on its refusal neither is returned.
//
// A queued launch's bound keeps ctx's cancellation: its publication observes
// the request, as a legacy launch's does. A request cancelled after the commit
// refuses that bound (the binding reads ctx.Err()) and never rollback, so the
// rollback still reaches the row. A park's bound is rollback: a park needs no
// request past its commit (a legacy launch persists its park in that commit),
// so a request cancelled after the commit refuses none of the park's own
// writes (the attachments' promotion, and on a store without a capacity park
// the status write and the retry's arming), and the park stands with its
// retry armed.
func bornContexts(ctx context.Context, born *store.Run, park bool) (bound, rollback context.Context, err error) {
	if rollback, err = bornContext(context.WithoutCancel(ctx), born); err != nil {
		return nil, nil, err
	}
	if park {
		return rollback, rollback, nil
	}
	if bound, err = bornContext(ctx, born); err != nil {
		return nil, rollback, err
	}
	return bound, rollback, nil
}

// bornContext is ctx bound to the run a birth committed: its data header
// (the birth identity, format and data protocol the store minted) and its
// value format. Every later write of the launch on that run (phase 3 and the
// rollback) is made under it, so it reaches this incarnation or none.
func bornContext(ctx context.Context, born *store.Run) (context.Context, error) {
	binding, err := store.CaptureRunDataBinding(store.RunDataHeader{RunID: born.ID, Format: store.ValueFormat(born.FormatVersion), Protocol: born.DataProtocol, BirthID: born.BirthID})
	if err != nil {
		return nil, err
	}
	bound, err := store.WithRunDataBinding(store.WithoutRunDataBinding(ctx), binding)
	if err != nil {
		return nil, err
	}
	return store.BindRunValueFormat(bound, born)
}
