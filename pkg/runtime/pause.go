package runtime

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// pauseOperatorWithCheckpoint is the shared soft-pause path: it saves a
// checkpoint anchored at nodeID (the node about to execute), flips the
// run status to paused_operator (distinct from paused_waiting_human so
// the studio can render a banner and resume routes through the
// cancellation-style restore path, not the human-answers path), and
// emits a run_paused event whose "reason" + extra fields the caller
// supplies via data. Returns ErrRunPausedOperator wrapped with detail —
// reusing that sentinel means every resumable-pause handler (runner,
// resume dispatch, dispatcher retry) treats both operator and cost-cap
// pauses correctly with no extra wiring. With an execution grant the status
// lands only on this execution's own document (recordRunStatus): a run
// another writer moved since the checkpoint keeps its record, run_paused is
// not announced and the outcome the document records is returned.
//
// It reads the run's spend-refusal latch first, as doPause does: a pause is
// a checkpoint a resume goes on from, so a spend the run refused to book —
// the booking of a node the duration deadline cut, under the budget pause
// policy — ends the run SPEND_REFUSED instead, and no paused_operator or
// run_paused lands before it. One chokepoint for the operator, daily-cap and
// budget-cap pauses, whichever caller reaches them.
func (e *Engine) pauseOperatorWithCheckpoint(rs *runState, nodeID, reason, detail string, data map[string]any) error {
	if stop := rs.spendRefusalStop(nodeID); stop != nil {
		return e.failRunErrWithCheckpoint(rs, nodeID, stop)
	}
	storeCtx, cancel := context.WithTimeout(context.WithoutCancel(rs.ctx), 5*time.Second)
	defer cancel()

	cp := buildCheckpoint(rs, nodeID)
	// Whole milliseconds: what every store keeps, so the time a resume
	// reads back is the one the pause wrote.
	pausedAt := time.Now().UTC().Truncate(time.Millisecond)
	cp.PausedAt = &pausedAt
	if err := e.saveOwnedCheckpoint(storeCtx, rs.runID, cp); err != nil {
		if errors.Is(err, errCorrectionOwnershipLost) {
			return err
		}
		e.logger.Error("failed to save checkpoint on %s pause: %v", reason, err)
		return fmt.Errorf("runtime: persist %s pause checkpoint: %w", reason, err)
	}
	declined, err := e.recordRunStatus(storeCtx, rs.runID, store.RunStatusPausedOperator, fmt.Errorf("runtime: %s pause at node %s", reason, nodeID))
	if declined != nil {
		// Another writer recorded the run first: nothing to announce.
		return declined
	}
	if err != nil {
		return fmt.Errorf("runtime: persist %s pause status: %w", reason, err)
	}
	if data == nil {
		data = make(map[string]any, 1)
	}
	data["reason"] = reason
	e.announceLandedOutcome(rs.runID, e.outcomeEvent(storeCtx, rs.runID, store.EventRunPaused, nodeID, data))
	if detail != "" {
		return fmt.Errorf("%w: paused at node %s (%s)", ErrRunPausedOperator, nodeID, detail)
	}
	return fmt.Errorf("%w: paused at node %s", ErrRunPausedOperator, nodeID)
}

// handleOperatorPauseWithCheckpoint is called from execLoop when the
// engine's WithPauseSignal channel fires (the studio "Pause now" button
// / POST /api/runs/{id}/pause).
func (e *Engine) handleOperatorPauseWithCheckpoint(rs *runState, nodeID string) error {
	return e.pauseOperatorWithCheckpoint(rs, nodeID, "operator", "", nil)
}

// handleCostCapPause pauses a run because the shared per-day spend cap is
// over the limit. It tags the run_paused event with reason=cost_cap_daily
// and the spend numbers so the studio can render the cost-cap banner. The
// run auto-resumes once the operator overrides for the day or the UTC day
// rolls over and the ledger resets.
func (e *Engine) handleCostCapPause(rs *runState, nodeID string, st CapStatus) error {
	e.logger.Warn("run %s paused: daily spend cap reached ($%.2f >= $%.2f for %s)",
		rs.runID, st.SpentUSD, st.LimitUSD, st.Date)
	return e.pauseOperatorWithCheckpoint(rs, nodeID, CapReasonDaily,
		fmt.Sprintf("daily spend cap $%.2f >= $%.2f", st.SpentUSD, st.LimitUSD),
		map[string]any{
			"spent_usd": st.SpentUSD,
			"limit_usd": st.LimitUSD,
			"date":      st.Date,
		})
}

// handleBudgetCapPause pauses a run whose declared budget policy is
// `on_exceeded: pause` at the boundary the cap crossing reached — instead
// of the fail the default policy ends the run with. The run_paused event
// carries reason=budget_cap_run and the dimension's numbers; an operator
// raise (`raise-budget`) resumes it at the preserved checkpoint, and the
// resume's own budget preflight re-judges the raised cap.
func (e *Engine) handleBudgetCapPause(rs *runState, nodeID string, exc *budgetCheckResult) error {
	e.logger.Warn("run %s paused: budget %s cap reached (%.0f/%.0f), policy pause",
		rs.runID, exc.dimension, exc.used, exc.limit)
	// paused_operator is a rewindable status: capture the workspace before
	// the durable write opens the pause interval, so an `iterion rewind`
	// on a budget park sees the same gap the fail path's
	// captureFailureBoundary records — at the deadline kill the node HAS
	// run and may have left files nothing else records.
	e.capturePauseBoundary(rs, nodeID)
	return e.pauseOperatorWithCheckpoint(rs, nodeID, "budget_cap_run",
		fmt.Sprintf("budget %s cap reached (%.0f/%.0f)", exc.dimension, exc.used, exc.limit),
		map[string]any{
			"dimension":  exc.dimension,
			"used":       exc.used,
			"limit":      exc.limit,
			"hard_limit": exc.hardLimited,
		})
}
