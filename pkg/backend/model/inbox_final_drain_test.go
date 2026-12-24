package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// drainStep is one scripted Drain result.
type drainStep struct {
	texts []string
	err   error
}

// scriptedInbox hands out its steps in order, then reports an empty inbox.
type scriptedInbox struct {
	mu     sync.Mutex
	steps  []drainStep
	drains int
	window time.Duration
}

func (s *scriptedInbox) FinalDrainWindow() (time.Duration, error) { return s.window, nil }

func (s *scriptedInbox) Consume(context.Context) error { return nil }
func (s *scriptedInbox) Drain(context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drains++
	if len(s.steps) == 0 {
		return nil, nil
	}
	step := s.steps[0]
	s.steps = s.steps[1:]
	return step.texts, step.err
}

// storeDown fails every drain with a transport error, as a partitioned
// store client reports it.
type storeDown struct {
	drains atomic.Int32
	window time.Duration
}

func (s *storeDown) FinalDrainWindow() (time.Duration, error) { return s.window, nil }

func (s *storeDown) Consume(context.Context) error { return nil }
func (s *storeDown) Drain(context.Context) ([]string, error) {
	s.drains.Add(1)
	return nil, &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}
}

// The end-of-turn drain never takes an unreadable inbox for an empty one:
// past its window the turn ends undecided, not with the provisional answer.
func TestFinalDrainEndsTheTurnOnAnUnreadableInbox(t *testing.T) {
	t.Parallel()
	opts := acpOptions()
	inbox := &storeDown{window: 300 * time.Millisecond}
	opts.Inbox = inbox
	var observed atomic.Int32
	opts.OnInboxFailure = func(error) { observed.Add(1) }
	var requests atomic.Int32
	client := acptest.Provider(t, func(api.CreateMessageRequest) string {
		requests.Add(1)
		return `{"text":"provisional"}`
	})
	_, err := GenerateTextDirect(t.Context(), client, opts)
	var undrained *InboxUndrainedError
	if !errors.As(err, &undrained) || undrained.Attempts < 2 || int(inbox.drains.Load()) != undrained.Attempts {
		t.Fatalf("want an undrained inbox after several attempts, got %v (drains=%d)", err, inbox.drains.Load())
	}
	if !errtrack.IsAmbiguousEffect(err) || isRetryable(err) || isDelegateRetryable(err) {
		t.Fatal("an undrained turn must be undecided: no in-node retry, no fallback")
	}
	if requests.Load() != 1 || int(observed.Load()) != undrained.Attempts {
		t.Fatalf("requests=%d observed=%d attempts=%d", requests.Load(), observed.Load(), undrained.Attempts)
	}
}

// A drain that fails then reads the inbox delivers the answer before the
// turn closes.
func TestFinalDrainRetriesUntilTheInboxReads(t *testing.T) {
	t.Parallel()
	opts := acpOptions()
	fail := errors.New("store unreachable")
	inbox := &scriptedInbox{window: 30 * time.Second, steps: []drainStep{{err: fail}, {err: fail}, {texts: []string{"late-answer"}}}}
	opts.Inbox = inbox
	var requests atomic.Int32
	client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
		if requests.Add(1) == 1 {
			return `{"text":"provisional"}`
		}
		if !strings.Contains(lastUserMessageText(req.Messages), "late-answer") {
			t.Error("the answer read after the failures did not reach the model")
		}
		return `{"text":"settled"}`
	})
	res, err := GenerateTextDirect(t.Context(), client, opts)
	if err != nil || res.Text != "settled" || requests.Load() != 2 || inbox.drains != 4 {
		t.Fatalf("text=%v requests=%d drains=%d err=%v", res, requests.Load(), inbox.drains, err)
	}
}

// Texts a failing drain delivered are injected at once: their rows are
// already delivered.
func TestFinalDrainInjectsWhatAFailingDrainDelivered(t *testing.T) {
	t.Parallel()
	opts := acpOptions()
	inbox := &scriptedInbox{window: 30 * time.Second, steps: []drainStep{{texts: []string{"first-half"}, err: errors.New("second row unreadable")}}}
	opts.Inbox = inbox
	var requests atomic.Int32
	client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
		if requests.Add(1) == 1 {
			return `{"text":"provisional"}`
		}
		if !strings.Contains(lastUserMessageText(req.Messages), "first-half") {
			t.Error("a delivered text was dropped with its drain's error")
		}
		return `{"text":"settled"}`
	})
	res, err := GenerateTextDirect(t.Context(), client, opts)
	if err != nil || res.Text != "settled" || requests.Load() != 2 {
		t.Fatalf("text=%v requests=%d err=%v", res, requests.Load(), err)
	}
}

// A drain between tool rounds that fails does not end the turn; it is
// reported, and the end-of-turn drain reads what it left queued.
func TestMidTurnDrainFailureLeavesTheRowsForTheFinalDrain(t *testing.T) {
	t.Parallel()
	opts := acpOptions()
	inbox := &scriptedInbox{window: 30 * time.Second, steps: []drainStep{{err: errors.New("store unreachable")}, {texts: []string{"queued-answer"}}}}
	opts.Inbox = inbox
	var observed atomic.Int32
	opts.OnInboxFailure = func(error) { observed.Add(1) }
	opts.Tools = []GenerationTool{{Name: "probe", Description: "test", InputSchema: json.RawMessage(`{"type":"object"}`),
		Execute: func(context.Context, json.RawMessage) (string, error) { return "ok", nil }}}
	var requests atomic.Int32
	client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
		switch requests.Add(1) {
		case 1:
			return `{"calls":[{"name":"probe","arguments":{}}]}`
		case 2:
			return `{"text":"provisional"}`
		}
		if !strings.Contains(lastUserMessageText(req.Messages), "queued-answer") {
			t.Error("the answer left queued by the failed mid-turn drain was lost")
		}
		return `{"text":"settled"}`
	})
	res, err := GenerateTextDirect(t.Context(), client, opts)
	if err != nil || res.Text != "settled" || requests.Load() != 3 || observed.Load() != 1 {
		t.Fatalf("text=%v requests=%d observed=%d err=%v", res, requests.Load(), observed.Load(), err)
	}
}

// The window's override is read strictly: a value that is no duration is
// refused, naming the variable, and the hook's turn ends on that refusal.
func TestFinalDrainWindowOverrideIsValidated(t *testing.T) {
	t.Parallel()
	for v, want := range map[string]time.Duration{"": DefaultInboxFinalDrainWindow, "0": 0, "45s": 45 * time.Second} {
		if got, err := parseInboxFinalDrainWindow(v); err != nil || got != want {
			t.Fatalf("%q: got %v %v, want %v", v, got, err, want)
		}
	}
	for _, v := range []string{"soon", "-1s"} {
		if _, err := parseInboxFinalDrainWindow(v); err == nil || !strings.Contains(err.Error(), InboxFinalDrainWindowEnv) {
			t.Fatalf("%q: want a refusal naming %s, got %v", v, InboxFinalDrainWindowEnv, err)
		}
	}
	opts := acpOptions()
	opts.Inbox = &storeInboxHook{drainWindowErr: errors.New("bad window")}
	client := acptest.Provider(t, func(api.CreateMessageRequest) string { return `{"text":"done"}` })
	if _, err := GenerateTextDirect(t.Context(), client, opts); err == nil || !strings.Contains(err.Error(), "bad window") {
		t.Fatalf("want the window refusal, got %v", err)
	}
}

// versionFault fails the scoped inbox version read.
type versionFault struct{ store.RunStore }

func (versionFault) QueuedInboxVersionContext(context.Context, string) (uint64, error) {
	return 0, errors.New("version read failed")
}

// The store hook reports a version read it could not make instead of an
// empty inbox.
func TestInboxReportsAFailedVersionRead(t *testing.T) {
	t.Parallel()
	s, r, ctx := inboxScopeFixture(t)
	appendScopeMessage(t, s, r, "waiting")
	h := (&StoreInboxBinder{Store: versionFault{s}}).Bind(ctx, r.ID)
	if got, err := h.Drain(t.Context()); err == nil || len(got) != 0 {
		t.Fatalf("got %v err %v, want the version failure", got, err)
	}
	pending, err := s.LoadPendingQueuedMessages(t.Context(), r.ID)
	if err != nil || len(pending) != 1 {
		t.Fatalf("the failed drain changed the inbox: %d %v", len(pending), err)
	}
}

// consumeFault fails the next delivered→consumed write.
type consumeFault struct {
	store.RunStore
	fail atomic.Bool
	// extra fails that many more acknowledgements once fail has fired.
	extra atomic.Int32
}

func (c *consumeFault) UpdateQueuedMessageStatus(ctx context.Context, runID, id string, status store.QueuedMessageStatus, from ...store.QueuedMessageStatus) error {
	if status == store.QueuedMessageStatusConsumed && (c.fail.Swap(false) || c.extra.Add(-1) >= 0) {
		return errors.New("ack write failed")
	}
	return c.RunStore.UpdateQueuedMessageStatus(ctx, runID, id, status, from...)
}

// A failed acknowledgement is reported and retried on the next Consume, even
// across a drain that delivers more.
func TestInboxKeepsAFailedAcknowledgement(t *testing.T) {
	t.Parallel()
	s, r, ctx := inboxScopeFixture(t)
	appendScopeMessage(t, s, r, "first")
	fault := &consumeFault{RunStore: s}
	fault.fail.Store(true)
	h := (&StoreInboxBinder{Store: fault}).Bind(ctx, r.ID)
	if got, err := h.Drain(t.Context()); err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	if err := h.Consume(t.Context()); err == nil {
		t.Fatal("a failed acknowledgement must surface")
	}
	appendScopeMessage(t, s, r, "second")
	if got, err := h.Drain(t.Context()); err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	if err := h.Consume(t.Context()); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ListQueuedMessages(t.Context(), r.ID)
	if err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	for _, row := range rows {
		if row.Status != store.QueuedMessageStatusConsumed {
			t.Fatalf("%s is %s, want consumed", row.ID, row.Status)
		}
	}
}

// storeHangs blocks every drain until its context ends, as a store client
// retrying a partition internally does.
type storeHangs struct{}

func (storeHangs) FinalDrainWindow() (time.Duration, error) { return 200 * time.Millisecond, nil }
func (storeHangs) Consume(context.Context) error            { return nil }
func (storeHangs) Drain(ctx context.Context) ([]string, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// Each attempt runs under the window's deadline: a client that never
// returns on its own cannot hold the turn past the window.
func TestFinalDrainAttemptIsBoundedByTheWindow(t *testing.T) {
	t.Parallel()
	opts := acpOptions()
	opts.Inbox = storeHangs{}
	client := acptest.Provider(t, func(api.CreateMessageRequest) string { return `{"text":"provisional"}` })
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	_, err := GenerateTextDirect(ctx, client, opts)
	var undrained *InboxUndrainedError
	if !errors.As(err, &undrained) || ctx.Err() != nil {
		t.Fatalf("want the window to end a hanging drain, got %v (node ctx: %v)", err, ctx.Err())
	}
}

// storeUnreadable fails every drain with a deterministic read failure.
type storeUnreadable struct{ drains atomic.Int32 }

func (s *storeUnreadable) FinalDrainWindow() (time.Duration, error) { return 30 * time.Second, nil }
func (s *storeUnreadable) Consume(context.Context) error            { return nil }
func (s *storeUnreadable) Drain(context.Context) ([]string, error) {
	s.drains.Add(1)
	return nil, fmt.Errorf("%w: a row exceeds the line bound", store.ErrQueuedMessagesUnreadable)
}

// A read failure that cannot change between attempts ends the turn at once,
// not after a window of identical retries.
func TestFinalDrainFailsFastOnAnUnreadableInbox(t *testing.T) {
	t.Parallel()
	opts := acpOptions()
	inbox := &storeUnreadable{}
	opts.Inbox = inbox
	client := acptest.Provider(t, func(api.CreateMessageRequest) string { return `{"text":"provisional"}` })
	_, err := GenerateTextDirect(t.Context(), client, opts)
	var undrained *InboxUndrainedError
	if !errors.As(err, &undrained) || undrained.Attempts != 1 || inbox.drains.Load() != 1 {
		t.Fatalf("want one attempt on a deterministic read failure, got %v (drains=%d)", err, inbox.drains.Load())
	}
}

// storeStops cancels the node on its first drain and then answers as a
// client on an ended context does.
type storeStops struct{ cancel context.CancelFunc }

func (storeStops) FinalDrainWindow() (time.Duration, error) { return 30 * time.Second, nil }
func (storeStops) Consume(context.Context) error            { return nil }
func (s storeStops) Drain(ctx context.Context) ([]string, error) {
	s.cancel()
	return nil, ctx.Err()
}

// A stop of the node during the drain returns the stop, not an undecided
// turn: the engine records it as the stop it is.
func TestFinalDrainStopIsNotUndecided(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opts := acpOptions()
	opts.Inbox = storeStops{cancel: cancel}
	client := acptest.Provider(t, func(api.CreateMessageRequest) string { return `{"text":"provisional"}` })
	_, err := GenerateTextDirect(ctx, client, opts)
	var undrained *InboxUndrainedError
	if !errors.Is(err, context.Canceled) || errors.As(err, &undrained) || errtrack.IsAmbiguousEffect(err) {
		t.Fatalf("want the cancellation without the undecided marker, got %v", err)
	}
}

// An acknowledgement that fails at the end-of-turn drain, and again at the
// loop's first exit flush attempt, is retried before the node ends: the
// answer the model read ends consumed.
func TestFinalDrainRetriesAFailedAcknowledgement(t *testing.T) {
	t.Parallel()
	s, r, ctx := inboxScopeFixture(t)
	appendScopeMessage(t, s, r, "answer")
	fault := &consumeFault{RunStore: s}
	h := (&StoreInboxBinder{Store: fault}).Bind(ctx, r.ID)
	opts := acpOptions()
	opts.Inbox = h
	var requests atomic.Int32
	client := acptest.Provider(t, func(api.CreateMessageRequest) string {
		if requests.Add(1) == 2 {
			// The reopened turn answers; the next two acknowledgements fail.
			fault.extra.Store(1)
			fault.fail.Store(true)
		}
		return `{"text":"done"}`
	})
	if _, err := GenerateTextDirect(t.Context(), client, opts); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ListQueuedMessages(t.Context(), r.ID)
	if err != nil || len(rows) != 1 || rows[0].Status != store.QueuedMessageStatusConsumed || fault.fail.Load() {
		t.Fatalf("the answer's acknowledgement was not retried before the turn closed: %+v %v (fault pending=%t)", rows, err, fault.fail.Load())
	}
}

// ackFailsAlways reads an empty inbox and never writes an acknowledgement.
type ackFailsAlways struct {
	window, bound time.Duration
	consumes      atomic.Int32
}

func (a *ackFailsAlways) FinalDrainWindow() (time.Duration, error) { return a.window, nil }
func (a *ackFailsAlways) AckRetryBound() time.Duration             { return a.bound }
func (a *ackFailsAlways) Consume(context.Context) error {
	a.consumes.Add(1)
	return errors.New("ack write failed")
}
func (a *ackFailsAlways) Drain(context.Context) ([]string, error) { return nil, nil }

// Under an unbounded window an acknowledgement alone is retried for a
// bounded time, then the turn closes on its result: the inbox read to the
// end, and the node does not wait for its context to end.
func TestFinalDrainBoundsAFailingAcknowledgementUnderAnUnboundedWindow(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	opts := acpOptions()
	inbox := &ackFailsAlways{window: 0, bound: 300 * time.Millisecond}
	opts.Inbox = inbox
	client := acptest.Provider(t, func(api.CreateMessageRequest) string { return `{"text":"done"}` })
	res, err := GenerateTextDirect(ctx, client, opts)
	if err != nil || res.Text != "done" || ctx.Err() != nil || inbox.consumes.Load() < 2 {
		t.Fatalf("text=%v err=%v ctx=%v consumes=%d, want the result after a bounded ack retry", res, err, ctx.Err(), inbox.consumes.Load())
	}
}

// A torn or corrupted log can be an append in progress: it is retried, and
// the answer the next attempt reads is delivered.
func TestFinalDrainRetriesACorruptedRead(t *testing.T) {
	t.Parallel()
	opts := acpOptions()
	corrupted := fmt.Errorf("store: load: %w: user_messages skipped=2 valid=0", store.ErrEventsCorrupted)
	inbox := &scriptedInbox{window: 30 * time.Second, steps: []drainStep{{err: corrupted}, {texts: []string{"late-answer"}}}}
	opts.Inbox = inbox
	var requests atomic.Int32
	client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
		if requests.Add(1) == 1 {
			return `{"text":"provisional"}`
		}
		if !strings.Contains(lastUserMessageText(req.Messages), "late-answer") {
			t.Error("the answer read after the corrupted read did not reach the model")
		}
		return `{"text":"settled"}`
	})
	res, err := GenerateTextDirect(t.Context(), client, opts)
	if err != nil || res.Text != "settled" {
		t.Fatalf("text=%v err=%v, want the corrupted read retried", res, err)
	}
}

// stopsUnreadable cancels the node on its drain and fails it as an
// unreadable inbox: the stop wins over the fail-fast.
type stopsUnreadable struct{ cancel context.CancelFunc }

func (stopsUnreadable) FinalDrainWindow() (time.Duration, error) { return 30 * time.Second, nil }
func (stopsUnreadable) Consume(context.Context) error            { return nil }
func (s stopsUnreadable) Drain(context.Context) ([]string, error) {
	s.cancel()
	return nil, fmt.Errorf("%w: a row exceeds the line bound", store.ErrQueuedMessagesUnreadable)
}

// A stop that lands on an attempt failing as unreadable is recorded as the
// stop: the check after the attempt sees it before the fail-fast does.
func TestFinalDrainStopOnAnUnreadableAttemptIsTheStop(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opts := acpOptions()
	opts.Inbox = stopsUnreadable{cancel: cancel}
	client := acptest.Provider(t, func(api.CreateMessageRequest) string { return `{"text":"provisional"}` })
	_, err := GenerateTextDirect(ctx, client, opts)
	var undrained *InboxUndrainedError
	if !errors.Is(err, context.Canceled) || errors.As(err, &undrained) {
		t.Fatalf("want the stop, got %v", err)
	}
}

// After the last tool round no model call of the loop reads the
// conversation, so the loop leaves the inbox alone there.
func TestLastToolRoundLeavesTheInboxAlone(t *testing.T) {
	t.Parallel()
	opts := acpOptions()
	opts.MaxSteps = 1
	inbox := &scriptedInbox{window: 30 * time.Second, steps: []drainStep{{texts: []string{"late-answer"}}}}
	opts.Inbox = inbox
	opts.Tools = []GenerationTool{{Name: "probe", Description: "test", InputSchema: json.RawMessage(`{"type":"object"}`),
		Execute: func(context.Context, json.RawMessage) (string, error) { return "ok", nil }}}
	client := acptest.Provider(t, func(api.CreateMessageRequest) string {
		return `{"calls":[{"name":"probe","arguments":{}}]}`
	})
	res, err := GenerateTextDirect(t.Context(), client, opts)
	if err != nil {
		t.Fatal(err)
	}
	if inbox.drains != 0 || strings.Contains(lastUserMessageText(res.Messages), "late-answer") {
		t.Fatalf("drains=%d: the last tool round drained the inbox", inbox.drains)
	}
}
