package model

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api/hooks"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// retryRoute is a scriptedRoute whose nil script is one failure: the next of
// faults, then a transient one.
type retryRoute struct {
	scriptedRoute
	faults []error
}

var errBadRequest = &api.APIError{Provider: "test", StatusCode: 400, Message: "bad request"}

var errBadGateway = &api.APIError{Provider: "test", StatusCode: 502, Retryable: true, Message: "bad gateway"}

var errWindow = &api.APIError{Provider: "test", StatusCode: 400, Message: "prompt is too long: context_length_exceeded"}

func (c *retryRoute) StreamResponse(ctx context.Context, req api.CreateMessageRequest) (<-chan api.StreamEvent, error) {
	c.mu.Lock()
	fail := len(c.scripts) > 0 && c.scripts[0] == nil
	c.mu.Unlock()
	events, err := c.scriptedRoute.StreamResponse(ctx, req)
	if !fail {
		return events, err
	}
	if len(c.faults) == 0 {
		return nil, errBadGateway
	}
	fault := c.faults[0]
	c.faults = c.faults[1:]
	return nil, fault
}

// retriedNode is one claw node with an operator inbox on a filesystem store.
type retriedNode struct {
	t     *testing.T
	store *store.FilesystemRunStore
	ctx   context.Context
	task  delegate.Task
	hooks *hooks.Runner
	// inbox binds the node's inbox, on store by default.
	inbox InboxBinder
}

const retriedRun = "run_retry"

// The histories a node starts from: its prompt alone, with the run's session
// store or without it (a fan-out branch), a pause it resumes, or a completed
// conversation it continues.
var retriedHistories = []string{"fresh", "branch", "resumed", "continued"}

func newRetriedNode(t *testing.T, history string) *retriedNode {
	t.Helper()
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fs.CreateRun(t.Context(), retriedRun, "demo", nil); err != nil {
		t.Fatal(err)
	}
	ctx := WithNodeID(WithRunID(t.Context(), retriedRun), "n1")
	if history != "branch" {
		ctx = withRuntimeContext(ctx, retriedRun, newNodeSessionStore())
	} else {
		ctx = WithInboxIdentity(t.Context(), retriedRun, "n1")
	}
	n := &retriedNode{t: t, store: fs, inbox: &StoreInboxBinder{Store: fs}, ctx: ctx, task: delegate.Task{
		NodeID: "n1", Model: "test/test-model", UserPrompt: "review", HasTools: true, ToolMaxSteps: 6,
		ToolDefs: []delegate.ToolDef{{Name: "echo", InputSchema: json.RawMessage(`{"type":"object"}`),
			Execute: func(context.Context, json.RawMessage) (string, error) { return "echoed", nil }}},
	}}
	switch history {
	case "resumed":
		n.task.ResumeConversation = json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"Judge."}]},{"role":"assistant","content":[{"type":"tool_use","id":"tu_ask","name":"ask_user","input":{"question":"go?"}}]}]`)
		n.task.ResumePendingToolUseID, n.task.ResumeAnswer = "tu_ask", "yes"
	case "continued":
		n.task.ContinueConversation = json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"Judge."}]},{"role":"assistant","content":[{"type":"text","text":"maybe"}]}]`)
	}
	return n
}

var verdictSchema = json.RawMessage(`{"type":"object","properties":{"verdict":{"type":"string"}},"required":["verdict"]}`)

// screenPrompt blocks a prompt that carries one of the operator's messages.
func (n *retriedNode) screenPrompt() {
	n.hooks = hooks.NewRunner()
	n.hooks.Register(hooks.UserPromptSubmit, func(_ context.Context, at hooks.Context) (hooks.Decision, error) {
		if strings.Contains(at.UserPrompt, "EARLY") || strings.Contains(at.UserPrompt, "LATE") {
			return hooks.Decision{Action: hooks.ActionBlock, Reason: "not the node's prompt"}, nil
		}
		return hooks.Decision{Action: hooks.ActionContinue}, nil
	})
}

// enqueue queues a message that ends on id, past what a compaction's summary
// keeps of a turn.
func (n *retriedNode) enqueue(id string) {
	text := "Stop the migration of the auth package and work on the branch " + id
	if err := n.store.AppendQueuedMessage(context.WithoutCancel(n.ctx), retriedRun, store.QueuedUserMessage{ID: id, Text: text, QueuedAt: time.Now().UTC(), NodeID: "n1"}); err != nil {
		n.t.Error(err)
	}
}

// guardATool adds a tool whose approval nobody can give: the call that asks for
// it fails the loop and stays without a result.
func (n *retriedNode) guardATool() {
	n.task.ToolDefs = append(n.task.ToolDefs, delegate.ToolDef{Name: "guarded", InputSchema: json.RawMessage(`{"type":"object"}`),
		Execute: func(context.Context, json.RawMessage) (string, error) {
			return "", &delegate.ErrAskUser{Question: "approve?", PermissionInput: json.RawMessage(`{"other":1}`), PermissionMarker: map[string]any{"tool": "guarded"}}
		}})
}

func (n *retriedNode) execute(client api.APIClient) (delegate.Result, error) {
	reg := NewRegistry()
	open := func(string) (api.APIClient, error) { return client, nil }
	reg.Register("test", open)
	reg.Register("anthropic", open)
	reg.Register("acp", open)
	return NewClawBackend(reg, EventHooks{}, RetryPolicy{MaxAttempts: 3, MaxAttemptsTransient: 3, BackoffBase: time.Millisecond},
		WithInbox(n.inbox), WithBackendLifecycleHooks(n.hooks)).Execute(n.ctx, n.task)
}

func (n *retriedNode) statuses() string {
	n.t.Helper()
	rows, err := n.store.ListQueuedMessages(context.WithoutCancel(n.ctx), retriedRun)
	if err != nil {
		n.t.Fatal(err)
	}
	var out []string
	for _, row := range rows {
		out = append(out, row.ID+"="+string(row.Status))
	}
	return strings.Join(out, " ")
}

// timesIn counts how often each request presents text.
func timesIn(calls []api.CreateMessageRequest, text string) []int {
	var out []int
	for _, call := range calls {
		raw, _ := json.Marshal(call.Messages)
		out = append(out, strings.Count(string(raw), text))
	}
	return out
}

func equalCounts(t *testing.T, calls []api.CreateMessageRequest, text string, want ...int) {
	t.Helper()
	got := timesIn(calls, text)
	raw, _ := json.Marshal([][]int{got, want})
	if len(got) != len(want) {
		t.Fatalf("%s per request, got and want: %s", text, raw)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%s per request, got and want: %s", text, raw)
		}
	}
}

// TestInboxRetriedCallCarriesTheMessage fails the call that carries an
// operator's message. The backend's own retry starts from the node's history,
// presents the message once, and only then is it consumed. The prompt hook
// screens the node's prompt, never the operator's message.
func TestInboxRetriedCallCarriesTheMessage(t *testing.T) {
	t.Parallel()
	for _, history := range retriedHistories {
		t.Run(history, func(t *testing.T) {
			t.Parallel()
			n := newRetriedNode(t, history)
			n.screenPrompt()
			client := &retryRoute{}
			client.scripts = [][]api.StreamEvent{textEvents("provisional", 10, 5), nil, nil, textEvents("final", 10, 5)}
			client.onCall = func(call int) {
				if call == 1 {
					n.enqueue("LATE")
				}
			}
			res, err := n.execute(client)
			if err != nil || res.Output["text"] != "final" {
				t.Fatalf("output=%v err=%v", res.Output, err)
			}
			equalCounts(t, client.calls, "LATE", 0, 1, 1, 1)
			if got := n.statuses(); got != "LATE=consumed" {
				t.Fatalf("rows: %s", got)
			}
		})
	}
}

// TestInboxRetryAfterACarryingCallKeepsTheMessage completes the carrying call
// and fails a later one. The dead attempt's turns may be gone from the retry's
// history; the operator's instruction is not.
func TestInboxRetryAfterACarryingCallKeepsTheMessage(t *testing.T) {
	t.Parallel()
	for _, history := range retriedHistories {
		t.Run(history, func(t *testing.T) {
			t.Parallel()
			n := newRetriedNode(t, history)
			n.enqueue("EARLY")
			client := &retryRoute{}
			client.scripts = [][]api.StreamEvent{
				toolUseEvents("tu_1", "echo", `{}`, 10, 5), // then EARLY is drained
				toolUseEvents("tu_2", "echo", `{}`, 10, 5), // carries EARLY; then LATE is drained
				nil,
				textEvents("final", 10, 5),
			}
			client.onCall = func(call int) {
				if call == 2 {
					n.enqueue("LATE")
				}
			}
			res, err := n.execute(client)
			if err != nil || res.Output["text"] != "final" {
				t.Fatalf("output=%v err=%v", res.Output, err)
			}
			equalCounts(t, client.calls, "EARLY", 0, 1, 1, 1)
			equalCounts(t, client.calls, "LATE", 0, 0, 1, 1)
			raw, _ := json.Marshal(client.calls[3].Messages)
			if strings.Index(string(raw), "EARLY") > strings.Index(string(raw), "LATE") {
				t.Fatalf("the retry reordered the operator's messages: %s", raw)
			}
			if got := n.statuses(); got != "EARLY=consumed LATE=consumed" {
				t.Fatalf("rows: %s", got)
			}
		})
	}
}

// TestInboxRetriedNudgeCarriesTheMessage drains a message in the re-run that
// asks a tool-equipped node for evidence, and fails the call that carries it.
// The session keeps the first pass, which does not hold the message. A resumed
// node already used a tool and is not nudged.
func TestInboxRetriedNudgeCarriesTheMessage(t *testing.T) {
	t.Parallel()
	for _, history := range []string{"fresh", "branch", "continued"} {
		t.Run(history, func(t *testing.T) {
			t.Parallel()
			n := newRetriedNode(t, history)
			n.task.OutputSchema = verdictSchema
			client := &retryRoute{}
			client.scripts = [][]api.StreamEvent{
				textEvents("I will review it", 10, 5),
				textEvents("still planning", 10, 5), // the nudge; LATE is drained
				nil,
				textEvents(`{"verdict":"done"}`, 10, 5),
			}
			client.onCall = func(call int) {
				if call == 2 {
					n.enqueue("LATE")
				}
			}
			res, err := n.execute(client)
			if err != nil || res.Output["verdict"] != "done" {
				t.Fatalf("output=%v err=%v", res.Output, err)
			}
			equalCounts(t, client.calls, "LATE", 0, 0, 1, 1)
			if got := n.statuses(); got != "LATE=consumed" {
				t.Fatalf("rows: %s", got)
			}
		})
	}
}

// TestInboxRecoveryCarriesTheMessage refuses the nudge's call for good once it
// drained a message, with or without a completed tool round. The recovery pass
// answers with the message in view, once, at its first request or at the one
// it makes at a lowered effort.
func TestInboxRecoveryCarriesTheMessage(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		nudge    []api.StreamEvent
		effort   string
		requests []int
	}{
		"no round":       {textEvents("still planning", 10, 5), "", []int{0, 0, 1, 1}},
		"one round":      {toolUseEvents("tu_1", "echo", `{}`, 10, 5), "", []int{0, 0, 1, 1}},
		"lowered effort": {textEvents("still planning", 10, 5), "high", []int{0, 0, 1, 1, 1}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := newRetriedNode(t, "fresh")
			n.task.OutputSchema = verdictSchema
			client := &retryRoute{faults: []error{errBadRequest, errBadRequest}}
			client.scripts = [][]api.StreamEvent{
				textEvents("I will review it", 10, 5),
				tc.nudge, // then LATE is drained
				nil,
			}
			if n.task.ReasoningEffort = tc.effort; tc.effort != "" {
				client.scripts = append(client.scripts, nil)
			}
			client.scripts = append(client.scripts, toolUseEvents("tu_out", "structured_output", `{"verdict":"done"}`, 10, 5))
			client.onCall = func(call int) {
				if call == 2 {
					n.enqueue("LATE")
				}
			}
			res, err := n.execute(client)
			if err != nil || res.Output["verdict"] != "done" || !res.FormattingPassUsed {
				t.Fatalf("output=%v err=%v", res.Output, err)
			}
			equalCounts(t, client.calls, "LATE", tc.requests...)
			if got := n.statuses(); got != "LATE=consumed" {
				t.Fatalf("rows: %s", got)
			}
		})
	}
}

// TestInboxFoldedMessageReachesACompletedCall refuses a request for its size,
// and the compaction folds a message no completed call has carried: the call
// that completes carries it whole. A model that thinks adaptively has the loop's
// own instruction joined to the message, which the compaction keeps: it is not
// presented twice. A message that was carried stays folded, on the retry too.
func TestInboxFoldedMessageReachesACompletedCall(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		history  string
		model    string
		schema   json.RawMessage
		scripts  [][]api.StreamEvent
		faults   []error
		at       int // the call that sees the message arrive
		requests []int
	}{
		"retry": {"fresh", "test/test-model", nil, [][]api.StreamEvent{
			textEvents("provisional", 10, 5), // then LATE is drained
			nil, nil,
			textEvents("final", 10, 5),
		}, []error{errBadGateway, errWindow}, 1, []int{0, 1, 1, 1}},
		"joined instruction": {"continued", "anthropic/claude-opus-5-5", nil, [][]api.StreamEvent{
			toolUseEvents("tu_1", "echo", `{}`, 10, 5), // then LATE is drained
			nil, nil,
			toolUseEvents("tu_2", "echo", `{}`, 10, 5), // carries LATE
			textEvents("final", 10, 5),
		}, []error{errBadGateway, errWindow}, 1, []int{0, 1, 1, 1, 1}},
		"recovery": {"fresh", "test/test-model", verdictSchema, [][]api.StreamEvent{
			textEvents("I will review it", 10, 5),
			textEvents("still planning", 10, 5), // the nudge; LATE is drained
			nil, nil,
			toolUseEvents("tu_out", "structured_output", `{"verdict":"done"}`, 10, 5),
		}, []error{errBadRequest, errWindow}, 2, []int{0, 0, 1, 1, 1}},
		"carried": {"fresh", "test/test-model", nil, [][]api.StreamEvent{
			toolUseEvents("tu_1", "echo", `{}`, 10, 5), // then LATE is drained
			toolUseEvents("tu_2", "echo", `{}`, 10, 5), // its long result folds LATE
			nil,
			textEvents("final", 10, 5),
		}, nil, 1, []int{0, 1, 0, 0}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := newRetriedNode(t, tc.history)
			n.task.Model = tc.model
			long := strings.Repeat("review this. ", 12000)
			n.task.UserPrompt = long
			n.task.ToolDefs[0].Execute = func(context.Context, json.RawMessage) (string, error) { return long, nil }
			n.task.CompactPreserveRecent = 1
			n.task.OutputSchema = tc.schema
			client := &retryRoute{faults: tc.faults}
			client.scripts = tc.scripts
			client.onCall = func(call int) {
				if call == tc.at {
					n.enqueue("LATE")
				}
			}
			if _, err := n.execute(client); err != nil {
				t.Fatal(err)
			}
			equalCounts(t, client.calls, "LATE", tc.requests...)
			if got := n.statuses(); got != "LATE=consumed" {
				t.Fatalf("rows: %s", got)
			}
		})
	}
}

// TestInboxCarriedMessageStaysFolded refuses a request for its size once a
// completed call has carried a first message and a second one waits. The
// compaction keeps the second; the first, already obeyed, is not sent again.
func TestInboxCarriedMessageStaysFolded(t *testing.T) {
	t.Parallel()
	n := newRetriedNode(t, "fresh")
	n.task.UserPrompt = strings.Repeat("review this. ", 12000)
	n.task.CompactPreserveRecent = 1
	client := &retryRoute{faults: []error{errWindow}}
	client.scripts = [][]api.StreamEvent{
		textEvents("provisional", 10, 5), // then EARLY is drained
		textEvents("noted", 10, 5),       // carries EARLY; then LATE is drained
		nil,
		textEvents("final", 10, 5),
	}
	client.onCall = func(call int) {
		switch call {
		case 1:
			n.enqueue("EARLY")
		case 2:
			n.enqueue("LATE")
		}
	}
	if _, err := n.execute(client); err != nil {
		t.Fatal(err)
	}
	equalCounts(t, client.calls, "EARLY", 0, 1, 1, 0)
	equalCounts(t, client.calls, "LATE", 0, 0, 1, 1)
	if got := n.statuses(); got != "EARLY=consumed LATE=consumed" {
		t.Fatalf("rows: %s", got)
	}
}

// TestInboxDroppedReplyKeepsTheMessage completes a call that read a message
// and whose reply the next pass does not hold: the text of a first pass before
// the nudge or the recovery, or a structured answer in prose before its
// re-ask. The next request is refused for its size, and the call that gives
// the node's output still reads the message.
func TestInboxDroppedReplyKeepsTheMessage(t *testing.T) {
	t.Parallel()
	object := toolUseEvents("tu_out", "structured_output", `{"verdict":"done"}`, 10, 5)
	for name, tc := range map[string]struct {
		model    string
		preserve int
		scripts  [][]api.StreamEvent
		requests []int
	}{
		"nudge": {"test/test-model", 1, [][]api.StreamEvent{
			textEvents("I will review it", 10, 5), // then LATE is drained
			textEvents("noted", 10, 5),            // dropped
			nil,
			toolUseEvents("tu_1", "echo", `{}`, 10, 5),
			textEvents(`{"verdict":"done"}`, 10, 5),
		}, []int{0, 1, 1, 1, 1}},
		"recovery": {"anthropic/claude-opus-5-5", 2, [][]api.StreamEvent{
			toolUseEvents("tu_1", "echo", `{}`, 10, 5), // then LATE is drained
			textEvents("noted", 10, 5),                 // dropped
			nil,
			object,
		}, []int{0, 1, 1, 1}},
		"re-ask": {"anthropic/claude-opus-5-5", 2, [][]api.StreamEvent{
			toolUseEvents("tu_1", "echo", `{}`, 10, 5), // then LATE is drained
			textEvents("noted", 10, 5),                 // dropped
			textEvents("still prose", 10, 5),           // dropped
			nil,
			textEvents(`{"verdict":"done"}`, 10, 5),
		}, []int{0, 1, 1, 1, 1}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := newRetriedNode(t, "fresh")
			n.task.Model = tc.model
			n.task.UserPrompt = strings.Repeat("review this. ", 12000)
			n.task.CompactPreserveRecent = tc.preserve
			n.task.OutputSchema = verdictSchema
			client := &retryRoute{faults: []error{errWindow}}
			client.scripts = tc.scripts
			client.onCall = func(call int) {
				if call == 1 {
					n.enqueue("LATE")
				}
			}
			res, err := n.execute(client)
			if err != nil || res.Output["verdict"] != "done" {
				t.Fatalf("output=%v err=%v", res.Output, err)
			}
			equalCounts(t, client.calls, "LATE", tc.requests...)
			if got := n.statuses(); got != "LATE=consumed" {
				t.Fatalf("rows: %s", got)
			}
		})
	}
}

// TestInboxUnaskableNudgeKeepsTheMessage ends the nudge on an approval claw
// cannot ask for: its conversation holds a call nothing answers. The rounds
// before that call stay, and so does the message they brought, for the
// recovery and for the next execution when the recovery is refused.
func TestInboxUnaskableNudgeKeepsTheMessage(t *testing.T) {
	t.Parallel()
	for name, recovery := range map[string][]api.StreamEvent{
		"refused":   nil,
		"completed": toolUseEvents("tu_out", "structured_output", `{"verdict":"done"}`, 10, 5),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := newRetriedNode(t, "fresh")
			n.task.OutputSchema = verdictSchema
			n.guardATool()
			client := &retryRoute{faults: []error{errBadRequest}}
			client.scripts = [][]api.StreamEvent{
				textEvents("I will review it", 10, 5),
				toolUseEvents("tu_1", "echo", `{}`, 10, 5), // the nudge; then LATE is drained
				toolUseEvents("tu_2", "guarded", `{}`, 10, 5),
				recovery,
			}
			client.onCall = func(call int) {
				if call == 2 {
					n.enqueue("LATE")
				}
			}
			if _, err := n.execute(client); err != nil {
				t.Fatal(err)
			}
			equalCounts(t, client.calls, "LATE", 0, 0, 1, 1)
			equalCounts(t, client.calls, `"tu_1"`, 0, 0, 2, 2)
			equalCounts(t, client.calls, `"tu_2"`, 0, 0, 0, 0)
			if got := n.statuses(); got != "LATE=consumed" {
				t.Fatalf("rows: %s", got)
			}
			next := &retryRoute{}
			next.scripts = [][]api.StreamEvent{textEvents(`{"verdict":"done"}`, 10, 5)}
			if _, err := n.execute(next); err != nil {
				t.Fatal(err)
			}
			equalCounts(t, next.calls, "LATE", 1)
			equalCounts(t, next.calls, `"tu_1"`, 2)
		})
	}
}

// TestInboxUnaskableNudgeRepairsARepeatedCallID completes two calls of one id
// before the call nobody can approve: the recovery still gets a conversation it
// can send.
func TestInboxUnaskableNudgeRepairsARepeatedCallID(t *testing.T) {
	t.Parallel()
	n := newRetriedNode(t, "fresh")
	n.task.OutputSchema = verdictSchema
	n.guardATool()
	client := &retryRoute{}
	client.scripts = [][]api.StreamEvent{
		textEvents("I will review it", 10, 5),
		forkCalls("on my way", [3]string{"tu_1", "echo", `{}`}, [3]string{"tu_1", "echo", `{}`}, [3]string{"tu_2", "guarded", `{}`}),
		toolUseEvents("tu_out", "structured_output", `{"verdict":"done"}`, 10, 5),
	}
	res, err := n.execute(client)
	if err != nil || res.Output["verdict"] != "done" {
		t.Fatalf("output=%v err=%v", res.Output, err)
	}
	equalCounts(t, client.calls, `"tu_1"`, 0, 0, 2)
	equalCounts(t, client.calls, "on my way", 0, 0, 1)
}

// TestInboxUndoneCallIsNoReply ends the nudge on a call nobody can approve,
// introduced by a sentence, with or without an id. Nothing it announces was
// done: the recovery that compacts the conversation still presents the message
// whole.
func TestInboxUndoneCallIsNoReply(t *testing.T) {
	t.Parallel()
	for name, callID := range map[string]string{"with an id": "tu_2", "without an id": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := newRetriedNode(t, "fresh")
			n.task.Model = "anthropic/claude-sonnet-4-5" // a window the prompt fits, so only the refusal compacts
			n.task.UserPrompt = strings.Repeat("review this. ", 12000)
			n.task.CompactPreserveRecent = 1
			n.task.OutputSchema = verdictSchema
			n.guardATool()
			client := &retryRoute{faults: []error{errWindow}}
			client.scripts = [][]api.StreamEvent{
				textEvents("I will review it", 10, 5),
				toolUseEvents("tu_1", "echo", `{}`, 10, 5), // the nudge; then LATE is drained
				textAndToolUseEvents("on my way", callID, "guarded", `{}`),
				nil,
				toolUseEvents("tu_out", "structured_output", `{"verdict":"done"}`, 10, 5),
			}
			client.onCall = func(call int) {
				if call == 2 {
					n.enqueue("LATE")
				}
			}
			res, err := n.execute(client)
			if err != nil || res.Output["verdict"] != "done" {
				t.Fatalf("output=%v err=%v", res.Output, err)
			}
			equalCounts(t, client.calls, "LATE", 0, 0, 1, 1, 1)
			equalCounts(t, client.calls, "on my way", 0, 0, 0, 0, 0)
			if got := n.statuses(); got != "LATE=consumed" {
				t.Fatalf("rows: %s", got)
			}
		})
	}
}

// TestInboxReplyWithoutACallIDIsKept has a gateway omit the id of a call that
// ran. The repair of the pairs takes the call and its result away; the text
// beside it still answers the message, whatever refuses the next call.
func TestInboxReplyWithoutACallIDIsKept(t *testing.T) {
	t.Parallel()
	n := newRetriedNode(t, "fresh")
	n.task.OutputSchema = verdictSchema
	client := &retryRoute{faults: []error{errBadRequest}}
	client.scripts = [][]api.StreamEvent{
		textEvents("I will review it", 10, 5),
		toolUseEvents("tu_1", "echo", `{}`, 10, 5), // the nudge; then LATE is drained
		textAndToolUseEvents("the branch is switched", "", "echo", `{}`),
		nil,
		toolUseEvents("tu_out", "structured_output", `{"verdict":"done"}`, 10, 5),
	}
	client.onCall = func(call int) {
		if call == 2 {
			n.enqueue("LATE")
		}
	}
	if res, err := n.execute(client); err != nil || res.Output["verdict"] != "done" {
		t.Fatalf("output=%v err=%v", res.Output, err)
	}
	equalCounts(t, client.calls, "LATE", 0, 0, 1, 1, 1)
	equalCounts(t, client.calls, "the branch is switched", 0, 0, 0, 1, 1)
}

// TestInboxOlderAnswerDoesNotServeTheNode has the first pass answer at the end
// of its reasoning, then fails the nudge. An operator's message delivered
// meanwhile makes that answer older than the conversation, so the recovery
// answers; without one, the answer serves.
func TestInboxOlderAnswerDoesNotServeTheNode(t *testing.T) {
	t.Parallel()
	older := thinkingEvents(`I think it is {"verdict":"older"}`, "end_turn", 10, 5)
	echo := toolUseEvents("tu_1", "echo", `{}`, 10, 5)
	answer := toolUseEvents("tu_out", "structured_output", `{"verdict":"done"}`, 10, 5)
	for name, tc := range map[string]struct {
		scripts  [][]api.StreamEvent
		requests []int
		verdict  string
	}{
		// The nudge's completed round drains LATE, and the refused call carries it.
		"after a round": {[][]api.StreamEvent{older, echo, nil, answer}, []int{0, 0, 1, 1}, "done"},
		// The nudge's own answer is provisional: LATE is drained behind it.
		"after a reply": {[][]api.StreamEvent{older, textEvents("nothing to do", 10, 5), nil, answer}, []int{0, 0, 1, 1}, "done"},
		"no message":    {[][]api.StreamEvent{older, echo, nil}, []int{0, 0, 0}, "older"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := newRetriedNode(t, "fresh")
			n.task.OutputSchema = verdictSchema
			client := &retryRoute{faults: []error{errBadRequest}}
			client.scripts = tc.scripts
			client.onCall = func(call int) {
				if call == 2 && name != "no message" {
					n.enqueue("LATE")
				}
			}
			res, err := n.execute(client)
			if err != nil || res.Output["verdict"] != tc.verdict {
				t.Fatalf("output=%v err=%v", res.Output, err)
			}
			equalCounts(t, client.calls, "LATE", tc.requests...)
			if got := n.statuses(); name != "no message" && got != "LATE=consumed" {
				t.Fatalf("rows: %s", got)
			}
		})
	}
}

// TestInboxOlderAnswerIsNamedInTheFailure refuses the recovery too: the node's
// error says whether a message followed the turn it describes.
func TestInboxOlderAnswerIsNamedInTheFailure(t *testing.T) {
	t.Parallel()
	weighing := thinkingEvents("still weighing", "end_turn", 10, 5)
	echo := toolUseEvents("tu_1", "echo", `{}`, 10, 5)
	for name, tc := range map[string]struct {
		scripts  [][]api.StreamEvent
		at       int // the call during which LATE is queued
		followed bool
	}{
		"followed":     {[][]api.StreamEvent{weighing, echo, nil, nil}, 2, true},
		"already read": {[][]api.StreamEvent{weighing, weighing, echo, nil, nil}, 1, false},
		"no message":   {[][]api.StreamEvent{weighing, echo, nil, nil}, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := newRetriedNode(t, "fresh")
			n.task.OutputSchema = verdictSchema
			client := &retryRoute{faults: []error{errBadRequest, errBadRequest}}
			client.scripts = tc.scripts
			client.onCall = func(call int) {
				if call == tc.at {
					n.enqueue("LATE")
				}
			}
			_, err := n.execute(client)
			if err == nil || strings.Contains(err.Error(), "followed by an operator's message") != tc.followed {
				t.Fatalf("err=%v", err)
			}
			if len(client.calls) != len(tc.scripts) {
				t.Fatalf("%d calls, want %d", len(client.calls), len(tc.scripts))
			}
		})
	}
}

// refusedAckInbox refuses to mark a message consumed while down.
type refusedAckInbox struct {
	*store.FilesystemRunStore
	down atomic.Bool
}

func (s *refusedAckInbox) UpdateQueuedMessageStatus(ctx context.Context, runID, id string, status store.QueuedMessageStatus, expected ...store.QueuedMessageStatus) error {
	if status == store.QueuedMessageStatusConsumed && s.down.Load() {
		return store.ErrQueuedWriteNotApplied
	}
	return s.FilesystemRunStore.UpdateQueuedMessageStatus(ctx, runID, id, status, expected...)
}

// shortWindowInbox gives up its final drain after 50 ms.
type shortWindowInbox struct{ StoreInboxBinder }

func (b *shortWindowInbox) Bind(ctx context.Context, runID string) InboxHook {
	hook := b.StoreInboxBinder.Bind(ctx, runID).(*storeInboxHook)
	hook.drainWindow = 50 * time.Millisecond
	return hook
}

// TestInboxFailedRecoverySettlesAnEarlierCall has the loop's last call read the
// message while the store refuses the acknowledgement for the whole window. The
// store is back when the recovery fails: the message is consumed all the same.
func TestInboxFailedRecoverySettlesAnEarlierCall(t *testing.T) {
	t.Parallel()
	for name, recovery := range map[string][]api.StreamEvent{
		"refused": nil,
		"broken":  {{Type: api.EventMessageStart, InputTokens: 10}, {Type: api.EventError, ErrorMessage: "bad frame"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := newRetriedNode(t, "fresh")
			n.task.OutputSchema = verdictSchema
			inbox := &refusedAckInbox{FilesystemRunStore: n.store}
			inbox.down.Store(true)
			n.inbox = &shortWindowInbox{StoreInboxBinder{Store: inbox}}
			client := &retryRoute{faults: []error{errBadRequest}}
			client.scripts = [][]api.StreamEvent{
				toolUseEvents("tu_1", "echo", `{}`, 10, 5), // then LATE is drained
				textEvents("no findings", 10, 5),
				recovery,
			}
			client.onCall = func(call int) {
				switch call {
				case 1:
					n.enqueue("LATE")
				case 3:
					if got := n.statuses(); got != "LATE=delivered" {
						t.Errorf("rows before the recovery: %s", got)
					}
					inbox.down.Store(false)
				}
			}
			if res, err := n.execute(client); err != nil || !res.ParseFallback {
				t.Fatalf("result=%+v err=%v", res, err)
			}
			equalCounts(t, client.calls, "LATE", 0, 1, 1)
			if got := n.statuses(); got != "LATE=consumed" {
				t.Fatalf("rows: %s", got)
			}
		})
	}
}

// TestInboxUnusableRecovery ends a node on a recovery pass that gives no
// object. A completed one carried the message, which is consumed; a refused one
// did not. Either way the next execution finds the message in the session.
func TestInboxUnusableRecovery(t *testing.T) {
	t.Parallel()
	prose := [][]api.StreamEvent{textEvents("prose", 10, 5), textEvents("prose again", 10, 5)}
	for name, tc := range map[string]struct {
		effort  string
		first   string // the first pass's text, the node's output when there is one
		scripts [][]api.StreamEvent
		row     string
	}{
		"completed, text":           {"", "I will review it", prose, "LATE=consumed"},
		"completed, error":          {"", "", prose, "LATE=consumed"},
		"refused, text":             {"", "I will review it", [][]api.StreamEvent{nil}, "LATE=delivered"},
		"refused, error":            {"", "", [][]api.StreamEvent{nil}, "LATE=delivered"},
		"completed at lower effort": {"high", "", append([][]api.StreamEvent{nil}, prose...), "LATE=consumed"},
		"refused at a lower effort": {"high", "", [][]api.StreamEvent{nil, nil}, "LATE=delivered"},
		"completed, then refused":   {"high", "", [][]api.StreamEvent{prose[0], prose[1], nil}, "LATE=consumed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := newRetriedNode(t, "fresh")
			n.task.OutputSchema, n.task.ReasoningEffort = verdictSchema, tc.effort
			client := &retryRoute{faults: []error{errBadRequest, errBadRequest, errBadRequest}}
			client.scripts = append([][]api.StreamEvent{
				textEvents(tc.first, 10, 5),
				textEvents("still planning", 10, 5), // the nudge; LATE is drained
				nil,
			}, tc.scripts...)
			client.onCall = func(call int) {
				if call == 2 {
					n.enqueue("LATE")
				}
			}
			res, err := n.execute(client)
			if (err != nil) != (tc.first == "") || err == nil && !res.ParseFallback {
				t.Fatalf("output=%v err=%v", res.Output, err)
			}
			if left := len(client.scripts); left != 0 {
				t.Fatalf("%d scripted calls were not made", left)
			}
			if got := n.statuses(); got != tc.row {
				t.Fatalf("rows: %s, want %s", got, tc.row)
			}
			next := &retryRoute{}
			next.scripts = [][]api.StreamEvent{textEvents(`{"verdict":"done"}`, 10, 5)}
			if _, err := n.execute(next); err != nil {
				t.Fatal(err)
			}
			equalCounts(t, next.calls, "LATE", 1)
		})
	}
}

// TestInboxRetryAtTheStepBoundKeepsTheMessage fails the recovery pass that
// follows an exhausted tool loop. Its retry runs no loop and answers from the
// stored conversation, which already holds the message.
func TestInboxRetryAtTheStepBoundKeepsTheMessage(t *testing.T) {
	t.Parallel()
	n := newRetriedNode(t, "fresh")
	n.task.ToolMaxSteps = 2
	n.task.OutputSchema = verdictSchema
	n.enqueue("EARLY")
	client := &retryRoute{}
	client.scripts = [][]api.StreamEvent{
		toolUseEvents("tu_1", "echo", `{}`, 10, 5), // then EARLY is drained
		toolUseEvents("tu_2", "echo", `{}`, 10, 5),
		nil,
		toolUseEvents("tu_out", "structured_output", `{"verdict":"done"}`, 10, 5),
	}
	res, err := n.execute(client)
	if err != nil || res.Output["verdict"] != "done" || !res.FormattingPassUsed {
		t.Fatalf("output=%v err=%v", res.Output, err)
	}
	equalCounts(t, client.calls, "EARLY", 0, 1, 1, 1)
	if got := n.statuses(); got != "EARLY=consumed" {
		t.Fatalf("rows: %s", got)
	}
}

// TestInboxNextExecutionStartsFromItsOwnHistory exhausts the node's attempts
// after one message was consumed and while another was only delivered, then
// runs the node again, as the executor's retry and the engine's recovery do.
// That execution keeps no record of the first one: it presents a message only
// when the stored session holds it, and claims none.
func TestInboxNextExecutionStartsFromItsOwnHistory(t *testing.T) {
	t.Parallel()
	for _, history := range retriedHistories {
		t.Run(history, func(t *testing.T) {
			t.Parallel()
			n := newRetriedNode(t, history)
			n.enqueue("EARLY")
			client := &retryRoute{}
			client.scripts = [][]api.StreamEvent{
				toolUseEvents("tu_1", "echo", `{}`, 10, 5), // then EARLY is drained
				toolUseEvents("tu_2", "echo", `{}`, 10, 5), // carries EARLY; then LATE is drained
				nil, nil, nil,
				textEvents("final", 10, 5),
			}
			client.onCall = func(call int) {
				if call == 2 {
					n.enqueue("LATE")
				}
			}
			if _, err := n.execute(client); err == nil {
				t.Fatal("the first execution succeeded")
			}
			res, err := n.execute(client)
			if err != nil || res.Output["text"] != "final" {
				t.Fatalf("output=%v err=%v", res.Output, err)
			}
			seen := 0
			if history == "fresh" {
				seen = 1
			}
			equalCounts(t, client.calls, "EARLY", 0, 1, 1, 1, 1, seen)
			equalCounts(t, client.calls, "LATE", 0, 0, 1, 1, 1, seen)
			if got := n.statuses(); got != "EARLY=consumed LATE=delivered" {
				t.Fatalf("rows: %s", got)
			}
		})
	}
}

// TestInboxACPRetryCarriesTheMessage drains a message in an attempt that
// completes no tool round. The next attempt starts from the last completed
// round of an earlier one, which holds the first message and not the second.
// The prompt hook does not judge the message that history ends on.
func TestInboxACPRetryCarriesTheMessage(t *testing.T) {
	t.Parallel()
	for _, history := range retriedHistories {
		t.Run(history, func(t *testing.T) {
			t.Parallel()
			n := newRetriedNode(t, history)
			n.task.Model = "acp/gpt-5.4"
			n.screenPrompt()
			n.enqueue("EARLY")
			answers := []string{
				`{"calls":[{"name":"echo","arguments":{}}]}`, // then EARLY is drained
				"",                       // carries EARLY and fails
				`{"text":"provisional"}`, // the retry; then LATE is drained
				"",                       // carries both and fails
				`{"text":"final"}`,
			}
			calls := 0
			var served []api.CreateMessageRequest
			p := acptest.Provider(t, func(r api.CreateMessageRequest) string {
				served = append(served, r)
				if calls == 3 {
					n.enqueue("LATE")
				}
				return answers[calls-1]
			})
			p.Model = "gpt-5.4"
			open := p.Open
			p.Open = func(ctx context.Context, l acp.Limits) (acp.TurnLaunch, error) {
				if calls++; calls <= len(answers) && answers[calls-1] == "" {
					return acp.TurnLaunch{}, errBadGateway
				}
				return open(ctx, l)
			}
			res, err := n.execute(p)
			if err != nil || res.Output["text"] != "final" || res.ToolTurns != 1 {
				t.Fatalf("output=%v turns=%d err=%v", res.Output, res.ToolTurns, err)
			}
			equalCounts(t, served, "EARLY", 0, 1, 1)
			equalCounts(t, served, "LATE", 0, 0, 1)
			if got := n.statuses(); got != "EARLY=consumed LATE=consumed" {
				t.Fatalf("rows: %s", got)
			}
		})
	}
}

// TestOperatorTurnsFollowACapturedRound stores a conversation at a completed
// tool round, as a loop that dies later does: the next attempt completes it
// with the turns drained after that round only.
func TestOperatorTurnsFollowACapturedRound(t *testing.T) {
	t.Parallel()
	n := newRetriedNode(t, "fresh")
	turns := &operatorTurns{}
	opts := GenerationOptions{operatorTurns: turns}
	early, late := buildOperatorMessage([]string{"EARLY"}), buildOperatorMessage([]string{"LATE"})
	turns.add(early)
	captureToolRounds(n.ctx, taskSessionKey(n.task), turns, nil)(TurnCaptureInfo{
		Result:       StepResult{FinishReason: FinishToolCalls, ToolCalls: []ToolCall{{ID: "tu_1"}}},
		Conversation: []api.Message{early},
	})
	turns.add(late)
	got, _ := json.Marshal(applySessionMessagesForTask(n.ctx, n.task, opts).Messages)
	want, _ := json.Marshal([]api.Message{early, late})
	if string(got) != string(want) {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// TestOperatorTurnsUnfold compacts a conversation: a turn it holds no reply to
// comes back whole, in the operator's order, and one it answered stays folded.
func TestOperatorTurnsUnfold(t *testing.T) {
	t.Parallel()
	text := func(role, s string) api.Message {
		return api.Message{Role: role, Content: []api.ContentBlock{{Type: "text", Text: s}}}
	}
	prompt, summary, reply := text("user", "prompt"), text("user", "summary"), text("assistant", "noted")
	first, second, again := buildOperatorMessage([]string{"first"}), buildOperatorMessage([]string{"second"}), buildOperatorMessage([]string{"first"})
	joined := withTrailingUserText([]api.Message{second}, "a loop's own instruction")[0]
	conversation := func(messages ...api.Message) []api.Message { return messages }
	for name, tc := range map[string]struct{ turns, messages, compacted, want []api.Message }{
		"all folded":        {conversation(first, second), conversation(prompt, first, second), conversation(summary), conversation(summary, first, second)},
		"all but the end":   {conversation(first, second), conversation(first, second, prompt), conversation(summary, prompt), conversation(summary, prompt, first, second)},
		"first folded":      {conversation(first, second), conversation(first, second, prompt), conversation(summary, second, prompt), conversation(summary, first, second, prompt)},
		"none folded":       {conversation(first, second), conversation(prompt, first, second), conversation(summary, first, second), conversation(summary, first, second)},
		"joined":            {conversation(first, second), conversation(prompt, first, joined), conversation(summary, joined), conversation(summary, first, joined)},
		"same words":        {conversation(first, again), conversation(prompt, first, again), conversation(summary, again), conversation(summary, first, again)},
		"answered":          {conversation(first), conversation(prompt, first, reply, prompt), conversation(summary, prompt), conversation(summary, prompt)},
		"answered and kept": {conversation(first, second), conversation(prompt, first, reply, second), conversation(summary, first, reply, second), conversation(summary, first, reply, second)},
		"one answered":      {conversation(first, second), conversation(prompt, first, reply, second), conversation(summary), conversation(summary, second)},
		"answered, same":    {conversation(first, again), conversation(prompt, first, reply, again), conversation(summary, reply, again), conversation(summary, reply, again)},
		"answered earlier":  {conversation(first, second), conversation(summary, second), conversation(summary), conversation(summary, second)},
	} {
		got, _ := json.Marshal((&operatorTurns{turns: tc.turns}).unfold(tc.messages, tc.compacted))
		want, _ := json.Marshal(tc.want)
		if string(got) != string(want) {
			t.Errorf("%s:\n got %s\nwant %s", name, got, want)
		}
	}
}
