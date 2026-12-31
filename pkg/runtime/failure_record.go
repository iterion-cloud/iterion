package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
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
	return failureRecorder{executor: e.executor, logger: e.logger, engine: true}.recordedFailureText(msg)
}

// failureRecorder is the scrubber of the failure text a run's document
// records: its executor's SecretScrubber, when it has one. The engine's is
// recordedFailureText's; a prepared birth's stop carries one in its options
// (PreparedStopOptions). A host retiring a birth before engine handoff may
// name the stage but always withholds dynamic text. An engine's recorder
// (engine set) records the text as it is when it has no executor to scrub with.
type failureRecorder struct {
	executor NodeExecutor
	logger   *iterlog.Logger
	engine   bool
	stage    PreparedStage
}

func (f failureRecorder) recordedFailureText(msg string) string {
	if msg == "" {
		return msg
	}
	if f.executor == nil {
		if f.engine {
			return msg
		}
		if label := f.stage.label(); label != "" {
			return label + " failed (details withheld before engine start)"
		}
		return unscrubbableFailureText
	}
	scrubber, ok := f.executor.(SecretScrubber)
	if !ok {
		return msg
	}
	text, ok := scrubber.ScrubOutput(map[string]any{recordedFailureKey: msg})[recordedFailureKey].(string)
	if !ok {
		// Persisting the raw message here would publish exactly what this
		// call exists to withhold, so the record keeps the marker — and the
		// log names the executor, because the seam is what needs fixing.
		if f.logger != nil {
			f.logger.Error("runtime: executor %T did not return the failure text from ScrubOutput — recording a withheld marker rather than a message the run's redactor never passed; ScrubOutput must return every key it is given", f.executor)
		}
		return unscrubbableFailureText
	}
	return text
}

// recordFailureResumable, recordFailureTerminal, recordFailureStatus,
// recordFailureStatusIf and writeOutcomeIf are the engine's writes of a
// failure text through the run store's status writers, and each passes the
// text through recordedFailureText first — a node's execution failure, a
// deliberate `fail:` node, an infrastructure interruption, a timeout, an
// operator cancel, a resume's sandbox death, the pre-resume budget preflight,
// a child-resource restore, the setup phase — so the scrub is one chokepoint
// instead of a guard repeated at nine call sites. A status write anywhere
// else in the package passes no text ("") or scrubs its text at the call
// site; TestEngineSweep_EveryRecordedFailureTextIsScrubbed holds every
// writer to that.
//
// While the engine holds the run's execution grant, every one of them writes
// through writeOutcomeIf, the outcome compare-and-set, and lands only on a
// document its caller's predicate takes. recordFailureResumable,
// recordFailureTerminal and recordFailureStatus take this execution's own
// document (recordOwnOutcome): the node loop's failures, a fail node, the
// run's finish, an operator's pause, a child-resource restore. recordStopIf
// and recordContextStopPark take the run `running` at the grant's epoch: a
// stop between a claim and the first node, a drain's or a deadline's park.
// recordFailureStatusIf takes the statuses its caller names, at any epoch:
// the operator's cancel, which ends the run whatever execution holds it.
// Without a grant recordFailureResumable, recordFailureTerminal and
// recordFailureStatus compare nothing and recordFailureStatusIf compares the
// status alone; writeResumableParkIf fences on the epoch it read the run at
// when the store has the outcome compare-and-set.
//
// A fenced write that declines writes nothing, announces nothing and fires
// no hook: its caller hands back, as declined, the outcome the document
// records (declinedStopErr, stopOutcomeOf).
//
// returned identifies the failure on a declined write. The caller announces
// a landed park and passes this error to its observer hook.
func (e *Engine) recordFailureResumable(ctx context.Context, runID string, cp *store.Checkpoint, msg string, code store.FailureCode, returned error) (declined, err error) {
	if _, granted := grantEpoch(ctx, runID); granted {
		landed, err := e.recordOwnOutcome(ctx, runID, store.RunStatusFailedResumable, cp, msg, code)
		if err != nil || !landed {
			return e.declinedOwnOutcome(ctx, runID, "resumable failure", store.RunStatusFailedResumable, failureCause(msg, code, returned), err)
		}
		return nil, nil
	}
	if err := e.store.FailRunResumable(ctx, runID, cp, e.recordedFailureText(msg), code); err != nil {
		return nil, err
	}
	return nil, nil
}

// recordFailureTerminal ends the run failed with cp, a deliberate `fail:`
// node's record: recordOwnOutcome's with an execution grant, otherwise
// FailRunTerminal, which writes over any status but `cancelled`. returned is
// the error the engine returns for it.
func (e *Engine) recordFailureTerminal(ctx context.Context, runID string, cp *store.Checkpoint, msg string, code store.FailureCode, returned error) (declined, err error) {
	if _, granted := grantEpoch(ctx, runID); granted {
		landed, err := e.recordOwnOutcome(ctx, runID, store.RunStatusFailed, cp, msg, code)
		if err != nil || !landed {
			return e.declinedOwnOutcome(ctx, runID, "terminal failure", store.RunStatusFailed, failureCause(msg, code, returned), err)
		}
		return nil, nil
	}
	return nil, e.store.FailRunTerminal(ctx, runID, cp, e.recordedFailureText(msg), code)
}

// recordFailureStatus records status with no checkpoint — a failure, the
// run's finish (recordRunStatus), an operator's pause, a child-resource
// restore: recordOwnOutcome's with an execution grant, otherwise
// UpdateRunStatusCoded, which writes over any status. returned is the error
// the engine returns for it.
func (e *Engine) recordFailureStatus(ctx context.Context, runID string, status store.RunStatus, msg string, code store.FailureCode, returned error) (declined, err error) {
	if _, granted := grantEpoch(ctx, runID); granted {
		landed, err := e.recordOwnOutcome(ctx, runID, status, nil, msg, code)
		if err != nil || !landed {
			return e.declinedOwnOutcome(ctx, runID, string(status), status, failureCause(msg, code, returned), err)
		}
		return nil, nil
	}
	return nil, e.store.UpdateRunStatusCoded(ctx, runID, status, e.recordedFailureText(msg), code)
}

// recordRunStatus records a status that carries no failure text: the run's
// finish, an operator's pause (recordFailureStatus).
func (e *Engine) recordRunStatus(ctx context.Context, runID string, status store.RunStatus, returned error) (declined, err error) {
	if _, granted := grantEpoch(ctx, runID); !granted {
		return nil, e.store.UpdateRunStatus(ctx, runID, status, "")
	}
	return e.recordFailureStatus(ctx, runID, status, "", "", returned)
}

// recordFailureStatusIf records status as a compare-and-set from
// expectedFrom. With an execution grant it is writeOutcomeIf's on the status
// alone, whatever epoch the run reads at, so the epoch its write leaves the
// run at is this execution's own (noteOwnOutcome); without one it is
// UpdateRunStatusIfCoded.
func (e *Engine) recordFailureStatusIf(ctx context.Context, runID string, status store.RunStatus, msg string, code store.FailureCode, expectedFrom []store.RunStatus) (bool, error) {
	if _, granted := grantEpoch(ctx, runID); granted {
		return e.writeOutcomeIf(ctx, runID, status, msg, code, func(cur *store.Run) bool { return slices.Contains(expectedFrom, cur.Status) })
	}
	return e.store.UpdateRunStatusIfCoded(ctx, runID, status, e.recordedFailureText(msg), code, expectedFrom)
}

// failureCause is the error a declined failure write reads the document's
// outcome against: returned, or the failure itself when the write returns
// nothing of its own.
func failureCause(msg string, code store.FailureCode, returned error) error {
	if returned != nil {
		return returned
	}
	return &RuntimeError{Code: code, Message: msg}
}

// declinedOwnOutcome is what a recordOwnOutcome that landed nothing hands
// back: err when the write failed, else, as declined, the outcome the
// document records (declinedStopErr), cause also standing for it when the
// document cannot be read again.
func (e *Engine) declinedOwnOutcome(ctx context.Context, runID, phase string, status store.RunStatus, cause, err error) (declined, _ error) {
	if err != nil {
		return nil, err
	}
	return e.declinedStopErr(ctx, runID, phase, status, cause, cause), nil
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
// store error leaves the run as it is and returns that retriable error.
// Without a grant it is
// recordFailureResumable, whose FailRunResumable writes over any status but
// `cancelled`: an engine that holds no grant has no epoch to fence with. The
// run's own finish or pause, landed under the stop, is read first and stands.
//
// A write that fails is tried once more, within the caller's budget and never
// after a refusal, when cp records a finished node whose edges alone remain:
// the stale cursor it leaves would run that node again.
func (e *Engine) recordContextStopPark(ctx context.Context, runID string, cp *store.Checkpoint, msg string, code store.FailureCode, returned error) (declined, err error) {
	for last := !pendingSelection(cp); ; last = true {
		if _, granted := grantEpoch(ctx, runID); granted {
			var parked bool
			if parked, err = e.writeResumableParkIf(ctx, runID, cp, msg, code); err == nil && !parked {
				return e.declinedStopErr(ctx, runID, "context stop", store.RunStatusFailedResumable, returned, returned), nil
			}
		} else if cur, rerr := e.readOwnRun(ctx, runID); rerr == nil && cur != nil && (cur.Status.IsFinalSuccess() || cur.Status == store.RunStatusPausedWaitingHuman) {
			// The finish or the pause whose write the stop answered for landed.
			return e.declinedStopErr(ctx, runID, "context stop", store.RunStatusFailedResumable, returned, returned), nil
		} else {
			declined, err = e.recordFailureResumable(ctx, runID, cp, msg, code, returned)
		}
		if err == nil || last || terminationRefusal(err) {
			return declined, err
		}
	}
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

// ownsDocument reports whether cur is this execution's own document, for an
// engine that holds the run's execution grant: `running` at the grant's
// epoch, or at an epoch one of this execution's own status writes left the
// run at (correctionExecution.ownEpochs) — its pause, its park, its end.
func ownsDocument(ctx context.Context, cur *store.Run) bool {
	x := correctionExecutionFromContext(ctx)
	if x == nil || cur == nil || x.authority.RunID != cur.ID || cur.ExecutionEpoch == "" {
		return false
	}
	if cur.ExecutionEpoch == x.authority.Epoch {
		return cur.Status == store.RunStatusRunning
	}
	return x.ownsEpoch(cur.ExecutionEpoch)
}

// undecidedOver takes a stopped, resumable document only when it belongs to
// this execution's grant. A publisher's cancel or drain verdict cannot prove
// an undecided effect stopped; a successor's park belongs to its own grant.
func undecidedOver(ctx context.Context, code store.FailureCode, cur *store.Run) bool {
	if cur == nil {
		return false
	}
	epoch, granted := grantEpoch(ctx, cur.ID)
	return granted && code == store.FailureAmbiguousEffect &&
		cur.Status.IsTerminalResumable() && cur.ExecutionGrantEpoch == epoch
}

// recordOwnOutcome records status, with cp when it is non-nil, on this
// execution's own document (ownsDocument), for an engine that holds the
// run's execution grant. A successor that acquired the run after this
// engine's lease lapsed holds it at an epoch this execution never wrote, so a
// write that reaches it late declines — whether the successor runs, waits
// paused or already ended the run — instead of ending the successor's
// execution or replacing its outcome; so does a write over another writer's
// record of the run: the publisher's cancel, a drain's verdict.
//
// One write lands on a document this execution does not own: an undecided
// effect (AMBIGUOUS_EFFECT) over a stopped, resumable document from the same
// grant (undecidedOver), which the store's rule lets outrank a cancel. It
// records the status and the code alone and keeps that document's
// checkpoint: a cancel or a park cannot prove the command stopped, and a
// resume must not re-drive it.
//
// The checkpoint goes first, on this execution's own document alone, owned
// by the epoch the document reads at, so it lands only while the run is
// still this execution's: `running` at the grant's epoch, or paused for a
// human at an epoch of its own, with the pending pause pointer kept on it as
// a sibling's write keeps it (pausePointerKept). The status follows through
// writeOutcomeIf, which takes the run on the same terms. A writer that lands
// between the two keeps its status; the checkpoint this write wrote was
// written while the run was still this execution's.
func (e *Engine) recordOwnOutcome(ctx context.Context, runID string, status store.RunStatus, cp *store.Checkpoint, msg string, code store.FailureCode) (bool, error) {
	if cp != nil {
		cur, err := e.readOwnRun(ctx, runID)
		if err != nil {
			return false, err
		}
		if ownsDocument(ctx, cur) {
			owned := store.WithModelCheckpointOwner(ctx, store.RunExecutionAuthority{RunID: runID, Epoch: cur.ExecutionEpoch})
			if err := e.store.SaveCheckpoint(owned, runID, pausePointerKept(cp, cur)); err != nil {
				if errors.Is(err, store.ErrRunConflict) {
					return false, nil
				}
				return false, err
			}
		}
	}
	return e.writeOutcomeIf(ctx, runID, status, msg, code, func(cur *store.Run) bool {
		return ownsDocument(ctx, cur) || undecidedOver(ctx, code, cur)
	})
}

// pausePointerKept is cp as a write onto cur keeps it: with cur's pending
// pause pointer while cur waits paused for a human — the store takes a
// checkpoint on a paused run only for that interaction — and the transition
// that follows consumes it.
func pausePointerKept(cp *store.Checkpoint, cur *store.Run) *store.Checkpoint {
	if cur.Status != store.RunStatusPausedWaitingHuman || cur.Checkpoint == nil || cur.Checkpoint.InteractionID == "" {
		return cp
	}
	kept := *cp
	kept.InteractionID = cur.Checkpoint.InteractionID
	kept.InteractionQuestions = cur.Checkpoint.InteractionQuestions
	kept.VisitInteractionID = cur.Checkpoint.VisitInteractionID
	return &kept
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

// ownedOutcomeAttempts bounds writeOutcomeIf's retries of a version that
// moved while its predicate still took the run.
const ownedOutcomeAttempts = 8

// recordOwnedOutcome is the epoch-fenced outcome write, the prepared birth's
// shape (stopPreparedSnapshot): read the run, decline unless it is at epoch
// and in expectedFrom, then compare-and-set its version, its epoch and its
// status (writeOutcomeIf).
func (e *Engine) recordOwnedOutcome(ctx context.Context, runID, epoch string, status store.RunStatus, msg string, code store.FailureCode, expectedFrom []store.RunStatus) (bool, error) {
	return e.writeOutcomeIf(ctx, runID, status, msg, code, func(cur *store.Run) bool {
		return cur.ExecutionEpoch == epoch && slices.Contains(expectedFrom, cur.Status)
	})
}

// writeOutcomeIf is the outcome compare-and-set every fenced status write
// goes through: read the run, decline unless takes takes it, then
// compare-and-set the version, the epoch and the status it read. A version
// that moved while takes still takes the run is read again. Once the write
// lands, the epoch it left the run at is this execution's own
// (noteOwnOutcome).
func (e *Engine) writeOutcomeIf(ctx context.Context, runID string, status store.RunStatus, msg string, code store.FailureCode, takes func(*store.Run) bool) (bool, error) {
	cas := store.AsRunOutcomeCASStore(e.store)
	if cas == nil {
		return false, fmt.Errorf("runtime: record %s on run %s: the store that granted its execution has no outcome compare-and-set", status, runID)
	}
	text := e.recordedFailureText(msg)
	for range ownedOutcomeAttempts {
		cur, err := e.readOwnRun(ctx, runID)
		if err != nil {
			return false, err
		}
		if cur.ExecutionEpoch == "" || !takes(cur) {
			return false, nil
		}
		expected := store.RunOutcomeExpectation{Version: cur.CASVersion, Epoch: cur.ExecutionEpoch}
		changed, writtenEpoch, err := cas.UpdateRunOutcomeIf(ctx, runID, expected, status, text, store.RunOutcomeMeta{Code: code}, []store.RunStatus{cur.Status})
		if err != nil {
			return false, err
		}
		if changed {
			e.noteOwnOutcome(ctx, runID, writtenEpoch)
			return true, nil
		}
	}
	return false, fmt.Errorf("runtime: record %s on run %s: %w: its version kept moving at the engine's epoch", status, runID, store.ErrRunConflict)
}

// readOwnRun reads this engine's run for a fenced write's read-back, under
// ctx as it is: a bound load when the execution carries the run's data
// binding (an admitted, checked origin), a bare one otherwise. It never binds
// on its own: an execution an unchecked request started makes no bound access
// (ADR-181 D8), and the compare-and-set the read feeds fences the write on
// the version and epoch it read. It reads through whatever store the engine
// was handed, so it needs no header observation.
func (e *Engine) readOwnRun(ctx context.Context, runID string) (*store.Run, error) {
	_, cur, err := store.LoadRunWithValueFormat(ctx, e.store, runID)
	return cur, err
}

// noteOwnOutcome records the epoch the atomic outcome write returned. A
// concurrent metadata save cannot hide that write's own epoch.
func (e *Engine) noteOwnOutcome(ctx context.Context, runID, epoch string) {
	x := correctionExecutionFromContext(ctx)
	if x == nil || x.authority.RunID != runID {
		return
	}
	x.noteOwnEpoch(epoch)
}

// noteOwnPause records, for an engine that holds the run's execution grant,
// the epoch the trunk's pause cp left the run at: the run paused for that
// interaction, at that instant.
func (e *Engine) noteOwnPause(ctx context.Context, runID string, cp *store.Checkpoint) {
	x := correctionExecutionFromContext(ctx)
	if x == nil || x.authority.RunID != runID || cp == nil {
		return
	}
	x.notePaused()
	cur, err := e.readOwnRun(ctx, runID)
	if err != nil {
		if e.logger != nil {
			e.logger.Warn("runtime: run %s: could not read back the pause this execution recorded (%v) — a later write of this execution reads it as another writer's", runID, err)
		}
		return
	}
	if cur.Status == store.RunStatusPausedWaitingHuman && cur.Checkpoint != nil && cur.Checkpoint.InteractionID == cp.InteractionID &&
		cur.Checkpoint.PausedAt != nil && cp.PausedAt != nil && cur.Checkpoint.PausedAt.Equal(*cp.PausedAt) {
		x.noteOwnEpoch(cur.ExecutionEpoch)
	}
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
	cur, err := e.readOwnRun(ctx, runID)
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
	if err := e.store.SaveCheckpoint(owned, runID, stillOwed(ctx, runID, cp)); err != nil {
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

// stopOutcomeOf is the error a stop, a park or a fenced write that declined
// hands back for the document cur, which another writer recorded first: the
// outcome cur records (setupErrFrom), and for an engine that holds the run's
// execution grant while cur sits at another epoch than the grant's:
//   - for this execution's own document (ownsDocument) — a pause, a park or
//     an end its own writes recorded — that record's class: the pause for a
//     run paused for a human, which the runner acks, the operator's pause
//     for one paused by its operator;
//   - the ownership loss (errCorrectionOwnershipLost), the class the runner
//     acks as an attempt with no outcome of its own, for a run another
//     execution holds — `running`, or paused, for a human or by its
//     operator — or ended: `finished`, which only an engine writes, or
//     `failed`, which an engine, the local orphan reaper (an unowned run)
//     and the runner's engine-floor refusal (a delivery refused before its
//     engine) write. Only the engine writes paused_operator on a live run
//     (pauseOperatorWithCheckpoint and the budget preflight, each ending
//     its execution; rewind parks a stopped one).
//
// A publisher cancel or drain on this grant keeps setupErrFrom's reading of
// its record: ErrRunCancelled for the cancel and ErrRunInterrupted for the
// drain. A successor's park carries another grant identity and reports
// ownership loss. cause rides as text only on the pause and ownership loss.
func stopOutcomeOf(ctx context.Context, cur *store.Run, cause error) error {
	if epoch, granted := grantEpoch(ctx, cur.ID); granted && cur.ExecutionEpoch != epoch {
		if ownsDocument(ctx, cur) {
			switch cur.Status {
			case store.RunStatusPausedWaitingHuman:
				return fmt.Errorf("%w: %v", ErrRunPaused, cause)
			case store.RunStatusPausedOperator:
				return fmt.Errorf("%w: %v", ErrRunPausedOperator, cause)
			}
			return setupErrFrom(cur.Status, cur.FailureCode, cause)
		}
		if cur.ExecutionGrantEpoch != "" && cur.ExecutionGrantEpoch != epoch {
			return fmt.Errorf("%w: run %s belongs to a newer execution (%v)", errCorrectionOwnershipLost, cur.ID, cause)
		}
		switch {
		case cur.Status == store.RunStatusRunning || cur.Status.IsPaused():
			return fmt.Errorf("%w: run %s is held by a newer execution (%v)", errCorrectionOwnershipLost, cur.ID, cause)
		case cur.Status.IsFinalSuccess() || cur.Status.IsFinalFailure():
			return fmt.Errorf("%w: run %s was ended %s by another writer (%v)", errCorrectionOwnershipLost, cur.ID, cur.Status, cause)
		}
	}
	return setupErrFrom(cur.Status, cur.FailureCode, cause)
}

// resumablePark tells the caller of WithOnResumablePark that the engine just
// wrote failed_resumable on its own run, with the code it wrote and the error
// it returns for that park.
func (e *Engine) resumablePark(ctx context.Context, code store.FailureCode, returned error) {
	if e.onResumablePark != nil {
		e.onResumablePark(ctx, code, returned)
	}
}
