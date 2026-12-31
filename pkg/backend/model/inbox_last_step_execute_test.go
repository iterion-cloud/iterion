package model

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// textAndToolUseEvents is one assistant turn carrying a text block AND a
// tool_use block, stop_reason tool_use: a model that writes something and
// calls one more tool in the same turn.
func textAndToolUseEvents(text, id, name, inputJSON string) []api.StreamEvent {
	return []api.StreamEvent{
		{Type: api.EventMessageStart, InputTokens: 10},
		{Type: api.EventContentBlockStart, Index: 0, ContentBlock: api.ContentBlockInfo{Type: "text", Index: 0}},
		{Type: api.EventContentBlockDelta, Index: 0, Delta: api.Delta{Type: "text_delta", Text: text}},
		{Type: api.EventContentBlockStop, Index: 0},
		{Type: api.EventContentBlockStart, Index: 1, ContentBlock: api.ContentBlockInfo{Type: "tool_use", Index: 1, ID: id, Name: name}},
		{Type: api.EventContentBlockDelta, Index: 1, Delta: api.Delta{Type: "input_json_delta", PartialJSON: inputJSON}},
		{Type: api.EventContentBlockStop, Index: 1},
		{Type: api.EventMessageDelta, StopReason: "tool_use", Usage: api.UsageDelta{Reported: true, OutputTokens: 5}},
		{Type: api.EventMessageStop},
	}
}

// scriptedRoute answers call n with scripts[n-1] after running onCall(n),
// and keeps every request.
type scriptedRoute struct {
	mu      sync.Mutex
	scripts [][]api.StreamEvent
	calls   []api.CreateMessageRequest
	onCall  func(n int)
}

func (c *scriptedRoute) StreamResponse(_ context.Context, req api.CreateMessageRequest) (<-chan api.StreamEvent, error) {
	c.mu.Lock()
	c.calls = append(c.calls, req)
	n := len(c.calls)
	var script []api.StreamEvent
	if len(c.scripts) > 0 {
		script = c.scripts[0]
		c.scripts = c.scripts[1:]
	}
	c.mu.Unlock()
	if c.onCall != nil {
		c.onCall(n)
	}
	if script == nil {
		script = textEvents("no more scripts", 1, 1)
	}
	ch := make(chan api.StreamEvent, len(script))
	for _, ev := range script {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

// carried counts the requests whose messages hold text.
func (c *scriptedRoute) carried(text string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, req := range c.calls {
		raw, _ := json.Marshal(req.Messages)
		n += strings.Count(string(raw), text)
	}
	return n
}

const executeAnswer = "OPERATOR-ANSWER-LAST-STEP"

// executeWithAnswer runs one claw node of tool_max_steps 2 through
// ClawBackend.Execute with the store inbox, queueing a node-scoped answer
// while model call queueAt is in flight, and returns the answer row and how
// many requests carried it.
func executeWithAnswer(t *testing.T, structured bool, queueAt int, scripts [][]api.StreamEvent) (store.QueuedMessageStatus, int) {
	t.Helper()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const runID = "run_last_step"
	if _, err := s.CreateRun(context.Background(), runID, "demo", nil); err != nil {
		t.Fatal(err)
	}
	client := &scriptedRoute{scripts: scripts, onCall: func(n int) {
		if n == queueAt {
			if err := s.AppendQueuedMessage(context.Background(), runID, store.QueuedUserMessage{ID: "msg-answer", Text: executeAnswer, QueuedAt: time.Now().UTC(), NodeID: "n1"}); err != nil {
				t.Error(err)
			}
		}
	}}
	reg := NewRegistry()
	reg.Register("test", func(string) (api.APIClient, error) { return client, nil })
	b := NewClawBackend(reg, EventHooks{}, RetryPolicy{}, WithInbox(&StoreInboxBinder{Store: s}))
	ctx := WithNodeID(WithRunID(context.Background(), runID), "n1")
	echo := delegate.ToolDef{Name: "echo", Description: "echoes", InputSchema: json.RawMessage(`{"type":"object"}`),
		Execute: func(_ context.Context, in json.RawMessage) (string, error) { return string(in), nil }}
	task := delegate.Task{NodeID: "n1", Model: "test/test-model", UserPrompt: "review", HasTools: true, ToolMaxSteps: 2, ToolDefs: []delegate.ToolDef{echo}}
	if structured {
		task.OutputSchema = json.RawMessage(`{"type":"object","properties":{"verdict":{"type":"string"}},"required":["verdict"]}`)
	}
	if _, err := b.Execute(ctx, task); err != nil {
		t.Fatalf("execute: %v", err)
	}
	rows, err := s.ListQueuedMessages(context.Background(), runID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("want the one answer row: %+v %v", rows, err)
	}
	return rows[0].Status, client.carried(executeAnswer)
}

// An answer that lands during a node's last model call is not taken off the
// queue, on a text node as on a structured one, whatever the last step
// holds beside its tool call: no call of the loop is left to carry it, and
// a structured node's post-loop passes may not run (a JSON object or braces
// in the step's own text are published as the result).
func TestExecuteAnswerDuringTheLastCallStaysQueued(t *testing.T) {
	t.Parallel()
	first := toolUseEvents("tu_1", "echo", `{"msg":"one"}`, 10, 5)
	recovery := toolUseEvents("tu_3", "structured_output", `{"verdict":"recovered"}`, 10, 5)
	for _, tc := range []struct {
		name       string
		structured bool
		last       []api.StreamEvent
	}{
		{"text/no-text-beside-the-last-call", false, toolUseEvents("tu_2", "echo", `{"msg":"two"}`, 10, 5)},
		{"text/final-answer-at-the-bound", false, textEvents("final", 10, 5)},
		{"structured/json-beside-the-last-call", true, textAndToolUseEvents(`{"verdict":"early"}`, "tu_2", "echo", `{"msg":"two"}`)},
		{"structured/prose-with-braces-beside-the-last-call", true, textAndToolUseEvents(`Reading {"path":"brief"} once more.`, "tu_2", "echo", `{"msg":"two"}`)},
		{"structured/no-text-beside-the-last-call", true, toolUseEvents("tu_2", "echo", `{"msg":"two"}`, 10, 5)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			status, carried := executeWithAnswer(t, tc.structured, 2, [][]api.StreamEvent{first, tc.last, recovery})
			if status != store.QueuedMessageStatusQueued || carried != 0 {
				t.Fatalf("answer row %s, carried %d times: want queued and never carried", status, carried)
			}
		})
	}
}

// An answer delivered at an earlier step and carried by a later call is
// acknowledged whatever ends the node: the step bound on a tool round, a
// final answer at the bound, a structured result published from the last
// step's text, or the structured recovery pass.
func TestExecuteAnswerCarriedLaterIsAcknowledgedOnEveryExit(t *testing.T) {
	t.Parallel()
	first := toolUseEvents("tu_1", "echo", `{"msg":"one"}`, 10, 5)
	recovery := toolUseEvents("tu_3", "structured_output", `{"verdict":"recovered"}`, 10, 5)
	for _, tc := range []struct {
		name       string
		structured bool
		last       []api.StreamEvent
	}{
		{"text/step-bound-on-a-tool-round", false, toolUseEvents("tu_2", "echo", `{"msg":"two"}`, 10, 5)},
		{"text/final-answer-at-the-bound", false, textEvents("final", 10, 5)},
		{"structured/result-from-the-last-step-text", true, textAndToolUseEvents(`{"verdict":"early"}`, "tu_2", "echo", `{"msg":"two"}`)},
		{"structured/recovery-pass", true, toolUseEvents("tu_2", "echo", `{"msg":"two"}`, 10, 5)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			status, carried := executeWithAnswer(t, tc.structured, 1, [][]api.StreamEvent{first, tc.last, recovery})
			if status != store.QueuedMessageStatusConsumed || carried < 1 {
				t.Fatalf("answer row %s, carried %d times: want consumed after a later call carried it", status, carried)
			}
		})
	}
}
