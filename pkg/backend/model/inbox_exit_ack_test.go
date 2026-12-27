package model

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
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
