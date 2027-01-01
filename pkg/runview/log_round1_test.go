package runview

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/runview/runstream"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A retained epoch belongs to the generation BEFORE the one starting now: the
// failure of the new producer must not be swallowed by it, and a subscriber
// must see that failure rather than the predecessor's retained end.
func TestRetainedEpochDoesNotSwallowANewerProducerFailure(t *testing.T) {
	svc, native := newLogLaneService(t)
	ctx := t.Context()
	seedLogLaneRun(t, native, "r", store.RunStatusRunning)
	bound := boundOriginCtx(t, svc, "r")

	first, _ := svc.prepareRunLog(ctx, "r")
	svc.dropRunLog("r", first) // the epoch is closed, retained, and served next

	marker := fmt.Errorf("the producer of the new generation failed")
	svc.recordLogProducerFailure("r", marker)

	if got := svc.localLogProducerFailure("r"); got == nil {
		t.Fatal("the failure of the new generation was swallowed by the retained epoch")
	}
	sub, _, err := svc.observedLogLane(bound, "r", false)
	if err == nil && sub != nil {
		sub.Cancel()
		t.Fatal("the subscriber adopted the retained end of the predecessor instead of the failure")
	}
	if err != nil && !errors.Is(err, marker) {
		t.Fatalf("the adoption refused with %v, want the producer's failure", err)
	}
}

// A Service stop is a typed end for the consumer, never a clean completion the
// client cannot tell from a finished run.
func TestReArmPublishesTheStopCause(t *testing.T) {
	svc, native := newLogLaneService(t)
	seedLogLaneRun(t, native, "r", store.RunStatusRunning)
	tightenLogLaneWait(t, 20*time.Millisecond)

	pipe := runstream.NewLogPipe()
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(runstream.ErrSourceClosed)
	m := &liveLogMerge{l: svc.liveEvents, ctx: ctx, runID: "r", out: pipe, entry: &liveLogEntry{}}
	if !m.rearm() {
		t.Fatal("rearm kept the merge alive on a cancelled context")
	}
	go pipe.Finish(nil)
	var got []error
	for err := range pipe.Errors() {
		got = append(got, err)
	}
	for _, err := range got {
		if errors.Is(err, runstream.ErrSourceClosed) {
			return
		}
	}
	t.Fatalf("the merge ended without a cause: errors = %v, want ErrSourceClosed", got)
}

func useSingleLogSettle(t *testing.T) {
	t.Helper()
	prevSettle, prevEvery := logTerminalSettle, logTerminalSettleEvery
	logTerminalSettle, logTerminalSettleEvery = time.Millisecond, time.Millisecond
	t.Cleanup(func() { logTerminalSettle, logTerminalSettleEvery = prevSettle, prevEvery })
	tightenBoundLogPoll(t, time.Hour) // Only the immediate status poll arms the settle.
}

// E3 is a promise about a run nobody produces here, not a verdict frozen when
// its window opened: a run resumed inside the window keeps its stream.
func TestSettleReReadsTheRunBeforeEnding(t *testing.T) {
	useSingleLogSettle(t)
	tightenLogLaneWait(t, 20*time.Millisecond)

	svc, native := newLogLaneService(t)
	ctx := t.Context()
	seedLogLaneRun(t, native, "r", store.RunStatusFinished)
	const before = "before\n"
	writeNativeRunLog(t, native, "r", before)

	// Resume just before the merge re-reads the status, even if the subscriber
	// takes longer than the entire settle window to see the first bytes.
	resumed := make(chan error, 1)
	svc.liveEvents.beforeLogSettleEnd = func() {
		resumed <- native.UpdateRunStatus(ctx, "r", store.RunStatusRunning, "")
	}
	sink := newLogSink(subscribeBoundLogs(t, svc, "r"))
	sink.awaitText(t, before, 2*time.Second)
	select {
	case err := <-resumed:
		if err != nil {
			t.Fatalf("resume: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("settle never reached its final decision")
	}
	assertResumedLogOpen(t, svc, native, sink, before)
}

func assertResumedLogOpen(t *testing.T, svc *Service, native *store.FilesystemRunStore, sink *logSink, before string) {
	t.Helper()
	ctx := t.Context()
	// The merge must finish deciding before it can ship these new bytes.
	if err := native.AppendRunLog(ctx, "r", int64(len(before)), []byte("after\n")); err != nil {
		t.Fatal(err)
	}
	sink.awaitText(t, before+"after\n", 2*time.Second)

	// A final drain could also deliver the new bytes. Only the explicit
	// service stop should end the stream.
	stopCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := svc.liveEvents.stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	text, errs := sink.awaitEnd(t, 2*time.Second)
	by, applies := svc.liveEvents.logEndBy("r")
	if by != logEndByStop || applies != 0 || text != before+"after\n" || !hasError(errs, runstream.ErrSourceClosed) {
		t.Fatalf("end = %q (%d applications), text = %q, errors = %v, want only the service stop and all bytes", by, applies, text, errs)
	}
}

// A retained PAUSE is not the truth of a run the status re-reads as terminal:
// the settle must conclude instead of parking on an epoch whose producer ended
// on another replica (round 2, F1).
func TestSettleEndsPastAStaleRetainedPause(t *testing.T) {
	prevSettle, prevEvery := logTerminalSettle, logTerminalSettleEvery
	logTerminalSettle, logTerminalSettleEvery = 120*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { logTerminalSettle, logTerminalSettleEvery = prevSettle, prevEvery })
	tightenBoundLogPoll(t, 20*time.Millisecond)
	tightenLogLaneWait(t, 20*time.Millisecond)

	svc, native := newLogLaneService(t)
	ctx := t.Context()
	seedLogLaneRun(t, native, "r", store.RunStatusRunning)
	// A producer of THIS process paused, leaving its epoch retained.
	buf, _ := NewRunLogBuffer("")
	lane := svc.registerRunLogOrigin(ctx, "r", buf, logDurable)
	if lane == nil {
		t.Fatal("no lane was registered")
	}
	lane.Close(logEndPaused)
	// Elsewhere the run was resumed and finished: the status is terminal.
	if err := native.UpdateRunStatus(ctx, "r", store.RunStatusFinished, ""); err != nil {
		t.Fatalf("UpdateRunStatus: %v", err)
	}

	sub := subscribeBoundLogs(t, svc, "r")
	sink := newLogSink(sub)
	if _, errs := sink.awaitEnd(t, 3*time.Second); len(errs) != 0 {
		t.Fatalf("the settle published errors: %v", errs)
	}
}

// An end already applied is final: a failure recorded while the stream drains
// afterwards adds neither a second end nor an error on a finished run
// (round 2, F2).
func TestReArmAddsNothingAfterAnAppliedEnd(t *testing.T) {
	svc, native := newLogLaneService(t)
	seedLogLaneRun(t, native, "r", store.RunStatusRunning)
	pipe := runstream.NewLogPipe()
	m := &liveLogMerge{l: svc.liveEvents, ctx: t.Context(), runID: "r", out: pipe, entry: &liveLogEntry{}, endAt: time.Now()}
	svc.recordLogProducerFailure("r", fmt.Errorf("a later producer failed: %w", store.ErrRunDataCapability))
	if m.rearm() {
		t.Fatal("rearm acted after the stream's end was applied")
	}
	go pipe.Finish(nil)
	for err := range pipe.Errors() {
		t.Fatalf("a finished stream published an error: %v", err)
	}
	if m.applies != 0 {
		t.Fatalf("applies = %d, want none after the end was applied", m.applies)
	}
}

// First-end-wins holds across sources and epochs: once an end is applied, the
// settle's epoch-0 application is a no-op (round 3, F3-1).
func TestApplyEndIsIdempotentOnceAnEndIsApplied(t *testing.T) {
	svc, native := newLogLaneService(t)
	seedLogLaneRun(t, native, "r", store.RunStatusFinished)
	m := &liveLogMerge{
		l: svc.liveEvents, ctx: t.Context(), runID: "r", out: runstream.NewLogPipe(),
		entry: &liveLogEntry{}, finalHint: make(chan struct{}, 1), dataWake: make(chan struct{}, 1),
	}
	if m.applyEnd(7, logEndTerminal, logEndByLane) {
		t.Fatal("a terminal end stopped the merge before its last drain")
	}
	if m.applyEnd(0, logEndTerminal, logEndBySettle) {
		t.Fatal("the settle stopped a stream whose end was already applied")
	}
	if m.applies != 1 || m.entry.endBy != logEndByLane {
		t.Fatalf("applies = %d endBy = %q, want exactly the lane's single application", m.applies, m.entry.endBy)
	}
}
