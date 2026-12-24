package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// ---------------------------------------------------------------------------
// The recorded failure text — Layer 0 on the run document
// ---------------------------------------------------------------------------

// recordedFailureKey is the key recordedFailureText hands the executor's
// SecretScrubber. The run document carries a failure STRING while the only
// secret matcher a run owns speaks output maps (Layer 0, docs/secrets.md):
// the string rides through that one seam rather than beside a second matcher
// of its own, which would drift from it — the reason pkg/errtrack is extended
// and never duplicated.
const recordedFailureKey = "error"

// unscrubbableFailureText replaces a message the run's scrubber did not give
// back. It names the defect instead of staying empty: an empty error on a
// failed run reads to an operator as "no reason was recorded".
const unscrubbableFailureText = "(failure text withheld: the run's secret scrubber did not return it — see the engine log)"

// recordedFailureText is what a failure writes on the run DOCUMENT: the
// message with every known secret value replaced by its placeholder.
//
// A tool node's error embeds the command's streams ("shell command failed:
// …\nstdout: …\nstderr: …", pkg/backend/model/executor_tool.go), so a secret
// the tool printed travels inside the engine's own failure text. The event
// path is scrubbed at emitBranch, which is why events.jsonl, the "Run failed"
// console line (hence run.log) and a supervisor's prompt carry the
// placeholder while the run document still held the value (iterion#2037).
//
// The document is an OBSERVATIONAL sink, like the event path: the studio and
// the run views display it, `iterion inspect --json` prints it, the merge
// gate's synthetic status quotes it, pkg/alert fingerprints it. Nothing reads
// it back to decide — a usage-window retry reads the LIVE error chain (typed
// error, then runtime code, then that error's flattened text:
// usageWindowEvidence in pkg/runner), never the record. The checkpoint, which
// IS load-bearing for a resume, is not touched here.
func (e *Engine) recordedFailureText(msg string) string {
	if msg == "" {
		return msg
	}
	scrubber, ok := e.executor.(SecretScrubber)
	if !ok {
		return msg
	}
	text, ok := scrubber.ScrubOutput(map[string]any{recordedFailureKey: msg})[recordedFailureKey].(string)
	if !ok {
		// Persisting the raw message here would publish exactly what this
		// call exists to withhold, so the record keeps the marker — and the
		// log names the executor, because the seam is what needs fixing.
		if e.logger != nil {
			e.logger.Error("runtime: executor %T did not return the failure text from ScrubOutput — recording a withheld marker rather than a message the run's redactor never passed; ScrubOutput must return every key it is given", e.executor)
		}
		return unscrubbableFailureText
	}
	return text
}

// recordFailureResumable, recordFailureTerminal, recordFailureStatus,
// recordFailureStatusIf and recordOwnedOutcome are the engine's writes of a
// failure text through the run store's status writers, and each passes the
// text through recordedFailureText first — a node's execution failure, a
// deliberate `fail:` node, an infrastructure interruption, a timeout, an
// operator cancel, a resume's sandbox death, the pre-resume budget preflight,
// a child-resource restore, the setup phase — so the scrub is one chokepoint
// instead of a guard repeated at nine call sites. A status write anywhere
// else in the package passes no text ("") or scrubs its text at the call
// site; TestEngineSweep_EveryRecordedFailureTextIsScrubbed holds every
// writer to that, prepared_entry.go's listed exception aside.
//
// Of these, recordOwnedOutcome alone is fenced by the execution epoch.
// recordStopIf and recordContextStopPark route the engine's own stops and
// parks through it — between a claim and the first node, and a drain's or a
// deadline's park in the node loop — while the engine holds the run's
// execution grant; writeResumableParkIf does as well, on the epoch it read
// the run at when the engine holds none and the store has the outcome
// compare-and-set. recordFailureStatusIf compares the status alone, and
// recordFailureResumable, recordFailureTerminal and recordFailureStatus
// compare nothing.
//
// returned is the error the engine returns for this park (nil where it
// carries nothing beyond code): the park hook reads it as the engine's caller
// will (WithOnResumablePark).
func (e *Engine) recordFailureResumable(ctx context.Context, runID string, cp *store.Checkpoint, msg string, code store.FailureCode, returned error) error {
	if err := e.store.FailRunResumable(ctx, runID, cp, e.recordedFailureText(msg), code); err != nil {
		return err
	}
	e.resumablePark(ctx, code, returned)
	return nil
}

// recordContextStopPark is the context-stop handler's park of a drain or a
// deadline (handleContextDoneWithDetail): failed_resumable with cp, then the
// park hook. While the engine holds this run's execution grant it is
// writeResumableParkIf — a compare-and-set from `running` at the grant's
// epoch — so a stop that reaches a stale engine after a successor acquired
// the run, or after another writer recorded first (the publisher's cancel,
// a sibling branch's pause, which rotates the epoch), writes nothing. Such a
// decline fires no hook and hands back, as declined, the outcome the
// document records (declinedStopErr). A park that fails with an ordinary
// store error leaves the run as it is: its handler hands back the stop's own
// decision (contextStopParkFailed). Without a grant it is
// recordFailureResumable, whose FailRunResumable writes over any status but
// `cancelled`: an engine that holds no grant has no epoch to fence with.
func (e *Engine) recordContextStopPark(ctx context.Context, runID string, cp *store.Checkpoint, msg string, code store.FailureCode, returned error) (declined, err error) {
	if _, granted := grantEpoch(ctx, runID); !granted {
		return nil, e.recordFailureResumable(ctx, runID, cp, msg, code, returned)
	}
	parked, err := e.writeResumableParkIf(ctx, runID, cp, msg, code)
	if err != nil {
		return nil, err
	}
	if !parked {
		return e.declinedStopErr(ctx, runID, "context stop", store.RunStatusFailedResumable, returned, returned), nil
	}
	e.resumablePark(ctx, code, returned)
	return nil, nil
}

// grantEpoch is the epoch of this run's execution grant when the engine
// holds one (correctionExecutionFromContext). A child engine's grant on its
// parent's run is not one.
func grantEpoch(ctx context.Context, runID string) (string, bool) {
	if x := correctionExecutionFromContext(ctx); x != nil && x.authority.RunID == runID && x.authority.Epoch != "" {
		return x.authority.Epoch, true
	}
	return "", false
}

// recordStopIf records the engine's own stop on its run — a launch setup
// stop, a resume's stop, a resume park's stop arm or terminal fallback, a
// reclaimed worktree's cancel, the budget preflight's pause re-park or
// terminal fallback — as a compare-and-set from expectedFrom and,
// while the engine holds this run's execution grant, from the grant's epoch.
// Every status change rotates the epoch: a successor that acquired the run
// after this engine's lease lapsed holds a newer one, so a stop recorded late
// declines instead of ending the successor's execution and voiding its grant.
// A decline leaves the document as it is and reports changed=false; the
// caller hands back the outcome the document records (stopOutcomeOf).
//
// Without a grant — an engine that is not correction-capable, or a launch
// before its acquisition — the write is the status compare-and-set alone.
// There is no epoch to fence with, so a successor that re-claimed the run
// `running` reads as this engine's own claim and the stop lands on it: the
// residual of an engine that holds no execution grant.
func (e *Engine) recordStopIf(ctx context.Context, runID string, status store.RunStatus, msg string, code store.FailureCode, expectedFrom []store.RunStatus) (bool, error) {
	epoch, granted := grantEpoch(ctx, runID)
	if !granted {
		return e.recordFailureStatusIf(ctx, runID, status, msg, code, expectedFrom)
	}
	return e.recordOwnedOutcome(ctx, runID, epoch, status, msg, code, expectedFrom)
}

// ownedOutcomeAttempts bounds recordOwnedOutcome's retries of a version that
// moved while the run stayed at the engine's epoch and an expected status.
const ownedOutcomeAttempts = 8

// recordOwnedOutcome is the epoch-fenced outcome write, the prepared birth's
// shape (stopPreparedSnapshot): read the run, decline unless it is at epoch
// and in expectedFrom, then compare-and-set its version, its epoch and its
// status. A version that moved under the same epoch is read again.
func (e *Engine) recordOwnedOutcome(ctx context.Context, runID, epoch string, status store.RunStatus, msg string, code store.FailureCode, expectedFrom []store.RunStatus) (bool, error) {
	cas := store.AsRunOutcomeCASStore(e.store)
	if cas == nil {
		return false, fmt.Errorf("runtime: record %s on run %s: the store that granted its execution has no outcome compare-and-set", status, runID)
	}
	text := e.recordedFailureText(msg)
	for range ownedOutcomeAttempts {
		_, cur, err := store.ObserveRun(ctx, e.store, runID)
		if err != nil {
			return false, err
		}
		if cur.ExecutionEpoch != epoch || !slices.Contains(expectedFrom, cur.Status) {
			return false, nil
		}
		expected := store.RunOutcomeExpectation{Version: cur.CASVersion, Epoch: epoch}
		changed, err := cas.UpdateRunOutcomeIf(ctx, runID, expected, status, text, store.RunOutcomeMeta{Code: code}, expectedFrom)
		if err != nil || changed {
			return changed, err
		}
	}
	return false, fmt.Errorf("runtime: record %s on run %s: %w: its version kept moving at the engine's epoch", status, runID, store.ErrRunConflict)
}

// writeResumableParkIf is a park's write, alone — the resume park's live
// arm, the budget preflight's park, the context-stop handler's drain or
// deadline park (recordContextStopPark): the run failed_resumable with cp, as
// a compare-and-set from `running` and from an execution epoch — the grant's
// while the engine holds this run's execution grant. It never writes over a
// document another writer moved — the publisher's cancel, a drain's verdict,
// a run queued again, a sibling branch's pause, a successor's execution —
// and reports parked=false for one, writing nothing over it. Its caller fires
// the hook itself once the park landed (TestEveryEngineParkFiresTheHook): the
// resume park and the budget preflight after their announce (run_failed), as
// the hook shares the park's write budget and a slow hold must not cost the
// run its event; recordContextStopPark right after the write, before its
// handler's announce, as recordFailureResumable does.
//
// The checkpoint and the status are two writes, each fenced on the same
// epoch: the grant's when the engine holds one, otherwise the epoch the park
// reads the run at. The checkpoint goes first, owned by that epoch, so it
// lands only while the run is still `running` at it; the status follows as
// recordOwnedOutcome records it, at that epoch too. A writer that lands
// between the two keeps its status; the checkpoint this park wrote was
// written while the run was still at the epoch the park read. Without a
// grant, a successor that re-claimed the run before the read reads as this
// engine's own claim, and a store without the outcome compare-and-set fences
// the status on `running` alone (recordFailureStatusIf).
func (e *Engine) writeResumableParkIf(ctx context.Context, runID string, cp *store.Checkpoint, msg string, code store.FailureCode) (bool, error) {
	epoch, granted := grantEpoch(ctx, runID)
	var cur *store.Run
	var err error
	if granted {
		_, cur, err = store.ObserveRun(ctx, e.store, runID)
	} else {
		// An engine without a grant reads the run as its claim and its
		// declined stops do, through whatever store it was handed: the door
		// (store.ObserveRun) needs a store that observes run headers.
		_, cur, err = store.LoadRunWithValueFormat(ctx, e.store, runID)
	}
	if err != nil {
		return false, err
	}
	if cur == nil {
		return false, fmt.Errorf("runtime: park run %s: %w", runID, store.ErrRunNotFound)
	}
	if cur.Status != store.RunStatusRunning || (granted && cur.ExecutionEpoch != epoch) {
		return false, nil
	}
	if !granted {
		if cur.ExecutionEpoch == "" {
			return false, fmt.Errorf("runtime: park run %s: its running document carries no execution epoch to fence the checkpoint with", runID)
		}
		epoch = cur.ExecutionEpoch
	}
	owned := store.WithModelCheckpointOwner(ctx, store.RunExecutionAuthority{RunID: runID, Epoch: epoch})
	if err := e.store.SaveCheckpoint(owned, runID, cp); err != nil {
		if errors.Is(err, store.ErrRunConflict) {
			return false, nil
		}
		return false, err
	}
	running := []store.RunStatus{store.RunStatusRunning}
	if granted || store.AsRunOutcomeCASStore(e.store) != nil {
		return e.recordOwnedOutcome(ctx, runID, epoch, store.RunStatusFailedResumable, msg, code, running)
	}
	return e.recordFailureStatusIf(ctx, runID, store.RunStatusFailedResumable, msg, code, running)
}

// stopOutcomeOf is the error a stop or a park that declined hands back for
// the document cur, which another writer recorded first: the outcome cur
// records (setupErrFrom), and for an engine that holds the run's execution
// grant while cur sits at another epoch:
//   - the pause, for a run paused for a human at the epoch a branch of this
//     execution nominated (noteBranchPause): this execution's own pause,
//     which the runner acks;
//   - the ownership loss (errCorrectionOwnershipLost), for a run a newer
//     execution holds — `running`, or paused, for a human or by its
//     operator: the class the runner acks as an attempt with no outcome of
//     its own. Only the engine writes paused_operator on a live run
//     (pauseOperatorWithCheckpoint and the budget preflight, each ending its
//     execution; rewind parks a stopped one), so an operator pause at a
//     foreign epoch is another execution's.
//
// cause rides as text only on those two: its sentinels are this engine's
// reading, not the run's. A run a successor already ended — finished,
// failed, parked — is read by setupErrFrom like any other recorded
// outcome, so a stale engine whose decline lands there hands back that
// status's class or its own decision: the residual, until the terminal
// writers record which execution ended the run.
func stopOutcomeOf(ctx context.Context, cur *store.Run, cause error) error {
	if epoch, granted := grantEpoch(ctx, cur.ID); granted && cur.ExecutionEpoch != epoch {
		if cur.Status == store.RunStatusPausedWaitingHuman && cur.ExecutionEpoch == ownBranchPause(ctx, cur.ID) {
			return fmt.Errorf("%w: %v", ErrRunPaused, cause)
		}
		if cur.Status == store.RunStatusRunning || cur.Status.IsPaused() {
			return fmt.Errorf("%w: run %s is held by a newer execution (%v)", errCorrectionOwnershipLost, cur.ID, cause)
		}
	}
	return setupErrFrom(cur.Status, cur.FailureCode, cause)
}

// ownBranchPause is the epoch a branch of this run's execution paused it at,
// "" for none or without a grant.
func ownBranchPause(ctx context.Context, runID string) string {
	if x := correctionExecutionFromContext(ctx); x != nil && x.authority.RunID == runID {
		return x.ownBranchPause()
	}
	return ""
}

// resumablePark tells the caller of WithOnResumablePark that the engine just
// wrote failed_resumable on its own run, with the code it wrote and the error
// it returns for that park.
func (e *Engine) resumablePark(ctx context.Context, code store.FailureCode, returned error) {
	if e.onResumablePark != nil {
		e.onResumablePark(ctx, code, returned)
	}
}

func (e *Engine) recordFailureTerminal(ctx context.Context, runID string, cp *store.Checkpoint, msg string, code store.FailureCode) error {
	return e.store.FailRunTerminal(ctx, runID, cp, e.recordedFailureText(msg), code)
}

func (e *Engine) recordFailureStatus(ctx context.Context, runID string, status store.RunStatus, msg string, code store.FailureCode) error {
	return e.store.UpdateRunStatusCoded(ctx, runID, status, e.recordedFailureText(msg), code)
}

func (e *Engine) recordFailureStatusIf(ctx context.Context, runID string, status store.RunStatus, msg string, code store.FailureCode, expectedFrom []store.RunStatus) (bool, error) {
	return e.store.UpdateRunStatusIfCoded(ctx, runID, status, e.recordedFailureText(msg), code, expectedFrom)
}
