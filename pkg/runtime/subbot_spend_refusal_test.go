package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// childSpendRefusal is a form in which a subbot child's refused spend reaches
// its parent's SubbotRunner.
type childSpendRefusal func(ctx context.Context, st store.RunStore, parentRunID, childRunID string) error

// childSpendRefusals are both forms: the error the child engine itself
// returns, and the failure a runner rebuilds from the child's record
// (runview.subbotChildFailure), which carries the code and no sentinel.
var childSpendRefusals = map[string]childSpendRefusal{
	"the child engine's error": func(ctx context.Context, st store.RunStore, parentRunID, childRunID string) error {
		exec := newStubExecutor()
		exec.on("a", func(map[string]any) (map[string]any, error) { return map[string]any{"_tokens": -5000}, nil })
		// The child's own invocation, prepared as a runner prepares it: its
		// run binding, and none of the parent's collectors.
		inv, err := prepareResourceInvocation(ctx, st, childRunID, parentRunID)
		if err != nil {
			return fmt.Errorf("scenario broken: prepare the child's invocation: %w", err)
		}
		err = New(refusedSpendWorkflow(&ir.AgentNode{BaseNode: ir.BaseNode{ID: "a"}}), st, exec, WithParentRunID(parentRunID)).Run(inv.Context, childRunID, nil)
		if !errors.Is(err, errSpendRefused) {
			return fmt.Errorf("scenario broken: the child engine did not refuse its spend: %v", err)
		}
		return err
	},
	"the child's record": func(_ context.Context, _ store.RunStore, _, childRunID string) error {
		return &RuntimeError{Code: ErrCodeSpendRefused, Message: "subbot child run " + childRunID + ` ended failed_resumable: node "a": spend refused: _tokens -5000 is negative`}
	},
}

// A subbot child's refused spend is a spend no counter of the run held: it
// ends the parent SPEND_REFUSED at the fan-out that ran the child, never
// auto-resumed, whatever the join awaits. A best_effort join does not go on
// past it to its collector, and a wait_all join whose other branch failed on
// a cause of its own does not record the catch-all a retry layer re-drives.
// Both forms of the child's refusal, either item refused, and under wait_all
// either branch ending first — except a child engine stopped by its sibling's
// failure before it refused, which refused nothing.
func TestASubbotChildsRefusedSpendEndsTheParentAtTheJoin(t *testing.T) {
	// A failure the sibling's cancellation leaves the node's own (the
	// ctx-stopped arm of runSubbotNode keeps a deterministic code), so the
	// wait_all aggregate holds two failed branches whichever ends first.
	otherFailure := SubbotChildRefusal(`subbot "child.bot"`, errors.New("the child workflow does not compile"))
	for name, refusal := range childSpendRefusals {
		for _, join := range []struct {
			name  string
			await ir.AwaitMode
			other error
			first []string
		}{
			{"best_effort, the other branch finishes", ir.AwaitBestEffort, nil, []string{"either"}},
			{"wait_all, the other branch fails", ir.AwaitWaitAll, otherFailure, []string{"the refusal", "the failure"}},
		} {
			for _, refused := range []string{"A", "B"} {
				for _, first := range join.first {
					if name == "the child engine's error" && first == "the failure" {
						continue
					}
					t.Run(fmt.Sprintf("%s/%s/item %s refused/%s first", name, join.name, refused, first), func(t *testing.T) {
						wf := subbotFanOutWorkflow(true, 2)
						wf.Nodes["collect"].(*ir.AgentNode).AwaitMode = join.await
						collectCalls := 0
						exec := newStubExecutor()
						exec.on("entry", func(map[string]any) (map[string]any, error) {
							return map[string]any{"items": []any{item("A"), item("B")}}, nil
						})
						exec.on("collect", func(map[string]any) (map[string]any, error) {
							collectCalls++
							return map[string]any{"done": true}, nil
						})
						s := tmpStore(t)
						// Under wait_all both branches are inside their runner
						// before either ends: the first to end cancels the other
						// inside its child, never before it started.
						refusingIn, failingIn := make(chan struct{}), make(chan struct{})
						refusalOut, failureOut := make(chan struct{}), make(chan struct{})
						runner := func(ctx context.Context, req SubbotRequest) (map[string]any, error) {
							if req.Vars["ticket"] == refused {
								if join.other != nil {
									close(refusingIn)
									<-failingIn
									if first == "the failure" {
										<-failureOut
									}
								}
								err := refusal(ctx, s, req.ParentRunID, "child-"+refused)
								close(refusalOut)
								return nil, err
							}
							if join.other == nil {
								return map[string]any{"committed": true}, nil
							}
							close(failingIn)
							<-refusingIn
							if first == "the refusal" {
								<-refusalOut
							}
							close(failureOut)
							return nil, join.other
						}
						err := New(wf, s, exec, WithSubbotRunner(runner)).Run(context.Background(), "run", nil)
						requireBestEffortJoinEndedOnRefusal(t, err, loadEndedRun(t, s, "run"), collectCalls, "dispatch")
						if !strings.Contains(err.Error(), `subbot "run_child" (source "child.bot")`) {
							t.Fatalf("Engine.Run = %v; want the refusal naming the subbot that ran the child", err)
						}
					})
				}
			}
		}
	}
}

// inFlightRefusingChild runs a real child engine whose node "a" closes in
// once it runs, waits until its context ends, then reports a figure no
// booking can hold beside the context's error: an attempt cut while it was
// spending, reporting what it spent.
func inFlightRefusingChild(st store.RunStore, childRunID string, in chan<- struct{}) SubbotRunner {
	return func(ctx context.Context, req SubbotRequest) (map[string]any, error) {
		exec := ctxNodeExecutor{stubExecutor: newStubExecutor(), a: func(ctx context.Context) (map[string]any, error) {
			close(in)
			<-ctx.Done()
			return map[string]any{"_tokens": -5000}, ctx.Err()
		}}
		inv, err := prepareResourceInvocation(ctx, st, childRunID, req.ParentRunID)
		if err != nil {
			return nil, fmt.Errorf("scenario broken: prepare the child's invocation: %w", err)
		}
		return nil, New(refusedSpendWorkflow(&ir.AgentNode{BaseNode: ir.BaseNode{ID: "a"}}), st, exec, WithParentRunID(req.ParentRunID)).Run(inv.Context, childRunID, nil)
	}
}

// A subbot child whose node is in flight when its parent's fan-out cancels
// the child's branch — a sibling child's failure under wait_all, a sibling's
// budget trip under best_effort, a sibling's human pause under either — and
// whose cut attempt reports a figure no booking can hold refused a spend. The
// fan-out's cancel is the engine's, not an operator's: the child ends
// SPEND_REFUSED, never the CANCELLED an operator's cancel records, and its
// parent ends on the refusal at the fan-out — not on the sibling's
// EXECUTION_FAILED or BUDGET_EXCEEDED, both of which a retry layer re-drives,
// nor parked on the sibling's question, whose answer would run the child
// again — whichever branch runs the child. An operator's cancel reaching the
// same child stays the operator's, in the child and in the parent.
func TestASubbotChildRefusingAsItsFanOutCancelsItEndsTheParentOnTheRefusal(t *testing.T) {
	requireEnded := func(t *testing.T, s store.RunStore, childRunID string, runErr error, joinCalls int, router, subbot string) {
		t.Helper()
		child := loadEndedRun(t, s, childRunID)
		if child.status != store.RunStatusFailedResumable || child.code != store.FailureSpendRefused {
			t.Fatalf("child %s ended %s (%s): %q; want its refusal, failed_resumable (SPEND_REFUSED)", childRunID, child.status, child.code, child.run.Error)
		}
		requireBestEffortJoinEndedOnRefusal(t, runErr, loadEndedRun(t, s, "run"), joinCalls, router)
		if !strings.Contains(runErr.Error(), subbot) {
			t.Fatalf("Engine.Run = %v; want the refusal naming the subbot that ran the child, %s", runErr, subbot)
		}
	}
	twoItems := func(exec *stubExecutor, joinCalls *int) {
		exec.on("entry", func(map[string]any) (map[string]any, error) {
			return map[string]any{"items": []any{item("A"), item("B")}}, nil
		})
		exec.on("collect", func(map[string]any) (map[string]any, error) {
			*joinCalls++
			return map[string]any{"done": true}, nil
		})
	}
	for _, refused := range []string{"A", "B"} {
		t.Run("wait_all, the sibling child fails/item "+refused+" refused", func(t *testing.T) {
			s := tmpStore(t)
			in := make(chan struct{})
			refusing := inFlightRefusingChild(s, "child-"+refused, in)
			runner := func(ctx context.Context, req SubbotRequest) (map[string]any, error) {
				if req.Vars["ticket"] == refused {
					return refusing(ctx, req)
				}
				<-in
				return nil, errors.New("the sibling child exploded")
			}
			joinCalls := 0
			exec := newStubExecutor()
			twoItems(exec, &joinCalls)
			err := New(subbotFanOutWorkflow(true, 2), s, exec, WithSubbotRunner(runner)).Run(context.Background(), "run", nil)
			requireEnded(t, s, "child-"+refused, err, joinCalls, "dispatch", `subbot "run_child" (source "child.bot")`)
		})
	}
	for _, refused := range []string{"a", "b"} {
		t.Run("best_effort, the sibling trips the budget/branch "+refused+" refused", func(t *testing.T) {
			wf := bestEffortJoinWorkflow(&ir.Budget{MaxTokens: 1000})
			wf.Nodes[refused] = &ir.SubbotNode{BaseNode: ir.BaseNode{ID: refused}, Source: "child.bot", Isolated: true}
			sibling := map[string]string{"a": "b", "b": "a"}[refused]
			s := tmpStore(t)
			in := make(chan struct{})
			joinCalls := 0
			exec := newStubExecutor()
			exec.on("entry", func(map[string]any) (map[string]any, error) { return map[string]any{"_tokens": 10}, nil })
			exec.on(sibling, func(map[string]any) (map[string]any, error) {
				<-in
				return map[string]any{"_tokens": 5000}, nil
			})
			exec.on("join", func(map[string]any) (map[string]any, error) {
				joinCalls++
				return map[string]any{}, nil
			})
			err := New(wf, s, exec, WithSubbotRunner(inFlightRefusingChild(s, "child", in))).Run(context.Background(), "run", nil)
			requireEnded(t, s, "child", err, joinCalls, "router", fmt.Sprintf(`subbot %q (source "child.bot")`, refused))
		})
	}
	for _, await := range []ir.AwaitMode{ir.AwaitWaitAll, ir.AwaitBestEffort} {
		t.Run(await.String()+", the sibling pauses on a human", func(t *testing.T) {
			wf := &ir.Workflow{
				Name:  "pause_sibling_subbot",
				Entry: "entry",
				Nodes: map[string]ir.Node{
					"entry":   &ir.AgentNode{BaseNode: ir.BaseNode{ID: "entry"}},
					"fan":     &ir.RouterNode{BaseNode: ir.BaseNode{ID: "fan"}, RouterMode: ir.RouterFanOutAll},
					"a":       &ir.SubbotNode{BaseNode: ir.BaseNode{ID: "a"}, Source: "child.bot", Isolated: true},
					"barrier": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "barrier"}},
					"gate":    &ir.HumanNode{BaseNode: ir.BaseNode{ID: "gate"}, InteractionFields: ir.InteractionFields{Interaction: ir.InteractionHuman}},
					"b":       &ir.AgentNode{BaseNode: ir.BaseNode{ID: "b"}},
					"merge":   &ir.AgentNode{BaseNode: ir.BaseNode{ID: "merge"}, AwaitMode: await},
					"done":    &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
				},
				Edges: []*ir.Edge{
					{From: "entry", To: "fan"},
					{From: "fan", To: "a"},
					{From: "fan", To: "barrier"},
					{From: "barrier", To: "gate"},
					{From: "gate", To: "b", Condition: "approved"},
					{From: "a", To: "merge"},
					{From: "b", To: "merge"},
					{From: "merge", To: "done"},
				},
				Schemas: map[string]*ir.Schema{}, Prompts: map[string]*ir.Prompt{}, Vars: map[string]*ir.Var{}, Loops: map[string]*ir.Loop{},
			}
			s := tmpStore(t)
			in := make(chan struct{})
			joinCalls := 0
			exec := newStubExecutor()
			exec.on("barrier", func(map[string]any) (map[string]any, error) {
				<-in
				return map[string]any{}, nil
			})
			exec.on("merge", func(map[string]any) (map[string]any, error) {
				joinCalls++
				return map[string]any{}, nil
			})
			err := New(wf, s, exec, WithSubbotRunner(inFlightRefusingChild(s, "child", in))).Run(context.Background(), "run", nil)
			requireEnded(t, s, "child", err, joinCalls, "fan", `subbot "a" (source "child.bot")`)
		})
	}
	// The run context holds no other child, so the cancel reaches the branch
	// before the collector wakes, or holds as many as a runner's run context
	// can (its heartbeat, its cancel and steer subscriptions, its observers),
	// so the collector wakes and cancels the branches while the operator's
	// cancel is still on its way to them: the fan-out's cancel must carry the
	// operator's, whichever lands first.
	for _, others := range []int{0, 2000} {
		t.Run(fmt.Sprintf("an operator's cancel, %d other children in the run context", others), func(t *testing.T) {
			const attempts = 4
			for attempt := range attempts {
				s := tmpStore(t)
				in := make(chan struct{})
				ctx, cancel := context.WithCancelCause(context.Background())
				release := withOtherChildren(ctx, others)
				refusing := inFlightRefusingChild(s, "child-A", in)
				runner := func(ctx context.Context, req SubbotRequest) (map[string]any, error) {
					if req.Vars["ticket"] == "A" {
						return refusing(ctx, req)
					}
					<-in
					cancel(nil)
					<-ctx.Done()
					return nil, ctx.Err()
				}
				joinCalls := 0
				exec := newStubExecutor()
				twoItems(exec, &joinCalls)
				err := New(subbotFanOutWorkflow(true, 2), s, exec, WithSubbotRunner(runner)).Run(ctx, "run", nil)
				release()
				cancel(nil)
				for _, id := range []string{"child-A", "run"} {
					if got := loadEndedRun(t, s, id); got.status != store.RunStatusCancelled || got.code != store.FailureCancelled {
						t.Fatalf("attempt %d of %d: %s ended %s (%s): %q; Engine.Run = %v; want the operator's cancel, cancelled (CANCELLED)", attempt+1, attempts, id, got.status, got.code, got.run.Error, err)
					}
				}
				if joinCalls != 0 {
					t.Fatalf("attempt %d of %d: the join ran %d time(s) after the operator's cancel", attempt+1, attempts, joinCalls)
				}
			}
		})
	}
}

// withOtherChildren gives ctx n other children and returns their release. A
// context cancels its children one by one after it closes its Done, so the
// more children it holds, the longer a waiter woken on that Done runs before
// the cancel reaches a given child.
func withOtherChildren(ctx context.Context, n int) (release func()) {
	stops := make([]context.CancelFunc, 0, n)
	for range n {
		_, stop := context.WithCancel(ctx)
		stops = append(stops, stop)
	}
	return func() {
		for _, stop := range stops {
			stop()
		}
	}
}

// The collector cancels a fan-out's branches as it wakes on the run's Done
// (collectBranches), and Go closes a context's Done before it cancels the
// context's children: with the run context holding many children, that
// cancel runs while the run's own cancel is still on its way to the branch.
// The branch keeps the run's cause on every attempt — a plain cancel, an
// operator's, a drain — never the engine's stop, which a subbot child would
// read as a sibling's failure instead of the run's end.
func TestAFanOutsBranchCancelSentAsTheRunEndsKeepsTheRunsCause(t *testing.T) {
	const attempts, others = 200, 2000
	for _, cause := range []error{nil, ErrRunCancelled, ErrRunInterrupted} {
		t.Run(fmt.Sprintf("cause %v", cause), func(t *testing.T) {
			for attempt := range attempts {
				run, end := context.WithCancelCause(context.Background())
				release := withOtherChildren(run, others)
				branchCtx, cancelBranches := (&parallelExecutionState{}).branchContext(run)
				woke := make(chan struct{})
				go func() {
					<-run.Done()
					cancelBranches()
					close(woke)
				}()
				end(cause)
				<-woke
				release()
				if got, want := context.Cause(branchCtx), context.Cause(run); got != want {
					t.Fatalf("attempt %d of %d: branch cause = %v; want the run's, %v", attempt+1, attempts, got, want)
				}
			}
		})
	}
}

// The cancel a fan-out sends its branches carries the engine's cause and
// still reads as a cancellation to every reader that matches one — an
// executor returning its context's cause, as the delegate multiplexer does.
// A branch context the run's own drain ended first keeps the drain's cause.
func TestAFanOutsBranchCancelCarriesTheEnginesCause(t *testing.T) {
	branchCtx, cancel := (&parallelExecutionState{}).branchContext(context.Background())
	cancel()
	if cause := context.Cause(branchCtx); !errors.Is(cause, errFanOutCancelledBranches) || !errors.Is(cause, context.Canceled) || !errors.Is(branchCtx.Err(), context.Canceled) {
		t.Fatalf("branch cause = %v, Err = %v; want the fan-out's cause, a cancellation", cause, branchCtx.Err())
	}
	run, drain := context.WithCancelCause(context.Background())
	branchCtx, cancel = (&parallelExecutionState{}).branchContext(run)
	drain(ErrRunInterrupted)
	cancel()
	if cause := context.Cause(branchCtx); !errors.Is(cause, ErrRunInterrupted) || errors.Is(cause, errFanOutCancelledBranches) {
		t.Fatalf("branch cause after the run's drain = %v; want the drain's", cause)
	}
}
