package mongo

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

var _ store.DecidedRunDeleter = (*Store)(nil)

// DeleteDecidedRun is the Mongo decided-only delete (store.DecidedRunDeleter):
// it finishes the deletion whose tombstone stands under id, and plants none.
// It is DeleteRun under the decided mark (withDecidedOnly): the same
// reads, the same sweep of the run's objects and side tables, the same
// completion under the tombstone's own deleted_at — so a deletion this call
// finishes leaves exactly what a delete that never stopped leaves. What the
// mark changes is the decision, made on the transaction's own read of the
// record (beginValueDeletion): an absent ID or a live run is refused with
// store.ErrRunNotFound before any write (a live protocol-1 run refuses even
// earlier, by the writer fence of DeleteRun's own reads), and a tombstone
// whose cleanup completed answers that there was nothing to finish.
//
// The pending cleanup is claimed by that transaction, one call at a time
// (valueCleanupClaimedAtField): a second call that meets the first one's
// live claim sweeps nothing and answers store.ErrRunDeletionHeld, so it never
// outlives the first call's completion to empty the objects of a successor
// born under the ID (#4479). The first call keeps its claim for as long as
// it sweeps (keepValueCleanupClaim), gives it back when the sweep fails, and
// is taken over only once its claim has gone unkept for
// valueCleanupClaimLease. The call that planted the tombstone holds no
// claim: a decided delete that claims beside that call's sweep loses its
// claim at the planter's completion, stops at its next keeping and answers
// the complete tombstone's (false, nil) (lostValueCleanupClaim).
func (s *Store) DeleteDecidedRun(ctx context.Context, id string) (bool, error) {
	if id == "" {
		return false, fmt.Errorf("store/mongo: DeleteDecidedRun requires a run id")
	}
	if ctx == nil {
		return false, store.ErrInvalidValueFormat
	}
	// The tombstone is the deletion's only anchor: the binding and the
	// format intent the context carries belong to a read of another
	// incarnation. The identity and the deadline stay.
	holder := &valueCleanupHolder{}
	dctx, stop := s.keepValueCleanupClaim(context.WithValue(withDecidedOnly(store.WithoutRunDataBinding(ctx)), valueCleanupHolderKey{}, holder), id, holder)
	defer stop()
	err := s.DeleteRun(dctx, id)
	stop()
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, errDecidedDeletionComplete):
		return false, nil
	}
	target, claimed := holder.claimed()
	switch {
	case !claimed:
	case holder.lostClaim():
		return s.lostValueCleanupClaim(ctx, id, err)
	default:
		// This call claimed the cleanup and stopped short of completing
		// it. The claim is given back under the caller's identity without
		// its cancellation: a caller that went away mid-sweep stopped that
		// sweep, and its retry takes the cleanup at once instead of meeting
		// a held claim until the lease ages. A write the store refuses is
		// reported beside the sweep's own error; the lease then ages the
		// claim out.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), valueCleanupReleaseTimeout)
		defer cancel()
		if rerr := s.releaseValueCleanupClaim(rctx, id, target); rerr != nil {
			err = errors.Join(err, fmt.Errorf("store/mongo: release the cleanup claim of run %s: %w", id, rerr))
		}
	}
	return false, err
}

// lostValueCleanupClaim answers a decided-only delete whose claim stopped
// being its own while it swept: keepValueCleanupClaim found the tombstone no
// longer pending under it and cancelled the sweep. A tombstone whose cleanup
// completed was finished by another call — the call that planted it holds no
// claim, and its completion clears the one a decided delete took beside its
// sweep — so nothing is left to finish: (false, nil), the answer to a
// complete tombstone. Otherwise another call took the cleanup over: the
// answer is store.ErrRunDeletionHeld beside the sweep's own error, and the
// error of a read that could not tell.
func (s *Store) lostValueCleanupClaim(ctx context.Context, id string, swept error) (bool, error) {
	rctx, cancel := context.WithTimeout(store.WithoutRunDataBinding(context.WithoutCancel(ctx)), valueCleanupReleaseTimeout)
	defer cancel()
	_, r, raw, err := s.readDecidedDeletion(rctx, id)
	if err == nil && r != nil && r.DeletedAt != nil {
		pending, perr := valueCleanupPending(raw, r)
		if perr == nil && !pending {
			return false, nil
		}
		err = perr
	}
	lost := fmt.Errorf("store/mongo: delete run %s: its cleanup claim was taken over and this call sweeps no further: %w", id, errors.Join(store.ErrRunDeletionHeld, swept))
	if err != nil {
		lost = errors.Join(lost, fmt.Errorf("store/mongo: read the cleanup state of run %s: %w", id, err))
	}
	return false, lost
}

// keepValueCleanupClaim keeps, for as long as the decided-only delete runs,
// the cleanup claim that call takes: every valueCleanupRenewEvery the claim
// it holds is renewed (renewValueCleanupClaim), so a holder still sweeping is
// never older than valueCleanupClaimLease and is never taken over. It answers
// the context the delete sweeps under and the function that stops the
// keeping, to call once the delete returned.
//
// A renewal the tombstone no longer matches under the claim ends the
// keeping. When this call's completion wrote the tombstone there is nothing
// left to keep. Otherwise the claim is another call's: the context is
// cancelled, so the sweeps that honour it stop there and the completion
// refuses under it. A renewal the store refuses is retried at the next tick:
// it is no verdict on the claim.
func (s *Store) keepValueCleanupClaim(ctx context.Context, id string, holder *valueCleanupHolder) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		every := s.valueCleanupRenewEvery
		if every <= 0 {
			every = valueCleanupClaimLease / 5
		}
		tick := time.NewTicker(every)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			target, claimed := holder.claimed()
			if !claimed {
				continue
			}
			kept, err := s.renewValueCleanupClaim(ctx, id, target)
			if err != nil || kept {
				continue
			}
			if holder.isCompleted() {
				return
			}
			holder.markLost()
			cancel()
			return
		}
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
	return ctx, stop
}
