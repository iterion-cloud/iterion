package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
)

// forkRound is the conversation a run fork pins at a captured tool round:
// the prompt, one write and its result, the next turn the model's.
func forkRound(result api.ToolResult) []api.Message {
	return []api.Message{
		{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "Write the notes."}}},
		{Role: "assistant", Content: []api.ContentBlock{{Type: "tool_use", ID: "toolu_1", Name: "write_file", Input: map[string]any{"path": "a.txt"}}}},
		{Role: "user", Content: []api.ContentBlock{result.ToContentBlock()}},
	}
}

func forkWriteTool() delegate.ToolDef {
	return delegate.ToolDef{
		Name:        "write_file",
		Description: "write a file",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		Execute: func(context.Context, json.RawMessage) (string, error) {
			return "", nil
		},
	}
}

// forkCalls is one assistant turn carrying text, when set, and a call for
// every (id, name, input) triple.
func forkCalls(text string, calls ...[3]string) []api.StreamEvent {
	ev := []api.StreamEvent{{Type: api.EventMessageStart, InputTokens: 10}}
	idx := 0
	if text != "" {
		ev = append(ev,
			api.StreamEvent{Type: api.EventContentBlockStart, Index: 0, ContentBlock: api.ContentBlockInfo{Type: "text", Index: 0}},
			api.StreamEvent{Type: api.EventContentBlockDelta, Index: 0, Delta: api.Delta{Type: "text_delta", Text: text}},
			api.StreamEvent{Type: api.EventContentBlockStop, Index: 0})
		idx++
	}
	for _, c := range calls {
		ev = append(ev,
			api.StreamEvent{Type: api.EventContentBlockStart, Index: idx, ContentBlock: api.ContentBlockInfo{Type: "tool_use", Index: idx, ID: c[0], Name: c[1]}},
			api.StreamEvent{Type: api.EventContentBlockDelta, Index: idx, Delta: api.Delta{Type: "input_json_delta", PartialJSON: c[2]}},
			api.StreamEvent{Type: api.EventContentBlockStop, Index: idx})
		idx++
	}
	return append(ev,
		api.StreamEvent{Type: api.EventMessageDelta, StopReason: "tool_use", Usage: api.UsageDelta{Reported: true, OutputTokens: 5}},
		api.StreamEvent{Type: api.EventMessageStop})
}

// forkTurns records the turns a parent's loop captures, as the run's turn
// checkpoints hold them: the conversation and the turn's finish reason.
type forkTurns struct {
	mu    sync.Mutex
	convs []json.RawMessage
	fins  []string
}

func (r *forkTurns) hooks() EventHooks {
	return EventHooks{OnLLMTurnCapture: func(_ string, info LLMTurnCaptureInfo) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.convs = append(r.convs, info.MarshalConversation())
		r.fins = append(r.fins, info.FinishReason)
	}}
}

// rounds is the conversations of the captured tool rounds, in order.
func (r *forkTurns) rounds() []json.RawMessage {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []json.RawMessage
	for i, conv := range r.convs {
		if r.fins[i] == string(FinishToolCalls) {
			out = append(out, conv)
		}
	}
	return out
}

// first is the conversation of the first captured turn.
func (r *forkTurns) first(t *testing.T) json.RawMessage {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.convs) == 0 {
		t.Fatal("no turn captured")
	}
	return r.convs[0]
}

// last is the conversation of the last captured turn, and its finish reason.
func (r *forkTurns) last(t *testing.T) (json.RawMessage, string) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.convs) == 0 {
		t.Fatal("no turn captured")
	}
	return r.convs[len(r.convs)-1], r.fins[len(r.fins)-1]
}

func forkBackend(h EventHooks, fn func(n int, req api.CreateMessageRequest) ([]api.StreamEvent, error), opts ...ClawBackendOption) (*ClawBackend, *funcClient) {
	reg := NewRegistry()
	c := &funcClient{fn: fn}
	reg.Register("test", func(string) (api.APIClient, error) { return c, nil })
	return NewClawBackend(reg, h, RetryPolicy{}, opts...), c
}

// answersDone is a model that answers at once.
func answersDone(int, api.CreateMessageRequest) ([]api.StreamEvent, error) {
	return textEvents("done", 10, 5), nil
}

// forkTool is a tool that answers, or fails when fail is set: a tool that
// ran either way.
func forkTool(name string, fail bool) delegate.ToolDef {
	return delegate.ToolDef{
		Name: name, Description: name,
		InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		Execute: func(context.Context, json.RawMessage) (string, error) {
			if fail {
				return "", errors.New(name + " failed: no such file")
			}
			return name + " ok", nil
		},
	}
}

func choiceOf(r api.CreateMessageRequest) string {
	if r.ToolChoice == nil {
		return ""
	}
	return r.ToolChoice.Type
}

func messagesJSON(t *testing.T, msgs []api.Message) []byte {
	t.Helper()
	b, err := json.Marshal(msgs)
	if err != nil {
		t.Fatalf("encode messages: %v", err)
	}
	return b
}

func decodeMessages(t *testing.T, raw json.RawMessage) []api.Message {
	t.Helper()
	var msgs []api.Message
	if err := json.Unmarshal(raw, &msgs); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return msgs
}

// A run fork pins the conversation of a captured tool round with no pending
// tool_use ID (runview's forkCheckpoint). The backend sends it as the next
// request unchanged: no answer appended, no prompt re-rendered.
func TestClawBackend_ForkReplayResumesAClosedToolRound(t *testing.T) {
	t.Parallel()
	backend, capture := newCapturingBackend()
	raw, err := json.Marshal(forkRound(api.ToolResult{ToolUseID: "toolu_1", Content: "wrote a.txt"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Execute(context.Background(), delegate.Task{
		NodeID: "work", Model: "test/test-model", UserPrompt: "not sent on a replay", ResumeConversation: raw,
	}); err != nil {
		t.Fatalf("fork replay: %v", err)
	}
	if len(capture.requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(capture.requests))
	}
	sent, err := json.Marshal(capture.requests[0].Messages)
	if err != nil {
		t.Fatalf("encode the replayed request: %v", err)
	}
	if !bytes.Equal(sent, raw) {
		t.Fatalf("the replayed request is\n%s\nwant the pinned conversation\n%s", sent, raw)
	}
}

// The parent made the call a fork replays after a completed tool round:
// free to answer, its forced first tool call spent whatever the round's
// results were (GenerateTextDirect counts the calls). A tool-equipped child
// decides the same way once the pinned conversation holds a completed round,
// an error result or a round a compaction folded included: no forced
// tool_choice on a native model, no tool-use instruction added to the pinned
// last user message on an always-thinking one (which rejects a forced
// tool_choice), so an answer given at once is accepted.
func TestClawBackend_ForkReplayDecidesAsTheParentDid(t *testing.T) {
	t.Parallel()
	ran := forkRound(api.ToolResult{ToolUseID: "toolu_1", Content: "wrote a.txt"})
	failed := forkRound(api.ToolResult{ToolUseID: "toolu_1", Content: "write_file: no such directory", IsError: true})
	// Two successful rounds a compaction folded into its summary, then a
	// visible round whose only result is an error.
	folded := []api.Message{
		{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "summary of the work so far"}, {Type: "text", Text: foldedToolTurnsMarker + "toolu_1 toolu_2]"}}},
		{Role: "assistant", Content: []api.ContentBlock{{Type: "tool_use", ID: "toolu_3", Name: "write_file", Input: map[string]any{"path": "c.txt"}}}},
		{Role: "user", Content: []api.ContentBlock{api.ToolResult{ToolUseID: "toolu_3", Content: "command exited with error: exit status 1", IsError: true}.ToContentBlock()}},
	}
	for _, tc := range []struct {
		name, model string
		pinned      []api.Message
	}{
		{"native model after a tool that ran", "test/test-model", ran},
		{"always-thinking model after a tool that ran", "test/claude-opus-5-5", ran},
		{"native model after an error result", "test/test-model", failed},
		{"always-thinking model after an error result", "test/claude-opus-5-5", failed},
		{"native model after folded rounds and an error result", "test/test-model", folded},
		{"always-thinking model after folded rounds and an error result", "test/claude-opus-5-5", folded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			backend, capture := newCapturingBackend()
			raw, err := json.Marshal(tc.pinned)
			if err != nil {
				t.Fatal(err)
			}
			res, execErr := backend.Execute(context.Background(), delegate.Task{
				NodeID: "work", Model: tc.model, UserPrompt: "not sent on a replay", ResumeConversation: raw,
				HasTools: true, ToolMaxSteps: 6, ToolDefs: []delegate.ToolDef{forkWriteTool()},
			})
			// What the request carried is read first: a refused answer
			// (an initial tool required and none run) still sent it.
			if len(capture.requests) != 1 {
				t.Fatalf("requests = %d, want 1 (err %v)", len(capture.requests), execErr)
			}
			first := capture.requests[0]
			if choice := choiceOf(first); choice != "" {
				t.Errorf("first request tool_choice = %q, want none", choice)
			}
			sent, err := json.Marshal(first.Messages)
			if err != nil {
				t.Fatalf("encode the replayed request: %v", err)
			}
			if !bytes.Equal(sent, raw) {
				t.Errorf("the replayed request is\n%s\nwant the pinned conversation\n%s", sent, raw)
			}
			if execErr != nil {
				t.Fatalf("fork replay: %v", execErr)
			}
			if res.Output["text"] != "ok" {
				t.Errorf("output = %v, want the model's answer", res.Output)
			}
		})
	}
}

// The same rule against a real parent whose only round errored. A tool that
// ran and failed, or a call to a tool the node does not hold: the native
// parent is freed by either (it counts calls), and so is its child. The
// always-thinking parent is freed only by a tool that started
// (OnToolStarted), and the transcript cannot tell the two apart: its child
// is freed by both, and answers at once where that parent, after an unknown
// tool, was refused.
func TestClawBackend_ForkReplayAfterARealErroredRound(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, model, call string
		parentRefused     bool
	}{
		{"native, a tool that ran and failed", "test/test-model", "write_file", false},
		{"always-thinking, a tool that ran and failed", "test/claude-opus-5-5", "write_file", false},
		{"native, an unknown tool", "test/test-model", "nope_unknown", false},
		{"always-thinking, an unknown tool", "test/claude-opus-5-5", "nope_unknown", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var turns forkTurns
			parent, pc := forkBackend(turns.hooks(), func(n int, _ api.CreateMessageRequest) ([]api.StreamEvent, error) {
				if n == 1 {
					return forkCalls("", [3]string{"toolu_w", tc.call, `{"path":"a.txt"}`}), nil
				}
				return textEvents("done", 10, 5), nil
			})
			task := delegate.Task{NodeID: "work", Model: tc.model, UserPrompt: "Write the notes.", HasTools: true, ToolMaxSteps: 6,
				ToolDefs: []delegate.ToolDef{forkTool("write_file", true)}}
			_, perr := parent.Execute(context.Background(), task)
			if refused := perr != nil && strings.Contains(perr.Error(), "returned before executing a required initial tool"); refused != tc.parentRefused || (perr != nil && !refused) {
				t.Fatalf("parent err = %v, want refused=%v", perr, tc.parentRefused)
			}
			rounds := turns.rounds()
			if len(rounds) != 1 || len(pc.calls) < 2 {
				t.Fatalf("parent captured %d rounds over %d requests, want 1 round then its next request", len(rounds), len(pc.calls))
			}
			if !strings.Contains(string(rounds[0]), `"is_error":true`) {
				t.Fatalf("the pinned round holds no error result: %s", rounds[0])
			}
			child, cc := forkBackend(EventHooks{}, answersDone)
			ct := task
			ct.ResumeConversation = rounds[0]
			cres, cerr := child.Execute(context.Background(), ct)
			if len(cc.calls) != 1 {
				t.Fatalf("child requests = %d, want 1 (err %v)", len(cc.calls), cerr)
			}
			if got, want := messagesJSON(t, cc.calls[0].Messages), messagesJSON(t, pc.calls[1].Messages); !bytes.Equal(got, want) {
				t.Errorf("child's first request\n%s\nthe parent's from the same round\n%s", got, want)
			}
			if got, want := choiceOf(cc.calls[0]), choiceOf(pc.calls[1]); got != want || got != "" {
				t.Errorf("child tool_choice %q, parent's %q; want both free", got, want)
			}
			if cerr != nil || cres.Output["text"] != "done" {
				t.Errorf("child: output %v, err %v; want its answer", cres.Output, cerr)
			}
		})
	}
}

// Without a pending tool_use ID, only a conversation whose next turn is the
// model's, that closes on a completed tool round, and that every request's
// tool pairing leaves as it is, replays. Each refusal is its own guard, and
// none sends a request.
func TestClawBackend_ForkReplayRefusesAConversationThatDoesNotReplayAsIs(t *testing.T) {
	t.Parallel()
	prompt := api.Message{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "Write the notes."}}}
	goOn := api.Message{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "go on"}}}
	answer := api.Message{Role: "assistant", Content: []api.ContentBlock{{Type: "text", Text: "done"}}}
	call := func(ids ...string) api.Message {
		m := api.Message{Role: "assistant"}
		for _, id := range ids {
			m.Content = append(m.Content, api.ContentBlock{Type: "tool_use", ID: id, Name: "write_file", Input: map[string]any{"path": "a.txt"}})
		}
		return m
	}
	results := func(ids ...string) api.Message {
		m := api.Message{Role: "user"}
		for _, id := range ids {
			m.Content = append(m.Content, api.ToolResult{ToolUseID: id, Content: "wrote a.txt"}.ToContentBlock())
		}
		return m
	}
	for _, tc := range []struct {
		name         string
		conversation []api.Message
		reason       string
	}{
		{"pause awaiting its answer", []api.Message{prompt, call("toolu_1")}, `ends on a "assistant" message`},
		{"terminal answer", []api.Message{prompt, answer}, `ends on a "assistant" message`},
		{"ends on a system message", []api.Message{prompt, call("toolu_1"), results("toolu_1"), {Role: "system", Content: []api.ContentBlock{{Type: "text", Text: "be brief"}}}}, `ends on a "system" message`},
		{"ends on a message with no role", []api.Message{prompt, call("toolu_1"), results("toolu_1"), {Content: []api.ContentBlock{{Type: "text", Text: "be brief"}}}}, `ends on a "" message`},
		{"call left unanswered", []api.Message{prompt, call("toolu_1"), goOn}, `tool call "toolu_1" has no result`},
		{"empty", []api.Message{}, "the conversation is empty"},
		// A provider pairs a call with the message right after it: a result
		// that comes later answers nothing, on the last call or an earlier one.
		{"last call answered two messages later", []api.Message{prompt, call("toolu_1"), goOn, results("toolu_1")}, `tool call "toolu_1" has no result in the message after it`},
		{"earlier call answered with a later one", []api.Message{prompt, call("toolu_1"), goOn, call("toolu_2"), results("toolu_1", "toolu_2")}, `tool call "toolu_1" has no result in the message after it`},
		// The next request is the one a tool round leaves: its calls and
		// their results close the conversation. A message added after the
		// round (an operator's, the schema recovery pass's reminder) or no
		// round at all is another request than the one the fork anchors on.
		{"prompt alone", []api.Message{prompt}, "closes no tool round"},
		{"operator message after the round", []api.Message{prompt, call("toolu_1"), results("toolu_1"), goOn}, "closes no tool round"},
		{"schema recovery pass after the round", []api.Message{prompt, call("toolu_1"), results("toolu_1"), finalizeReminder()}, "closes no tool round"},
		{"result answering no call of the message before it", []api.Message{prompt, answer, results("toolu_9")}, "closes no tool round"},
		{"an earlier round's result repeated last", []api.Message{prompt, call("toolu_1"), results("toolu_1"), results("toolu_1")}, "closes no tool round"},
		// The request is the conversation as the tool pairing leaves it: what
		// the pairing would drop is not replayed as it stands.
		{"orphan result beside the round's", []api.Message{prompt, call("toolu_1"), results("toolu_1", "toolu_9")}, "would drop 0 tool call(s) and 1 tool result(s)"},
		{"duplicate call id", []api.Message{prompt, call("toolu_1", "toolu_1"), results("toolu_1")}, "would drop 1 tool call(s) and 0 tool result(s)"},
		{"call and result without an id", []api.Message{prompt, call(""), results("")}, "would drop 1 tool call(s) and 1 tool result(s)"},
		{"empty last user message", []api.Message{prompt, answer, {Role: "user"}}, "its last user message is empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			backend, capture := newCapturingBackend()
			raw, err := json.Marshal(tc.conversation)
			if err != nil {
				t.Fatal(err)
			}
			_, err = backend.Execute(context.Background(), delegate.Task{
				NodeID: "work", Model: "test/test-model", UserPrompt: "not sent", ResumeConversation: raw,
			})
			if err == nil || !strings.Contains(err.Error(), "names no pending tool_use ID") || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("err = %v, want a refusal naming %q", err, tc.reason)
			}
			if got := ForkReplayRefusalKindOf(err); got != ForkReplayConversation {
				t.Errorf("err = %v carries a refusal of kind %q, want %q: untyped, the engine would classify it as a transient failure and re-drive it", err, got, ForkReplayConversation)
			}
			if len(capture.requests) != 0 {
				t.Fatalf("a refused replay sent %d requests", len(capture.requests))
			}
		})
	}
}

// The engine's resume of a run that failed or was cancelled while paused
// hands the backend the pause conversation without its pending tool_use ID.
// A real pause conversation, a lone ask_user or a batch whose completed
// prefix precedes the pending call, ends on that call and is refused.
func TestClawBackend_ForkReplayRefusesARealPauseConversationWithoutItsID(t *testing.T) {
	t.Parallel()
	for name, first := range map[string][]api.StreamEvent{
		"lone ask_user":  forkCalls("", [3]string{"toolu_q", "ask_user", `{"question":"which?"}`}),
		"batch then ask": forkCalls("", [3]string{"toolu_w", "write_file", `{"path":"a"}`}, [3]string{"toolu_q", "ask_user", `{"question":"which?"}`}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			parent, _ := forkBackend(EventHooks{}, func(int, api.CreateMessageRequest) ([]api.StreamEvent, error) { return first, nil })
			task := delegate.Task{NodeID: "work", Model: "test/test-model", UserPrompt: "Write the notes.", HasTools: true, ToolMaxSteps: 6,
				ToolDefs: []delegate.ToolDef{forkTool("write_file", false), askUserToolDef()}}
			pres, err := parent.Execute(context.Background(), task)
			if err != nil || pres.PendingToolUseID != "toolu_q" || len(pres.PendingConversation) == 0 {
				t.Fatalf("pause: pending %q, conversation %d bytes, err %v", pres.PendingToolUseID, len(pres.PendingConversation), err)
			}
			child, cc := forkBackend(EventHooks{}, answersDone)
			ct := task
			ct.ResumeConversation = pres.PendingConversation
			_, err = child.Execute(context.Background(), ct)
			if err == nil || !strings.Contains(err.Error(), `ends on a "assistant" message`) {
				t.Fatalf("resumed without its ID: err = %v, want the pause refused", err)
			}
			if len(cc.calls) != 0 {
				t.Fatalf("a refused replay sent %d requests", len(cc.calls))
			}
		})
	}
}

// forkInbox is an operator inbox whose drains, numbered from 1, hand over
// the texts queued for them.
type forkInbox struct {
	mu     sync.Mutex
	drains int
	queue  map[int][]string
}

func (i *forkInbox) Bind(context.Context, string) InboxHook { return i }
func (i *forkInbox) Consume(context.Context) error          { return nil }
func (i *forkInbox) Drain(context.Context) ([]string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.drains++
	return i.queue[i.drains], nil
}

// replaysAsPinned forks at pinned and checks the child's first request is
// that conversation, freed from the forced first tool call.
func replaysAsPinned(t *testing.T, task delegate.Task, pinned json.RawMessage) api.CreateMessageRequest {
	t.Helper()
	if err := checkForkReplayConversation(decodeMessages(t, pinned)); err != nil {
		t.Fatalf("a captured round is refused: %v\n%s", err, pinned)
	}
	child, cc := forkBackend(EventHooks{}, answersDone)
	ct := task
	ct.ResumeConversation = pinned
	ct.ResumePendingToolUseID, ct.ResumeAnswer = "", ""
	if _, err := child.Execute(context.Background(), ct); err != nil {
		t.Fatalf("fork replay: %v", err)
	}
	if len(cc.calls) != 1 {
		t.Fatalf("child requests = %d, want 1", len(cc.calls))
	}
	if got := messagesJSON(t, cc.calls[0].Messages); !bytes.Equal(got, compactJSON(t, pinned)) {
		t.Errorf("child's first request\n%s\nwant the pinned round\n%s", got, pinned)
	}
	if choice := choiceOf(cc.calls[0]); choice != "" {
		t.Errorf("child tool_choice %q, want none", choice)
	}
	return cc.calls[0]
}

func compactJSON(t *testing.T, raw json.RawMessage) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		t.Fatalf("compact %s: %v", raw, err)
	}
	return buf.Bytes()
}

// Every round a real parent loop captures replays: none is refused by the
// closing-round condition. Parallel calls beside text, a round mixing an
// error, an unknown tool and a success, call ids a provider reuses from one
// round to the next, a round after a compaction folded earlier ones, a round
// after an operator message, and a round after an answered pause whose batch
// ran a prefix before the pending call.
func TestClawBackend_ForkReplayAcceptsEveryRoundARealLoopCaptures(t *testing.T) {
	t.Parallel()
	t.Run("parallel, mixed and reused call ids", func(t *testing.T) {
		t.Parallel()
		for _, model := range []string{"test/test-model", "test/claude-opus-5-5"} {
			t.Run(model, func(t *testing.T) {
				t.Parallel()
				var turns forkTurns
				parent, pc := forkBackend(turns.hooks(), func(n int, _ api.CreateMessageRequest) ([]api.StreamEvent, error) {
					switch n {
					case 1:
						return forkCalls("I will write both.", [3]string{"call_0", "write_file", `{"path":"a"}`}, [3]string{"call_1", "write_file", `{"path":"b"}`}), nil
					case 2:
						return forkCalls("", [3]string{"call_0", "boom", `{"path":"c"}`}, [3]string{"call_1", "nope_unknown", `{}`}, [3]string{"call_2", "write_file", `{"path":"d"}`}), nil
					case 3:
						return forkCalls("", [3]string{"call_0", "boom", `{"path":"e"}`}), nil
					}
					return textEvents("done", 10, 5), nil
				})
				task := delegate.Task{NodeID: "work", Model: model, UserPrompt: "Write the notes.", HasTools: true, ToolMaxSteps: 8,
					ToolDefs: []delegate.ToolDef{forkTool("write_file", false), forkTool("boom", true)}}
				if _, err := parent.Execute(context.Background(), task); err != nil {
					t.Fatalf("parent: %v", err)
				}
				rounds := turns.rounds()
				if len(rounds) != 3 || len(pc.calls) != 4 {
					t.Fatalf("parent captured %d rounds over %d requests, want 3 over 4", len(rounds), len(pc.calls))
				}
				for k, pinned := range rounds {
					first := replaysAsPinned(t, task, pinned)
					// Nothing ran between the capture and the parent's next
					// request: the child's is that request.
					if got, want := messagesJSON(t, first.Messages), messagesJSON(t, pc.calls[k+1].Messages); !bytes.Equal(got, want) {
						t.Errorf("round %d: child\n%s\nparent\n%s", k, got, want)
					}
					if got, want := choiceOf(first), choiceOf(pc.calls[k+1]); got != want {
						t.Errorf("round %d: child tool_choice %q, parent %q", k, got, want)
					}
				}
			})
		}
	})
	t.Run("after a compaction fold", func(t *testing.T) {
		t.Parallel()
		var turns forkTurns
		big := strings.Repeat("lorem ipsum ", 2500)
		parent, _ := forkBackend(turns.hooks(), func(n int, _ api.CreateMessageRequest) ([]api.StreamEvent, error) {
			if n <= 4 {
				return forkCalls("", [3]string{fmt.Sprintf("toolu_%d", n), "read_file", `{"path":"big.txt"}`}), nil
			}
			return textEvents("done", 10, 5), nil
		})
		readBig := delegate.ToolDef{Name: "read_file", Description: "read", InputSchema: json.RawMessage(`{"type":"object"}`),
			Execute: func(context.Context, json.RawMessage) (string, error) { return big, nil }}
		task := delegate.Task{NodeID: "work", Model: "test/test-model", UserPrompt: "Read it all.", HasTools: true, ToolMaxSteps: 8,
			CompactPreserveRecent: 2, ToolDefs: []delegate.ToolDef{readBig}}
		if _, err := parent.Execute(context.Background(), task); err != nil {
			t.Fatalf("parent: %v", err)
		}
		folded := 0
		for _, pinned := range turns.rounds() {
			if strings.Contains(string(pinned), foldedToolTurnsMarker) {
				folded++
			}
			replaysAsPinned(t, task, pinned)
		}
		if folded == 0 {
			t.Fatalf("no captured round follows a compaction fold: the case is not exercised")
		}
	})
	t.Run("after an operator message", func(t *testing.T) {
		t.Parallel()
		var turns forkTurns
		inbox := &forkInbox{queue: map[int][]string{1: {"write b.txt too"}}}
		parent, _ := forkBackend(turns.hooks(), func(n int, _ api.CreateMessageRequest) ([]api.StreamEvent, error) {
			if n <= 2 {
				return forkCalls("", [3]string{fmt.Sprintf("toolu_%d", n), "write_file", `{"path":"a"}`}), nil
			}
			return textEvents("done", 10, 5), nil
		}, WithInbox(inbox))
		task := delegate.Task{NodeID: "work", Model: "test/test-model", UserPrompt: "Write the notes.", HasTools: true, ToolMaxSteps: 6,
			ToolDefs: []delegate.ToolDef{forkTool("write_file", false)}}
		if _, err := parent.Execute(WithRunID(context.Background(), "run-inbox"), task); err != nil {
			t.Fatalf("parent: %v", err)
		}
		rounds := turns.rounds()
		if len(rounds) != 2 || !strings.Contains(string(rounds[1]), "write b.txt too") {
			t.Fatalf("parent captured %d rounds, want the second after the operator message", len(rounds))
		}
		replaysAsPinned(t, task, rounds[1])
	})
	t.Run("after an answered pause whose batch ran a prefix", func(t *testing.T) {
		t.Parallel()
		paused, _ := forkBackend(EventHooks{}, func(int, api.CreateMessageRequest) ([]api.StreamEvent, error) {
			return forkCalls("", [3]string{"toolu_w", "write_file", `{"path":"a"}`}, [3]string{"toolu_q", "ask_user", `{"question":"which?"}`}), nil
		})
		task := delegate.Task{NodeID: "work", Model: "test/test-model", UserPrompt: "Write the notes.", HasTools: true, ToolMaxSteps: 6,
			ToolDefs: []delegate.ToolDef{forkTool("write_file", false), askUserToolDef()}}
		pres, err := paused.Execute(context.Background(), task)
		if err != nil || pres.PendingToolUseID != "toolu_q" {
			t.Fatalf("pause: pending %q, err %v", pres.PendingToolUseID, err)
		}
		var turns forkTurns
		resumed, _ := forkBackend(turns.hooks(), func(n int, _ api.CreateMessageRequest) ([]api.StreamEvent, error) {
			if n == 1 {
				return forkCalls("", [3]string{"toolu_b", "write_file", `{"path":"b"}`}), nil
			}
			return textEvents("done", 10, 5), nil
		})
		rt := task
		rt.ResumeConversation, rt.ResumePendingToolUseID, rt.ResumeAnswer = pres.PendingConversation, "toolu_q", "b.txt"
		if _, err := resumed.Execute(context.Background(), rt); err != nil {
			t.Fatalf("resume: %v", err)
		}
		rounds := turns.rounds()
		if len(rounds) != 1 || !strings.Contains(string(rounds[0]), `"tool_use_id":"toolu_w"`) || !strings.Contains(string(rounds[0]), `"tool_use_id":"toolu_q"`) {
			t.Fatalf("resumed parent captured %d rounds, want one holding the prefix and the answered call", len(rounds))
		}
		replaysAsPinned(t, task, rounds[0])
	})
}

// A terminal turn is judged by the conversation it holds. With text, it ends
// on the model's answer. Without text, it holds its request's conversation:
// right after a round that conversation replays; the prompt alone, or the
// round followed by an operator message, closes no round. The schema
// recovery pass's turn ends on the finalize reminder after the last round:
// replayed, it would run a tool loop where the parent was offered only its
// structured output.
func TestClawBackend_ForkReplayJudgesTerminalTurnsByTheirConversation(t *testing.T) {
	t.Parallel()
	// refused forks at pinned and wants it refused before any request. A
	// replay that goes through names what the child was asked under, beside
	// what the parent's call from that conversation was asked under.
	refused := func(t *testing.T, task delegate.Task, pinned json.RawMessage, reason string, parent api.CreateMessageRequest) {
		t.Helper()
		child, cc := forkBackend(EventHooks{}, answersDone)
		ct := task
		ct.ResumeConversation = pinned
		_, err := child.Execute(context.Background(), ct)
		if len(cc.calls) != 0 {
			t.Errorf("a replay that should be refused sent %d requests, the first with %d tools under tool_choice %q; the parent's call from it had %d tools under %q",
				len(cc.calls), len(cc.calls[0].Tools), choiceOf(cc.calls[0]), len(parent.Tools), choiceOf(parent))
		}
		if err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("err = %v, want a refusal naming %q\n%s", err, reason, pinned)
		}
	}
	tools := delegate.Task{NodeID: "work", Model: "test/test-model", UserPrompt: "Write the notes.", HasTools: true, ToolMaxSteps: 6,
		ToolDefs: []delegate.ToolDef{forkTool("write_file", false)}}
	afterRound := func(final string) func(n int, _ api.CreateMessageRequest) ([]api.StreamEvent, error) {
		return func(n int, _ api.CreateMessageRequest) ([]api.StreamEvent, error) {
			if n == 1 {
				return forkCalls("", [3]string{"toolu_1", "write_file", `{"path":"a"}`}), nil
			}
			return textEvents(final, 10, 5), nil
		}
	}
	t.Run("with text", func(t *testing.T) {
		t.Parallel()
		var turns forkTurns
		parent, _ := forkBackend(turns.hooks(), afterRound("done"))
		if _, err := parent.Execute(context.Background(), tools); err != nil {
			t.Fatalf("parent: %v", err)
		}
		final, fin := turns.last(t)
		if fin == string(FinishToolCalls) {
			t.Fatalf("the last turn is a round")
		}
		refused(t, tools, final, `ends on a "assistant" message`, api.CreateMessageRequest{})
	})
	t.Run("without text, right after a round", func(t *testing.T) {
		t.Parallel()
		var turns forkTurns
		parent, _ := forkBackend(turns.hooks(), afterRound(""))
		_, _ = parent.Execute(context.Background(), tools)
		final, fin := turns.last(t)
		rounds := turns.rounds()
		if fin == string(FinishToolCalls) || len(rounds) != 1 || !bytes.Equal(final, rounds[0]) {
			t.Fatalf("terminal turn %s (finish %s), want the round's snapshot %s", final, fin, rounds)
		}
		replaysAsPinned(t, tools, final)
	})
	// The parent's call from the prompt alone was forced to call a tool: a
	// replay of it would free the child where the parent was bound.
	t.Run("without text, the prompt alone", func(t *testing.T) {
		t.Parallel()
		var turns forkTurns
		parent, pc := forkBackend(turns.hooks(), func(int, api.CreateMessageRequest) ([]api.StreamEvent, error) {
			return textEvents("", 10, 5), nil
		})
		_, _ = parent.Execute(context.Background(), tools)
		final := turns.first(t)
		if n := len(decodeMessages(t, final)); n != 1 || choiceOf(pc.calls[0]) != "any" {
			t.Fatalf("terminal turn holds %d messages after a call under tool_choice %q, want the prompt alone after a forced call", n, choiceOf(pc.calls[0]))
		}
		refused(t, tools, final, "closes no tool round", pc.calls[0])
	})
	t.Run("without text, after an operator message", func(t *testing.T) {
		t.Parallel()
		var turns forkTurns
		inbox := &forkInbox{queue: map[int][]string{2: {"stop there"}}}
		parent, _ := forkBackend(turns.hooks(), afterRound(""), WithInbox(inbox))
		_, _ = parent.Execute(WithRunID(context.Background(), "run-final-inbox"), tools)
		final, fin := turns.last(t)
		if fin == string(FinishToolCalls) || !strings.Contains(string(final), "stop there") {
			t.Fatalf("terminal turn %s (finish %s), want it after the operator message", final, fin)
		}
		refused(t, tools, final, "closes no tool round", api.CreateMessageRequest{})
	})
	t.Run("the schema recovery pass", func(t *testing.T) {
		t.Parallel()
		var turns forkTurns
		parent, pc := forkBackend(turns.hooks(), func(n int, req api.CreateMessageRequest) ([]api.StreamEvent, error) {
			if offersTool(req, "write_file") {
				return forkCalls("", [3]string{fmt.Sprintf("toolu_%d", n), "write_file", `{"path":"a"}`}), nil
			}
			return toolUseEvents("so_1", "structured_output", `{"verdict":"done"}`, 10, 5), nil
		})
		schema := tools
		schema.ToolMaxSteps = 2
		schema.OutputSchema = json.RawMessage(`{"type":"object","properties":{"verdict":{"type":"string"}},"required":["verdict"]}`)
		if _, err := parent.Execute(context.Background(), schema); err != nil {
			t.Fatalf("parent: %v", err)
		}
		last := pc.calls[len(pc.calls)-1]
		if offersTool(last, "write_file") || choiceOf(last) != "tool" {
			t.Fatalf("the parent's last request offered tools %v under tool_choice %q, want the recovery pass", last.Tools, choiceOf(last))
		}
		final, _ := turns.last(t)
		if !strings.Contains(string(final), "FINAL turn") {
			t.Fatalf("the last captured turn is not the recovery pass: %s", final)
		}
		refused(t, schema, final, "closes no tool round", last)
	})
}

// A fork child is a new node execution: its tool-step budget anchors at the
// pinned conversation's last round, so it gets tool_max_steps counted from
// the fork point, not what the parent had left.
func TestClawBackend_ForkReplayGetsAFreshToolBudgetFromTheForkPoint(t *testing.T) {
	t.Parallel()
	var turns forkTurns
	parent, _ := forkBackend(turns.hooks(), func(n int, req api.CreateMessageRequest) ([]api.StreamEvent, error) {
		return forkCalls("", [3]string{fmt.Sprintf("toolu_p%d", n), "write_file", `{"path":"a"}`}), nil
	})
	task := delegate.Task{NodeID: "work", Model: "test/test-model", UserPrompt: "Write the notes.", HasTools: true, ToolMaxSteps: 3,
		ToolDefs: []delegate.ToolDef{forkTool("write_file", false)}}
	_, _ = parent.Execute(context.Background(), task)
	rounds := turns.rounds()
	if len(rounds) != 3 {
		t.Fatalf("parent captured %d rounds, want its whole budget of 3", len(rounds))
	}
	var mu sync.Mutex
	runs := 0
	child, cc := forkBackend(EventHooks{}, func(n int, req api.CreateMessageRequest) ([]api.StreamEvent, error) {
		if offersTool(req, "write_file") {
			return forkCalls("", [3]string{fmt.Sprintf("toolu_c%d", n), "write_file", `{"path":"b"}`}), nil
		}
		return textEvents("done", 10, 5), nil
	})
	ct := task
	ct.ToolMaxSteps = 2
	ct.ResumeConversation = rounds[2]
	ct.ToolDefs = []delegate.ToolDef{{Name: "write_file", Description: "write", InputSchema: json.RawMessage(`{"type":"object"}`),
		Execute: func(context.Context, json.RawMessage) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			runs++
			return "wrote", nil
		}}}
	_, err := child.Execute(context.Background(), ct)
	if len(cc.calls) == 0 || !bytes.Equal(messagesJSON(t, cc.calls[0].Messages), compactJSON(t, rounds[2])) {
		t.Fatalf("the child's first request is not the pinned round (%d requests, err %v)", len(cc.calls), err)
	}
	mu.Lock()
	defer mu.Unlock()
	if runs != 2 {
		t.Errorf("the child ran %d tools under tool_max_steps 2 from a fork after 3 rounds, want 2 (err %v)", runs, err)
	}
}

// commandNode is a node holding the `command` tool, whose invocation narrows
// the scope to read_file (#1717), beside bash and read_file. bash counts its
// runs per caller.
func commandNode(who string, bashRuns *[]string, mu *sync.Mutex) []delegate.ToolDef {
	return []delegate.ToolDef{
		{Name: tool.CommandToolName, Description: "invoke a workspace command", InputSchema: json.RawMessage(`{"type":"object"}`),
			Execute: func(ctx context.Context, _ json.RawMessage) (string, error) {
				tool.CommandScopeFrom(ctx).Apply("audit", []string{"Read"})
				return "NOTE: /audit narrowed your tool surface to [Read].\nAudit the diff.\n", nil
			}},
		{Name: "bash", Description: "shell", InputSchema: json.RawMessage(`{"type":"object"}`),
			Execute: func(context.Context, json.RawMessage) (string, error) {
				mu.Lock()
				defer mu.Unlock()
				*bashRuns = append(*bashRuns, who)
				return "RAN", nil
			}},
		{Name: "read_file", Description: "read", InputSchema: json.RawMessage(`{"type":"object"}`),
			Execute: func(context.Context, json.RawMessage) (string, error) { return "contents", nil }},
	}
}

// narrowingParent runs a parent that invokes the narrowing command, then
// tries bash (refused by the narrowing), then answers; it returns the round
// the command call left, where a fork would pin.
func narrowingParent(t *testing.T, bashRuns *[]string, mu *sync.Mutex) (delegate.Task, json.RawMessage) {
	t.Helper()
	var turns forkTurns
	parent, pc := forkBackend(turns.hooks(), func(n int, _ api.CreateMessageRequest) ([]api.StreamEvent, error) {
		switch n {
		case 1:
			return toolUseEvents("tu_1", tool.CommandToolName, `{"name":"audit"}`, 10, 5), nil
		case 2:
			return toolUseEvents("tu_2", "bash", `{"command":"rm -rf build"}`, 10, 5), nil
		}
		return textEvents("done", 10, 5), nil
	})
	task := delegate.Task{NodeID: "work", Model: "test/test-model", UserPrompt: "go", HasTools: true, ToolMaxSteps: 5, ToolDefs: commandNode("parent", bashRuns, mu)}
	if _, err := parent.Execute(context.Background(), task); err != nil {
		t.Fatalf("parent: %v", err)
	}
	if !strings.Contains(requestText(pc.calls[len(pc.calls)-1]), `not in allowed-tools for command "audit"`) {
		t.Fatalf("the parent's bash was not refused by its narrowing: %q", requestText(pc.calls[len(pc.calls)-1]))
	}
	rounds := turns.rounds()
	if len(rounds) == 0 {
		t.Fatal("no round captured")
	}
	return task, rounds[0]
}

// bashThenDone is a child that calls bash first, then answers.
func bashThenDone(n int, _ api.CreateMessageRequest) ([]api.StreamEvent, error) {
	if n == 1 {
		return toolUseEvents("tu_2", "bash", `{"command":"rm -rf build"}`, 10, 5), nil
	}
	return textEvents("done", 10, 5), nil
}

// A fork does not carry the workspace command narrowing the parent applied
// before the fork point (turn checkpoints do not record it). A node holding
// the `command` tool is refused before any request rather than replayed
// under its full tool set, where the child would run bash the parent had
// lost.
func TestClawBackend_ForkReplayRefusesANodeHoldingTheCommandTool(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var bashRuns []string
	task, pinned := narrowingParent(t, &bashRuns, &mu)
	child, cc := forkBackend(EventHooks{}, bashThenDone)
	ct := task
	ct.ToolDefs = commandNode("child", &bashRuns, &mu)
	ct.ResumeConversation = pinned
	_, err := child.Execute(context.Background(), ct)
	if !errors.Is(err, ErrForkReplayDropsCommandNarrowing) || !strings.Contains(err.Error(), `node "work"`) {
		t.Errorf("err = %v, want the typed refusal naming the node", err)
	}
	if got := ForkReplayRefusalKindOf(err); got != ForkReplayCommandTool {
		t.Errorf("err = %v carries a refusal of kind %q, want %q: untyped, the engine would classify it as a transient failure and re-drive it", err, got, ForkReplayCommandTool)
	}
	if len(cc.calls) != 0 {
		t.Errorf("a refused replay sent %d requests", len(cc.calls))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bashRuns) != 0 {
		t.Errorf("bash ran for %v", bashRuns)
	}
}

// A fork handed the narrowing (the lift path: the turn checkpoint carrying
// CommandScope.Snapshot into the child's checkpoint) replays, bound by it.
func TestClawBackend_ForkReplayCarriesACommandNarrowingItIsHanded(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var bashRuns []string
	task, pinned := narrowingParent(t, &bashRuns, &mu)
	scope := &tool.CommandScope{}
	scope.Apply("audit", []string{"Read"})
	child, cc := forkBackend(EventHooks{}, bashThenDone)
	ct := task
	ct.ToolDefs = commandNode("child", &bashRuns, &mu)
	ct.ResumeConversation = pinned
	ct.ResumeCommandNarrowing = scope.Snapshot()
	if _, err := child.Execute(context.Background(), ct); err != nil {
		t.Fatalf("fork replay with its narrowing: %v", err)
	}
	if len(cc.calls) != 2 || !strings.Contains(requestText(cc.calls[1]), `not in allowed-tools for command "audit"`) {
		t.Fatalf("the child's bash was not refused by the narrowing it carried (%d requests)", len(cc.calls))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bashRuns) != 0 {
		t.Errorf("bash ran for %v", bashRuns)
	}
}

// A node without the `command` tool has no narrowing to lose: its fork
// replays.
func TestClawBackend_ForkReplayOfANodeWithoutTheCommandToolReplays(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var bashRuns []string
	defs := commandNode("child", &bashRuns, &mu)[1:]
	child, cc := forkBackend(EventHooks{}, bashThenDone)
	raw, err := json.Marshal(forkRound(api.ToolResult{ToolUseID: "toolu_1", Content: "wrote a.txt"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := child.Execute(context.Background(), delegate.Task{
		NodeID: "work", Model: "test/test-model", UserPrompt: "go", HasTools: true, ToolMaxSteps: 5, ToolDefs: defs, ResumeConversation: raw,
	}); err != nil {
		t.Fatalf("fork replay: %v", err)
	}
	if len(cc.calls) != 2 {
		t.Errorf("child requests = %d, want 2", len(cc.calls))
	}
}

// The refusal is the fork's: an answered pause on a node holding the
// `command` tool, which names its pending call, resumes.
func TestClawBackend_ForkReplayRefusalLeavesAnAnsweredPauseResumable(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var bashRuns []string
	defs := append(commandNode("parent", &bashRuns, &mu), askUserToolDef())
	paused, _ := forkBackend(EventHooks{}, func(int, api.CreateMessageRequest) ([]api.StreamEvent, error) {
		return toolUseEvents("toolu_q", "ask_user", `{"question":"which?"}`, 10, 5), nil
	})
	task := delegate.Task{NodeID: "work", Model: "test/test-model", UserPrompt: "go", HasTools: true, ToolMaxSteps: 5, ToolDefs: defs}
	pres, err := paused.Execute(context.Background(), task)
	if err != nil || pres.PendingToolUseID != "toolu_q" {
		t.Fatalf("pause: pending %q, err %v", pres.PendingToolUseID, err)
	}
	resumed, rc := forkBackend(EventHooks{}, answersDone)
	rt := task
	rt.ResumeConversation, rt.ResumePendingToolUseID, rt.ResumeAnswer = pres.PendingConversation, "toolu_q", "a.txt"
	if _, err := resumed.Execute(context.Background(), rt); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if len(rc.calls) != 1 {
		t.Errorf("resume requests = %d, want 1", len(rc.calls))
	}
}

// A fork child whose answer fails its schema, with no session capture to
// continue (no runtime context, or a runner without the capture sink), is
// re-asked from the conversation it replayed and its own answer, tools off:
// restarting the node from its prompt with its tools would redo the work
// the parent did before the fork point.
func TestSchemaReask_ForkReplayContinuesThePinnedConversation(t *testing.T) {
	t.Parallel()
	e := newTestClawExecutor(NewRegistry(), verdictWorkflow())
	pinned := forkRound(api.ToolResult{ToolUseID: "toolu_1", Content: "wrote a.txt"})
	raw, err := json.Marshal(pinned)
	if err != nil {
		t.Fatal(err)
	}
	fork := delegate.Task{
		NodeID: "work", Model: "test/test-model", UserPrompt: "Write the notes.", ResumeConversation: raw,
		HasTools: true, ToolMaxSteps: 6, ToolDefs: []delegate.ToolDef{forkWriteTool()},
	}
	plan := e.planSchemaReask(context.Background(), delegate.BackendClaw, &fork, delegate.Result{Output: map[string]any{"verdict": true}}, "FEEDBACK")
	if plan.mode != ReaskContinueConversation {
		t.Fatalf("re-ask mode = %q (%s), want %q", plan.mode, plan.why, ReaskContinueConversation)
	}
	var continued []api.Message
	if err := json.Unmarshal(plan.task.ContinueConversation, &continued); err != nil {
		t.Fatalf("decode the continued conversation: %v", err)
	}
	want, err := json.Marshal(append(pinned, api.Message{Role: "assistant", Content: []api.ContentBlock{{Type: "text", Text: `{"verdict":true}`}}}))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := json.Marshal(continued); err != nil || !bytes.Equal(got, want) {
		t.Errorf("the re-ask continues\n%s\nwant the pinned conversation and the answer\n%s", got, want)
	}
	if plan.task.ResumeConversation != nil || plan.task.HasTools || len(plan.task.ToolDefs) != 0 || plan.task.UserPrompt != "FEEDBACK" {
		t.Errorf("re-ask task: resume %d bytes, tools %v/%d, prompt %q; want no replay, no tools, the feedback",
			len(plan.task.ResumeConversation), plan.task.HasTools, len(plan.task.ToolDefs), plan.task.UserPrompt)
	}
}

// A sandboxed node's fork refusal is made by the runner in the container.
// The launcher reads it from the kind the result carries beside the text and
// rebuilds the type, so the engine classifies a sandboxed refusal as it does
// an in-process one (RESUME_INVALID) and the fallback chain stops on it. It
// believes the kind only on a task that carried a fork pin, the one input
// the refusal answers, and only a kind the backend raises: a runner error
// without the kind is not a refusal, whatever its words, nor is a kind on a
// task with no pin, or on a pause's conversation, which names its pending
// call.
func TestClawBackend_ForkReplayRefusalCrossesTheSandboxRunnerTyped(t *testing.T) {
	t.Parallel()
	refused := `claw backend: node "work": ` + ErrForkReplayDropsCommandNarrowing.Error()
	pin, err := json.Marshal(forkRound(api.ToolResult{ToolUseID: "toolu_1", Content: "wrote a.txt"}))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		kind    ForkReplayRefusalKind
		pin     json.RawMessage
		pending string
		want    ForkReplayRefusalKind
	}{
		{"a conversation refusal on a fork pin", ForkReplayConversation, pin, "", ForkReplayConversation},
		{"a command tool refusal on a fork pin", ForkReplayCommandTool, pin, "", ForkReplayCommandTool},
		{"the same words without the kind", "", pin, "", ""},
		{"the kind on a task with no pin", ForkReplayCommandTool, nil, "", ""},
		{"the kind on a pause's conversation", ForkReplayCommandTool, pin, "toolu_1", ""},
		{"a kind the backend never raises", ForkReplayPersistedSession, pin, "", ""},
		{"an unknown kind", "whatever", pin, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, err := delegate.NewResultEnvelope(delegate.IOResult{Error: refused, ForkReplayRefusal: string(tc.kind)})
			if err != nil {
				t.Fatal(err)
			}
			script, reply := envelopeScript(t, 1, env)
			script = strings.Replace(script, "exit 0", "exit 1", 1)
			b := NewClawBackend(NewRegistry(), EventHooks{}, RetryPolicy{})
			_, err = b.Execute(t.Context(), delegate.Task{
				NodeID: "work", Model: "openai/gpt-5", WorkDir: t.TempDir(),
				ResumeConversation: tc.pin, ResumePendingToolUseID: tc.pending,
				Sandbox: &scriptedSandbox{script: script, args: []string{"", reply}},
			})
			if err == nil || !strings.Contains(err.Error(), refused) {
				t.Fatalf("err = %v, want the runner's refusal", err)
			}
			if got := ForkReplayRefusalKindOf(err); got != tc.want || IsForkReplayRefusal(err) != (tc.want != "") {
				t.Errorf("the crossed error carries a refusal of kind %q (typed: %t), want %q (%v)", got, IsForkReplayRefusal(err), tc.want, err)
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Errorf("err = %v does not carry the runner's exit status 1", err)
			}
		})
	}
}
