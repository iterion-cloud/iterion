package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
)

// A lost prompt acknowledgement can carry both a retryable transport error
// and an undecided effect. A false first marker, even behind redaction, must
// not hide the latter. The same transport failure alone still retries.
func TestAmbiguousEffectStopsDelegateRetryAndFallback(t *testing.T) {
	t.Parallel()
	for _, ambiguous := range []bool{false, true} {
		cause := errors.Join(correctionAmbiguous(false), &delegate.ErrTransient{Reason: "stream closed"}, correctionAmbiguous(ambiguous))
		e, head, tail, chain := crossBackendChain(t, &redactedNodeError{msg: "redacted", err: cause})
		build := e.newElementBuilder("review", head.name, nil,
			func(context.Context, string) (*delegate.Task, error) {
				return &delegate.Task{NodeID: "review", Model: "primary"}, nil
			})
		out, err := e.dispatchChain(context.Background(), "review", chain, "primary", build)
		if !ambiguous {
			if err != nil || len(head.tasks) != 2 || len(tail.tasks) != 1 {
				t.Fatalf("ordinary failure: %v, calls %d/%d", err, len(head.tasks), len(tail.tasks))
			}
			continue
		}
		if !errtrack.IsAmbiguousEffect(err) || len(head.tasks) != 1 || len(tail.tasks) != 0 {
			t.Fatalf("undecided operation retried or routed away: %v, calls %d/%d", err, len(head.tasks), len(tail.tasks))
		}
		if out.Result.Tokens != head.tokens || out.Result.CostUSD != head.costUSD {
			t.Fatalf("ambiguous attempt charged %d tokens, %g USD", out.Result.Tokens, out.Result.CostUSD)
		}
	}
}

// A stale optional session can be discarded. An undecided effect in that
// session cannot be repaired by replaying the prompt on a fresh one.
func TestAmbiguousEffectStopsFreshSessionRetry(t *testing.T) {
	t.Parallel()
	e, be, chain := sessionDegradeExecutor(errors.Join(correctionAmbiguous(false), errtrack.ErrAmbiguousEffect))
	build := e.newElementBuilder("review", be.name, nil, sessionDegradeBuilder(true))
	_, err := e.dispatchChain(context.Background(), "review", chain, "primary", build)
	if !errtrack.IsAmbiguousEffect(err) || len(be.tasks) != 1 || be.tasks[0].SessionID == "" {
		t.Fatalf("lost session or its effect: %v after %d attempts", err, len(be.tasks))
	}
}

// A skip would silently turn the failed operation into a successful node.
// A terminal failure must retain the bill for every route already attempted.
func TestAmbiguousEffectStopsSkipAndKeepsEarlierSpend(t *testing.T) {
	t.Parallel()
	for _, duringBuild := range []bool{false, true} {
		e, head, tail, chain := crossBackendChain(t, errors.New("ordinary failure"))
		head.costUSD, tail.costUSD = 0.25, 0.5
		tail.fail = errtrack.ErrAmbiguousEffect
		chain = append(chain, chainElement{Label: "skip", Skip: true})
		build := e.newElementBuilder("review", head.name, nil,
			func(_ context.Context, name string) (*delegate.Task, error) {
				if duringBuild && name == tail.name {
					return nil, errtrack.ErrAmbiguousEffect
				}
				return &delegate.Task{NodeID: "review", Model: "primary"}, nil
			})
		out, err := e.dispatchChain(context.Background(), "review", chain, "primary", build)
		if !errtrack.IsAmbiguousEffect(err) || out.Skipped {
			t.Fatalf("build=%t: skip erased the ambiguity: %v", duringBuild, err)
		}
		wantTokens, wantCost := head.tokens, head.costUSD
		if !duringBuild {
			wantTokens += tail.tokens
			wantCost += tail.costUSD
		}
		bill := meteredFailureOutput(out, head.name)
		if bill["_tokens"] != wantTokens || bill["_cost_usd"] != wantCost || len(out.FoldedSpend) != 1 || out.FoldedSpend[0].Tokens != head.tokens {
			t.Fatalf("build=%t: incorrect spend: %v, folded %+v", duringBuild, bill, out.FoldedSpend)
		}
	}
}

// A nudge is itself a tool loop. Neither the transport retry nor the
// structured recovery pass may run once its effect is undecided.
func TestAmbiguousEffectStopsClawNudge(t *testing.T) {
	t.Parallel()
	reg := NewRegistry()
	mock := &streamThenErrorClient{
		first: mockStreamEvents("I will review it.", "end_turn"),
		err:   errors.Join(&APIError{Message: "stream closed", IsRetryable: true}, errtrack.ErrAmbiguousEffect),
	}
	reg.Register("test", func(string) (api.APIClient, error) { return mock, nil })
	backend := NewClawBackend(reg, EventHooks{}, RetryPolicy{MaxAttempts: 2, BackoffBase: time.Millisecond})
	got, err := backend.Execute(context.Background(), delegate.Task{
		NodeID: "review", Model: "test/test-model", UserPrompt: "Review.",
		OutputSchema: []byte(`{"type":"object"}`), HasTools: true, ToolMaxSteps: 5,
	})
	if !errtrack.IsAmbiguousEffect(err) || mock.calls != 2 || got.Tokens != 150 {
		t.Fatalf("nudge: %v, calls=%d, charged %d tokens", err, mock.calls, got.Tokens)
	}
}

func TestAmbiguousEffectStopsVerifiedActionRecovery(t *testing.T) {
	t.Parallel()
	reg := delegate.NewRegistry()
	backend := &backendScriptedBackend{name: "scripted", fail: errtrack.ErrAmbiguousEffect, tokens: 9, costUSD: 0.25}
	reg.Register(backend.name, backend)
	e := NewClawExecutor(NewRegistry(), &ir.Workflow{}, WithWorkDir(t.TempDir()), WithDefaultBackend(backend.name), WithBackendRegistry(reg))
	node := &ir.ToolNode{
		BaseNode: ir.BaseNode{ID: "recover"}, Command: "echo noop", Goal: "recover",
		Postcondition: "false", Policy: ir.PolicyRecover,
		Recovery: &ir.RecoverySpec{Model: "test/agent", MaxAgentAttempts: 2},
	}
	collector := &ExecutionUsageCollector{}
	_, err := e.Execute(WithExecutionUsageCollector(context.Background(), collector), node, nil)
	if !errtrack.IsAmbiguousEffect(err) || len(backend.tasks) != 1 {
		t.Fatalf("recovery lost the agent's undecided effect: %v, calls=%d", err, len(backend.tasks))
	}
	usage, err := collector.Snapshot()
	if err != nil || usage.Tokens != backend.tokens || usage.OtherCostUSD != backend.costUSD {
		t.Fatalf("recovery spend = %+v, %v", usage, err)
	}
}

func TestAmbiguousEffectStopsSelfRepairBeforeAgent(t *testing.T) {
	t.Parallel()
	client := &funcClient{fn: func(int, api.CreateMessageRequest) ([]api.StreamEvent, error) {
		return nil, errors.Join(errSelfRepairUnchanged, errtrack.ErrAmbiguousEffect)
	}}
	models := NewRegistry()
	models.Register("test", func(string) (api.APIClient, error) { return client, nil })
	reg := delegate.NewRegistry()
	backend := &backendScriptedBackend{name: "scripted", fail: errors.New("unexpected agent call")}
	reg.Register(backend.name, backend)
	e := NewClawExecutor(models, &ir.Workflow{}, WithWorkDir(t.TempDir()), WithDefaultBackend(backend.name), WithBackendRegistry(reg))
	node := &ir.ToolNode{
		BaseNode: ir.BaseNode{ID: "recover"}, Command: "echo noop", Goal: "recover",
		Postcondition: "false", Policy: ir.PolicyRecover,
		Recovery: &ir.RecoverySpec{Model: "test/agent", MaxRepairAttempts: 1, MaxAgentAttempts: 2},
	}
	_, err := e.Execute(t.Context(), node, nil)
	if !errtrack.IsAmbiguousEffect(err) || client.count() != 1 || len(backend.tasks) != 0 {
		t.Fatalf("self-repair: %v, repair calls=%d, agent calls=%d", err, client.count(), len(backend.tasks))
	}
}
