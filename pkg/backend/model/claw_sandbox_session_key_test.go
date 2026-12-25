package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
)

// dispatchBound is one budget for seed preparation, runner I/O and cleanup.
// A timeout alone cannot tell a slow compaction from a stuck abort (#3405).
const dispatchBound = 300 * time.Second

// A session slot is ONE conversation two nodes share. Across the sandbox
// boundary the host holds it: the mirror of the runner's capture writes it,
// the next crossing's pre-spawn seed reads it. Both address it by the task's
// session key, so what the first node said is what the second node's runner
// replays — and nothing is left under the bare node id, a key no other site
// writes and the one a schema re-ask can mistake for the answer it is
// re-asking about.
func TestSandboxSessionMirrorAndSeedShareTheTasksSessionKey(t *testing.T) {
	t.Parallel()
	const runID = "run-1"
	for _, tc := range []struct {
		name  string
		slot  string
		first string
		next  string
	}{
		{name: "an explicit slot, two nodes", slot: "assistant_conversation", first: "draft", next: "revise"},
		{name: "no slot: the node id is the key", slot: "", first: "copi", next: "copi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newNodeSessionStore()
			ctx := withRuntimeContext(context.Background(), runID, store)
			b := newTestClawBackend()

			first := delegate.Task{NodeID: tc.first, SessionSlot: tc.slot, Model: "openai/gpt-5"}
			snapshot := mustMarshalMessages(t, []api.Message{{
				Role:    "user",
				Content: []api.ContentBlock{{Type: "text", Text: "the-first-nodes-turn"}},
			}})
			handler, _ := b.multiplexerHandler(ctx, first, sessionSeed{}, newCrossingApprovalState())
			handler.OnSessionCapture(snapshot)

			if got := store.load(runID, taskSessionKey(first)); len(got) == 0 {
				t.Fatalf("the runner's capture did not land under the task's session key %q — the slot's conversation never accumulates on the host", taskSessionKey(first))
			}
			if tc.slot != "" {
				if got := store.load(runID, tc.first); len(got) != 0 {
					t.Errorf("the mirror also wrote the bare node id %q: an entry no other site writes, which a schema re-ask can serve as the answer it is re-asking about", tc.first)
				}
			}

			// The next crossing on the same slot: the pre-spawn seed must
			// send that conversation ahead of the task envelope.
			next := delegate.Task{NodeID: tc.next, SessionSlot: tc.slot, Model: "openai/gpt-5", WorkDir: t.TempDir()}
			env := firstDispatchedEnvelope(t, b, ctx, next)
			if env.Type != delegate.EnvelopeSessionReplay {
				t.Fatalf("the runner's first envelope is %q, want %q — the next crossing is spawned with none of the slot's conversation", env.Type, delegate.EnvelopeSessionReplay)
			}
			if !strings.Contains(string(env.Data), "the-first-nodes-turn") {
				t.Fatalf("the session_replay envelope does not carry the captured turn: %s", env.Data)
			}
		})
	}
}

// A schema re-ask replays the conversation the backend captured under the
// task's session key. For a slot node the bare node id is not that key and
// nothing writes it: anything found there is residue from an earlier
// crossing, never the answer being re-asked about.
func TestCompletedClawConversation_ReadsOnlyTheTasksSessionKey(t *testing.T) {
	t.Parallel()
	const runID = "run-1"
	stale := []api.Message{{
		Role:    "assistant",
		Content: []api.ContentBlock{{Type: "text", Text: "an-earlier-crossing"}},
	}}
	slotted := []api.Message{{
		Role:    "assistant",
		Content: []api.ContentBlock{{Type: "text", Text: "this-nodes-answer"}},
	}}

	t.Run("residue under the bare node id is not the answer", func(t *testing.T) {
		store := newNodeSessionStore()
		store.save(runID, "copi", stale)
		ctx := withRuntimeContext(context.Background(), runID, store)
		e := NewClawExecutor(NewRegistry(), &ir.Workflow{})
		task := &delegate.Task{NodeID: "copi", SessionSlot: "assistant_conversation"}
		if got := e.completedClawConversation(ctx, task, delegate.Result{}); got != nil {
			t.Fatalf("the re-ask replayed %s — a transcript stored under the bare node id, not this slot's conversation", got)
		}
	})

	t.Run("the slot's own conversation is the answer", func(t *testing.T) {
		store := newNodeSessionStore()
		store.save(runID, "assistant_conversation", slotted)
		ctx := withRuntimeContext(context.Background(), runID, store)
		e := NewClawExecutor(NewRegistry(), &ir.Workflow{})
		task := &delegate.Task{NodeID: "copi", SessionSlot: "assistant_conversation"}
		got := e.completedClawConversation(ctx, task, delegate.Result{})
		if !strings.Contains(string(got), "this-nodes-answer") {
			t.Fatalf("the re-ask replayed %s, want the slot's captured conversation", got)
		}
	})
}

// CompactAndRetry shrinks the conversation the next attempt replays. The
// store holds that conversation under the node's session key, so Compact —
// handed only a node id by the recovery dispatcher — resolves the key from
// the workflow. Keyed by the bare node id it finds nothing for a slot node,
// reports "nothing to compact", and the retry replays the whole
// pre-overflow history again.
func TestClawExecutorCompact_FindsASlotNodesConversation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		node ir.Node
		key  string
	}{
		{
			name: "a persisted node with an explicit slot",
			node: &ir.AgentNode{
				BaseNode:  ir.BaseNode{ID: "copi"},
				LLMFields: ir.LLMFields{Backend: delegate.BackendClaw, Model: "openai/gpt-5"},
				Session:   ir.SessionPersist, SessionSlot: "assistant_conversation",
			},
			key: "assistant_conversation",
		},
		{
			name: "a node without a slot",
			node: &ir.AgentNode{
				BaseNode:  ir.BaseNode{ID: "copi"},
				LLMFields: ir.LLMFields{Backend: delegate.BackendClaw, Model: "openai/gpt-5"},
			},
			key: "copi",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := NewClawExecutor(NewRegistry(), &ir.Workflow{Nodes: map[string]ir.Node{"copi": tc.node}})
			msgs := make([]api.Message, 0, 20)
			for range 20 {
				msgs = append(msgs, api.Message{
					Role:    "user",
					Content: []api.ContentBlock{{Type: "text", Text: largePadding()}},
				})
			}
			e.sessions.save("run-1", tc.key, msgs)

			if err := e.Compact(WithRunID(context.Background(), "run-1"), "copi"); err != nil {
				t.Fatalf("Compact: %v — the recovery path found no conversation to shrink under %q", err, tc.key)
			}
			if got := e.sessions.load("run-1", tc.key); len(got) >= 20 {
				t.Fatalf("the conversation under %q still holds %d messages — the retry replays the whole pre-overflow history", tc.key, len(got))
			}
		})
	}
}

// dispatchTiming reports the intervals between the two observable Command
// calls. The first is requested after sessionSeedForCrossing. The second
// sweeps the node session after the runner has ended. A delayed timeout
// reader must ignore milestones that came after the timer fired.
func (s *taskCaptureSandbox) dispatchTiming(start, end time.Time) string {
	runner := s.runner.Load()
	if runner == nil || runner.After(end) {
		return fmt.Sprintf("preparation (includes session seed)=%s, runner command not reached", end.Sub(start))
	}
	cleanup := s.cleanup.Load()
	if cleanup == nil || cleanup.After(end) {
		return fmt.Sprintf("preparation=%s, runner command and I/O=%s, cleanup not reached", runner.Sub(start), end.Sub(*runner))
	}
	return fmt.Sprintf("preparation=%s, runner command and I/O=%s, cleanup=%s", runner.Sub(start), cleanup.Sub(*runner), end.Sub(*cleanup))
}

func TestSandboxDispatchTimingUsesThePhaseAtExpiry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := &taskCaptureSandbox{}
		start := time.Now()
		// Record both commands before inspecting the earlier deadlines,
		// as when the timeout reader was itself starved of CPU.
		time.Sleep(3 * time.Second)
		s.Command(t.Context(), []string{"iterion", "__claw-runner"}, sandbox.ExecOpts{})
		time.Sleep(2 * time.Second)
		s.Command(t.Context(), []string{"sh", "-c", "iterion-node-session"}, sandbox.ExecOpts{})
		for _, tc := range []struct {
			after time.Duration
			want  string
		}{
			{time.Second, "runner command not reached"},
			{4 * time.Second, "runner command and I/O=1s, cleanup not reached"},
			{6 * time.Second, "preparation=3s, runner command and I/O=2s, cleanup=1s"},
		} {
			if got := s.dispatchTiming(start, start.Add(tc.after)); !strings.Contains(got, tc.want) {
				t.Errorf("at %s got %q, want %q", tc.after, got, tc.want)
			}
		}
	})
}

type dispatchResult struct {
	end time.Time
	err error
}

// A busy test goroutine can wake with both the result and timer ready.
// Judge the return time recorded by the dispatcher, even if select picked
// the timer. A missing result and a late one both miss the same deadline.
func awaitDispatch(done <-chan dispatchResult, deadline time.Time) dispatchResult {
	var result dispatchResult
	select {
	case result = <-done:
	case <-time.After(time.Until(deadline)):
		select {
		case result = <-done:
		default:
		}
	}
	if result.end.After(deadline) {
		return dispatchResult{}
	}
	return result
}

func TestSandboxDispatchDelayedReader(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		done := make(chan dispatchResult, 1)
		// Exercise both choices of select when the reader wakes late.
		for range 64 {
			deadline := time.Now().Add(dispatchBound)
			done <- dispatchResult{end: deadline}
			time.Sleep(dispatchBound + time.Second)
			if awaitDispatch(done, deadline).end.IsZero() {
				t.Fatal("discarded an on-time return")
			}
		}
		deadline := time.Now().Add(-time.Nanosecond)
		done <- dispatchResult{end: time.Now()}
		if !awaitDispatch(done, deadline).end.IsZero() {
			t.Error("accepted a late return")
		}
		if !awaitDispatch(done, deadline).end.IsZero() {
			t.Error("accepted a dispatch that never returned")
		}
	})
}

func boundedSandboxDispatch(ctx context.Context, b *ClawBackend, task delegate.Task) (time.Time, dispatchResult) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan dispatchResult, 1)
	start := time.Now()
	go func() {
		_, err := b.executeViaSandboxRunner(ctx, task)
		done <- dispatchResult{time.Now(), err}
	}()
	return start, awaitDispatch(done, start.Add(dispatchBound))
}

// firstDispatchedLine drives the real sandbox dispatch under one bound.
// The runner keeps the first envelope and never answers. A captured line
// alone is insufficient: the launcher must also return from Kill and Wait.
func firstDispatchedLine(t *testing.T, b *ClawBackend, ctx context.Context, task delegate.Task) []byte {
	t.Helper()
	s := &taskCaptureSandbox{path: filepath.Join(t.TempDir(), "first.ndjson")}
	task.Sandbox = s
	start, result := boundedSandboxDispatch(ctx, b, task)
	if result.end.IsZero() {
		t.Fatalf("dispatch bound of %s expired: %s", dispatchBound, s.dispatchTiming(start, start.Add(dispatchBound)))
	}
	t.Logf("dispatch timing: %s", s.dispatchTiming(start, result.end))
	if result.err == nil {
		t.Fatal("a runner that never answers must fail the dispatch")
	}
	if s.cleanup.Load() == nil {
		t.Fatal("dispatch returned without requesting the node session sweep")
	}
	line, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatalf("read what the runner received: %v", err)
	}
	return line
}

func firstDispatchedEnvelope(t *testing.T, b *ClawBackend, ctx context.Context, task delegate.Task) delegate.Envelope {
	t.Helper()
	line := firstDispatchedLine(t, b, ctx, task)
	var env delegate.Envelope
	if err := json.Unmarshal(line, &env); err != nil {
		t.Fatalf("decode the runner's %d-byte first envelope: %v", len(line), err)
	}
	return env
}

func mustMarshalMessages(t *testing.T, msgs []api.Message) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(msgs)
	if err != nil {
		t.Fatalf("marshal messages: %v", err)
	}
	return raw
}

// The recovery dispatcher hands Compact a node id and reports back what it
// found. An empty store is not a failure, but it is not a compaction
// either: the run log already says compact_and_retry was chosen, so the
// sentinel names the ADDRESS that held nothing — for a slot node that is
// the slot, not the node id the dispatcher knows it by.
func TestClawExecutorCompact_NamesTheKeyItFoundEmpty(t *testing.T) {
	t.Parallel()
	e := NewClawExecutor(NewRegistry(), &ir.Workflow{Nodes: map[string]ir.Node{"copi": &ir.AgentNode{
		BaseNode:  ir.BaseNode{ID: "copi"},
		LLMFields: ir.LLMFields{Backend: delegate.BackendClaw, Model: "openai/gpt-5"},
		Session:   ir.SessionPersist, SessionSlot: "assistant_conversation",
	}}})
	err := e.Compact(WithRunID(context.Background(), "run-1"), "copi")
	if !errors.Is(err, ErrCompactionUnsupported) {
		t.Fatalf("Compact over an empty store = %v, want ErrCompactionUnsupported", err)
	}
	if !strings.Contains(err.Error(), `"assistant_conversation"`) {
		t.Errorf("the reported gap does not name the key it found empty: %v — the operator cannot tell which address was consulted", err)
	}
}
