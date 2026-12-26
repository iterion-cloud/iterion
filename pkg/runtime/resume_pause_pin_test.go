package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A failure resume that meets a pause's checkpoint — the pause cancelled or
// parked, its interaction gone — does not hand the restart node the pause's
// conversation: it ends on the call awaiting the operator's answer, which
// only the pause path answers, and handed on without that call it is a
// conversation claw refuses as a run fork's replay. The command narrowing
// and the stranding fact qualify the conversation and go with it: the run
// from the prompt is a fresh crossing whose captures join the session. The
// session id stands on its own and still reaches the node.
func TestResumeFromFailure_APauseConversationIsNotPinned(t *testing.T) {
	for _, tc := range []struct {
		name      string
		sessionID string
	}{
		{"with a session", "sess-42"},
		{"without a session", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := &ir.Workflow{
				Name:  "resume_pause_pin",
				Entry: "step_a",
				Nodes: map[string]ir.Node{
					"step_a": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step_a"}},
					"step_b": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "step_b"}},
					"done":   &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
				},
				Edges:   []*ir.Edge{{From: "step_a", To: "step_b"}, {From: "step_b", To: "done"}},
				Schemas: map[string]*ir.Schema{},
				Prompts: map[string]*ir.Prompt{},
				Vars:    map[string]*ir.Var{},
				Loops:   map[string]*ir.Loop{},
			}
			s := tmpStore(t)
			ctx := context.Background()
			const runID = "run-pause-pin"
			if _, err := s.CreateRun(ctx, runID, "resume_pause_pin", nil); err != nil {
				t.Fatalf("CreateRun: %v", err)
			}
			cp := &store.Checkpoint{
				NodeID:                  "step_b",
				Outputs:                 map[string]map[string]any{"step_a": {"result": "ok"}},
				BackendName:             delegate.BackendClaw,
				BackendConversation:     json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"hi"}]},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_ask","name":"ask_user","input":{}}]}]`),
				BackendPendingToolUseID: "toolu_ask",
				BackendCommandNarrowing: json.RawMessage(`{"allowed":["read_file"]}`),
				BackendSessionID:        tc.sessionID,
				BackendSessionStranded:  true,
			}
			if err := s.FailRunResumable(ctx, runID, cp, "cancelled while paused", ""); err != nil {
				t.Fatalf("FailRunResumable: %v", err)
			}
			var in map[string]any
			exec := newStubExecutor()
			exec.on("step_b", func(input map[string]any) (map[string]any, error) {
				in = input
				return map[string]any{"result": "b"}, nil
			})
			if err := New(wf, s, exec).Resume(ctx, runID, nil); err != nil {
				t.Fatalf("Resume: %v", err)
			}
			if in == nil {
				t.Fatal("step_b never executed")
			}
			for _, key := range []string{delegate.ResumeConversationKey, delegate.ResumeCommandNarrowingKey} {
				if v, has := in[key]; has {
					t.Errorf("the restart node was handed the pause's %s without its pending call: %s", key, v)
				}
			}
			if got, has := in[delegate.SessionIDKey]; (tc.sessionID != "") != has || (has && got != tc.sessionID) {
				t.Errorf("restart node session id = %v (present: %t), want %q", got, has, tc.sessionID)
			}
			if got, has := in[delegate.ResumeSessionStrandedKey]; has {
				t.Errorf("restart node was handed the pause's stranding fact: input[%q] = %v, want it absent: the run from the prompt is a fresh crossing whose captures join the session", delegate.ResumeSessionStrandedKey, got)
			}
		})
	}
}

// A pause raised through the interaction protocol (the model's own
// `_needs_interaction` output: no ask_user call, so no conversation and no
// pending call) can still come from a stranded crossing, which stamps
// SessionStranded on it. Cancelled, then resumed, the node runs again from
// its prompt as a fresh crossing: the stranding fact, which qualifies a
// handed-on conversation, does not reach it, with or without a session id.
func TestResumeFromFailure_AStrandedPauseWithoutAConversationIsNotStranded(t *testing.T) {
	for _, sessionID := range []string{"", "sess-1"} {
		t.Run("session="+sessionID, func(t *testing.T) {
			wf := interactionWorkflow(ir.InteractionHuman)
			s := tmpStore(t)
			ctx := context.Background()
			const runID = "run-protocol-pause-stranded"
			calls := 0
			var rerun map[string]any
			exec := newStubExecutor()
			exec.on("worker", func(input map[string]any) (map[string]any, error) {
				calls++
				if calls == 1 {
					return nil, &model.ErrNeedsInteraction{
						NodeID:          "worker",
						Questions:       map[string]any{"env": "Which env?"},
						Backend:         delegate.BackendClaw,
						SessionID:       sessionID,
						SessionStranded: true,
					}
				}
				rerun = input
				return map[string]any{"text": "ok"}, nil
			})
			if err := New(wf, s, exec).Run(ctx, runID, nil); !errors.Is(err, ErrRunPaused) {
				t.Fatalf("Run: want paused, got %v", err)
			}
			r, err := s.LoadRun(ctx, runID)
			if err != nil {
				t.Fatal(err)
			}
			if cp := r.Checkpoint; cp == nil || !cp.BackendSessionStranded || len(cp.BackendConversation) != 0 || cp.BackendPendingToolUseID != "" {
				t.Fatalf("pause checkpoint = %+v, want a stranded claw pause with no conversation and no pending call", cp)
			}
			if err := s.UpdateRunStatus(ctx, runID, store.RunStatusCancelled, ""); err != nil {
				t.Fatalf("cancel: %v", err)
			}
			if err := New(wf, s, exec).Resume(ctx, runID, nil); err != nil {
				t.Fatalf("Resume: %v", err)
			}
			if rerun == nil {
				t.Fatal("worker never ran again")
			}
			if got, has := rerun[delegate.ResumeSessionStrandedKey]; has {
				t.Errorf("the re-run from the prompt was handed the pause's stranding fact: input[%q] = %v, want it absent", delegate.ResumeSessionStrandedKey, got)
			}
			if got, has := rerun[delegate.SessionIDKey]; (sessionID != "") != has || (has && got != sessionID) {
				t.Errorf("re-run session id = %v (present: %t), want %q", got, has, sessionID)
			}
		})
	}
}
