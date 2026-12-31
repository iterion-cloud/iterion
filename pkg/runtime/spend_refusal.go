package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// spendRefusedHint is the remedy every spend refusal carries onto the run's
// record: SPEND_REFUSED is never re-driven automatically (retrypolicy), so
// the way on is an operator's.
const spendRefusedHint = "a node declared, or its provider reported, a spend no budget counter can hold; fix the node's output or the provider, then resume the run by hand — no automatic resume re-drives a refused spend"

// spendRefusals is the run's refusal latch: every spend a booking refused,
// kept once per refusing node. The trunk and every fan-out branch share one
// (cloneRunStateForBranch copies the pointer), because a refusal anywhere is
// the run's: no transition may leave the run in a state that goes on past a
// figure no cap saw.
//
// The refusal is DETECTED at one door, runState.refuseSpend, which every
// booking that refuses goes through — the extraction of a node's declared
// figure, the run budget's sum guard, the accounting carrier's book and
// reconcile, the execution collector's readings — and a subbot child's
// SPEND_REFUSED, which runSubbotNode latches as its node's. The run's ENDING
// is decided at its transition writers, each of which reads the latch first:
// the failure writers (failRunErrWithCheckpoint, failRunWithCheckpoint, and
// failClaimedApproval, the approval claim's own), the pause writers (doPause,
// through the claim's own writer on an approval claim, and
// pauseOperatorWithCheckpoint, the operator, daily-cap and budget-cap
// pauses), the drain and timeout teardown (handleContextDoneWithDetail) and
// the resume's own stop writer (recordResumeStop, through the run state the
// resume arm carries), the trunk's continuation and exits (execLoop), the
// recovery dispatch, a re-invocation with answers, a fan-out settling its
// branches (execFanOut, execFanOutEach, execLLMRouterMulti) and a branch
// going on to its next node.
// One writer records after the run state is gone — a child resource restore
// that failed once the run ended (recordResourceRestoreFailure) — and reads
// the verdict off the run's end instead (restoreKeepsRefusal): it keeps a
// refusal's code, which a parent latches its subbot node on.
//
// A resume reads no latch from its checkpoint: none carries one. A spend
// counter a checkpoint holds that no booking could have written is refused
// when the resume restores it (restoreBudgetAccounting), and the resume's
// first transition ends the run on it — a drain or the deadline that stops
// the resume before that transition too (recordResumeStop); the budget
// preflight before the restore reads the counters the same way
// (resumeBudget), so it judges no cap on a checkpoint that holds such a
// counter, whatever its other counters read. Under the accounting carrier,
// the preparation before the claim (prepareCorrectionAccounting) reads them
// the same way too, and leaves such a counter to the restore's refusal.
//
// Nothing of it rides a checkpoint: every writer of a checkpoint the run
// goes on from — a pause, an interruption, a timeout — reads the latch first
// and ends the run instead, and the failure it writes is the refusal's.
type spendRefusals struct {
	mu    sync.Mutex
	byKey map[string]*RuntimeError
}

// refuseSpend latches a booking's refusal and returns it as the node's
// failure: SPEND_REFUSED, errSpendRefused in its chain — the reading's own
// refusal, or the accounting carrier's (an overflow) wrapped here — naming the
// node and the figure.
func (rs *runState) refuseSpend(nodeID string, err error) error {
	return rs.refuse(nodeID, fmt.Sprintf("node %q", nodeID), spendRefusedHint, err)
}

// refuseCheckpointSpend latches the refusal of a spend counter a resumed
// checkpoint holds (restoreBudgetAccounting): the counter is the refused
// figure, not the node the checkpoint is anchored on. A checkpoint that names
// no node — the one a carrier's launch restores — is worded without one.
func (rs *runState) refuseCheckpointSpend(nodeID string, err error) {
	refused := "the checkpoint"
	if nodeID != "" {
		refused = fmt.Sprintf("the checkpoint at node %q", nodeID)
	}
	_ = rs.refuse(nodeID, refused, checkpointSpendRefusedHint, err)
}

// checkpointSpendRefusedHint is the remedy of a refused checkpoint counter:
// the resume restored it as 0, so resuming again goes on.
const checkpointSpendRefusedHint = "the checkpoint holds a spend counter an earlier engine booked from a figure it should have refused; it now reads 0 — resume the run by hand to go on, without what that figure hid"

func (rs *runState) refuse(nodeID, refused, hint string, err error) error {
	if !errors.Is(err, errSpendRefused) {
		err = fmt.Errorf("%w: %w", errSpendRefused, err)
	}
	refusal := &RuntimeError{
		Code:    ErrCodeSpendRefused,
		NodeID:  nodeID,
		Message: fmt.Sprintf("%s: %v", refused, err),
		Hint:    hint,
		Cause:   err,
	}
	rs.latchSpendRefusal(rs.correctionScope+"\x00"+nodeID, refusal)
	return refusal
}

// latchSpendRefusal keeps the first refusal of each key. A runState built
// outside newRunState (a test's) gets its latch here; every run state the
// engine builds already holds the run's.
func (rs *runState) latchSpendRefusal(key string, refusal *RuntimeError) {
	if rs.spendRefusals == nil {
		rs.spendRefusals = &spendRefusals{}
	}
	l := rs.spendRefusals
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byKey == nil {
		l.byKey = make(map[string]*RuntimeError)
	}
	if _, latched := l.byKey[key]; !latched {
		kept := *refusal
		l.byKey[key] = &kept
	}
}

// spendRefusal is the refusal the run stops on, nil when none is latched.
// Concurrent branches latch in whatever order they finish; the run names the
// refusal of the smallest key (branch scope, then node), so the record is the
// same whichever branch refused first.
func (rs *runState) spendRefusal() *RuntimeError {
	if rs == nil || rs.spendRefusals == nil {
		return nil
	}
	l := rs.spendRefusals
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.byKey) == 0 {
		return nil
	}
	keys := make([]string, 0, len(l.byKey))
	for key := range l.byKey {
		keys = append(keys, key)
	}
	first := *l.byKey[slices.Min(keys)]
	return &first
}

// spendRefusalStop is the verdict a transition writer ends the run with at
// nodeID when a refusal is latched: SPEND_REFUSED, naming the refused node
// and its figure. nil when nothing is latched.
func (rs *runState) spendRefusalStop(nodeID string) error {
	stop := rs.spendRefusal()
	if stop == nil {
		return nil
	}
	stop.NodeID = nodeID
	return stop
}

// withSpendRefusal is the failure a failure writer records at nodeID when a
// refusal is latched: the refusal, under SPEND_REFUSED, whatever else ended
// the node — the cause's own words stay in the message. Two failures keep
// their own record: one that already carries SPEND_REFUSED, and an undecided
// remote effect, which outranks every code a resume could re-drive and the
// refusal alike (recordedCode). Without a latched refusal the failure passes
// unchanged.
func (rs *runState) withSpendRefusal(nodeID string, failure error) error {
	refusal := rs.spendRefusal()
	if refusal == nil || IsAmbiguousEffect(failure) {
		return failure
	}
	var rt *RuntimeError
	if errors.As(failure, &rt) && rt.Code == ErrCodeSpendRefused {
		return failure
	}
	stop := *refusal
	stop.NodeID = nodeID
	if failure != nil && !errors.Is(failure, errSpendRefused) {
		// The refusal's own message ends the text, so Error() leaves its
		// cause, already printed, out of the tail.
		stop.Message = fmt.Sprintf("%v; the run stops on %s", failure, refusal.Message)
	}
	return &stop
}

// refusalOutranksStop reports whether a stop of the run's context, ended
// with ctxErr and cause, ends the run on a latched refusal instead of the
// park it would leave for a resume. A drain and the deadline park the run
// for a resume to go on from — a redelivery, an auto-resume — so they end on
// the refusal, which no resume may pass; so does a branch cancel the fan-out
// sends (errFanOutCancelledBranches), which is the engine's, not an
// operator's. An operator's cancel stays theirs: the run ends cancelled. The
// context-stop writers decide by it: the node loop's
// (handleContextDoneWithDetail) and the resume's (recordResumeStop).
func refusalOutranksStop(ctxErr, cause error) bool {
	operatorCancel := errors.Is(ctxErr, context.Canceled) && !errors.Is(cause, ErrRunInterrupted) && !errors.Is(cause, errFanOutCancelledBranches)
	return !operatorCancel
}

// resumeArmResult carries an error a resume arm returns once it built its
// run state to the resume's stop writer (recordResumeStop): the run state —
// the refusal latch it reads, and the node the arm stood at — travels with
// the result. Error and Unwrap are the arm's own error's: every other reader
// sees that error unchanged.
type resumeArmResult struct {
	err    error
	owner  *runState
	nodeID string
}

func (r *resumeArmResult) Error() string { return r.err.Error() }
func (r *resumeArmResult) Unwrap() error { return r.err }

// carryRunState is what a resume arm returns for err once rs exists, the run
// standing at nodeID: err with rs carried along (resumeArmResult); nil passes
// unchanged. A stop one of rs's own writers settled (settledBy) travels with
// rs too: a settled writer whose write failed — the node loop's refusal
// write met a store outage — recorded nothing, and the stop writer's
// compare-and-set from `running` declines over any end a writer did record.
func carryRunState(rs *runState, nodeID string, err error) error {
	if rs == nil {
		return err
	}
	rs.keepStop(nodeID) // a child in its parent's workspace has yet to publish its finish
	if err == nil {
		return nil
	}
	return &resumeArmResult{err: err, owner: rs, nodeID: nodeID}
}

// splitArmResult parts what a resume arm returned into the run state it
// carried (carryRunState), nil when none, and the error the resume hands
// back: the arm's own, so no run state outlives the resume. A carrier another
// step wrapped — the pause handoff's park joins the arm's error with its own
// — stays inside that step's error, where it reads as the arm's error.
func splitArmResult(err error) (*resumeArmResult, error) {
	if outer, ok := err.(*resumeArmResult); ok {
		return outer, outer.err
	}
	var arm *resumeArmResult
	if errors.As(err, &arm) {
		return arm, err
	}
	return nil, err
}

// resumeStopRefusal is the refusal a stop that reached a resume after its
// claim ends the run on: the arm's error, carried with its run state
// (carryRunState), read through withSpendRefusal at the node the arm stood
// at — the refusal the run state latched, or the arm's error itself when it
// already carries SPEND_REFUSED. Its message is stopped — what the stop alone
// would record — followed by the latched refusal's, or stopped alone when the
// arm's error carries the refusal, whose words stopped already holds. nil
// when the arm carried no run state, when neither the latch nor the arm's
// error holds a SPEND_REFUSED refusal, and when the arm's error records
// another code: an undecided remote effect outranks the refusal
// (recordedCode).
func resumeStopRefusal(arm *resumeArmResult, stopped string) *RuntimeError {
	if arm == nil {
		return nil
	}
	failure := arm.owner.withSpendRefusal(arm.nodeID, &resumeStopFailure{text: stopped, err: arm.err})
	var rt *RuntimeError
	if !errors.As(failure, &rt) || recordedCode(rt, failure) != ErrCodeSpendRefused {
		return nil
	}
	stop := *rt
	stop.NodeID = arm.nodeID
	if !strings.HasPrefix(stop.Message, stopped) {
		// The arm's own error carries the refusal, whose words stopped
		// already holds.
		stop.Message = stopped
	}
	return &stop
}

// resumeStopFailure is a resume arm's error as its stop reads on the run's
// record: text, with the error itself underneath, so an undecided effect or
// a refusal it carries is still found.
type resumeStopFailure struct {
	text string
	err  error
}

func (f *resumeStopFailure) Error() string { return f.text }
func (f *resumeStopFailure) Unwrap() error { return f.err }

// settleSpendRefusal ends the run on a latched refusal when the run leaves
// with an error no writer settled — a refusal a booking door returned raw, a
// pause a branch persisted before a sibling's refusal: the run must not stay
// `running`, nor parked. A settled failure, an ownership loss, a format
// refusal and a superseded resume are someone else's record, and pass.
func (e *Engine) settleSpendRefusal(rs *runState, nodeID string, err error) error {
	if err == nil || rs.spendRefusal() == nil {
		return err
	}
	if settledBy(rs, err) {
		return err
	}
	if terminationRefusal(err) || errors.Is(err, ErrResumeSuperseded) {
		return err
	}
	return e.failRunErrWithCheckpoint(rs, nodeID, err)
}
