package cloudpublisher

import (
	"context"
	"fmt"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// launchBirth is the Exact arm of a fresh launch's persistence (ADR-181 D3):
// the run is born once, through the birth port, from the launch frozen
// before any admission effect.
//
//   - phase 0, freezeLaunchBirth: the launch document, its store-minted
//     fields and its admission outputs left out, frozen by
//     store.FreezeRunLaunch;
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
// A legacy launch keeps its whole-document save (PersistLaunchRun), byte for
// byte.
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
// as the publisher built it so far. The copy it freezes leaves out the fields
// the store mints (format, instants, version) and the execution context, an
// admission output that joins in phase 1; r is left untouched. A submission
// key records the launch's queued attempt as its submission attempt.
func freezeLaunchBirth(ctx context.Context, r *store.Run, submission bool) (*launchBirth, error) {
	launch := *r
	launch.FormatVersion = 0
	launch.CreatedAt, launch.UpdatedAt = time.Time{}, time.Time{}
	launch.QueuedAt, launch.SubmissionAttemptAt = nil, nil
	launch.CASVersion = 0
	launch.ExecutionContext = nil
	preimage, err := store.FreezeRunLaunch(ctx, &launch)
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
// run is returned only once the guard returned nil, with ctx bound to it
// (bornContext); on any error no run is adopted and the caller's state is
// unchanged.
func (b *launchBirth) birth(ctx context.Context, runs store.RunStore, runID string) (context.Context, *store.Run, error) {
	born, err := store.PersistLaunchBirth(ctx, runs, b.preimage)
	if err != nil {
		return nil, nil, fmt.Errorf("cloudpublisher: birth run %s: %w", runID, err)
	}
	bound, err := bornContext(ctx, born)
	if err != nil {
		return nil, nil, fmt.Errorf("cloudpublisher: bind run %s to its birth: %w", runID, err)
	}
	return bound, born, nil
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
