package model

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestInboxNotAcknowledgedBeforeCarryingCallCompletes keeps a delivered row
// pending when the request that contains it fails before a model response.
func TestInboxNotAcknowledgedBeforeCarryingCallCompletes(t *testing.T) {
	t.Parallel()
	const runID, msgText = "failed-carry", "P12-FAILED-CARRY-TEXT"
	ctx := t.Context()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AppendQueuedMessage(ctx, runID, store.QueuedUserMessage{ID: "m1", Text: msgText, NodeID: "ask", QueuedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	client := newMockClient(toolUseEvents("tu_1", "probe", `{}`, 10, 5))
	hook := &storeInboxHook{store: s, runID: runID, activeNode: "ask", versioner: asInboxVersioner(s), drainWindow: DefaultInboxFinalDrainWindow}
	_, err = GenerateTextDirect(ctx, client, GenerationOptions{
		Model:    "claude-sonnet-4-6",
		MaxSteps: 3,
		Tools: []GenerationTool{{Name: "probe", InputSchema: json.RawMessage(`{"type":"object"}`), Execute: func(context.Context, json.RawMessage) (string, error) {
			return "step complete", nil
		}}},
		Inbox:    hook,
		Messages: []api.Message{{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "go"}}}},
	})
	if err == nil || !strings.Contains(err.Error(), "no more scripts") {
		t.Fatalf("second model call must fail before returning a response: %v", err)
	}
	requests := client.getCalls()
	if len(requests) != 2 || !strings.Contains(lastUserMessageText(requests[1].Messages), msgText) {
		t.Fatalf("injected message missing from failed second request: calls=%d", len(requests))
	}
	rows, err := s.ListQueuedMessages(ctx, runID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("row count=%d err=%v", len(rows), err)
	}
	if rows[0].Status != store.QueuedMessageStatusDelivered {
		t.Fatalf("failed carrying call marked row %s, want delivered", rows[0].Status)
	}
	events, err := s.LoadEvents(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type == store.EventUserMessageConsumed {
			t.Fatal("failed carrying call emitted user_message_consumed")
		}
	}
}

func TestInboxModelRelayCarryingLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		size int
		want store.QueuedMessageStatus
	}{{"fits", 100, store.QueuedMessageStatusConsumed}, {"oversize", delegate.MaxEnvelopeLineBytes, store.QueuedMessageStatusDelivered}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, r, bound := inboxScopeFixture(t)
			opts := acpOptions()
			opts.Inbox = (&StoreInboxBinder{Store: s}).Bind(bound, r.ID)
			if err := s.AppendQueuedMessage(bound, r.ID, store.QueuedUserMessage{ID: "operator", Text: "private-marker" + strings.Repeat("q", tc.size), QueuedAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			calls := 0
			const wire = "test-model"
			client := acp.NewRelayClient(wire, func(_ context.Context, data json.RawMessage) (json.RawMessage, error) {
				calls++
				text := "provisional"
				if calls > 1 {
					if !strings.Contains(string(data), "private-marker") {
						t.Error("missing operator message")
					}
					text = "settled"
				}
				return json.Marshal(struct {
					Model   string      `json:"model"`
					Answer  string      `json:"answer"`
					Receipt acp.Receipt `json:"receipt"`
				}{wire, `{"text":"` + text + `"}`, acp.Receipt{Model: wire, Input: 10, Output: 3}})
			})
			result, err := GenerateTextDirect(ctx, client, opts)
			if tc.want == store.QueuedMessageStatusConsumed {
				if err != nil || calls != 2 || result.Text != "settled" {
					t.Fatalf("fitting carry: calls=%d err=%v", calls, err)
				}
			} else if !errors.Is(err, delegate.ErrEnvelopeLineTooLong) || calls != 1 || strings.Contains(err.Error(), "private-marker") || (result != nil && result.Text != "") {
				t.Fatalf("oversize carry: calls=%d err=%v", calls, err)
			}
			rows, err := s.ListQueuedMessages(bound, r.ID)
			if err != nil || len(rows) != 1 || rows[0].Status != tc.want {
				t.Fatalf("want %s, rows=%d err=%v", tc.want, len(rows), err)
			}
		})
	}
}

func TestInboxFinalTextCancelledAfterCarry(t *testing.T) {
	t.Parallel()
	s, r, bound := inboxScopeFixture(t)
	ctx, cancel := context.WithCancel(bound)
	defer cancel()
	if err := s.AppendQueuedMessage(ctx, r.ID, store.QueuedUserMessage{ID: "operator", Text: "witness", QueuedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	opts := acpOptions()
	opts.Inbox = (&StoreInboxBinder{Store: s}).Bind(ctx, r.ID)
	opts.OnStepFinish = func(step StepResult) {
		if step.Number == 2 {
			cancel()
		}
	}
	client := newMockClient(textEvents("first", 10, 5), textEvents("last", 10, 5))
	_, err := GenerateTextDirect(ctx, client, opts)
	if !errors.Is(err, context.Canceled) || len(client.getCalls()) != 2 {
		t.Fatalf("carrying call: %v", err)
	}
	rows, err := s.ListQueuedMessages(bound, r.ID)
	if err != nil || len(rows) != 1 || rows[0].Status != store.QueuedMessageStatusConsumed {
		t.Fatalf("completed carrying call left unsettled: %v %v", rows, err)
	}
}
