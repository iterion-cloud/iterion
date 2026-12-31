package runtime

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func (e *Engine) pauseHandoffForClaim(r *store.Run, cp *store.Checkpoint) *store.ResumePauseHandoff {
	if cp == nil || cp.InteractionID == "" || (r.ResumePauseHandoff == nil && e.resumeCodemodeQuota == (store.CodemodeScratchLimits{})) {
		return nil
	}
	if node, ok := e.workflow.Nodes[cp.NodeID].(*ir.HumanNode); ok && node.Interaction == ir.InteractionReview {
		return nil
	}
	return &store.ResumePauseHandoff{ID: uuid.NewString(), NodeID: cp.NodeID,
		InteractionID: cp.InteractionID, InteractionQuestions: cp.InteractionQuestions,
		RecoveryPause: cp.RecoveryPause, RecoveryCode: cp.RecoveryCode}
}

// finishResumePauseHandoff retires the claimed pause's handoff, replacing
// the live checkpoint with cp in the same write. It runs between the claim
// and the first node, so while the engine holds the run's execution grant
// the write is bound to it (checkpointOwnerContext): a successor's
// acquisition keeps the handoff, and only the epoch tells this attempt's run
// from the successor's. A bound finish that does not land is the ownership
// loss, as saveOwnedCheckpoint reports one.
func (e *Engine) finishResumePauseHandoff(ctx context.Context, r *store.Run, cp *store.Checkpoint) error {
	if r.ResumePauseHandoff == nil {
		return nil
	}
	s := store.AsResumePauseHandoffStore(e.store)
	if s == nil {
		return errors.New("runtime: store cannot finish a resume pause handoff")
	}
	ctx = checkpointOwnerContext(ctx, r.ID)
	changed, err := s.FinishResumePauseHandoff(ctx, r.ID, r.ResumePauseHandoff.ID, cp)
	if err != nil {
		return fmt.Errorf("runtime: finish resume pause handoff: %w", err)
	}
	if !changed {
		if _, bound := store.ModelCheckpointOwner(ctx); bound {
			return errors.Join(errCorrectionOwnershipLost, store.ErrRunConflict)
		}
		return store.ErrRunConflict
	}
	r.ResumePauseHandoff = nil
	if cp != nil {
		// The setup's own record writes back r's checkpoint.
		r.Checkpoint = cp
	}
	return nil
}

// finishHandoffOnPendingEdges retires the handoff of a pause whose node has
// finished and whose edges alone a stop left to choose: a handoff left behind
// sends the next resume back through the pause, which runs the node again. The
// stop has ended the run's context, so the write is detached and bounded.
func (e *Engine) finishHandoffOnPendingEdges(rs *runState, r *store.Run, nodeID string) error {
	if !rs.edgesPending || r == nil || r.ResumePauseHandoff == nil {
		return nil
	}
	rs.delegateHandoffCheckpoint = nil
	ctx, cancel := context.WithTimeout(context.WithoutCancel(rs.ctx), resumeParkWriteBudget)
	defer cancel()
	cp := buildCheckpoint(rs, nodeID)
	err := e.finishResumePauseHandoff(ctx, r, cp)
	if err != nil && !terminationRefusal(err) && !errors.Is(err, store.ErrRunConflict) {
		// Tried once more, as recordContextStopPark: the handoff a refused write
		// leaves sends the next resume back through the pause.
		err = e.finishResumePauseHandoff(ctx, r, cp)
		if errors.Is(err, store.ErrRunConflict) {
			if cur := e.runAtPendingEdges(ctx, r.ID, nodeID); cur != nil && cur.Status == store.RunStatusRunning && cur.ResumePauseHandoff == nil {
				r.ResumePauseHandoff, err = nil, nil
			}
		}
	}
	return err
}

// runAtPendingEdges is the run as a write of nodeID's pending edges leaves it,
// nil when it stands elsewhere: a first try that landed, its answer lost, is
// what the second declines over.
func (e *Engine) runAtPendingEdges(ctx context.Context, runID, nodeID string) *store.Run {
	cur, err := e.readOwnRun(ctx, runID)
	if err != nil || cur == nil || cur.Checkpoint == nil || cur.Checkpoint.NodeID != nodeID || !cur.Checkpoint.EdgesPending {
		return nil
	}
	return cur
}

// parkResumePauseHandoff parks a resume whose pause handoff did not
// complete: failed_resumable INTERRUPTED, compare-and-set from `running` and
// the handoff's identity and, while the engine holds the run's execution
// grant, from the grant's epoch (checkpointOwnerContext). A successor's
// acquisition keeps the handoff — only the epoch tells this attempt's run
// from the successor's. A park that declines announces nothing, fires no
// hook, and hands back the document's outcome (declinedStopErr).
func (e *Engine) parkResumePauseHandoff(ctx context.Context, r *store.Run, cause error) error {
	s := store.AsResumePauseHandoffStore(e.store)
	if s == nil {
		return errors.Join(cause, errors.New("runtime: store cannot park a resume pause handoff"))
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resumeParkWriteBudget)
	defer cancel()
	const reason = "resume pause handoff did not complete"
	changed, err := s.ParkResumePauseHandoff(checkpointOwnerContext(writeCtx, r.ID), r.ID, r.ResumePauseHandoff.ID, reason, e.resumePauseBudget)
	returned := errors.Join(cause, err)
	switch {
	case changed:
		// The event first: the hook shares this write budget, and a slow
		// hold must not cost the run its run_failed event.
		e.announceSetupOutcome(writeCtx, r.ID, "resume pause handoff", store.RunStatusFailedResumable, reason, store.FailureInterrupted, Remedy{}, returned)
		return returned
	case err != nil:
		return returned
	}
	return e.declinedStopErr(writeCtx, r.ID, "resume pause handoff", store.RunStatusFailedResumable, cause, returned)
}

func (e *Engine) reclaimResumePauseHandoff(ctx context.Context, r *store.Run, next *store.ResumePauseHandoff) (bool, error) {
	if next == nil {
		return false, errors.New("runtime: cannot resume a handoff without its original pause")
	}
	s := store.AsResumePauseHandoffStore(e.store)
	if s == nil {
		return false, errors.New("runtime: store cannot reclaim a resume pause handoff")
	}
	var queuedAt time.Time
	if r.Status == store.RunStatusQueued && r.QueuedAt != nil {
		queuedAt = *r.QueuedAt
	}
	changed, err := s.ReclaimResumePauseHandoff(ctx, r.ID, r.ResumePauseHandoff.ID, next.ID, r.Status, r.CASVersion, queuedAt)
	if changed && err == nil {
		r.ResumePauseHandoff = next
	}
	return changed, err
}

func restoreResumePauseHandoff(r *store.Run) error {
	marker := r.ResumePauseHandoff
	if r.Checkpoint == nil || marker.NodeID != r.Checkpoint.NodeID || marker.InteractionID == "" {
		return fmt.Errorf("runtime: run %q has a pause handoff without its original checkpoint", r.ID)
	}
	cp := *r.Checkpoint
	cp.InteractionID, cp.InteractionQuestions = marker.InteractionID, marker.InteractionQuestions
	cp.RecoveryPause, cp.RecoveryCode = marker.RecoveryPause, marker.RecoveryCode
	r.Checkpoint = &cp
	return nil
}
