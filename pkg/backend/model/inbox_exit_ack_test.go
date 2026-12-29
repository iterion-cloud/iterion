package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// failingAckInbox drains one text, then refuses every acknowledgement and
// counts the attempts.
type failingAckInbox struct {
	window   time.Duration
	drained  bool
	attempts int
}

func (h *failingAckInbox) FinalDrainWindow() (time.Duration, error) { return h.window, nil }

func (h *failingAckInbox) Consume(context.Context) error {
	if !h.drained {
		return nil
	}
	h.attempts++
	return errors.New("acknowledgement store unavailable")
}

func (h *failingAckInbox) Drain(context.Context) ([]string, error) {
	if h.drained {
		return nil, nil
	}
	h.drained = true
	return []string{"EXIT-ACK-MESSAGE"}, nil
}

// TestInboxExitAcknowledgementIsOneAttempt holds the pause exit to a single
// acknowledgement attempt: a failing store neither holds the pause for the
// end-of-turn retry window nor replaces its cause.
func TestInboxExitAcknowledgementIsOneAttempt(t *testing.T) {
	t.Parallel()
	hook := &failingAckInbox{window: 450 * time.Millisecond}
	client := newMockClient(
		toolUseEvents("tu_1", "probe", `{}`, 10, 5),
		toolUseEvents("tu_2", "ask", `{}`, 10, 5),
	)
	var failures int
	_, err := GenerateTextDirect(t.Context(), client, GenerationOptions{
		Model:    "claude-sonnet-4-6",
		MaxSteps: 3,
		Tools: []GenerationTool{
			{Name: "probe", InputSchema: json.RawMessage(`{"type":"object"}`), Execute: func(context.Context, json.RawMessage) (string, error) { return "ok", nil }},
			{Name: "ask", InputSchema: json.RawMessage(`{"type":"object"}`), Execute: func(context.Context, json.RawMessage) (string, error) {
				return "", &delegate.ErrAskUser{Question: "Continue?"}
			}},
		},
		Inbox:          hook,
		OnInboxFailure: func(error) { failures++ },
		Messages:       []api.Message{{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "go"}}}},
	})
	var ask *delegate.ErrAskUser
	if !errors.As(err, &ask) || ask.PendingToolUseID != "tu_2" {
		t.Fatalf("pause cause = %v, want ErrAskUser for tu_2", err)
	}
	if hook.attempts != 1 || failures != 1 {
		t.Fatalf("exit acknowledgement attempts = %d, reported failures = %d; want one of each", hook.attempts, failures)
	}
}

// TestInboxAcknowledgedOnCancelledExit holds a cancelled node to what its
// completed call carried: cancellation after the carrying response still
// marks the row consumed, once.
func TestInboxAcknowledgedOnCancelledExit(t *testing.T) {
	t.Parallel()
	const runID, msgText = "cancelled-exit", "CANCELLED-EXIT-CARRIED-MESSAGE"
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AppendQueuedMessage(t.Context(), runID, store.QueuedUserMessage{ID: "m1", Text: msgText, NodeID: "ask", QueuedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := newMockClient(
		toolUseEvents("tu_1", "probe", `{}`, 10, 5),
		toolUseEvents("tu_2", "probe", `{}`, 10, 5),
	)
	hook := &storeInboxHook{store: s, runID: runID, activeNode: "ask", versioner: asInboxVersioner(s), drainWindow: 300 * time.Millisecond}
	var inboxErrors []error
	_, err = GenerateTextDirect(ctx, client, GenerationOptions{
		Model:    "claude-sonnet-4-6",
		MaxSteps: 3,
		Tools: []GenerationTool{{Name: "probe", InputSchema: json.RawMessage(`{"type":"object"}`),
			Execute: func(context.Context, json.RawMessage) (string, error) { return "ok", nil }}},
		Inbox:          hook,
		OnInboxFailure: func(err error) { inboxErrors = append(inboxErrors, err) },
		OnStepFinish: func(step StepResult) {
			if step.Number == 2 {
				cancel() // the carrying response is already aggregated
			}
		},
		Messages: []api.Message{{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "go"}}}},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("generation error = %v, want cancellation", err)
	}
	requests := client.getCalls()
	if len(requests) != 2 || !strings.Contains(lastUserMessageText(requests[1].Messages), msgText) {
		t.Fatalf("the completed second call must carry the message: calls=%d", len(requests))
	}
	if len(inboxErrors) != 0 {
		t.Fatalf("inbox failures = %v, want none", inboxErrors)
	}
	rows, err := s.ListQueuedMessages(t.Context(), runID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %d, err = %v", len(rows), err)
	}
	if rows[0].Status != store.QueuedMessageStatusConsumed {
		t.Fatalf("row status = %s, want consumed after the completed carrying call", rows[0].Status)
	}
	events, err := s.LoadEvents(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	consumed := 0
	for _, event := range events {
		if event.Type == store.EventUserMessageConsumed {
			consumed++
		}
	}
	if consumed != 1 {
		t.Fatalf("user_message_consumed events = %d, want 1", consumed)
	}
}

// stopDuringFlushInbox refuses the acknowledgement at the end-of-turn drain
// and at the first try of the exit flush, which it answers with stop. It
// accepts the next one whose context is live.
type stopDuringFlushInbox struct {
	failingAckInbox
	stop    func()
	settled bool
}

func (h *stopDuringFlushInbox) Consume(ctx context.Context) error {
	if err := h.failingAckInbox.Consume(ctx); err == nil || h.attempts < 2 {
		return err
	} else if h.attempts == 2 {
		h.stop()
		return err
	}
	h.settled = ctx.Err() == nil
	return ctx.Err()
}

// TestInboxExitFlushSettlesWhenTheNodeStops stops the node while the exit
// flush retries a refused acknowledgement, inside the attempt or in the wait
// before the next one: the completed call's message is settled all the same.
func TestInboxExitFlushSettlesWhenTheNodeStops(t *testing.T) {
	t.Parallel()
	for name, after := range map[string]time.Duration{"during the attempt": 0, "between attempts": 20 * time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				hook := &stopDuringFlushInbox{failingAckInbox: failingAckInbox{window: 10 * time.Second}, stop: cancel}
				if after > 0 {
					hook.stop = func() { time.AfterFunc(after, cancel) }
				}
				client := newMockClient(toolUseEvents("tu_1", "probe", `{}`, 10, 5), textEvents("done", 10, 5))
				_, _ = GenerateTextDirect(ctx, client, GenerationOptions{
					Model:    "claude-sonnet-4-6",
					MaxSteps: 3,
					Tools: []GenerationTool{{Name: "probe", InputSchema: json.RawMessage(`{"type":"object"}`),
						Execute: func(context.Context, json.RawMessage) (string, error) { return "ok", nil }}},
					Inbox:    hook,
					Messages: []api.Message{{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "go"}}}},
				})
				if len(client.getCalls()) != 2 || !hook.settled || hook.attempts != 3 {
					t.Fatalf("calls=%d attempts=%d settled=%v; want the third attempt to settle", len(client.getCalls()), hook.attempts, hook.settled)
				}
			})
		})
	}
}

// contextInbox fails a write whose context ended, as a remote store does.
type contextInbox struct{ *store.FilesystemRunStore }

func (s contextInbox) UpdateQueuedMessageStatus(ctx context.Context, runID, id string, status store.QueuedMessageStatus, expected ...store.QueuedMessageStatus) error {
	if err := ctx.Err(); err != nil {
		return errors.Join(store.ErrQueuedWriteNotApplied, err)
	}
	return s.FilesystemRunStore.UpdateQueuedMessageStatus(ctx, runID, id, status, expected...)
}

// TestInboxSettledWhenAToolIsCancelled ends the node inside a tool, which
// reports the cancellation as its ordinary failure. The message the last
// completed call carried is consumed, and one queued meanwhile stays queued:
// no later call would carry it.
func TestInboxSettledWhenAToolIsCancelled(t *testing.T) {
	t.Parallel()
	for _, remote := range []bool{true, false} {
		t.Run(fmt.Sprintf("remote=%v", remote), func(t *testing.T) {
			t.Parallel()
			const runID = "cancelled-tool"
			fs, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			enqueue := func(id string) {
				if err := fs.AppendQueuedMessage(context.WithoutCancel(t.Context()), runID, store.QueuedUserMessage{ID: id, Text: id, QueuedAt: time.Now().UTC()}); err != nil {
					t.Error(err)
				}
			}
			enqueue("carried")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			client := newMockClient(
				toolUseEvents("tu_1", "probe", `{}`, 10, 5),
				toolUseEvents("tu_2", "probe", `{}`, 10, 5),
			)
			hook := &storeInboxHook{store: fs, runID: runID, versioner: asInboxVersioner(fs), drainWindow: 300 * time.Millisecond}
			if remote {
				hook.store = contextInbox{fs}
			}
			var inboxErrors []error
			_, err = GenerateTextDirect(ctx, client, GenerationOptions{
				Model:    "claude-sonnet-4-6",
				MaxSteps: 4,
				Tools: []GenerationTool{{Name: "probe", InputSchema: json.RawMessage(`{"type":"object"}`),
					Execute: func(ctx context.Context, _ json.RawMessage) (string, error) {
						if calls++; calls == 1 {
							return "ok", nil
						}
						enqueue("late")
						cancel()
						return "", ctx.Err()
					}}},
				Inbox:          hook,
				OnInboxFailure: func(err error) { inboxErrors = append(inboxErrors, err) },
				Messages:       []api.Message{{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "go"}}}},
			})
			if !errors.Is(err, context.Canceled) || calls != 2 || len(inboxErrors) != 0 {
				t.Fatalf("cancelled tool: calls=%d inbox=%v err=%v", calls, inboxErrors, err)
			}
			rows, err := fs.ListQueuedMessages(t.Context(), runID)
			if err != nil || len(rows) != 2 || rows[0].Status != store.QueuedMessageStatusConsumed || rows[1].Status != store.QueuedMessageStatusQueued {
				t.Fatalf("want the carried row consumed and the late one queued: %+v %v", rows, err)
			}
		})
	}
}

// deadAcks refuses every acknowledgement and counts the attempts made on a
// live context.
type deadAcks struct {
	*store.FilesystemRunStore
	live int
}

func (s *deadAcks) UpdateQueuedMessageStatus(ctx context.Context, runID, id string, status store.QueuedMessageStatus, expected ...store.QueuedMessageStatus) error {
	if status != store.QueuedMessageStatusConsumed {
		return s.FilesystemRunStore.UpdateQueuedMessageStatus(ctx, runID, id, status, expected...)
	}
	if ctx.Err() == nil {
		s.live++
	}
	return fmt.Errorf("%w: acknowledgements are down", store.ErrQueuedWriteNotApplied)
}

// TestInboxCancelledToolSettlesInOneAttempt holds a node that ends inside a
// tool to one detached acknowledgement: two would hold its stop twice.
func TestInboxCancelledToolSettlesInOneAttempt(t *testing.T) {
	t.Parallel()
	const runID = "cancelled-tool-down"
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.AppendQueuedMessage(t.Context(), runID, store.QueuedUserMessage{ID: "carried", Text: "carried", QueuedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	down := &deadAcks{FilesystemRunStore: fs}
	calls, before, failures := 0, 0, 0
	_, err = GenerateTextDirect(ctx, newMockClient(
		toolUseEvents("tu_1", "probe", `{}`, 10, 5),
		toolUseEvents("tu_2", "probe", `{}`, 10, 5),
	), GenerationOptions{
		Model:    "claude-sonnet-4-6",
		MaxSteps: 4,
		Tools: []GenerationTool{{Name: "probe", InputSchema: json.RawMessage(`{"type":"object"}`),
			Execute: func(ctx context.Context, _ json.RawMessage) (string, error) {
				if calls++; calls == 1 {
					return "ok", nil
				}
				before = down.live
				cancel()
				return "", ctx.Err()
			}}},
		Inbox:          &storeInboxHook{store: down, runID: runID, versioner: asInboxVersioner(fs)},
		OnInboxFailure: func(error) { failures++ },
		Messages:       []api.Message{{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "go"}}}},
	})
	if !errors.Is(err, context.Canceled) || calls != 2 || down.live-before != 1 || failures != 1 {
		t.Fatalf("calls=%d detached attempts=%d reported=%d err=%v; want one attempt, reported once", calls, down.live-before, failures, err)
	}
}

// TestInboxSettledWhenALaterCallFails fails the model call after a refused
// acknowledgement. What the completed call carried is settled on the way out;
// what only the failed call carried stays delivered.
func TestInboxSettledWhenALaterCallFails(t *testing.T) {
	t.Parallel()
	const runID = "failed-call"
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	enqueue := func(id string) {
		if err := fs.AppendQueuedMessage(t.Context(), runID, store.QueuedUserMessage{ID: id, Text: id, QueuedAt: time.Now().UTC()}); err != nil {
			t.Error(err)
		}
	}
	enqueue("carried")
	fault := &consumeFault{RunStore: fs}
	fault.fail.Store(true)
	hook := &storeInboxHook{store: fault, runID: runID, versioner: asInboxVersioner(fs)}
	tools, failures := 0, 0
	client := newMockClient(
		toolUseEvents("tu_1", "probe", `{}`, 10, 5),
		toolUseEvents("tu_2", "probe", `{}`, 10, 5),
	)
	_, err = GenerateTextDirect(t.Context(), client, GenerationOptions{
		Model:    "claude-sonnet-4-6",
		MaxSteps: 4,
		Tools: []GenerationTool{{Name: "probe", InputSchema: json.RawMessage(`{"type":"object"}`),
			Execute: func(context.Context, json.RawMessage) (string, error) {
				if tools++; tools == 2 {
					enqueue("unread")
				}
				return "ok", nil
			}}},
		Inbox:          hook,
		OnInboxFailure: func(error) { failures++ },
		Messages:       []api.Message{{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "go"}}}},
	})
	calls := client.getCalls()
	if err == nil || failures != 1 || len(calls) != 3 || !strings.Contains(lastUserMessageText(calls[2].Messages), "unread") {
		t.Fatalf("calls=%d inbox failures=%d err=%v; want the third call to carry the late message and fail", len(calls), failures, err)
	}
	rows, err := fs.ListQueuedMessages(t.Context(), runID)
	if err != nil || len(rows) != 2 || rows[0].Status != store.QueuedMessageStatusConsumed || rows[1].Status != store.QueuedMessageStatusDelivered {
		t.Fatalf("want the carried row consumed and the unread one delivered: %+v %v", rows, err)
	}
	if !slices.Equal(hook.lastDelivered, []string{"unread"}) {
		t.Fatalf("still owed %v; want the unread message", hook.lastDelivered)
	}
}
