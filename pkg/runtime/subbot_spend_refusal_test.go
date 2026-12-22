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
