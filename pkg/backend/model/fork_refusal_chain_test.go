package model

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/llmroute"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// A route whose build refuses the run fork's replay stops the chain, as an
// execution's refusal does: no later route runs the node, and the refusal is
// what the chain returns.
func TestAFallbackBuildRefusalStopsTheChain(t *testing.T) {
	t.Parallel()
	refused := &ForkReplayRefusal{Kind: ForkReplayPersistedSession, Err: errors.New("a persisted session resumes only on one")}
	later := &backendScriptedBackend{name: delegate.BackendCodex}
	reg := delegate.NewRegistry()
	reg.Register(delegate.BackendClaudeCode, &backendScriptedBackend{name: delegate.BackendClaudeCode, fail: &delegate.ErrModelUnavailable{Model: "primary", Detail: "down"}})
	reg.Register(delegate.BackendClaw, &backendScriptedBackend{name: delegate.BackendClaw})
	reg.Register(delegate.BackendCodex, later)
	e := newFallbackExecutor(reg, EventHooks{})
	build := e.newElementBuilder("work", delegate.BackendClaudeCode, nil,
		func(_ context.Context, backend string) (*delegate.Task, error) {
			if backend == delegate.BackendClaw {
				return nil, refused
			}
			return &delegate.Task{NodeID: "work", Model: "openai/gpt-5.5"}, nil
		})
	_, err := e.dispatchChain(context.Background(), "work", []chainElement{
		{Label: "primary"}, {Label: "refusing", Backend: delegate.BackendClaw}, {Label: "later", Backend: delegate.BackendCodex},
	}, "openai/gpt-5.5", build)
	if !IsForkReplayRefusal(err) {
		t.Errorf("chain error = %v, want the build's refusal", err)
	}
	if len(later.tasks) != 0 {
		t.Errorf("the route after the refusing build ran %d times, want none", len(later.tasks))
	}
}

// The same through a policy ladder's cross-harness routes on a `session:
// persist` node: claw refuses the fork pin at its build, and the codex route
// after it never runs the node from its prompt.
func TestAPolicyLadderRouteAfterABuildRefusalNeverRuns(t *testing.T) {
	t.Parallel()
	node := &ir.AgentNode{
		BaseNode:  ir.BaseNode{ID: "work"},
		LLMFields: ir.LLMFields{Backend: delegate.BackendClaudeCode, Model: "claude-opus-5-5"},
		Session:   ir.SessionPersist, Tools: []string{}, AutoMemory: "off",
	}
	wf := &ir.Workflow{Nodes: map[string]ir.Node{"work": node}}
	stages := []ir.PolicyLadderStage{
		{Harness: delegate.BackendClaw, Credential: "anthropic_key", On: []string{"any"}, CrossHarness: "restart"},
		{Harness: delegate.BackendCodex, Credential: "chatgpt_forfait", On: []string{"any"}, CrossHarness: "restart"},
	}
	if refusals := ir.ApplyPolicyLadder(wf, stages, false, nil, nil, nil, llmroute.ResolveClasses(nil), false); len(refusals) != 0 || len(node.Fallbacks) != 2 {
		t.Fatalf("the policy ladder: refusals=%v routes=%d, want two cross-harness routes", refusals, len(node.Fallbacks))
	}
	primary := &backendScriptedBackend{name: delegate.BackendClaudeCode, fail: &delegate.ErrModelUnavailable{Model: "primary", Detail: "down"}}
	last := &backendScriptedBackend{name: delegate.BackendCodex}
	reg := delegate.NewRegistry()
	reg.Register(delegate.BackendClaudeCode, primary)
	reg.Register(delegate.BackendClaw, &backendScriptedBackend{name: delegate.BackendClaw})
	reg.Register(delegate.BackendCodex, last)
	e := NewClawExecutor(NewRegistry(), wf, WithBackendRegistry(reg), WithLogger(iterlog.Nop()),
		WithWorkDir(t.TempDir()), WithRetryPolicy(RetryPolicy{MaxAttempts: 1}))
	_, err := e.Execute(WithRunID(context.Background(), "run"), node, map[string]any{
		delegate.ResumeConversationKey: json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"the parent's tool already ran"}]}]`),
	})
	if len(primary.tasks) != 1 || len(primary.tasks[0].ResumeConversation) == 0 {
		t.Fatalf("the primary route: %d calls, want one handed the fork conversation", len(primary.tasks))
	}
	if !IsForkReplayRefusal(err) {
		t.Errorf("Execute error = %v, want the claw build's refusal", err)
	}
	if len(last.tasks) != 0 {
		t.Errorf("the codex route after the refusal ran %d times, want none: it would run the node from its prompt", len(last.tasks))
	}
}
