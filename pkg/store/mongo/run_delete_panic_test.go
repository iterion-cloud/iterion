package mongo

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
)

// errSweepPanicked is what panickingSweep panics with.
var errSweepPanicked = errors.New("panickingSweep: the attachment sweep panicked")

// panickingSweep is the store's blob, its attachment sweep panicking once
// while armed.
type panickingSweep struct {
	blob.Client
	armed bool
}

func (b *panickingSweep) RunObjectsForFormat(int) (blob.RunObjects, error) { return b, nil }

func (b *panickingSweep) DeleteRunAttachments(ctx context.Context, runID string) error {
	if b.armed {
		b.armed = false
		panic(errSweepPanicked)
	}
	return b.Client.DeleteRunAttachments(ctx, runID)
}

// deleteRecovering runs del and answers the panic it raised, nil when it
// returned.
func deleteRecovering(del func()) (recovered any) {
	defer func() { recovered = recover() }()
	del()
	return nil
}

// TestDeleteMongoGivesBackTheClaimOfASweepThatPanics: a delete — plain,
// bound, or the decided-only delete — that took the claim of a stopped
// deletion's pending cleanup and whose sweep panics gives the claim back
// before the panic goes on, the panic unchanged. The caller that recovers it
// retries into a cleanup it takes at once and finishes, never one answered
// held until the lease ages.
func TestDeleteMongoGivesBackTheClaimOfASweepThatPanics(t *testing.T) {
	type deleter struct {
		name  string
		bound bool
		del   func(s *Store, ctx context.Context, id string) error
	}
	deleteRun := func(s *Store, ctx context.Context, id string) error { return s.DeleteRun(ctx, id) }
	decided := func(s *Store, ctx context.Context, id string) error {
		finished, err := s.DeleteDecidedRun(ctx, id)
		if err == nil && !finished {
			return errors.New("the decided delete finished nothing")
		}
		return err
	}
	for _, d := range []deleter{{"plain", false, deleteRun}, {"bound", true, deleteRun}, {"decided", false, decided}} {
		t.Run(d.name, func(t *testing.T) {
			const id = "panicked-sweep"
			s, ctx, callerCtx := stoppedDeletionFor(t, id, d.bound)
			real := s.blob
			s.blob = &panickingSweep{Client: real, armed: true}
			recovered := deleteRecovering(func() { _ = d.del(s, callerCtx, id) })
			s.blob = real
			if recovered != errSweepPanicked {
				t.Fatalf("the %s delete whose sweep panics raised %v, want the sweep's panic unchanged", d.name, recovered)
			}
			requireCleanupState(t, s, ctx, id, true)
			requireNoCleanupClaim(t, s, ctx, id)

			if err := d.del(s, callerCtx, id); err != nil {
				t.Fatalf("the %s delete's retry after a recovered panic = %v, want the deletion finished (held: %v)", d.name, err, errors.Is(err, store.ErrRunDeletionHeld))
			}
			requireCleanupState(t, s, ctx, id, false)
			requireNoCleanupClaim(t, s, ctx, id)
		})
	}
}
