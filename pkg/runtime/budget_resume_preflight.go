package runtime

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// failSpentBudgetBeforeResume applies the same persisted accounting and cap
// raises as a rebuilt runState, but does so immediately after the resume CAS
// and before restoreRunEnv/startSandbox. A redelivery that cannot start its
// next node therefore reaches the normal budget_exceeded + run_failed
// disposition without provisioning a sandbox merely to rediscover the cap.
//
// The spend counters are read as the restore reads them
// (restoredSpendCounters). A checkpoint that holds one no booking could have
// written is not judged at all, whatever its other counters read: the restore
// refuses that counter, latched, and the resume ends SPEND_REFUSED at its
// first transition — the refusal outranks a cap crossing, and BUDGET_EXCEEDED
// would send the operator to raise a cap first, a resume spent on the wrong
// cause. A bookable counter over its cap is judged by the resume after that
// failure, whose checkpoint holds the refused counter as 0.
func (e *Engine) resumeBudget(r *store.Run) *SharedBudget {
	if e == nil || e.workflow == nil || r == nil || r.Checkpoint == nil {
		return nil
	}
	cp := r.Checkpoint
	counters, unbookable := restoredSpendCounters(cp)
	if len(unbookable) != 0 {
		return nil
	}
	b := e.newRunBudget()
	if b == nil {
		return nil
	}
	b.Restore(counters.tokens, counters.costUSD, cp.BudgetIterationsUsed,
		time.Duration(cp.BudgetElapsedNS), counters.unpricedTokens, counters.unpricedNodes, counters.unreportedCalls)
	if raises := r.BudgetRaises; raises != nil {
		b.RaiseCaps(ir.BudgetOverrides{
			MaxCostUSD:    raises.MaxCostUSD,
			MaxTokens:     raises.MaxTokens,
			MaxIterations: raises.MaxIterations,
			MaxDuration:   raises.MaxDuration,
		})
	}

	return b
}

func (e *Engine) resumeBudgetStop(r *store.Run) (*budgetCheckResult, bool) {
	b := e.resumeBudget(r)
	if b == nil {
		return nil, false
	}
	checks := b.Check()
	if exc := findExceeded(checks); exc != nil {
		if _, ok := e.withinSharedBudgetGrace(b); ok {
			return nil, false
		}
		return exc, false
	}
	return findHardLimited(checks), true
}

func (e *Engine) failSpentBudgetBeforeResume(ctx context.Context, r *store.Run) error {
	check, hard := e.resumeBudgetStop(r)
	if check == nil {
		return nil
	}
	if e.budgetPausePolicy() {
		return e.pauseSpentBudgetBeforeResume(ctx, r, check, hard)
	}
	return e.finalizeSpentBudgetBeforeResume(ctx, r, check, hard)
}

// budgetPreflightRunning is what every budget preflight write expects of the
// run: the `running` the resume claim left (recordStopIf).
var budgetPreflightRunning = []store.RunStatus{store.RunStatusRunning}

// declinedPreflightErr is declinedStopErr for a budget preflight write that
// declined, its re-read of the run on a detached, bounded context: the
// preflight runs on the resume's own context, and a stop that ends it
// between the decline and the re-read would otherwise fail the read and
// hand back the preflight's own decision, not the document's.
func (e *Engine) declinedPreflightErr(ctx context.Context, runID string, status store.RunStatus, cause, returned error) error {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resumeParkWriteBudget)
	defer cancel()
	return e.declinedStopErr(readCtx, runID, "budget preflight", status, cause, returned)
}

// pauseSpentBudgetBeforeResume re-parks a policy-pause run whose budget is
// still over its cap at resume time: the same persisted accounting and cap
// raises as finalizeSpentBudgetBeforeResume, the pause disposition instead
// of the failure — status back to paused_operator, checkpoint kept, and
// the run_paused event re-emitted so the banner stays truthful.
//
// The preflight runs between the claim and the first node, so each of its
// writes is a compare-and-set from `running` and, while the engine holds the
// run's execution grant, from the grant's epoch (recordStopIf,
// writeResumableParkIf): a writer that recorded first — the publisher's
// cancel, a drain's verdict, a successor's execution — keeps its document,
// and the preflight hands back the outcome that document records
// (declinedStopErr).
func (e *Engine) pauseSpentBudgetBeforeResume(ctx context.Context, r *store.Run, check *budgetCheckResult, hardLimit bool) error {
	nodeID := r.Checkpoint.NodeID
	paused := fmt.Errorf("%w: budget %s cap still reached (%.0f/%.0f) — raise the budget and resume again",
		ErrRunPausedOperator, check.dimension, check.used, check.limit)
	changed, err := e.recordStopIf(ctx, r.ID, store.RunStatusPausedOperator, "", "", budgetPreflightRunning)
	if isRunValueFormatRefusal(err) || errors.Is(err, errCorrectionOwnershipLost) {
		return err
	}
	if err != nil {
		if e.logger != nil {
			e.logger.Error("failed to persist the re-park status: %v", err)
		}
		return e.finalizeSpentBudgetBeforeResume(ctx, r, check, hardLimit)
	}
	if !changed {
		cause := fmt.Errorf("budget %s cap still reached at resume (%.0f/%.0f)", check.dimension, check.used, check.limit)
		return e.declinedPreflightErr(ctx, r.ID, store.RunStatusPausedOperator, cause, paused)
	}
	e.announceLandedOutcome(r.ID,
		e.outcomeEvent(ctx, r.ID, store.EventBudgetExceeded, nodeID, budgetExceededData(check)),
		e.outcomeEvent(ctx, r.ID, store.EventRunPaused, nodeID, map[string]any{
			"reason":     "budget_cap_run",
			"dimension":  check.dimension,
			"used":       check.used,
			"limit":      check.limit,
			"hard_limit": hardLimit,
		}),
	)
	e.logger.Warn("run %s stays paused: budget %s cap still reached (%.0f/%.0f) at resume, policy pause",
		r.ID, check.dimension, check.used, check.limit)
	// The sentinel aborts the resume with the pause, not a failure: the
	// status is already back to paused_operator, the checkpoint is the
	// rich one the park kept.
	return paused
}

func (e *Engine) finalizeSpentBudgetBeforeResume(ctx context.Context, r *store.Run, check *budgetCheckResult, hardLimit bool) error {
	nodeID := r.Checkpoint.NodeID
	data := map[string]any{
		"dimension": check.dimension,
		"used":      check.used,
		"limit":     check.limit,
	}
	var rtErr *RuntimeError
	if hardLimit {
		data["hard_limit"] = true
		rtErr = &RuntimeError{
			Code:    ErrCodeBudgetExceeded,
			Message: fmt.Sprintf("budget hard limit reached: %s at %.0f%% (%.0f/%.0f)", check.dimension, (check.used/check.limit)*100, check.used, check.limit),
			NodeID:  nodeID,
			Hint:    fmt.Sprintf("increase the %s budget or optimize the workflow; new executions are blocked at 90%% to prevent concurrent overage", check.dimension),
			Cause:   ErrBudgetExceeded,
		}
	} else {
		rtErr = &RuntimeError{
			Code:    ErrCodeBudgetExceeded,
			Message: fmt.Sprintf("budget exceeded: %s (%.0f/%.0f)", check.dimension, check.used, check.limit),
			NodeID:  nodeID,
			Hint:    fmt.Sprintf("raise budget.%s and resume — local: `iterion resume --max-%s`; cloud: `runs resume --file <workflow with the raised budget>`", check.dimension, check.dimension),
			Cause:   ErrBudgetExceeded,
		}
	}

	// The run was claimed to running immediately before this guard. Restore
	// its existing rich checkpoint while moving it back to failed_resumable,
	// exactly like failRunErrWithCheckpoint does after an in-loop budget death
	// — as a compare-and-set (pauseSpentBudgetBeforeResume).
	remedy := RemedyOf(rtErr)
	parked, err := e.writeResumableParkIf(ctx, r.ID, r.Checkpoint, remedy.Annotate(rtErr.Message), rtErr.Code)
	if isRunValueFormatRefusal(err) || errors.Is(err, errCorrectionOwnershipLost) {
		return err
	}
	switch {
	case err != nil:
		if e.logger != nil {
			e.logger.Error("failed to persist pre-resume budget failure: %v", err)
		}
		return e.failSpentBudgetTerminal(ctx, r.ID, r.Checkpoint, rtErr, remedy, data)
	case !parked:
		return e.declinedPreflightErr(ctx, r.ID, store.RunStatusFailedResumable, rtErr, rtErr)
	}
	failed := map[string]any{
		"error":     rtErr.Message,
		"code":      string(rtErr.Code),
		"resumable": true,
	}
	remedy.Record(failed)
	stopEventData(r.Checkpoint, failed)
	e.announceLandedOutcome(r.ID,
		e.outcomeEvent(ctx, r.ID, store.EventBudgetExceeded, nodeID, data),
		e.outcomeEvent(ctx, r.ID, store.EventRunFailed, nodeID, failed),
		e.outcomeParkHook(ctx, rtErr.Code, rtErr, store.EventRunFailed),
	)
	return rtErr
}

// failSpentBudgetTerminal is finalizeSpentBudgetBeforeResume's fallback when
// its park could not be written: a terminal failed, so the run does not
// linger `running`, compare-and-set like the park (recordStopIf).
func (e *Engine) failSpentBudgetTerminal(ctx context.Context, runID string, cp *store.Checkpoint, rtErr *RuntimeError, remedy Remedy, budgetData map[string]any) error {
	nodeID := cp.NodeID
	changed, err := e.recordStopIf(ctx, runID, store.RunStatusFailed, remedy.Annotate(rtErr.Message), rtErr.Code, budgetPreflightRunning)
	if isRunValueFormatRefusal(err) || errors.Is(err, errCorrectionOwnershipLost) {
		return err
	}
	switch {
	case err != nil:
		if e.logger != nil {
			e.logger.Error("failed to persist run failure status: %v", err)
		}
		return unpersisted(rtErr, nodeID, rtErr.Message, err)
	case !changed:
		return e.declinedPreflightErr(ctx, runID, store.RunStatusFailed, rtErr, rtErr)
	}
	data := map[string]any{
		"error": rtErr.Message,
		"code":  string(rtErr.Code),
	}
	remedy.Record(data)
	stopEventData(cp, data)
	e.announceLandedOutcome(runID,
		e.outcomeEvent(ctx, runID, store.EventBudgetExceeded, nodeID, budgetData),
		e.outcomeEvent(ctx, runID, store.EventRunFailed, nodeID, data),
	)
	return rtErr
}
