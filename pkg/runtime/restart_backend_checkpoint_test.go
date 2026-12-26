package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func restartCheckpointState() *runState {
	return &runState{budget: newSharedBudget(&ir.Budget{}, nil)}
}

func TestRestartBackendCheckpointCarriesPinUntilNodeCompletion(t *testing.T) {
	rs := restartCheckpointState()
	seed := &store.Checkpoint{
		NodeID:                  "work",
		BackendConversation:     json.RawMessage(`[{"role":"user"}]`),
		BackendCommandNarrowing: json.RawMessage(`{"allowed":["read_file"]}`),
		BackendSessionID:        "session-1",
		BackendSessionStranded:  true,
	}
	pinBackendRehydration(rs, seed)
	// Execution has consumed its one in-memory injection.
	rs.resumeBackend = resumeBackendState{}
	cp := buildCheckpoint(rs, "work")
	if !bytes.Equal(cp.BackendConversation, seed.BackendConversation) ||
		!bytes.Equal(cp.BackendCommandNarrowing, seed.BackendCommandNarrowing) ||
		cp.BackendSessionID != seed.BackendSessionID || !cp.BackendSessionStranded {
		t.Errorf("restart checkpoint pin: conversation=%d bytes, narrowing=%d bytes, session present=%t, stranded=%t", len(cp.BackendConversation), len(cp.BackendCommandNarrowing), cp.BackendSessionID != "", cp.BackendSessionStranded)
	}
	if downstream := buildCheckpoint(rs, "next"); len(downstream.BackendConversation) != 0 || downstream.BackendSessionID != "" || downstream.BackendSessionStranded {
		t.Errorf("downstream checkpoint inherited work's pin: conversation=%d bytes, session present=%t, stranded=%t", len(downstream.BackendConversation), downstream.BackendSessionID != "", downstream.BackendSessionStranded)
	}
	branch := cloneRunStateForBranch(rs)
	if carried := buildCheckpoint(branch, "work"); !bytes.Equal(carried.BackendConversation, seed.BackendConversation) {
		t.Errorf("branch clone lost the restart pin: conversation=%d bytes", len(carried.BackendConversation))
	}
}

func TestRestartBackendCheckpointDoesNotRevivePendingPauseConversation(t *testing.T) {
	rs := restartCheckpointState()
	pinBackendRehydration(rs, &store.Checkpoint{
		NodeID:                  "work",
		BackendConversation:     json.RawMessage(`[{"role":"assistant"}]`),
		BackendPendingToolUseID: "pending-call",
		BackendCommandNarrowing: json.RawMessage(`{"allowed":["read_file"]}`),
		BackendSessionID:        "session-1",
		BackendSessionStranded:  true,
	})
	cp := buildCheckpoint(rs, "work")
	if len(cp.BackendConversation) != 0 || len(cp.BackendCommandNarrowing) != 0 || cp.BackendSessionStranded || cp.BackendSessionID != "session-1" {
		t.Errorf("failure resume revived a pending pause conversation: conversation=%d bytes, narrowing=%d bytes, session present=%t, stranded=%t", len(cp.BackendConversation), len(cp.BackendCommandNarrowing), cp.BackendSessionID != "", cp.BackendSessionStranded)
	}
}

func TestRestartBackendCheckpointDefersToDelegateHandoff(t *testing.T) {
	rs := restartCheckpointState()
	pinBackendRehydration(rs, &store.Checkpoint{
		NodeID:              "work",
		BackendConversation: json.RawMessage(`[{"role":"user","content":"old"}]`),
		BackendSessionID:    "old-session",
	})
	rs.delegateHandoffCheckpoint = &store.Checkpoint{
		NodeID:              "work",
		BackendConversation: json.RawMessage(`[{"role":"user","content":"handoff"}]`),
		BackendSessionID:    "handoff-session",
	}
	cp := buildCheckpoint(rs, "work")
	if !bytes.Equal(cp.BackendConversation, rs.delegateHandoffCheckpoint.BackendConversation) || cp.BackendSessionID != "handoff-session" {
		t.Errorf("delegate handoff lost precedence: conversation=%d bytes, handoff session=%t", len(cp.BackendConversation), cp.BackendSessionID == "handoff-session")
	}
}

func TestRestartBackendLoopVisitDoesNotReplayParentConversation(t *testing.T) {
	wf := &ir.Workflow{
		Name: "restart_backend_loop", Entry: "work",
		Nodes: map[string]ir.Node{
			"work":  &ir.AgentNode{BaseNode: ir.BaseNode{ID: "work"}},
			"judge": &ir.JudgeNode{BaseNode: ir.BaseNode{ID: "judge"}},
			"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{
			{From: "work", To: "judge"},
			{From: "judge", To: "done", Condition: "pass"},
			{From: "judge", To: "work", Condition: "pass", Negated: true, LoopName: "retry"},
		},
		Schemas: map[string]*ir.Schema{}, Prompts: map[string]*ir.Prompt{},
		Vars: map[string]*ir.Var{}, Loops: map[string]*ir.Loop{"retry": {Name: "retry", MaxIterations: 2}},
	}
	s := tmpStore(t)
	ctx := context.Background()
	const runID = "run-restart-backend-loop"
	if _, err := s.CreateRun(ctx, runID, wf.Name, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.FailRunResumable(ctx, runID, &store.Checkpoint{
		NodeID: "work", BackendConversation: json.RawMessage(`[{"role":"user"}]`),
	}, "restart work", ""); err != nil {
		t.Fatal(err)
	}
	var inputs []map[string]any
	exec := newStubExecutor()
	exec.on("work", func(in map[string]any) (map[string]any, error) {
		inputs = append(inputs, in)
		return map[string]any{"attempt": len(inputs)}, nil
	})
	exec.on("judge", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"pass": len(inputs) == 2}, nil
	})
	if err := New(wf, s, exec).Resume(ctx, runID, nil); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if len(inputs) != 2 {
		t.Fatalf("work visits = %d, want 2", len(inputs))
	}
	if _, ok := inputs[0][delegate.ResumeConversationKey]; !ok {
		t.Error("first visit lost the fork conversation")
	}
	if _, ok := inputs[1][delegate.ResumeConversationKey]; ok {
		t.Error("second visit replayed the parent's conversation")
	}
}

// A human node that answers itself completes like an agent: the checkpoint
// it writes once done no longer carries the restart pin a failure resume
// put on it.
func TestRestartBackendClearsWhenAnAutoAnsweredHumanNodeCompletes(t *testing.T) {
	wf := humanModeWorkflow(ir.InteractionLLMOrHuman)
	s := tmpStore(t)
	ctx := context.Background()
	const runID = "run-restart-backend-human"
	if _, err := s.CreateRun(ctx, runID, wf.Name, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.FailRunResumable(ctx, runID, &store.Checkpoint{
		NodeID:              "review",
		Outputs:             map[string]map[string]any{"analyze": {"summary": "small change"}},
		BackendConversation: json.RawMessage(`[{"role":"user"}]`),
		BackendSessionID:    "session-1",
	}, "restart review", ""); err != nil {
		t.Fatal(err)
	}
	exec := newStubExecutor()
	exec.on("review", func(_ map[string]any) (map[string]any, error) {
		return map[string]any{"approved": true, "reason": "small", "needs_human_input": false}, nil
	})
	integrated := false
	exec.on("integrate", func(_ map[string]any) (map[string]any, error) {
		integrated = true
		boundary, err := s.LoadRun(ctx, runID)
		if err != nil {
			t.Fatalf("load completed human node: %v", err)
		}
		if boundary.Checkpoint == nil || boundary.Checkpoint.NodeID != "review" {
			t.Fatalf("completed human node checkpoint = %+v, want review's", boundary.Checkpoint)
		}
		if len(boundary.Checkpoint.BackendConversation) != 0 || boundary.Checkpoint.BackendSessionID != "" {
			t.Errorf("completed human node kept the restart pin: conversation=%d bytes, session present=%t", len(boundary.Checkpoint.BackendConversation), boundary.Checkpoint.BackendSessionID != "")
		}
		return map[string]any{}, nil
	})
	if err := New(wf, s, exec).Resume(ctx, runID, nil); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if !integrated {
		t.Fatal("integrate never ran: the human node did not complete")
	}
}

// A recovery pause on the restart node keeps its pin, and the acknowledged
// re-execution replays it, as a failure resume would.
func TestRestartBackendRidesARecoveryPause(t *testing.T) {
	ctx := context.Background()
	st := tmpStore(t)
	wf := newRecoveryGateWorkflow()
	const runID = "run-restart-backend-recovery"
	if _, err := st.CreateRun(ctx, runID, wf.Name, nil); err != nil {
		t.Fatal(err)
	}
	conversation := json.RawMessage(`[{"role":"user","content":"the parent's tool already ran"}]`)
	if err := st.FailRunResumable(ctx, runID, &store.Checkpoint{NodeID: "agent_a", BackendConversation: conversation}, "fork child", ""); err != nil {
		t.Fatal(err)
	}
	var inputs []map[string]any
	exec := newStubExecutor()
	exec.on("agent_a", func(in map[string]any) (map[string]any, error) {
		inputs = append(inputs, in)
		if len(inputs) == 1 {
			return nil, &RuntimeError{Code: ErrCodeAuthFailed, Message: "credential expired"}
		}
		return map[string]any{"ok": true}, nil
	})
	eng := New(wf, st, exec, WithRecoveryDispatch(pauseForHumanOn(ErrCodeAuthFailed)))
	if err := eng.Resume(ctx, runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("first resume = %v, want the recovery pause", err)
	}
	paused, err := st.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if paused.Checkpoint == nil || !paused.Checkpoint.RecoveryPause {
		t.Fatalf("checkpoint = %+v, want a recovery pause", paused.Checkpoint)
	}
	if len(paused.Checkpoint.BackendConversation) == 0 || !sameJSON(t, paused.Checkpoint.BackendConversation, conversation) {
		t.Errorf("the recovery pause dropped the restart pin: conversation=%d bytes", len(paused.Checkpoint.BackendConversation))
	}
	if err := eng.Resume(ctx, runID, map[string]any{"acknowledge_recovery": "credential fixed"}); err != nil {
		t.Fatalf("acknowledged resume: %v", err)
	}
	if len(inputs) != 2 {
		t.Fatalf("agent_a executions = %d, want 2", len(inputs))
	}
	for i, in := range inputs {
		if _, ok := in[delegate.ResumeConversationKey]; !ok {
			t.Errorf("execution %d of agent_a was not handed the fork conversation", i+1)
		}
	}
}

// A recovery pause takes only the restart pin: a delegate handoff's
// conversation awaits a call the pause does not carry, so it stays off the
// pause as it was.
func TestARecoveryPauseCarriesNoHandoffConversation(t *testing.T) {
	ctx := context.Background()
	st := tmpStore(t)
	wf := newRecoveryGateWorkflow()
	const runID = "run-recovery-pause-handoff"
	if _, err := st.CreateRun(ctx, runID, wf.Name, nil); err != nil {
		t.Fatal(err)
	}
	eng := New(wf, st, newStubExecutor())
	rs := eng.newRunState(runID, nil)
	rs.ctx = ctx
	rs.delegateHandoffCheckpoint = &store.Checkpoint{
		NodeID:                  "agent_a",
		BackendConversation:     json.RawMessage(`[{"role":"assistant","content":"asks"}]`),
		BackendPendingToolUseID: "call-1",
		BackendSessionID:        "handoff-session",
	}
	if err := eng.doPause(rs, "agent_a", map[string]any{"acknowledge_recovery": "fix it"}, nil, pauseInfo{RecoveryPause: true, RecoveryCode: ErrCodeAuthFailed, Kind: store.InteractionKindRecovery}); err != nil {
		t.Fatalf("doPause: %v", err)
	}
	paused, err := st.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if cp := paused.Checkpoint; cp == nil || len(cp.BackendConversation) != 0 || cp.BackendSessionID != "" {
		t.Errorf("the recovery pause carried the handoff: %+v", cp)
	}
}

// A special dispatch never replays a pinned conversation: once it has
// handled the restart node, a later visit's checkpoint carries no pin.
func TestRestartBackendReleasedOnceASpecialDispatchHandlesTheNode(t *testing.T) {
	ctx := context.Background()
	st := tmpStore(t)
	wf := &ir.Workflow{
		Name: "restart_backend_router_loop", Entry: "route",
		Nodes: map[string]ir.Node{
			"route": &ir.RouterNode{BaseNode: ir.BaseNode{ID: "route"}, RouterMode: ir.RouterLLM},
			"work":  &ir.AgentNode{BaseNode: ir.BaseNode{ID: "work"}},
			"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
		},
		Edges: []*ir.Edge{
			{From: "route", To: "work"},
			{From: "work", To: "route", Condition: "again", LoopName: "retry"},
			{From: "work", To: "done", Condition: "again", Negated: true},
		},
		Schemas: map[string]*ir.Schema{}, Prompts: map[string]*ir.Prompt{}, Vars: map[string]*ir.Var{},
		Loops: map[string]*ir.Loop{"retry": {Name: "retry", MaxIterations: 2}},
	}
	const runID = "run-restart-backend-router"
	if _, err := st.CreateRun(ctx, runID, wf.Name, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.FailRunResumable(ctx, runID, &store.Checkpoint{NodeID: "route", BackendConversation: json.RawMessage(`[{"role":"user"}]`)}, "fork child", ""); err != nil {
		t.Fatal(err)
	}
	visits := 0
	exec := newStubExecutor()
	exec.on("route", func(_ map[string]any) (map[string]any, error) {
		visits++
		if visits == 2 {
			return nil, errors.New("the peer is down on the loop's second visit")
		}
		return map[string]any{"selected_route": "work"}, nil
	})
	exec.on("work", func(_ map[string]any) (map[string]any, error) { return map[string]any{"again": true}, nil })
	if err := New(wf, st, exec).Resume(ctx, runID, nil); err == nil {
		t.Fatal("the resume finished; want the second router visit to fail")
	}
	if visits != 2 {
		t.Fatalf("router visits = %d, want 2", visits)
	}
	failed, err := st.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if cp := failed.Checkpoint; cp == nil || cp.NodeID != "route" || len(cp.BackendConversation) != 0 {
		t.Errorf("the second router visit's failure checkpoint = %+v, want route's with no conversation", cp)
	}
}

// A node completed by an inline re-invocation, after an interaction answered
// in process, writes its completion checkpoint without the restart pin.
func TestRestartBackendClearsWhenAnInlineReinvocationCompletes(t *testing.T) {
	ctx := context.Background()
	st := tmpStore(t)
	wf := newRecoveryWorkflow()
	const runID = "run-restart-backend-inline"
	if _, err := st.CreateRun(ctx, runID, wf.Name, nil); err != nil {
		t.Fatal(err)
	}
	exec := newStubExecutor()
	exec.on("agent_a", func(_ map[string]any) (map[string]any, error) { return map[string]any{"ok": true}, nil })
	eng := New(wf, st, exec)
	rs := eng.newRunState(runID, nil)
	rs.ctx = ctx
	pinBackendRehydration(rs, &store.Checkpoint{NodeID: "agent_a", BackendConversation: json.RawMessage(`[{"role":"user"}]`)})
	// The first invocation consumed the one-shot injection.
	rs.resumeBackend = resumeBackendState{}
	ni := &model.ErrNeedsInteraction{NodeID: "agent_a", Questions: map[string]any{"question": "continue?"}}
	if err := eng.reInvokeBackend(ctx, rs, "agent_a", wf.Nodes["agent_a"], ni, map[string]any{"answer": "yes"}, 0, nil); err != nil {
		t.Fatalf("re-invoke: %v", err)
	}
	run, err := st.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Checkpoint == nil || len(run.Checkpoint.BackendConversation) != 0 {
		t.Errorf("the completed node's checkpoint kept the restart pin: %+v", run.Checkpoint)
	}
}

// forkRefusal is the typed refusal claw raises on a pinned replay it does not
// accept.
func forkRefusal() error {
	return &model.ForkReplayRefusal{Kind: model.ForkReplayConversation, Err: errors.New("replay refused")}
}

// seedRestartPin records a failed run whose checkpoint pins agent_a to a fork
// conversation.
func seedRestartPin(t *testing.T, st store.RunStore, runID, name string) {
	t.Helper()
	ctx := context.Background()
	if _, err := st.CreateRun(ctx, runID, name, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.FailRunResumable(ctx, runID, &store.Checkpoint{NodeID: "agent_a", BackendConversation: json.RawMessage(`[{"role":"user","content":"the parent's tool already ran"}]`)}, "fork child", ""); err != nil {
		t.Fatal(err)
	}
}

// A refusal that returns as the run stops, by a cancellation or the node's
// budget deadline, spends the pin all the same: the stop's checkpoint carries
// no conversation the backend already refused.
func TestRestartBackendRefusalUnderAStopLeavesNoPin(t *testing.T) {
	for _, stop := range []string{"cancellation", "budget deadline"} {
		t.Run(stop, func(t *testing.T) {
			base := context.Background()
			ctx, cancel := context.WithCancel(base)
			defer cancel()
			st := tmpStore(t)
			wf := newRecoveryGateWorkflow()
			if stop == "budget deadline" {
				wf.Budget = &ir.Budget{MaxDuration: "1s"}
			}
			const runID = "run-restart-backend-refused-stop"
			seedRestartPin(t, st, runID, wf.Name)
			exec := newStubExecutor()
			exec.on("agent_a", func(in map[string]any) (map[string]any, error) {
				if _, ok := in[delegate.ResumeConversationKey]; !ok {
					t.Error("agent_a was not handed the fork conversation")
				}
				if stop == "cancellation" {
					cancel()
				} else {
					time.Sleep(1200 * time.Millisecond)
				}
				return nil, forkRefusal()
			})
			_ = New(wf, st, exec).Resume(ctx, runID, nil)
			run, err := st.LoadRun(base, runID)
			if err != nil {
				t.Fatal(err)
			}
			if run.Checkpoint == nil || run.Checkpoint.NodeID != "agent_a" {
				t.Fatalf("checkpoint = %+v, want agent_a's", run.Checkpoint)
			}
			if n := len(run.Checkpoint.BackendConversation); n != 0 {
				t.Errorf("the %s's checkpoint (status %s) keeps the refused conversation (%d bytes)", stop, run.Status, n)
			}
		})
	}
}

// A recovery pause a dispatcher chooses for a refusal does not keep the
// refused conversation: its acknowledgement runs the node from its prompt.
func TestRestartBackendRefusalUnderARecoveryPauseLeavesNoPin(t *testing.T) {
	ctx := context.Background()
	st := tmpStore(t)
	wf := newRecoveryGateWorkflow()
	const runID = "run-restart-backend-refused-pause"
	seedRestartPin(t, st, runID, wf.Name)
	var pinned []bool
	exec := newStubExecutor()
	exec.on("agent_a", func(in map[string]any) (map[string]any, error) {
		_, has := in[delegate.ResumeConversationKey]
		pinned = append(pinned, has)
		if has {
			return nil, forkRefusal()
		}
		return map[string]any{"ok": true}, nil
	})
	dispatch := RecoveryDispatch(func(_ context.Context, _ error, _ func(ErrorCode) int) (RecoveryAction, ErrorCode) {
		return RecoveryAction{Kind: RecoveryPauseForHuman, Reason: "the operator decides"}, ErrCodeResumeInvalid
	})
	eng := New(wf, st, exec, WithRecoveryDispatch(dispatch))
	if err := eng.Resume(ctx, runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("resume = %v, want the recovery pause", err)
	}
	paused, err := st.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if paused.Checkpoint == nil || !paused.Checkpoint.RecoveryPause || len(paused.Checkpoint.BackendConversation) != 0 {
		t.Errorf("the recovery pause keeps the refused conversation: %+v", paused.Checkpoint)
	}
	if err := eng.Resume(ctx, runID, map[string]any{"acknowledge_recovery": "run it again"}); err != nil {
		t.Fatalf("acknowledged resume: %v", err)
	}
	if len(pinned) != 2 || !pinned[0] || pinned[1] {
		t.Errorf("agent_a executions handed the fork conversation = %v, want [true false]", pinned)
	}
}

// A human node the standard pipeline executes (an LLM interaction, or any
// human under a dry run that answers humans) consumes the pin like an agent:
// the special dispatch's release does not reach it, and its ordinary failure
// keeps the pin.
func TestRestartBackendStaysOnAStandardPipelineHumanNode(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode ir.InteractionMode
		sim  Simulation
	}{
		{name: "llm interaction", mode: ir.InteractionLLM},
		{name: "dry run answering humans", mode: ir.InteractionHuman, sim: Simulation{AnswerHumans: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st := tmpStore(t)
			wf := humanModeWorkflow(tc.mode)
			const runID = "run-restart-backend-human-pipeline"
			if _, err := st.CreateRun(ctx, runID, wf.Name, nil); err != nil {
				t.Fatal(err)
			}
			if err := st.FailRunResumable(ctx, runID, &store.Checkpoint{
				NodeID:              "review",
				BackendConversation: json.RawMessage(`[{"role":"user"}]`),
				Outputs:             map[string]map[string]any{"analyze": {"summary": "ready"}},
			}, "fork child", ""); err != nil {
				t.Fatal(err)
			}
			handed := false
			exec := newStubExecutor()
			exec.on("review", func(in map[string]any) (map[string]any, error) {
				_, handed = in[delegate.ResumeConversationKey]
				return nil, errors.New("the peer is down")
			})
			if err := New(wf, st, exec, WithSimulation(tc.sim)).Resume(ctx, runID, nil); err == nil {
				t.Fatal("the resume finished; want the ordinary failure")
			}
			run, err := st.LoadRun(ctx, runID)
			if err != nil {
				t.Fatal(err)
			}
			if !handed {
				t.Error("review was not handed the fork conversation")
			}
			if run.Checkpoint == nil || run.Checkpoint.NodeID != "review" || len(run.Checkpoint.BackendConversation) == 0 {
				t.Errorf("the failure checkpoint lost review's pin: %+v", run.Checkpoint)
			}
		})
	}
}
