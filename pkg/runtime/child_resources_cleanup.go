package runtime

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

const resourceDrainTimeout = 5 * time.Second

// finishRunResources closes the run's resource scope after its execution
// ended with end, the error the run returns; a restore failure is recorded
// over that end (recordResourceRestoreFailure).
func (e *Engine) finishRunResources(ctx context.Context, runID string, scope *runResourceScope, backup string, restore func() error, release func(), end error) error {
	workspaceResourceGates.Lock()
	delete(workspaceResourceGates.active, resourceOwnerKey{scope.path, runID})
	workspaceResourceGates.Unlock()
	scope.setupRelease()
	// A scope is opened for any run carrying a bundle, contributions or a subbot
	// node — not only for a child that borrowed the workspace's resources. When
	// nothing was borrowed `restore` is a no-op and the gate is the SHARED
	// per-workspace one, so draining it here waits on readers this run does not
	// own: a sibling still in setup, or an abandoned branch executor after a
	// cancellation. The timeout would then write FAILED_RESUMABLE over a run
	// that reached its end, skip `run_finished`, and orphan its commits — all to
	// hand back nothing.
	if !scope.borrowed {
		release()
		if scope.reachedDone {
			return e.publishRunFinished(context.WithoutCancel(ctx), runID)
		}
		return nil
	}
	drainCtx, cancel := context.WithTimeout(context.Background(), resourceDrainTimeout)
	err := scope.gate.sem.Acquire(drainCtx, resourceWriterWeight)
	cancel()
	if err != nil {
		cause := fmt.Errorf("resource drain for run %s exceeded %s; snapshot retained at %s until outstanding executions exit: %w", runID, resourceDrainTimeout, backup, err)
		recorded := e.recordResourceRestoreFailure(ctx, runID, end, cause)
		// Return promptly without restoring underneath an abandoned executor. Keep
		// the outer workspace lease and backup alive. The last reader's eventual
		// exit allows restoration and releases the quarantine; never publish success
		// from this background cleanup after reporting a failure to the caller.
		go func() {
			_ = scope.gate.sem.Acquire(context.Background(), resourceWriterWeight)
			defer scope.gate.sem.Release(resourceWriterWeight)
			defer release()
			if err := restore(); err != nil {
				_ = e.recordResourceRestoreFailure(ctx, runID, end, err)
			}
		}()
		return recorded
	}
	defer scope.gate.sem.Release(resourceWriterWeight)
	defer release()
	if err := restore(); err != nil {
		return e.recordResourceRestoreFailure(ctx, runID, end, err)
	}
	if scope.reachedDone {
		return e.publishRunFinished(context.WithoutCancel(ctx), runID)
	}
	return nil
}

// recordResourceRestoreFailure parks the run failed_resumable on a child
// resource it could not restore, after the run's execution ended with end —
// over that end. With an execution grant the park lands only on this
// execution's own document (recordFailureStatus): the run as this
// execution's own writes left it, never a successor's. A decline records,
// announces and hooks nothing, and returns the outcome the document records.
//
// The park is RESOURCE_RESTORE_FAILED, which outranks every end but a
// refused spend (restoreKeepsRefusal): there the park keeps SPEND_REFUSED,
// never auto-resumed, and the refusal's remedy, and the restore failure leads
// its text. The engine puts the restore error first in the join, so it
// must carry the kept code and remedy for readers of the returned error.
func (e *Engine) recordResourceRestoreFailure(ctx context.Context, runID string, end, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), childResourceIOTimeout)
	defer cancel()
	code, reason, remedy := store.FailureResourceRestore, cause.Error(), setupFailureRemedy(cause, store.FailureResourceRestore)
	if kept := restoreKeepsRefusal(end); kept != nil {
		code, remedy = kept.Code, RemedyOf(kept)
		reason = fmt.Sprintf("resource restoration failed: %s; the run stops on %s", reason, kept.Message)
	}
	restoreFailure := &RuntimeError{Code: code, Message: "resource restoration failed", Cause: cause}
	declined, err := e.recordFailureStatus(ctx, runID, store.RunStatusFailedResumable, remedy.Annotate(reason), code, restoreFailure)
	if declined != nil {
		return declined
	}
	if err != nil {
		if e.logger != nil {
			e.logger.Error("runtime: could not record resource restoration failure for %s: %v (cause: %v)", runID, err, cause)
		}
		return fmt.Errorf("runtime: persist resource restoration failure for %s: %w", runID, err)
	}
	returned := &RuntimeError{Code: code, Message: "resource restoration failed", Cause: cause, Hint: remedy.Hint, AlsoNeedsForce: remedy.AlsoNeedsForce}
	e.announceSetupOutcome(ctx, runID, "resource restoration", store.RunStatusFailedResumable, reason, code, remedy, returned)
	return returned
}

// restoreKeepsRefusal is the refusal a restore failure leaves the run's class
// to, nil for any other end: a refused spend, which the run's transition
// writers recorded from the run's refusal latch (withSpendRefusal) and which
// a parent latches its subbot node on. The latch went with the run's state;
// the verdict rides the run's end, read here by the mark every refusal the
// latch hands out carries: its sentinel (runState.refuse). An undecided
// remote effect outranks the refusal there (withSpendRefusal), and the
// restore failure outranks that effect, so an end that carries one is not
// read as the refusal's.
func restoreKeepsRefusal(end error) *RuntimeError {
	if !errors.Is(end, errSpendRefused) || IsAmbiguousEffect(end) {
		return nil
	}
	kept := &RuntimeError{Code: ErrCodeSpendRefused, Message: end.Error(), Hint: spendRefusedHint}
	var rt *RuntimeError
	if errors.As(end, &rt) && rt.Code == ErrCodeSpendRefused {
		kept.Message, kept.Hint = rt.Message, rt.Hint
	}
	return kept
}
