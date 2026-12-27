package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// stopAtTheGatesVerdictStore ends the resume's context once the resumed
// review gate reads its interaction to record the verdict — the first store
// call after the resume rebuilt its run state from the checkpoint — and,
// as the Mongo driver does, refuses every event and interaction write
// issued on the ended context: the verdict's human_answers_recorded is the
// step that meets the stop, and it returns the store's refusal bare.
type stopAtTheGatesVerdictStore struct {
	store.RunStore
	stop  func()
	fired bool
}

// Unwrap hands the store's other capabilities through.
func (s *stopAtTheGatesVerdictStore) Unwrap() store.RunStore { return s.RunStore }

func (s *stopAtTheGatesVerdictStore) LoadInteraction(ctx context.Context, runID, id string) (*store.Interaction, error) {
	interaction, err := s.RunStore.LoadInteraction(ctx, runID, id)
	if s.fired {
		return interaction, err
	}
	if r, loadErr := s.LoadRun(context.Background(), runID); loadErr == nil && r.Status == store.RunStatusRunning {
		s.fired = true
		s.stop()
	}
	return interaction, err
}

func (s *stopAtTheGatesVerdictStore) AppendEvent(ctx context.Context, id string, ev store.Event) (*store.Event, error) {
	if err := refuseEnded(ctx, "append event"); err != nil {
		return nil, err
	}
	return s.RunStore.AppendEvent(ctx, id, ev)
}

func (s *stopAtTheGatesVerdictStore) WriteInteraction(ctx context.Context, i *store.Interaction) error {
	if err := refuseEnded(ctx, "write interaction"); err != nil {
		return err
	}
	return s.RunStore.WriteInteraction(ctx, i)
}

func reviewGateResumeWorkflow(t *testing.T) *ir.Workflow {
	t.Helper()
	const src = `
schema v:
  decision: string

agent impl:
  model: "test-model"
  output: v

human gate:
  interaction: review
  model: "test-model"
  output: v

workflow wf:
  entry: impl
  impl -> gate
  gate -> done when "decision == 'approved'"
  gate -> impl when "decision == 'changes_requested'" as fix_loop(3)
  gate -> fail
`
	cr := ir.Compile(parsertest.Parse("t.bot", src).File)
	if cr.Workflow == nil {
		t.Fatalf("compile failed: %+v", cr.Diagnostics)
	}
	return cr.Workflow
}

// seedReviewGatePause leaves runID paused at the review gate with a token
// counter of tokens on its checkpoint.
func seedReviewGatePause(t *testing.T, s store.RunStore, runID string, tokens int) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.CreateRun(ctx, runID, "wf", nil); err != nil {
		t.Fatal(err)
	}
	interactionID := runID + "_gate"
	if err := s.WriteInteraction(ctx, &store.Interaction{ID: interactionID, RunID: runID, NodeID: "gate"}); err != nil {
		t.Fatal(err)
	}
	if err := s.PauseRun(ctx, runID, &store.Checkpoint{
		NodeID: "gate", InteractionID: interactionID, Outputs: map[string]map[string]any{},
		BudgetTokensUsed: tokens,
	}); err != nil {
		t.Fatal(err)
	}
}

// A resume whose checkpoint holds a token counter no booking could have
// written latches its refusal when it restores the counter. A drain or the
// deadline that then reaches the resumed review gate before its first
// transition — the verdict's event write meets the ended context — ends the
// run SPEND_REFUSED, failed_resumable with the refusal's remedy, as the node
// loop's context-stop writer ends one: a redelivery or an auto-resume would
// otherwise go on past the refused figure. The record is the status alone:
// the checkpoint the claim persisted stands, so the operator's next resume
// refuses its counter again at its first transition, which writes it back as
// 0, and the resume after that goes on. An operator's cancel stays the
// operator's: the run ends cancelled, as a cancel without a refusal does. Red
// when the resume's stop writer records the drain INTERRUPTED and the
// deadline TIMEOUT over the latched refusal.
func TestAResumeStopOnALatchedRefusalEndsSpendRefused(t *testing.T) {
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			base := tmpStore(t)
			const runID = "run-review-stop-refused"
			seedReviewGatePause(t, base, runID, -5000)
			ctx, stopRun := stop.start(t.Context())
			s := &stopAtTheGatesVerdictStore{RunStore: base, stop: stopRun}
			err := New(reviewGateResumeWorkflow(t), s, newStubExecutor()).Resume(ctx, runID, map[string]any{reviewActionKey: reviewActionRequestChanges})
			if !s.fired {
				t.Fatalf("the stop never reached the gate's verdict (Resume = %v)", err)
			}
			if stop.wantStatus == store.RunStatusCancelled {
				checkStopRecord(t, base, runID, stop, "resume", err)
				return
			}
			checkRefusedStopRecord(t, base, runID, "resume", err)
			r, loadErr := base.LoadRun(t.Context(), runID)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if r.Checkpoint == nil || r.Checkpoint.NodeID != "gate" || r.Checkpoint.BudgetTokensUsed != -5000 {
				t.Fatalf("checkpoint %+v; want the one the claim persisted, at the gate", r.Checkpoint)
			}
			err = New(reviewGateResumeWorkflow(t), base, newStubExecutor()).Resume(t.Context(), runID, nil)
			if r, loadErr = base.LoadRun(t.Context(), runID); loadErr != nil {
				t.Fatal(loadErr)
			}
			if !errors.Is(err, errSpendRefused) || r.FailureCode != store.FailureSpendRefused || r.Checkpoint == nil || r.Checkpoint.BudgetTokensUsed != 0 {
				t.Fatalf("the operator's next resume = %v, run %s (%s), checkpoint %+v; want the counter refused at its first transition and written back as 0", err, r.Status, r.FailureCode, r.Checkpoint)
			}
			err = New(reviewGateResumeWorkflow(t), base, newStubExecutor()).Resume(t.Context(), runID, nil)
			if r, loadErr = base.LoadRun(t.Context(), runID); loadErr != nil {
				t.Fatal(loadErr)
			}
			if errors.Is(err, errSpendRefused) || r.FailureCode == store.FailureSpendRefused {
				t.Fatalf("the resume after the counter was written back = %v, run %s (%s); want it to go on", err, r.Status, r.FailureCode)
			}
		})
	}
}

// The same stops without a latched refusal are recorded as they always were:
// cancelled, failed_resumable INTERRUPTED, failed_resumable TIMEOUT.
func TestAResumeStopWithoutALatchedRefusalKeepsItsRecord(t *testing.T) {
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			base := tmpStore(t)
			const runID = "run-review-stop"
			seedReviewGatePause(t, base, runID, 10)
			ctx, stopRun := stop.start(t.Context())
			s := &stopAtTheGatesVerdictStore{RunStore: base, stop: stopRun}
			err := New(reviewGateResumeWorkflow(t), s, newStubExecutor()).Resume(ctx, runID, map[string]any{reviewActionKey: reviewActionRequestChanges})
			if !s.fired {
				t.Fatalf("the stop never reached the gate's verdict (Resume = %v)", err)
			}
			checkStopRecord(t, base, runID, stop, "resume", err)
		})
	}
}

// refusalWriteOutageStore ends the resume's context once the resumed review
// gate's node_finished lands, so the stop reaches the node loop's first
// iteration, and fails the two status writes of the node loop's failure door
// — FailRunResumable, then UpdateRunStatusCoded, failRunErr's fallback — as a
// store outage would. The compare-and-set of the resume's stop writer
// (UpdateRunStatusIfCoded) goes through.
type refusalWriteOutageStore struct {
	store.RunStore
	stop func()

	mu sync.Mutex
	// fired reports that the stop was sent.
	fired bool
	// failed holds the code of each status write the outage failed.
	failed []store.FailureCode
}

// Unwrap hands the store's other capabilities through.
func (s *refusalWriteOutageStore) Unwrap() store.RunStore { return s.RunStore }

func (s *refusalWriteOutageStore) AppendEvent(ctx context.Context, id string, ev store.Event) (*store.Event, error) {
	appended, err := s.RunStore.AppendEvent(ctx, id, ev)
	s.mu.Lock()
	fire := err == nil && !s.fired && ev.Type == store.EventNodeFinished && ev.NodeID == "gate"
	if fire {
		s.fired = true
	}
	s.mu.Unlock()
	if fire {
		s.stop()
	}
	return appended, err
}

func (s *refusalWriteOutageStore) FailRunResumable(_ context.Context, _ string, _ *store.Checkpoint, _ string, code store.FailureCode) error {
	return s.outage(code)
}

func (s *refusalWriteOutageStore) UpdateRunStatusCoded(_ context.Context, _ string, _ store.RunStatus, _ string, code store.FailureCode) error {
	return s.outage(code)
}

func (s *refusalWriteOutageStore) outage(code store.FailureCode) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed = append(s.failed, code)
	return errors.New("fixture: store unavailable")
}

// A drain or the deadline reaches the node loop of a resume whose restore
// latched a refused checkpoint counter, and the loop's context-stop writer
// ends the run on the refusal — but the store is out, and the write records
// nothing. The stop that writer returns is settled, its own, yet the run is
// still `running`, and the resume's stop writer records it: failed_resumable
// SPEND_REFUSED with the refusal's remedy, the stop's words and the failed
// write's first, never the INTERRUPTED or TIMEOUT a redelivery or an
// auto-resume would go on from. The checkpoint the claim persisted stands.
// Red when carryRunState leaves the run state of a settled stop behind.
func TestAResumeStopOverAnUnrecordedRefusalEndsSpendRefused(t *testing.T) {
	for _, stop := range runStops[1:] {
		t.Run(stop.name, func(t *testing.T) {
			base := tmpStore(t)
			const runID = "run-review-stop-unrecorded-refusal"
			seedReviewGatePause(t, base, runID, -5000)
			ctx, stopRun := stop.start(t.Context())
			s := &refusalWriteOutageStore{RunStore: base, stop: stopRun}
			err := New(reviewGateResumeWorkflow(t), s, newStubExecutor()).Resume(ctx, runID, map[string]any{reviewActionKey: reviewActionRequestChanges})
			s.mu.Lock()
			fired, failed := s.fired, slices.Clone(s.failed)
			s.mu.Unlock()
			if !fired || !slices.Contains(failed, store.FailureSpendRefused) {
				t.Fatalf("stop sent %t, failed writes %v (Resume = %v); want the node loop's refusal write met by the outage", fired, failed, err)
			}
			checkRefusedStopRecord(t, base, runID, "resume", err)
			r, loadErr := base.LoadRun(t.Context(), runID)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			stopped := map[string]string{"interrupt": resumeInterrupted, "deadline": resumeTimedOut}[stop.name]
			if !strings.HasPrefix(r.Error, stopped) || !strings.Contains(r.Error, "could not persist failure: fixture: store unavailable") {
				t.Fatalf("reason = %q; want the stop's words %q and the failed write's first", r.Error, stopped)
			}
			if r.Checkpoint == nil || r.Checkpoint.NodeID != "gate" || r.Checkpoint.BudgetTokensUsed != -5000 {
				t.Fatalf("checkpoint %+v; want the one the claim persisted, at the gate", r.Checkpoint)
			}
		})
	}
}

// checkRefusedStopRecord asserts what a resume stop that ends on the latched
// refusal of a -5000 token counter leaves: failed_resumable SPEND_REFUSED,
// the reason naming the phase, the stop and the refused counter, the
// refusal's remedy on the record and on the one run_failed the timeline
// carries, and the refusal handed back.
func checkRefusedStopRecord(t *testing.T, s store.RunStore, runID, phase string, err error) {
	t.Helper()
	var rt *RuntimeError
	if !errors.Is(err, errSpendRefused) || !errors.As(err, &rt) || rt.Code != ErrCodeSpendRefused {
		t.Fatalf("Resume = %v; want the latched refusal handed back, SPEND_REFUSED", err)
	}
	r, loadErr := s.LoadRun(t.Context(), runID)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if r.Status != store.RunStatusFailedResumable || r.FailureCode != store.FailureSpendRefused {
		t.Fatalf("run %s (%s) %q; want failed_resumable SPEND_REFUSED", r.Status, r.FailureCode, r.Error)
	}
	if !strings.HasPrefix(r.Error, phase+" ") || !strings.Contains(r.Error, "budget_tokens_used -5000 is negative") || !strings.HasSuffix(r.Error, store.RunErrorHintSeparator+checkpointSpendRefusedHint) {
		t.Fatalf("reason = %q; want the phase %q, the refused counter, and the refusal's remedy", r.Error, phase)
	}
	var stops []*store.Event
	for _, ev := range timelineOf(t, s, runID) {
		if ev.Type == store.EventRunCancelled || ev.Type == store.EventRunFailed {
			stops = append(stops, ev)
		}
	}
	if len(stops) != 1 || stops[0].Type != store.EventRunFailed {
		t.Fatalf("stop events = %v; want one run_failed", stops)
	}
	data := stops[0].Data
	if data["code"] != string(store.FailureSpendRefused) || data["resumable"] != true || data["phase"] != phase || data["hint"] != checkpointSpendRefusedHint {
		t.Fatalf("run_failed = %v; want SPEND_REFUSED, resumable, the phase %q and the refusal's remedy, like the document", data, phase)
	}
}

// resumeStopRow is one stop of the resume's context recordResumeStop meets,
// with the run state a resume arm carried (carryRunState).
type resumeStopRow struct {
	name string
	// start returns the resume's context, already ended.
	start   func() context.Context
	latched bool
	// arm is the arm's error, rs the run state it carries; nil for the
	// verdict's event write met by the ended context.
	arm func(t *testing.T, rs *runState) error
	// undecided makes the arm's error an undecided remote effect.
	undecided bool
	// moved is what another writer recorded first, "" for none.
	moved      store.FailureCode
	wantStatus store.RunStatus
	wantCode   store.FailureCode
	// wantReason starts the reason the stop writer records, "" for no check.
	wantReason string
	// wantEvent is the one stop event the timeline carries, "" for none.
	wantEvent store.EventType
	returned  func(error) bool
}

// latchedRefusalOf is the refusal of a -5000 token counter a checkpoint held,
// as rs's restore latched it at the campaign node.
func latchedRefusalOf(rs *runState) error {
	rs.refuseCheckpointSpend("campaign", fmt.Errorf("%w: budget_tokens_used -5000 is negative", errSpendRefused))
	return rs.spendRefusalStop("campaign")
}

const (
	resumeInterrupted = "resume interrupted before the first node (resumable): "
	resumeTimedOut    = "resume timed out before the first node (resumable): "
)

func endedBy(stop runStop) func() context.Context {
	return func() context.Context {
		ctx, end := stop.start(context.Background())
		end()
		return ctx
	}
}

// endedByTheFanOut is the context of a branch its fan-out cancelled.
func endedByTheFanOut() context.Context {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(errFanOutCancelledBranches)
	return ctx
}

func isTheRefusal(err error) bool {
	var rt *RuntimeError
	return errors.Is(err, errSpendRefused) && errors.As(err, &rt) && rt.Code == ErrCodeSpendRefused
}

// recordResumeStop decides a stop that reached the resume after its claim by
// the context-stop writers' one rule (refusalOutranksStop), reading the
// latch the arm's run state carries through withSpendRefusal: a drain, the
// deadline and a branch cancel the fan-out sent end the run failed_resumable
// SPEND_REFUSED with the refusal's remedy; an operator's cancel stays
// cancelled; an undecided remote effect and a run state that latched nothing
// keep the stop's own record. A write another writer got to first declines,
// and the resume hands back the document's outcome — the refusal itself
// when that writer recorded SPEND_REFUSED, never the bare context failure.
//
// The arm's error may carry the refusal itself — the latched one, or a raw
// one a booking door returned — and the record then starts with the stop's
// words, which already hold the refusal's: the refusal's own words alone
// would hide the stop. A refusal the arm's error carries is the record even
// when the carried run state latched nothing. A stop one of the run state's
// own writers settled while its write failed — nothing recorded — is
// recorded on the refusal too.
func TestTheResumeStopReadsTheLatchTheArmCarried(t *testing.T) {
	interrupt, deadline, cancel := endedBy(runStops[1]), endedBy(runStops[2]), endedBy(runStops[0])
	isCancel := runStops[0].returned
	isInterrupt := runStops[1].returned
	for _, row := range []resumeStopRow{
		{name: "drain", start: interrupt, latched: true, wantStatus: store.RunStatusFailedResumable, wantCode: store.FailureSpendRefused, wantReason: resumeInterrupted + "runtime: emit human_answers_recorded: context canceled; the run stops on ", wantEvent: store.EventRunFailed, returned: isTheRefusal},
		{name: "deadline", start: deadline, latched: true, wantStatus: store.RunStatusFailedResumable, wantCode: store.FailureSpendRefused, wantReason: resumeTimedOut, wantEvent: store.EventRunFailed, returned: isTheRefusal},
		{name: "fan-out branch cancel", start: endedByTheFanOut, latched: true, wantStatus: store.RunStatusFailedResumable, wantCode: store.FailureSpendRefused, wantReason: "resume cancelled before the first node: ", wantEvent: store.EventRunFailed, returned: isTheRefusal},
		{name: "drain on the latched refusal itself", start: interrupt, latched: true, arm: func(_ *testing.T, rs *runState) error {
			return fmt.Errorf("runtime: emit human_answers_recorded: %w", rs.spendRefusalStop("campaign"))
		}, wantStatus: store.RunStatusFailedResumable, wantCode: store.FailureSpendRefused, wantReason: resumeInterrupted + "runtime: emit human_answers_recorded: [SPEND_REFUSED] the checkpoint at node \"campaign\": spend refused", wantEvent: store.EventRunFailed, returned: isTheRefusal},
		{name: "drain on a raw refusal", start: interrupt, latched: true, arm: func(*testing.T, *runState) error {
			return fmt.Errorf("runtime: book the node's spend: %w", fmt.Errorf("%w: budget_tokens_used -5000 is negative", errSpendRefused))
		}, wantStatus: store.RunStatusFailedResumable, wantCode: store.FailureSpendRefused, wantReason: resumeInterrupted + "runtime: book the node's spend: spend refused", wantEvent: store.EventRunFailed, returned: isTheRefusal},
		{name: "drain on a refusal another run state latched", start: interrupt, arm: func(*testing.T, *runState) error {
			return fmt.Errorf("runtime: emit human_answers_recorded: %w", latchedRefusalOf(&runState{}))
		}, wantStatus: store.RunStatusFailedResumable, wantCode: store.FailureSpendRefused, wantReason: resumeInterrupted + "runtime: emit human_answers_recorded: [SPEND_REFUSED] the checkpoint at node \"campaign\": spend refused", wantEvent: store.EventRunFailed, returned: isTheRefusal},
		{name: "drain on a settled refusal write that recorded nothing", start: interrupt, latched: true, arm: func(t *testing.T, rs *runState) error {
			var refusal *RuntimeError
			if !errors.As(rs.spendRefusalStop("campaign"), &refusal) {
				t.Fatal("the run state latched no refusal")
			}
			return &terminationSettledError{cause: unpersisted(refusal, "campaign", refusal.Message, errors.New("fixture: store unavailable")), owner: rs}
		}, wantStatus: store.RunStatusFailedResumable, wantCode: store.FailureSpendRefused, wantReason: resumeInterrupted + "runtime: node \"campaign\" failed (", wantEvent: store.EventRunFailed, returned: isTheRefusal},
		{name: "operator cancel", start: cancel, latched: true, wantStatus: store.RunStatusCancelled, wantCode: store.FailureCancelled, wantEvent: store.EventRunCancelled, returned: isCancel},
		{name: "drain on an undecided effect", start: interrupt, latched: true, undecided: true, wantStatus: store.RunStatusFailedResumable, wantCode: store.FailureInterrupted, wantEvent: store.EventRunFailed, returned: isInterrupt},
		{name: "drain with nothing latched", start: interrupt, wantStatus: store.RunStatusFailedResumable, wantCode: store.FailureInterrupted, wantEvent: store.EventRunFailed, returned: isInterrupt},
		{name: "fan-out branch cancel with nothing latched", start: endedByTheFanOut, wantStatus: store.RunStatusCancelled, wantCode: store.FailureCancelled, wantEvent: store.EventRunCancelled, returned: isCancel},
		{name: "drain after a writer recorded the refusal", start: interrupt, latched: true, moved: store.FailureSpendRefused, wantStatus: store.RunStatusFailedResumable, wantCode: store.FailureSpendRefused, returned: isTheRefusal},
		{name: "operator cancel after a writer recorded the refusal", start: cancel, latched: true, moved: store.FailureSpendRefused, wantStatus: store.RunStatusFailedResumable, wantCode: store.FailureSpendRefused, returned: isTheRefusal},
		{name: "drain after the publisher's cancel", start: interrupt, latched: true, moved: store.FailureCancelled, wantStatus: store.RunStatusCancelled, wantCode: store.FailureCancelled, returned: isCancel},
	} {
		t.Run(row.name, func(t *testing.T) {
			s := tmpStore(t)
			const runID = "run-resume-stop-latch"
			cp := seedRunningResume(t, s, runID)
			switch row.moved {
			case store.FailureSpendRefused:
				if err := s.FailRunResumable(context.Background(), runID, cp, "the run stops on a refused spend", store.FailureSpendRefused); err != nil {
					t.Fatal(err)
				}
			case store.FailureCancelled:
				if err := s.UpdateRunStatusCoded(context.Background(), runID, store.RunStatusCancelled, "cancelled by the operator", store.FailureCancelled); err != nil {
					t.Fatal(err)
				}
			}
			before := len(timelineOf(t, s, runID))
			rs := &runState{runID: runID}
			if row.latched {
				_ = latchedRefusalOf(rs)
			}
			ctx := row.start()
			armErr := fmt.Errorf("runtime: emit human_answers_recorded: %w", ctx.Err())
			if row.arm != nil {
				armErr = row.arm(t, rs)
			}
			if row.undecided {
				armErr = &RuntimeError{Code: ErrCodeAmbiguousEffect, NodeID: "campaign", Message: "the approved call may have run", Cause: armErr}
			}
			e := &Engine{store: s, logger: iterlog.Nop()}
			e.resumeClaimLanded = true
			got := e.recordResumeStop(ctx, runID, carryRunState(rs, "campaign", armErr))
			if !row.returned(got) {
				t.Fatalf("recordResumeStop = %v; want the %s's error", got, row.wantCode)
			}
			r, err := s.LoadRun(context.Background(), runID)
			if err != nil {
				t.Fatal(err)
			}
			if r.Status != row.wantStatus || r.FailureCode != row.wantCode {
				t.Fatalf("run %s (%s) %q; want %s (%s)", r.Status, r.FailureCode, r.Error, row.wantStatus, row.wantCode)
			}
			var stops []*store.Event
			for _, ev := range timelineOf(t, s, runID)[before:] {
				if ev.Type == store.EventRunFailed || ev.Type == store.EventRunCancelled {
					stops = append(stops, ev)
				}
			}
			if row.wantEvent == "" {
				if len(stops) != 0 {
					t.Fatalf("stop events %v; want none: the write declined", stops)
				}
				return
			}
			if len(stops) != 1 || stops[0].Type != row.wantEvent || (row.wantEvent == store.EventRunFailed && stops[0].Data["code"] != string(row.wantCode)) {
				t.Fatalf("stop events %v; want one %s with code %s", stops, row.wantEvent, row.wantCode)
			}
			if !strings.HasPrefix(r.Error, row.wantReason) {
				t.Fatalf("reason = %q; want it to start with %q", r.Error, row.wantReason)
			}
			if row.wantCode == store.FailureSpendRefused {
				if !strings.Contains(r.Error, "interrupted") && !strings.Contains(r.Error, "timed out") && !strings.Contains(r.Error, "cancelled") {
					t.Fatalf("reason = %q; want the stop's own words before the refusal's", r.Error)
				}
				if !strings.Contains(r.Error, "budget_tokens_used -5000 is negative") || !strings.HasSuffix(r.Error, store.RunErrorHintSeparator+checkpointSpendRefusedHint) || stops[0].Data["hint"] != checkpointSpendRefusedHint {
					t.Fatalf("reason = %q, run_failed %v; want the refused counter and the refusal's remedy on both", r.Error, stops[0].Data)
				}
			}
		})
	}
}

// The run state a resume arm carried to the stop writer goes no further than
// it: whenever the stop writer records nothing of its own — a failure under a
// live context, a stop before this attempt's claim, a classified failure
// another writer recorded first, an approval claim a successor took — the
// resume hands back the arm's own error, as it did before any run state
// travelled with it. A drain that meets the claim a successor took records
// nothing, the latched refusal included: the `running` run is the
// successor's, and this engine holds no grant whose epoch would tell.
func TestTheResumeStopHandsBackTheArmsOwnError(t *testing.T) {
	for _, row := range []struct {
		name    string
		start   func() context.Context
		claimed bool
		// cancelled records the publisher's cancel before the stop writer runs.
		cancelled bool
		armErr    error
	}{
		{name: "live context", start: context.Background, claimed: true, armErr: errors.New("runtime: emit human_answers_recorded: event log blip")},
		{name: "stop before the claim", start: endedBy(runStops[1]), armErr: fmt.Errorf("runtime: claim run for resume: %w", context.Canceled)},
		{name: "classified failure recorded first", start: endedBy(runStops[1]), claimed: true, cancelled: true, armErr: &RuntimeError{Code: ErrCodeAmbiguousEffect, NodeID: "campaign", Message: "the approved call may have run"}},
		{name: "approval claim a successor took", start: endedBy(runStops[1]), claimed: true, armErr: fmt.Errorf("%w: approval failure lost its resume claim", ErrResumeSuperseded)},
	} {
		t.Run(row.name, func(t *testing.T) {
			s := tmpStore(t)
			const runID = "run-resume-arm-error"
			seedRunningResume(t, s, runID)
			want := store.RunStatusRunning
			if row.cancelled {
				if err := s.UpdateRunStatusCoded(context.Background(), runID, store.RunStatusCancelled, "cancelled by the operator", store.FailureCancelled); err != nil {
					t.Fatal(err)
				}
				want = store.RunStatusCancelled
			}
			before := len(timelineOf(t, s, runID))
			rs := &runState{runID: runID}
			rs.refuseCheckpointSpend("campaign", fmt.Errorf("%w: budget_tokens_used -5000 is negative", errSpendRefused))
			e := &Engine{store: s, logger: iterlog.Nop()}
			e.resumeClaimLanded = row.claimed
			if got := e.recordResumeStop(row.start(), runID, carryRunState(rs, "campaign", row.armErr)); got != row.armErr {
				t.Fatalf("recordResumeStop = %#v; want the arm's own error %#v, the run state it carried left behind", got, row.armErr)
			}
			r, err := s.LoadRun(context.Background(), runID)
			if err != nil {
				t.Fatal(err)
			}
			if r.Status != want {
				t.Fatalf("run %s (%s) %q; want %s: the stop writer recorded nothing of its own", r.Status, r.FailureCode, r.Error, want)
			}
			for _, ev := range timelineOf(t, s, runID)[before:] {
				if ev.Type == store.EventRunFailed || ev.Type == store.EventRunCancelled {
					t.Fatalf("timeline carries %s %v; want no stop event", ev.Type, ev.Data)
				}
			}
		})
	}
}
