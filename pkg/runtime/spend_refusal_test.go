package runtime

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/retrypolicy"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A drain or a timeout cuts a node whose attempt declared a figure no booking
// can hold. The teardown parks the run for a resume to go on from — the
// runner redelivers an interruption, a CLI auto-resumes a timeout — and that
// resume ran the node again and finished past the figure. The teardown reads
// the latch first: the run ends SPEND_REFUSED, which nothing re-drives, and
// the error the runner reads carries no interruption. An operator's cancel
// stays the operator's.
func TestATeardownEndsTheRunOnARefusedSpend(t *testing.T) {
	for _, tc := range []struct {
		name    string
		run     func(t *testing.T, eng *Engine, exec *stubExecutor) error
		status  store.RunStatus
		code    store.FailureCode
		refusal bool
	}{
		{"a drain", func(t *testing.T, eng *Engine, exec *stubExecutor) error {
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			exec.on("a", func(map[string]any) (map[string]any, error) {
				cancel(ErrRunInterrupted)
				return map[string]any{"_tokens": -5000}, context.Canceled
			})
			return eng.Run(ctx, "run", nil)
		}, store.RunStatusFailedResumable, store.FailureSpendRefused, true},
		{"a timeout", func(t *testing.T, eng *Engine, exec *stubExecutor) error {
			// The run's deadline passes while node a runs: in a bubble, the
			// hour elapses once every goroutine waits on it.
			var err error
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
				defer cancel()
				exec.on("a", func(map[string]any) (map[string]any, error) {
					<-ctx.Done()
					return map[string]any{"_tokens": -5000}, ctx.Err()
				})
				err = eng.Run(ctx, "run", nil)
			})
			return err
		}, store.RunStatusFailedResumable, store.FailureSpendRefused, true},
		{"an operator's cancel", func(t *testing.T, eng *Engine, exec *stubExecutor) error {
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			exec.on("a", func(map[string]any) (map[string]any, error) {
				cancel(nil)
				return map[string]any{"_tokens": -5000}, context.Canceled
			})
			return eng.Run(ctx, "run", nil)
		}, store.RunStatusCancelled, store.FailureCancelled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec := newStubExecutor()
			s := tmpStore(t)
			err := tc.run(t, New(refusedSpendWorkflow(&ir.AgentNode{BaseNode: ir.BaseNode{ID: "a"}}), s, exec), exec)
			got := loadEndedRun(t, s, "run")
			if got.status != tc.status || got.code != tc.code {
				t.Fatalf("persisted %s (%s), want %s (%s); Engine.Run = %v; events %v", got.status, got.code, tc.status, tc.code, err, got.events)
			}
			if !tc.refusal {
				return
			}
			if !errors.Is(err, errSpendRefused) || errors.Is(err, ErrRunInterrupted) {
				t.Fatalf("Engine.Run = %v; want the refusal, never an interruption the runner redelivers", err)
			}
			if !retrypolicy.IsDeterministic(got.code) || retrypolicy.AutoResumable(got.code) {
				t.Fatalf("%s is re-driven automatically: the resume would go on past the refused figure", got.code)
			}
			if countEvents(got, store.EventRunFailed) != 1 {
				t.Fatalf("want one run_failed, got %v", got.events)
			}
		})
	}
}

// A branch whose node runs while a sibling's spend is refused goes on to no
// further node: b's first node runs beside a's, returns once branch a has
// ended on its refusal — a's branch_finished is on the run's record — and b's
// next node, which would spend on top of the refusal, never runs.
func TestABranchGoesOnToNoNodeAfterASiblingsRefusal(t *testing.T) {
	wf := budgetFanOutWorkflow(&ir.Budget{MaxTokens: 1000})
	wf.Nodes["b2"] = &ir.AgentNode{BaseNode: ir.BaseNode{ID: "b2"}}
	for i, edge := range wf.Edges {
		if edge.From == "b" {
			wf.Edges[i] = &ir.Edge{From: "b", To: "b2"}
		}
	}
	wf.Edges = append(wf.Edges, &ir.Edge{From: "b2", To: "done"})
	s := tmpStore(t)
	b2Calls := 0
	both := rendezvous(2)
	exec := newStubExecutor()
	exec.on("entry", func(map[string]any) (map[string]any, error) { return map[string]any{"_tokens": 10}, nil })
	exec.on("a", func(map[string]any) (map[string]any, error) {
		if err := both(); err != nil {
			return nil, err
		}
		return map[string]any{"_tokens": -5000}, nil
	})
	exec.on("b", func(map[string]any) (map[string]any, error) {
		if err := both(); err != nil {
			return nil, err
		}
		if err := awaitBranchFinished(s, "run", "branch_router_a"); err != nil {
			return nil, err
		}
		return map[string]any{"_tokens": 10}, nil
	})
	exec.on("b2", func(map[string]any) (map[string]any, error) {
		b2Calls++
		return map[string]any{"_tokens": 10}, nil
	})
	err := New(wf, s, exec).Run(context.Background(), "run", nil)
	got := loadEndedRun(t, s, "run")
	if !errors.Is(err, errSpendRefused) || got.status != store.RunStatusFailedResumable || got.code != store.FailureSpendRefused {
		t.Fatalf("Engine.Run = %v, status %s (%s); want the refusal ending the run", err, got.status, got.code)
	}
	if b2Calls != 0 {
		t.Fatalf("branch b went on to its next node %d time(s) past its sibling's refused spend", b2Calls)
	}
}

// rendezvous holds each of n branch nodes until all n run: no branch can end
// before its siblings' nodes have started, and none waits past ten seconds.
func rendezvous(n int) func() error {
	var wg sync.WaitGroup
	wg.Add(n)
	all := make(chan struct{})
	go func() {
		wg.Wait()
		close(all)
	}()
	return func() error {
		wg.Done()
		select {
		case <-all:
			return nil
		case <-time.After(10 * time.Second):
			return errors.New("a sibling branch node never started")
		}
	}
}

// awaitBranchFinished waits until the run's record holds branchID's
// branch_finished: the branch has returned, whatever it latched before.
func awaitBranchFinished(s store.RunStore, runID, branchID string) error {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		evs, err := s.LoadEvents(context.Background(), runID)
		if err != nil {
			return err
		}
		for _, ev := range evs {
			if ev.Type == store.EventBranchFinished && ev.BranchID == branchID {
				return nil
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errors.New("branch " + branchID + " never finished")
}

// A node that fails on its own cause and declares a figure no booking can
// hold ends the run on the refusal: its own failure would wear
// EXECUTION_FAILED, which an auto-resume re-drives past the figure. The
// failure writer records the refusal, the node's own cause kept in the
// message.
func TestAFailingNodesRefusedSpendIsWhatTheRunRecords(t *testing.T) {
	exec := newStubExecutor()
	exec.on("a", func(map[string]any) (map[string]any, error) {
		return map[string]any{"_tokens": -5000}, errors.New("stream closed mid-answer")
	})
	s := tmpStore(t)
	err := New(refusedSpendWorkflow(&ir.AgentNode{BaseNode: ir.BaseNode{ID: "a"}}), s, exec).Run(context.Background(), "run", nil)
	got := loadEndedRun(t, s, "run")
	requireEndedOnRefusedSpend(t, err, got)
	if !strings.Contains(err.Error(), "stream closed mid-answer") || !strings.Contains(err.Error(), `node "a": spend refused: _tokens -5000 is negative`) {
		t.Fatalf("Engine.Run = %v; want the refusal with the node's own cause", err)
	}
}

// proseAnswerClient answers an interaction generation in prose, never through
// the structured-output tool, and reports inputTokens for each request.
type proseAnswerClient struct {
	inputTokens int
}

func (c *proseAnswerClient) StreamResponse(context.Context, api.CreateMessageRequest) (<-chan api.StreamEvent, error) {
	events := []api.StreamEvent{
		{Type: api.EventMessageStart, InputTokens: c.inputTokens},
		{Type: api.EventContentBlockStart, ContentBlock: api.ContentBlockInfo{Type: "text", Index: 0}},
		{Type: api.EventContentBlockDelta, Index: 0, Delta: api.Delta{Type: "text_delta", Text: "I would rather not say."}},
		{Type: api.EventContentBlockStop, Index: 0},
		{Type: api.EventMessageDelta, StopReason: "end_turn", Usage: api.UsageDelta{Reported: true, OutputTokens: 30}},
		{Type: api.EventMessageStop},
	}
	ch := make(chan api.StreamEvent, len(events))
	for _, event := range events {
		ch <- event
	}
	close(ch)
	return ch, nil
}

// The interaction model's generation fails, and the usage its provider
// reported — a negative prompt count — is refused. The generation's failure
// ends the run, through the failure writer that takes a reason: it records
// the refusal, never the EXECUTION_FAILED an auto-resume would re-drive.
func TestAFailedInteractionGenerationsRefusedSpendIsWhatTheRunRecords(t *testing.T) {
	wf := interactionWorkflow(ir.InteractionLLM)
	wf.Budget = &ir.Budget{MaxTokens: 1000}
	node := wf.Nodes["worker"].(*ir.AgentNode)
	node.Backend = "metered_stub"
	node.InteractionModel = "anthropic/claude-opus-5"
	reg := model.NewRegistry()
	reg.Register("anthropic", func(string) (api.APIClient, error) { return &proseAnswerClient{inputTokens: -5000}, nil })
	backend := &trustedMeteringBackend{asks: true, result: delegate.Result{Output: map[string]any{"answer": "done"}}}
	delegates := delegate.NewRegistry()
	delegates.Register("metered_stub", backend)
	exec := model.NewClawExecutor(reg, wf, model.WithBackendRegistry(delegates), model.WithRetryPolicy(model.RetryPolicy{MaxAttempts: 1}))
	s := tmpStore(t)
	err := New(wf, s, exec, WithWorkDir(t.TempDir())).Run(context.Background(), "run", map[string]any{"task": "pick one"})
	got := loadEndedRun(t, s, "run")
	if !errors.Is(err, errSpendRefused) || got.status != store.RunStatusFailedResumable || got.code != store.FailureSpendRefused {
		t.Fatalf("Engine.Run = %v, status %s (%s), events %v; want the generation's refused spend ending the run SPEND_REFUSED", err, got.status, got.code, got.events)
	}
	if !strings.Contains(err.Error(), "interaction LLM for node") {
		t.Fatalf("Engine.Run = %v; want the generation's own failure kept in the message", err)
	}
	if len(backend.tasks) != 1 || slices.Contains(got.events, string(store.EventRunPaused)) {
		t.Fatalf("delegate calls = %d, events %v; the run went on past the refused generation", len(backend.tasks), got.events)
	}
}

// An undecided remote effect in one branch outranks a refused spend in
// another: the run stops on AMBIGUOUS_EFFECT, which waits for an operator who
// reconciled the remote state, never on the refusal a resume could pass by
// re-running the call. Branch a refuses once b's call has ended undecided, so
// b's call was made.
func TestAnUndecidedBranchOutranksASiblingsRefusedSpend(t *testing.T) {
	s := tmpStore(t)
	exec := newStubExecutor()
	exec.on("entry", func(map[string]any) (map[string]any, error) { return map[string]any{"_tokens": 10}, nil })
	exec.on("a", func(map[string]any) (map[string]any, error) {
		if err := awaitBranchFinished(s, "run", "branch_router_b"); err != nil {
			return nil, err
		}
		return map[string]any{"_tokens": -5000}, nil
	})
	exec.on("b", func(map[string]any) (map[string]any, error) {
		return nil, &RuntimeError{Code: ErrCodeAmbiguousEffect, NodeID: "b", Message: "connection reset after the write was sent"}
	})
	err := New(budgetFanOutWorkflow(&ir.Budget{MaxTokens: 1000}), s, exec).Run(context.Background(), "run", nil)
	got := loadEndedRun(t, s, "run")
	if !IsAmbiguousEffect(err) || got.code != store.FailureAmbiguousEffect {
		t.Fatalf("Engine.Run = %v, status %s (%s); want the undecided effect's own code", err, got.status, got.code)
	}
}
