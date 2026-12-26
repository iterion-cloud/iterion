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

// A sibling's budget trip cancels a best_effort fan-out's branches. A refusal
// a branch meets after that cancel — the generic corrector's refusal of its
// node's `_tokens: -5000`, flattened to text by the branch's context rewrap —
// ended the run on nothing: a done join finished it. At an agent join the
// run's code depended on which branch finished first: the refusal's, or the
// join's BUDGET_EXCEEDED. The refusal is latched where it is met, and the
// fan-out reads the latch first: in both orders, at both joins, the run ends
// SPEND_REFUSED on the router with the same record. Both nodes run before
// either returns, so the trip and the refusal are both met.
func TestARefusalAfterASiblingsBudgetTripEndsTheRunInBothOrders(t *testing.T) {
	for _, agentJoin := range []bool{false, true} {
		records := map[bool]string{}
		for _, refusalFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("agent join=%v, refusal first=%v", agentJoin, refusalFirst), func(t *testing.T) {
				wf := budgetFanOutWorkflow(&ir.Budget{MaxTokens: 1000})
				if agentJoin {
					wf = bestEffortJoinWorkflow(&ir.Budget{MaxTokens: 1000})
				}
				wf.Schemas = validationWorkflow().Schemas
				for _, id := range []string{"a", "b"} {
					wf.Nodes[id] = &ir.AgentNode{BaseNode: ir.BaseNode{ID: id}, SchemaFields: ir.SchemaFields{OutputSchema: "MySchema"}}
				}
				s := tmpStore(t)
				joinCalls := 0
				both := rendezvous(2)
				exec := &correctingExecutor{stubExecutor: newStubExecutor()}
				exec.on("entry", func(map[string]any) (map[string]any, error) { return map[string]any{"_tokens": 10}, nil })
				exec.on("a", func(map[string]any) (map[string]any, error) {
					if err := both(); err != nil {
						return nil, err
					}
					if refusalFirst {
						if err := awaitBranchFinished(s, "run", "branch_router_b"); err != nil {
							return nil, err
						}
					}
					return map[string]any{"summary": "fine", "score": 1, "_tokens": 5000}, nil
				})
				exec.on("b", func(map[string]any) (map[string]any, error) {
					if err := both(); err != nil {
						return nil, err
					}
					if !refusalFirst {
						if err := awaitBranchFinished(s, "run", "branch_router_a"); err != nil {
							return nil, err
						}
					}
					return map[string]any{"summary": "fine", "score": 1, "_tokens": -5000}, nil
				})
				exec.on("join", func(map[string]any) (map[string]any, error) {
					joinCalls++
					return map[string]any{"_tokens": 10}, nil
				})
				err := New(wf, s, exec, WithOutputValidation(true)).Run(context.Background(), "run", nil)
				got := loadEndedRun(t, s, "run")
				requireBestEffortJoinEndedOnRefusal(t, err, got, joinCalls, "router")
				if !strings.Contains(got.run.Error, `node "b": spend refused: _tokens -5000 is negative`) {
					t.Fatalf("the run records %q; want b's refusal", got.run.Error)
				}
				records[refusalFirst] = got.run.Error
			})
		}
		if records[true] != records[false] {
			t.Errorf("agent join=%v: the record depends on which branch finished first:\n%q\n%q", agentJoin, records[true], records[false])
		}
	}
}

// Two branches' spends are refused, both nodes running before either
// returns. The run names one refusal, and the same one whichever branch
// refused first: the latch keeps every refusal and the record names the
// smallest key's (branch scope, then node), never the order the branches
// happened to finish in.
func TestTwoRefusalsRecordTheSameRefusalInBothOrders(t *testing.T) {
	records := map[bool]string{}
	for _, aFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("a first=%v", aFirst), func(t *testing.T) {
			s := tmpStore(t)
			both := rendezvous(2)
			exec := newStubExecutor()
			exec.on("entry", func(map[string]any) (map[string]any, error) { return map[string]any{"_tokens": 10}, nil })
			exec.on("a", func(map[string]any) (map[string]any, error) {
				if err := both(); err != nil {
					return nil, err
				}
				if !aFirst {
					if err := awaitBranchFinished(s, "run", "branch_router_b"); err != nil {
						return nil, err
					}
				}
				return map[string]any{"_tokens": -5000}, nil
			})
			exec.on("b", func(map[string]any) (map[string]any, error) {
				if err := both(); err != nil {
					return nil, err
				}
				if aFirst {
					if err := awaitBranchFinished(s, "run", "branch_router_a"); err != nil {
						return nil, err
					}
				}
				return map[string]any{"_tokens": 1e300}, nil
			})
			err := New(budgetFanOutWorkflow(&ir.Budget{MaxTokens: 1000}), s, exec).Run(context.Background(), "run", nil)
			got := loadEndedRun(t, s, "run")
			if !errors.Is(err, errSpendRefused) || got.code != store.FailureSpendRefused || !strings.Contains(got.run.Error, `node "a": spend refused: _tokens -5000 is negative`) {
				t.Fatalf("Engine.Run = %v, code %s, record %q; want a's refusal, the smallest key's", err, got.code, got.run.Error)
			}
			records[aFirst] = got.run.Error
		})
	}
	if records[true] != records[false] {
		t.Errorf("the record depends on which branch refused first:\n%q\n%q", records[true], records[false])
	}
}

// unbookedCounterStore parks every pause with the checkpoint's token counter
// replaced by tokens: what an engine that booked `_tokens: -5000` as is left.
type unbookedCounterStore struct {
	*store.FilesystemRunStore
	tokens int
}

func (s *unbookedCounterStore) PauseRun(ctx context.Context, id string, cp *store.Checkpoint) error {
	parked := *cp
	parked.BudgetTokensUsed = s.tokens
	return s.FilesystemRunStore.PauseRun(ctx, id, &parked)
}

// A checkpoint written by an engine that booked `_tokens: -5000` as is holds a
// negative counter. Restored as is, every resume refused the next node's
// booking on a sum the counter could not hold, blaming a node that spent
// nothing, resume after resume. The resume refuses the counter itself: it ends
// SPEND_REFUSED naming the checkpoint's counter before any node runs, and the
// checkpoint that failure writes holds the counter restored as 0, so an
// operator's resume goes on.
func TestARestoredCounterNoBookingCouldWriteEndsOneResume(t *testing.T) {
	wf := humanModeWorkflow(ir.InteractionHuman)
	wf.Budget = &ir.Budget{MaxTokens: 1000}
	integrateCalls := 0
	exec := newStubExecutor()
	exec.on("analyze", func(map[string]any) (map[string]any, error) {
		return map[string]any{"summary": "change", "_tokens": 10}, nil
	})
	exec.on("integrate", func(map[string]any) (map[string]any, error) {
		integrateCalls++
		return map[string]any{"done": true}, nil
	})
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	s := &unbookedCounterStore{FilesystemRunStore: fs, tokens: -5000}
	if err := New(wf, s, exec).Run(context.Background(), "run", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("want the run parked at the human node, got %v", err)
	}
	err = New(wf, s, exec).Resume(context.Background(), "run", map[string]any{"approved": true, "reason": "ok"})
	got := loadEndedRun(t, s, "run")
	if !errors.Is(err, errSpendRefused) || got.status != store.RunStatusFailedResumable || got.code != store.FailureSpendRefused {
		t.Fatalf("Resume = %v, status %s (%s); want the checkpoint's counter refused", err, got.status, got.code)
	}
	if !strings.Contains(err.Error(), "budget_tokens_used -5000 is negative") || integrateCalls != 0 {
		t.Fatalf("Resume = %v after %d integrate call(s); want the refusal naming the checkpoint's counter, before any node runs", err, integrateCalls)
	}
	if got.checkpoint == nil || got.checkpoint.BudgetTokensUsed != 0 {
		t.Fatalf("failure checkpoint = %+v, want the counter restored as 0", got.checkpoint)
	}
	if err := New(wf, s, exec).Resume(context.Background(), "run", nil); err != nil {
		t.Fatalf("the operator's resume = %v, want the run to go on", err)
	}
	if got := loadEndedRun(t, s, "run"); got.status != store.RunStatusFinished || integrateCalls != 1 {
		t.Fatalf("after the operator's resume: status %s, integrate ran %d time(s); want the run finished", got.status, integrateCalls)
	}
}
