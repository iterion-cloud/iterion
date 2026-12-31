package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A best_effort join goes on without a branch that failed, never without the
// answer of a human gate the run's stop kept a branch from.

// cutGateBot has one branch with a gate, and two without.
const cutGateBot = `prompt p:
  Approve?
schema decision:
  approve: bool
router fan:
  mode: fan_out_all
agent side:
  model: "m"
  readonly: true
agent other:
  model: "m"
  readonly: true
agent before:
  model: "m"
  readonly: true
human h:
  interaction: human
  output: decision
  instructions: p
agent after:
  model: "m"
  readonly: true
agent collect:
  model: "m"
  await: best_effort
workflow w:
  entry: fan
  worktree: none
  sandbox: none
  fan -> side
  fan -> other
  fan -> before
  side -> collect
  other -> collect
  before -> h
  h -> after
  after -> collect
  collect -> done
`

// spentAt closes hit once node's budget_exceeded, or its branch's end, is on
// record.
type spentAt struct {
	store.RunStore
	node string
	typ  store.EventType
	hit  chan struct{}
	once atomic.Bool
}

func (s *spentAt) Unwrap() store.RunStore { return s.RunStore }

func (s *spentAt) AppendEvent(ctx context.Context, id string, e store.Event) (*store.Event, error) {
	ev, err := s.RunStore.AppendEvent(ctx, id, e)
	if e.Type == s.typ && e.NodeID == s.node && !s.once.Swap(true) {
		close(s.hit)
	}
	return ev, err
}

// joinedWithout is the branches the join went on without, and whether it did.
func joinedWithout(t *testing.T, s store.RunStore) (failed []string, joined bool) {
	t.Helper()
	ctx, _, err := store.ObserveRun(context.Background(), s, "run")
	if err != nil {
		t.Fatal(err)
	}
	events, err := s.LoadEvents(ctx, "run")
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if ev.Type != store.EventJoinReady {
			continue
		}
		joined = true
		list, _ := ev.Data["failed_branches"].([]any)
		for _, b := range list {
			failed = append(failed, fmt.Sprint(b.(map[string]any)["branch_id"]))
		}
	}
	return failed, joined
}

// wantHeld asserts the run stopped on the router, resumable, under code, once.
func wantHeld(t *testing.T, s store.RunStore, err error, code store.FailureCode) {
	t.Helper()
	r := loadObserved(t, s, "run")
	if _, joined := joinedWithout(t, s); joined {
		t.Fatalf("GATE_SKIPPED: the join went on (err=%v status=%s)", err, r.Status)
	}
	if r.Checkpoint == nil {
		t.Fatalf("NOT_STARTED: err=%v status=%s", err, r.Status)
	}
	failed := countNodeEvents(t, s, "run", "fan", store.EventRunFailed)
	if err == nil || r.Status != store.RunStatusFailedResumable || r.FailureCode != code || r.Checkpoint.NodeID != "fan" || failed != 1 {
		t.Fatalf("STOP_UNRECORDED: err=%v status=%s code=%s at %s, run_failed=%d; want one %s on the router", err, r.Status, r.FailureCode, r.Checkpoint.NodeID, failed, code)
	}
	if code == store.FailureBudgetExceeded && (!errors.Is(err, ErrBudgetExceeded) || !strings.Contains(RemedyOf(err).Hint, "raise the exceeded budget")) {
		t.Fatalf("NO_REMEDY: err=%v hint=%q", err, RemedyOf(err).Hint)
	}
}

// wantAskedThenEnded resumes the run to its gate, answers it, and wants its end.
func wantAskedThenEnded(t *testing.T, wf *ir.Workflow, s store.RunStore, x NodeExecutor, runs *nodeRuns) {
	t.Helper()
	bg := context.Background()
	if err := New(wf, s, x).Resume(bg, "run", nil); !errors.Is(err, ErrRunPaused) || runs.of("collect") != 0 {
		t.Fatalf("NOT_ASKED: %v collect=%d", err, runs.of("collect"))
	}
	err := New(wf, s, x).Resume(bg, "run", map[string]any{"approve": true})
	if r := loadObserved(t, s, "run"); err != nil || r.Status != store.RunStatusFinished || runs.of("collect") != 1 || runs.of("after") != 1 {
		t.Fatalf("NOT_ENDED: err=%v status=%s collect=%d after=%d", err, r.Status, runs.of("collect"), runs.of("after"))
	}
}

// TestABranchTheBudgetCutShortOfItsGateHoldsTheJoin: the budget stops the branch
// at the node before its gate, by that node's own spend or by a sibling's. The
// join waits, and once the cap is raised the gate asks.
func TestABranchTheBudgetCutShortOfItsGateHoldsTheJoin(t *testing.T) {
	llm := strings.Replace(cutGateBot, "mode: fan_out_all", "mode: llm\n  model: \"m\"\n  multi: true", 1)
	for name, bot := range map[string]string{"all": cutGateBot, "llm": llm} {
		for _, spender := range []string{"before", "side"} {
			t.Run(name+"/"+spender, func(t *testing.T) {
				t.Parallel()
				wf, s, runs := enginefixture.CompileBotText(t, bot), tmpStore(t), &nodeRuns{}
				wf.Budget = &ir.Budget{MaxTokens: 1000}
				x := countedStub(runs, map[string]map[string]any{spender: {"_tokens": 1000}, "fan": {"selected_routes": []any{"side", "other", "before"}}},
					"fan", "side", "other", "before", "after", "collect")
				at := &spentAt{RunStore: s, node: "side", typ: store.EventBranchFinished, hit: make(chan struct{})}
				if spender == "side" {
					atWork := make(chan struct{})
					x.on("side", func(map[string]any) (map[string]any, error) {
						runs.add("side")
						<-atWork
						return map[string]any{"_tokens": 1000}, nil
					})
					x.on("before", func(map[string]any) (map[string]any, error) {
						if runs.add("before"); runs.of("before") > 1 {
							return map[string]any{}, nil
						}
						close(atWork)
						<-at.hit
						time.Sleep(20 * time.Millisecond) // the branch's end cancels its siblings
						return nil, errors.New("signal: killed")
					})
				}
				err := New(wf, at, x).Run(context.Background(), "run", nil)
				wantHeld(t, s, err, store.FailureBudgetExceeded)
				wf.Budget = nil
				wantAskedThenEnded(t, wf, s, x, runs)
				if runs.of(spender) != 1 {
					t.Errorf("FINISHED_NODE_REPLAYED: %s, whose spend reached the cap, ran %d times", spender, runs.of(spender))
				}
			})
		}
	}
}

// TestASpentBudgetOutranksARefusedArtifact: the node before the gate reaches the
// cap and its artifact is refused. The budget still cut the branch short of its
// gate.
func TestASpentBudgetOutranksARefusedArtifact(t *testing.T) {
	bot := strings.Replace(cutGateBot, "agent before:\n  model: \"m\"\n", "agent before:\n  model: \"m\"\n  publish: draft\n  output: decision\n", 1)
	wf, s, runs := enginefixture.CompileBotText(t, bot), tmpStore(t), &nodeRuns{}
	wf.Budget = &ir.Budget{MaxTokens: 1000}
	x := countedStub(runs, map[string]map[string]any{"before": {"approve": true, "_tokens": 1000}}, "side", "other", "before", "after", "collect")
	err := New(wf, &artifactRefused{RunStore: s}, x).Run(context.Background(), "run", nil)
	wantHeld(t, s, err, store.FailureBudgetExceeded)
	wf.Budget = nil
	wantAskedThenEnded(t, wf, s, x, runs)
}

// TestAModelNodeThatSpendsTheBudgetIsDecided: an agent that reserved a model
// effect reaches the cap with its own iteration. Its result settles the effect:
// the run reads as out of budget, and the raised cap takes it to the gate
// without running the agent again.
func TestAModelNodeThatSpendsTheBudgetIsDecided(t *testing.T) {
	for _, await := range []string{"wait_all", "best_effort"} {
		t.Run(await, func(t *testing.T) {
			t.Parallel()
			wf, s, runs := enginefixture.CompileBotText(t, strings.Replace(cutGateBot, "best_effort", await, 1)), tmpStore(t), &nodeRuns{}
			wf.Budget = &ir.Budget{MaxIterations: 3}
			at := &finishedBranches{RunStore: s, all: make(chan struct{})}
			at.n.Store(2)
			stub := countedStub(runs, nil, "side", "other", "after", "collect")
			stub.on("before", func(map[string]any) (map[string]any, error) {
				runs.add("before")
				<-at.all
				return map[string]any{}, nil
			})
			x := reservesEffects{preparedAccountingExecutor{stub}}
			err := New(wf, at, x).Run(context.Background(), "run", nil)
			wantHeld(t, s, err, store.FailureBudgetExceeded)
			if r := loadObserved(t, s, "run"); len(r.PendingModelEffects) != 0 {
				t.Fatalf("EFFECT_UNDECIDED: %d pending", len(r.PendingModelEffects))
			}
			wf.Budget = nil
			wantAskedThenEnded(t, wf, s, x, runs)
			if runs.of("before") != 1 {
				t.Errorf("FINISHED_NODE_REPLAYED: before ran %d times", runs.of("before"))
			}
		})
	}
}

// TestAJoinToleratesABranchThatFailedShortOfItsGate: the branch failed by
// itself before its gate, by a timeout of its own too, whatever the budget then
// does to its siblings.
func TestAJoinToleratesABranchThatFailedShortOfItsGate(t *testing.T) {
	for name, fault := range map[string]error{"error": errors.New("exit 3"), "timeout": fmt.Errorf("node: %w", context.DeadlineExceeded)} {
		for _, spent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/spent=%t", name, spent), func(t *testing.T) {
				t.Parallel()
				wf, s, runs := enginefixture.CompileBotText(t, cutGateBot), tmpStore(t), &nodeRuns{}
				wf.Budget = &ir.Budget{MaxTokens: 1000}
				at := &spentAt{RunStore: s, node: "before", typ: store.EventBranchFinished, hit: make(chan struct{})}
				x := countedStub(runs, nil, "other", "collect")
				x.on("before", func(map[string]any) (map[string]any, error) { return nil, fault })
				x.on("side", func(map[string]any) (map[string]any, error) {
					<-at.hit
					if spent {
						return map[string]any{"_tokens": 1000}, nil
					}
					return map[string]any{}, nil
				})
				err := New(wf, at, x).Run(context.Background(), "run", nil)
				failed, joined := joinedWithout(t, s)
				if !joined || !slices.Contains(failed, "branch_fan_before") {
					t.Fatalf("JOIN_REFUSED: err=%v joined=%t without %v", err, joined, failed)
				}
			})
		}
	}
}

// TestAHeldJoinNamesWhatHeldIt: beside the held gate, a sibling failed in a way
// the join tolerates. The run ends with what stopped the gate, never with it.
func TestAHeldJoinNamesWhatHeldIt(t *testing.T) {
	for _, c := range []struct {
		name string
		code store.FailureCode
		says string
	}{
		{"budget", store.FailureBudgetExceeded, "hard limit"},
		{"store", store.FailureNetworkTransient, "connection reset"},
		{"panic", store.FailureExecutionFailed, "panic in branch branch_fan_side: a bug"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			wf, s, runs := enginefixture.CompileBotText(t, strings.Replace(cutGateBot, "  other -> collect\n", "  other -> collect with { a: \"b\" }\n", 1)), tmpStore(t), &nodeRuns{}
			wf.Budget = &ir.Budget{MaxTokens: 1000}
			x := countedStub(runs, nil, "side", "before", "after", "collect")
			x.on("other", func(map[string]any) (map[string]any, error) {
				if runs.add("other"); runs.of("other") > 1 {
					return map[string]any{}, nil
				}
				return nil, &RuntimeError{Code: ErrCodeToolFailedPermanent, Message: "the tolerated sibling"}
			})
			otherFailed := &spentAt{RunStore: s, node: "other", typ: store.EventBranchFinished, hit: make(chan struct{})}
			before := func(out map[string]any) {
				x.on("before", func(map[string]any) (map[string]any, error) {
					runs.add("before")
					<-otherFailed.hit
					return out, nil
				})
			}
			var st store.RunStore = otherFailed
			switch c.name {
			case "budget":
				before(map[string]any{"_tokens": 950})
			case "store":
				before(map[string]any{})
				st = &gateUnasked{RunStore: otherFailed}
			case "panic":
				sideEnds := make(chan struct{})
				x.on("side", func(map[string]any) (map[string]any, error) {
					if runs.add("side"); runs.of("side") > 1 {
						return map[string]any{}, nil
					}
					<-otherFailed.hit
					defer close(sideEnds)
					panic("a bug")
				})
				x.on("before", func(map[string]any) (map[string]any, error) {
					if runs.add("before"); runs.of("before") == 1 {
						<-sideEnds
						time.Sleep(200 * time.Millisecond) // long enough for the cancellation to come
					}
					return map[string]any{}, nil
				})
			}
			err := New(wf, st, x).Run(context.Background(), "run", nil)
			wantHeld(t, s, err, c.code)
			if !strings.Contains(err.Error(), c.says) || strings.Contains(err.Error(), "tolerated sibling") {
				t.Fatalf("WRONG_CAUSE: %v", err)
			}
			wf.Budget = nil
			wantAskedThenEnded(t, wf, s, x, runs)
			if runs.of("before") != 1 {
				t.Errorf("FINISHED_NODE_REPLAYED: before ran %d times", runs.of("before"))
			}
		})
	}
}

const slotGateBot = `prompt p:
  Approve?
schema decision:
  approve: bool
schema list:
  items: json
agent plan:
  model: "m"
  output: list
router fan:
  mode: fan_out_each
  over: "{{outputs.plan.items}}"
agent pick:
  model: "m"
  readonly: true
human h:
  interaction: human
  output: decision
  instructions: p
agent after:
  model: "m"
  readonly: true
agent collect:
  model: "m"
  await: best_effort
workflow w:
  entry: plan
  worktree: none
  sandbox: none
  plan -> fan
  fan -> pick
  pick -> h when "outputs.pick.gate == true"
  pick -> collect else
  h -> after
  after -> collect
  collect -> done
`

// TestAGateCutBeforeItsSlotHoldsTheJoin: a branch parked at its gate waits for
// the slot of the answered one, which then spends the budget or panics. No
// launcher started the waiting branch: its cursor alone says where it stands.
func TestAGateCutBeforeItsSlotHoldsTheJoin(t *testing.T) {
	bg := context.Background()
	for _, end := range []string{"budget", "panic"} {
		t.Run(end, func(t *testing.T) {
			t.Parallel()
			wf, s, runs := enginefixture.CompileBotText(t, slotGateBot), tmpStore(t), &nodeRuns{}
			wf.Budget = &ir.Budget{MaxTokens: 1000, MaxParallelBranches: 1}
			x := countedStub(runs, map[string]map[string]any{"plan": {"items": []any{"a", "b", "c"}}, "pick": {"gate": true}}, "plan", "pick", "collect")
			x.on("after", func(map[string]any) (map[string]any, error) {
				if runs.add("after"); runs.of("after") > 1 {
					return map[string]any{}, nil
				} else if end == "panic" {
					panic("a bug")
				}
				return map[string]any{"_tokens": 1000}, nil
			})
			err := New(wf, s, x).Run(bg, "run", nil)
			asked := map[string]bool{}
			for range 8 {
				r := loadObserved(t, s, "run")
				if r.Status == store.RunStatusFinished {
					break
				}
				var answers map[string]any
				if r.Status == store.RunStatusPausedWaitingHuman {
					asked[r.Checkpoint.InteractionID], answers = true, map[string]any{"approve": true}
				} else {
					wantHeld(t, s, err, map[string]store.FailureCode{"budget": store.FailureBudgetExceeded, "panic": store.FailureExecutionFailed}[end])
					wf.Budget = &ir.Budget{MaxParallelBranches: 1}
				}
				err = New(wf, s, x).Resume(bg, "run", answers)
			}
			if r := loadObserved(t, s, "run"); r.Status != store.RunStatusFinished || len(asked) != 3 || runs.of("collect") != 1 {
				t.Fatalf("GATE_SKIPPED: err=%v status=%s asked %d of 3 gates, collect=%d", err, r.Status, len(asked), runs.of("collect"))
			}
			if runs.of("pick") > 5 { // one per item, and two cut at the first pause at most
				t.Errorf("FINISHED_NODE_REPLAYED: pick ran %d times", runs.of("pick"))
			}
		})
	}
}

// finishedBranches closes all once n branches ended.
type finishedBranches struct {
	store.RunStore
	n   atomic.Int32
	all chan struct{}
}

func (s *finishedBranches) Unwrap() store.RunStore { return s.RunStore }

func (s *finishedBranches) AppendEvent(ctx context.Context, id string, e store.Event) (*store.Event, error) {
	ev, err := s.RunStore.AppendEvent(ctx, id, e)
	if e.Type == store.EventBranchFinished && s.n.Add(-1) == 0 {
		close(s.all)
	}
	return ev, err
}

// TestACutKeepsABranchThatFinished: every branch but one completed before the
// pause. The answered one spends the budget at its slot, and the join still
// gets every other.
func TestACutKeepsABranchThatFinished(t *testing.T) {
	bg := context.Background()
	const quick = 8
	dag := strings.Replace(slotGateBot, "  over: \"{{outputs.plan.items}}\"\n", "  over: \"{{outputs.plan.items}}\"\n  key: id\n  depends_on: deps\n", 1)
	for name, bot := range map[string]string{"plain": slotGateBot, "dag": dag} {
		for i := range 5 {
			t.Run(fmt.Sprintf("%s/%d", name, i), func(t *testing.T) {
				t.Parallel()
				wf, s, runs := enginefixture.CompileBotText(t, bot), tmpStore(t), &nodeRuns{}
				at := &finishedBranches{RunStore: s, all: make(chan struct{})}
				at.n.Store(quick)
				items := []any{map[string]any{"id": "gate"}}
				for i := range quick {
					items = append(items, map[string]any{"id": fmt.Sprint(i)})
				}
				x := countedStub(runs, map[string]map[string]any{"plan": {"items": items}, "after": {"_tokens": 1000}}, "plan", "after", "collect")
				var gated atomic.Bool
				x.on("pick", func(map[string]any) (map[string]any, error) {
					if gated.Swap(true) {
						return map[string]any{"gate": false}, nil
					}
					<-at.all
					return map[string]any{"gate": true}, nil
				})
				if err := New(wf, at, x).Run(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
					t.Fatal(err)
				}
				wf.Budget = &ir.Budget{MaxTokens: 1000, MaxParallelBranches: 1}
				err := New(wf, s, x).Resume(bg, "run", map[string]any{"approve": true})
				if failed, joined := joinedWithout(t, s); !joined || len(failed) != 1 {
					t.Fatalf("FINISHED_BRANCH_DROPPED: err=%v joined=%t without %v", err, joined, failed)
				}
			})
		}
	}
}

// TestAnAnswerThatSpendsTheBudgetIsKept: the iteration the answered gate books
// reaches the cap. The gate finishes with its answer, and nobody is asked again.
func TestAnAnswerThatSpendsTheBudgetIsKept(t *testing.T) {
	bg := context.Background()
	for _, await := range []string{"wait_all", "best_effort"} {
		for name, bot := range map[string]string{"node next": cutGateBot, "join next": strings.NewReplacer("h -> after\n", "h -> collect\n", "  after -> collect\n", "", "agent after:\n  model: \"m\"\n  readonly: true\n", "").Replace(cutGateBot)} {
			t.Run(await+"/"+name, func(t *testing.T) {
				t.Parallel()
				wf, s, runs := enginefixture.CompileBotText(t, strings.Replace(bot, "best_effort", await, 1)), tmpStore(t), &nodeRuns{}
				x := countedStub(runs, nil, "side", "other", "before", "after", "collect")
				// The gate comes last, so the siblings are done when it is answered.
				at := &finishedBranches{RunStore: s, all: make(chan struct{})}
				at.n.Store(2)
				x.on("before", func(map[string]any) (map[string]any, error) {
					runs.add("before")
					<-at.all
					return map[string]any{}, nil
				})
				wf.Budget = &ir.Budget{MaxIterations: 4}
				if err := New(wf, at, x).Run(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
					t.Fatal(err)
				}
				err := New(wf, s, x).Resume(bg, "run", map[string]any{"approve": true})
				if countNodeEvents(t, s, "run", "h", store.EventBudgetExceeded) != 1 {
					t.Fatal("the answer did not spend the budget: the test proves nothing")
				}
				wantHeld(t, s, err, store.FailureBudgetExceeded)
				wf.Budget = nil
				err = New(wf, s, x).Resume(bg, "run", nil)
				asked := 0
				for _, node := range []string{"h", ""} {
					asked += countNodeEvents(t, s, "run", node, store.EventHumanInputRequested)
				}
				if r := loadObserved(t, s, "run"); err != nil || r.Status != store.RunStatusFinished || asked != 1 || runs.of("before") != 1 || runs.of("collect") != 1 {
					t.Fatalf("ANSWER_LOST: err=%v status=%s asked %d times, before=%d collect=%d", err, r.Status, asked, runs.of("before"), runs.of("collect"))
				}
			})
		}
	}
}

// TestAPassedGateHoldsNoJoin: the gate was answered, and the run stopped before
// its edge was chosen: the answer spent the budget, or a cancel landed. The
// resume goes past the gate and the next node fails by itself: a failed branch
// like another, though the branch's cursor is still on the gate.
func TestAPassedGateHoldsNoJoin(t *testing.T) {
	bg := context.Background()
	bot := strings.Replace(cutGateBot, "  h -> after\n", "  h -> after when \"outputs.h.approve == true\"\n  h -> collect else\n", 1)
	for _, spent := range []bool{false, true} {
		t.Run(fmt.Sprintf("spent=%t", spent), func(t *testing.T) {
			t.Parallel()
			wf, s, runs := enginefixture.CompileBotText(t, bot), tmpStore(t), &nodeRuns{}
			x := countedStub(runs, nil, "side", "other", "collect")
			at := &finishedBranches{RunStore: s, all: make(chan struct{})}
			at.n.Store(2)
			x.on("before", func(map[string]any) (map[string]any, error) {
				<-at.all
				return map[string]any{}, nil
			})
			x.on("after", func(map[string]any) (map[string]any, error) { return nil, errors.New("exit 3") })
			ctx, cancel := context.WithCancel(bg)
			defer cancel()
			var opts []EngineOption
			if spent {
				wf.Budget = &ir.Budget{MaxIterations: 4}
			} else {
				opts = append(opts, WithOnNodeFinished(stopOnceAt("h", cancel)))
			}
			if err := New(wf, at, x).Run(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
				t.Fatal(err)
			}
			if err := New(wf, s, x, opts...).Resume(ctx, "run", map[string]any{"approve": true}); err == nil {
				t.Fatal("nothing stopped the run at its gate: the test proves nothing")
			}
			if b := loadObserved(t, s, "run").Checkpoint.Parallel.Branches["branch_fan_before"]; b.CurrentNodeID != "h" || !b.EdgesPending {
				t.Fatalf("the cursor is at %s, edges pending %t: the test proves nothing", b.CurrentNodeID, b.EdgesPending)
			}
			wf.Budget = nil
			err := New(wf, s, x).Resume(bg, "run", nil)
			if failed, joined := joinedWithout(t, s); err != nil || !joined || !slices.Equal(failed, []string{"branch_fan_before"}) {
				t.Fatalf("JOIN_REFUSED: err=%v joined=%t without %v", err, joined, failed)
			}
		})
	}
}

// TestAGateNobodyWaitsAtHoldsNoJoin: a gate a model answers, and any gate of a
// dry run, is a node like another: the join goes on without a branch the budget
// cut before it, or that failed at it.
func TestAGateNobodyWaitsAtHoldsNoJoin(t *testing.T) {
	for _, who := range []string{"model", "dry run"} {
		for _, at := range []string{"before", "h"} {
			t.Run(who+"/"+at, func(t *testing.T) {
				t.Parallel()
				wf, s, runs := enginefixture.CompileBotText(t, cutGateBot), tmpStore(t), &nodeRuns{}
				var opts []EngineOption
				if who == "model" {
					wf.Nodes["h"].(*ir.HumanNode).Interaction = ir.InteractionLLM
				} else {
					opts = append(opts, WithSimulation(Simulation{AnswerHumans: true}))
				}
				x := countedStub(runs, nil, "side", "other", "before", "collect")
				if at == "before" {
					wf.Budget = &ir.Budget{MaxTokens: 1000}
					x.on("before", func(map[string]any) (map[string]any, error) { return map[string]any{"_tokens": 1000}, nil })
				} else {
					x.on("h", func(map[string]any) (map[string]any, error) { return nil, errors.New("no answer") })
				}
				err := New(wf, s, x, opts...).Run(context.Background(), "run", nil)
				if failed, joined := joinedWithout(t, s); !joined || !slices.Contains(failed, "branch_fan_before") {
					t.Fatalf("JOIN_REFUSED: err=%v joined=%t without %v", err, joined, failed)
				}
			})
		}
	}
}

// TestADependentOfAnItemThatEndedPastItsGate: item b waits for item a, whose
// gate was answered. When a then fails, b is a failed branch like another; when
// the budget cuts a, it keeps b from its gate, and the join waits.
func TestADependentOfAnItemThatEndedPastItsGate(t *testing.T) {
	bg := context.Background()
	bot := strings.NewReplacer("  over: \"{{outputs.plan.items}}\"\n", "  over: \"{{outputs.plan.items}}\"\n  key: id\n  depends_on: deps\n",
		"  fan -> pick\n  pick -> h when \"outputs.pick.gate == true\"\n  pick -> collect else\n", "  fan -> h\n",
		"agent pick:\n  model: \"m\"\n  readonly: true\n", "").Replace(slotGateBot)
	for i := range 10 { // b learns of a's end from a itself, or from the cancellation
		spent := i > 0
		t.Run(fmt.Sprintf("spent=%t/%d", spent, i), func(t *testing.T) {
			t.Parallel()
			wf, s, runs := enginefixture.CompileBotText(t, bot), tmpStore(t), &nodeRuns{}
			wf.Budget = &ir.Budget{MaxTokens: 1000}
			x := countedStub(runs, map[string]map[string]any{"plan": {"items": []any{map[string]any{"id": "a"}, map[string]any{"id": "b", "deps": []any{"a"}}}}}, "plan", "collect")
			x.on("after", func(map[string]any) (map[string]any, error) {
				if spent {
					return map[string]any{"_tokens": 1000}, nil
				}
				return nil, errors.New("exit 3")
			})
			if err := New(wf, s, x).Run(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
				t.Fatal(err)
			}
			err := New(wf, s, x).Resume(bg, "run", map[string]any{"approve": true})
			if spent {
				wantHeld(t, s, err, store.FailureBudgetExceeded)
			} else if failed, _ := joinedWithout(t, s); err != nil || len(failed) != 2 {
				t.Fatalf("JOIN_REFUSED: err=%v, joined without %v", err, failed)
			}
		})
	}
}

// TestASubbotChildAtItsGateHoldsTheJoin: the branch waits on a child that waits
// for its human, or whose own child does, when a sibling spends the budget.
func TestASubbotChildAtItsGateHoldsTheJoin(t *testing.T) {
	bg := context.Background()
	bot := strings.NewReplacer("agent before:\n  model: \"m\"\n  readonly: true\n", "subbot before:\n  source: \"child.bot\"\n  isolated: true\n",
		"  before -> h\n", "  before -> collect\n", "  h -> after\n  after -> collect\n", "",
		"human h:\n  interaction: human\n  output: decision\n  instructions: p\n", "", "agent after:\n  model: \"m\"\n  readonly: true\n", "").Replace(cutGateBot)
	for _, c := range []struct {
		name          string
		child, nested store.RunStatus
		code          store.FailureCode // of child's end
		held          bool
	}{
		{"child", store.RunStatusPausedWaitingHuman, "", "", true},
		{"grandchild", store.RunStatusRunning, store.RunStatusPausedWaitingHuman, "", true},
		{"grandchild, the child cancelled", store.RunStatusCancelled, store.RunStatusPausedWaitingHuman, store.FailureCancelled, true},
		{"grandchild, the child cancelled without a cause", store.RunStatusCancelled, store.RunStatusPausedWaitingHuman, "", true},
		{"grandchild, the child interrupted", store.RunStatusFailedResumable, store.RunStatusPausedWaitingHuman, store.FailureInterrupted, true},
		{"grandchild, the child stopped by its operator", store.RunStatusFailedResumable, store.RunStatusPausedWaitingHuman, store.FailureCancelled, true},
		{"grandchild, the child failed by itself", store.RunStatusFailedResumable, store.RunStatusPausedWaitingHuman, store.FailureExecutionFailed, false},
		{"at work", store.RunStatusRunning, store.RunStatusRunning, "", false},
		{"finished past it", store.RunStatusFinished, store.RunStatusPausedWaitingHuman, "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			wf, s, runs := enginefixture.CompileBotText(t, bot), tmpStore(t), &nodeRuns{}
			wf.Budget = &ir.Budget{MaxTokens: 1000}
			waiting := make(chan struct{})
			child := func(id, parent string, status store.RunStatus, code store.FailureCode) error {
				if _, err := store.AsParentedRunCreator(s).CreateChildRun(bg, id, "child", parent, nil); err != nil {
					return err
				}
				return s.UpdateRunStatusCoded(bg, id, status, "", code)
			}
			runner := func(ctx context.Context, req SubbotRequest) (map[string]any, error) {
				if runs.add("before"); runs.of("before") > 1 {
					return map[string]any{}, nil
				}
				err := errors.Join(child("kid", "run", c.child, c.code), s.SetSubbotChild(bg, "run", req.ReattachKey, "kid"))
				if c.nested != "" {
					err = errors.Join(err, child("grandkid", "kid", c.nested, ""), s.SetSubbotChild(bg, "kid", "n", "grandkid"))
				}
				if err != nil {
					t.Error(err)
				}
				close(waiting)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			x := countedStub(runs, nil, "other", "collect")
			x.on("side", func(map[string]any) (map[string]any, error) {
				<-waiting
				return map[string]any{"_tokens": 1000}, nil
			})
			err := New(wf, s, x, WithSubbotRunner(runner)).Run(bg, "run", nil)
			if !c.held {
				if failed, joined := joinedWithout(t, s); !joined {
					t.Fatalf("JOIN_REFUSED: %v, without %v", err, failed)
				}
				return
			}
			wantHeld(t, s, err, store.FailureBudgetExceeded)
			wf.Budget = nil
			err = New(wf, s, countedStub(runs, nil, "side", "other", "collect"), WithSubbotRunner(runner)).Resume(bg, "run", nil)
			if r := loadObserved(t, s, "run"); err != nil || r.Status != store.RunStatusFinished || runs.of("collect") != 1 {
				t.Fatalf("NOT_ENDED: err=%v status=%s collect=%d", err, r.Status, runs.of("collect"))
			}
		})
	}
}

// childBot has a gate in one branch, and a child behind a node in the other.
const childBot = `prompt p:
  Approve?
schema decision:
  approve: bool
router fan:
  mode: fan_out_all
agent side:
  model: "m"
  readonly: true
agent prep:
  model: "m"
  readonly: true
subbot kid:
  source: "child.bot"
  isolated: true
human h:
  interaction: human
  output: decision
  instructions: p
agent collect:
  model: "m"
  await: best_effort
workflow w:
  entry: fan
  worktree: none
  sandbox: none
  fan -> side
  fan -> prep
  side -> h
  h -> collect
  prep -> kid
  kid -> collect
  collect -> done
`

// TestAWaitingChildHoldsTheJoinWhateverEndedTheWait: a child waits for its human
// when one read of its record fails, so its branch fails by itself. Nobody has
// answered: the join waits, and the resume goes on with the same child.
func TestAWaitingChildHoldsTheJoinWhateverEndedTheWait(t *testing.T) {
	bg := context.Background()
	bot := strings.NewReplacer("  side -> h\n  h -> collect\n", "  side -> collect\n", "human h:\n  interaction: human\n  output: decision\n  instructions: p\n", "").Replace(childBot)
	wf, s, runs := enginefixture.CompileBotText(t, bot), tmpStore(t), &nodeRuns{}
	runner := func(_ context.Context, req SubbotRequest) (map[string]any, error) {
		if runs.add("kid"); runs.of("kid") > 1 {
			return map[string]any{}, nil
		}
		if _, err := store.AsParentedRunCreator(s).CreateChildRun(bg, "kid", "child", "run", nil); err != nil {
			t.Error(err)
		}
		if err := errors.Join(s.UpdateRunStatus(bg, "kid", store.RunStatusPausedWaitingHuman, ""), s.SetSubbotChild(bg, "run", req.ReattachKey, "kid")); err != nil {
			t.Error(err)
		}
		return nil, errors.New("load run: exit 3")
	}
	x := countedStub(runs, nil, "side", "prep", "collect")
	err := New(wf, s, x, WithSubbotRunner(runner)).Run(bg, "run", nil)
	wantHeld(t, s, err, store.FailureExecutionFailed)
	err = New(wf, s, x, WithSubbotRunner(runner)).Resume(bg, "run", nil)
	if r := loadObserved(t, s, "run"); err != nil || r.Status != store.RunStatusFinished || runs.of("collect") != 1 {
		t.Fatalf("NOT_ENDED: err=%v status=%s collect=%d", err, r.Status, runs.of("collect"))
	}
}

// TestAWaitingChildHoldsABranchThatEndsShortOfIt: a branch held for its child
// starts over, and fails or is cut at the node before it. The child still asks:
// the join waits, until the answer has come.
func TestAWaitingChildHoldsABranchThatEndsShortOfIt(t *testing.T) {
	bot := strings.NewReplacer("  side -> h\n  h -> collect\n", "  side -> collect\n", "human h:\n  interaction: human\n  output: decision\n  instructions: p\n", "").Replace(childBot)
	for name, second := range map[string]struct {
		out  map[string]any
		err  error
		code store.FailureCode
	}{
		"failed by itself": {err: errors.New("exit 3"), code: store.FailureExecutionFailed},
		"cut":              {out: map[string]any{"_tokens": 1000}, code: store.FailureBudgetExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bg := context.Background()
			wf, s, runs := enginefixture.CompileBotText(t, bot), tmpStore(t), &nodeRuns{}
			wf.Budget = &ir.Budget{MaxTokens: 1000}
			runner := func(_ context.Context, req SubbotRequest) (map[string]any, error) {
				if runs.add("kid"); runs.of("kid") > 1 {
					return map[string]any{}, s.ClearSubbotChild(bg, "run", req.ReattachKey)
				}
				if _, err := store.AsParentedRunCreator(s).CreateChildRun(bg, "kid", "child", "run", nil); err != nil {
					t.Error(err)
				}
				if err := errors.Join(s.UpdateRunStatus(bg, "kid", store.RunStatusPausedWaitingHuman, ""), s.SetSubbotChild(bg, "run", req.ReattachKey, "kid")); err != nil {
					t.Error(err)
				}
				return nil, errors.New("load run: exit 3")
			}
			x := countedStub(runs, nil, "side", "collect")
			x.on("prep", func(map[string]any) (map[string]any, error) {
				if runs.add("prep"); runs.of("prep") == 2 {
					return second.out, second.err
				}
				return map[string]any{}, nil
			})
			err := New(wf, s, x, WithSubbotRunner(runner)).Run(bg, "run", nil)
			wantHeld(t, s, err, store.FailureExecutionFailed)
			err = New(wf, s, x, WithSubbotRunner(runner)).Resume(bg, "run", nil)
			if runs.of("prep") != 2 || runs.of("kid") != 1 {
				t.Fatalf("NOT_SHORT_OF_IT: prep=%d kid=%d", runs.of("prep"), runs.of("kid"))
			}
			if _, joined := joinedWithout(t, s); joined {
				t.Fatalf("GATE_SKIPPED: the join went on (err=%v)", err)
			}
			if r := loadObserved(t, s, "run"); err == nil || r.Status != store.RunStatusFailedResumable || r.FailureCode != second.code {
				t.Fatalf("STOP_UNRECORDED: err=%v status=%s code=%s; want %s", err, r.Status, r.FailureCode, second.code)
			}

			wf.Budget = nil // the cap is raised, the child answered
			if err := s.UpdateRunStatus(bg, "kid", store.RunStatusFinished, ""); err != nil {
				t.Fatal(err)
			}
			err = New(wf, s, x, WithSubbotRunner(runner)).Resume(bg, "run", nil)
			if r := loadObserved(t, s, "run"); err != nil || r.Status != store.RunStatusFinished || runs.of("collect") != 1 || runs.of("kid") != 2 {
				t.Fatalf("NOT_ENDED: err=%v status=%s collect=%d kid=%d", err, r.Status, runs.of("collect"), runs.of("kid"))
			}
		})
	}
}

// unreadRun fails the reads of one run.
type unreadRun struct {
	store.RunStore
	id string
}

func (s *unreadRun) Unwrap() store.RunStore { return s.RunStore }

func (s *unreadRun) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	if id == s.id {
		return store.RunDataHeader{}, errors.New("connection reset")
	}
	return store.AsRunDataHeaderStore(s.RunStore).ObserveRunDataHeader(ctx, id)
}

// TestWhoseChildHoldsABranch reads the owner of a waiting child off the key it
// is recorded under. The branch has other children, which finished.
func TestWhoseChildHoldsABranch(t *testing.T) {
	wf := enginefixture.CompileBotText(t, childBot)
	wf.Nodes["one.kid"] = wf.Nodes["kid"] // as in a group
	for _, c := range []struct {
		name, key string
		unread    string
		want      bool
	}{
		{name: "its own", key: "kid#branch_fan_one_k", want: true},
		{name: "its own, in a loop", key: "kid@inner=0;outer=1#branch_fan_one_k", want: true},
		{name: "its own, in a group", key: "one_kid#branch_fan_one_k", want: true},
		{name: "a sibling's", key: "kid#branch_fan_side"},
		{name: "the trunk's", key: "kid"},
		{name: "of a node this workflow no longer has", key: "gone#branch_fan_one_k"},
		{name: "one that does not read", key: "gone#branch_fan_one_k", unread: "done-0", want: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			bg, s := context.Background(), tmpStore(t)
			_, err := s.CreateRun(bg, "run", wf.Name, nil)
			child := func(id, key string, status store.RunStatus) {
				_, cerr := store.AsParentedRunCreator(s).CreateChildRun(bg, id, "child", "run", nil)
				err = errors.Join(err, cerr, s.UpdateRunStatus(bg, id, status, ""), s.SetSubbotChild(bg, "run", key, id))
			}
			child("asks", c.key, store.RunStatusPausedWaitingHuman)
			for i := range 3 {
				child(fmt.Sprintf("done-%d", i), fmt.Sprintf("kid@inner=%d#branch_fan_one_k", i+2), store.RunStatusFinished)
			}
			if err != nil {
				t.Fatal(err)
			}
			e, rs := New(wf, &unreadRun{RunStore: s, id: c.unread}, newStubExecutor()), &runState{ctx: bg, runID: "run"}
			for range 8 { // the record is a map: whichever child it gives first
				if got := e.childAsks(rs, "branch_fan_one.k", func() (map[string][]string, error) { return e.boundChildren(rs) }); got != c.want {
					t.Fatalf("asks=%t, want %t", got, c.want)
				}
			}
		})
	}
}

// joinReads counts the reads of the run once left branches have ended, and calls
// first on the first one, whose error that read answers.
type joinReads struct {
	store.RunStore
	left, reads atomic.Int32
	first       func() error
}

func (s *joinReads) Unwrap() store.RunStore { return s.RunStore }

func (s *joinReads) AppendEvent(ctx context.Context, id string, e store.Event) (*store.Event, error) {
	ev, err := s.RunStore.AppendEvent(ctx, id, e)
	switch e.Type {
	case store.EventBranchFinished:
		s.left.Add(-1)
	case store.EventJoinReady:
		s.left.Add(1) // the join is over
	}
	return ev, err
}

func (s *joinReads) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	if id == "run" && s.left.Load() == 0 && s.reads.Add(1) == 1 && s.first != nil {
		if err := s.first(); err != nil {
			return store.RunDataHeader{}, err
		}
	}
	return store.AsRunDataHeaderStore(s.RunStore).ObserveRunDataHeader(ctx, id)
}

// failingBot has two branches that fail by themselves, one of them short of a
// subbot. Nobody waits for a human.
var failingBot = strings.NewReplacer("  side -> h\n  h -> collect\n", "  side -> collect\n", "human h:\n  interaction: human\n  output: decision\n  instructions: p\n", "").Replace(childBot)

// TestAJoinReadsTheRunOnce: whatever the number of branches that failed.
func TestAJoinReadsTheRunOnce(t *testing.T) {
	wf, runs := enginefixture.CompileBotText(t, failingBot), &nodeRuns{}
	s := &joinReads{RunStore: tmpStore(t)}
	s.left.Store(2)
	x := countedStub(runs, nil, "collect")
	for _, id := range []string{"side", "prep"} {
		x.on(id, func(map[string]any) (map[string]any, error) { return nil, errors.New("exit 3") })
	}
	err := New(wf, s, x).Run(context.Background(), "run", nil)
	if failed, joined := joinedWithout(t, s); err != nil || !joined || len(failed) != 2 {
		t.Fatalf("JOIN_REFUSED: err=%v joined=%t without %v", err, joined, failed)
	}
	if got := s.reads.Load(); got != 1 {
		t.Errorf("the join read the run %d times, want 1", got)
	}
}

// TestAJoinHeldByAFailedReadSaysSo: nobody waits, but the record that would say
// so does not read. The run stops, names the read, and the resume goes on.
func TestAJoinHeldByAFailedReadSaysSo(t *testing.T) {
	wf, runs := enginefixture.CompileBotText(t, failingBot), &nodeRuns{}
	s := &joinReads{RunStore: tmpStore(t), first: func() error { return errors.New("connection reset") }}
	s.left.Store(2)
	x := countedStub(runs, nil, "side", "collect")
	x.on("prep", func(map[string]any) (map[string]any, error) { return nil, errors.New("exit 3") })
	err := New(wf, s, x).Run(context.Background(), "run", nil)
	if r := loadObserved(t, s, "run"); err == nil || !strings.Contains(r.Error, "connection reset") || strings.Contains(r.Error, "human gate of") {
		t.Fatalf("CAUSE_UNSAID: err=%v status=%s: %s", err, r.Status, r.Error)
	}
	if err := New(wf, s, x).Resume(context.Background(), "run", nil); err != nil || runs.of("collect") != 1 || runs.of("side") != 1 {
		t.Errorf("NOT_ENDED: err=%v collect=%d side=%d", err, runs.of("collect"), runs.of("side"))
	}
}

// TestAStopDuringTheJoinsReadIsAStop: the read a stop refused says nothing of a
// gate. The run is recorded as stopped, not as held by one.
func TestAStopDuringTheJoinsReadIsAStop(t *testing.T) {
	for cause, want := range map[error]store.FailureCode{context.Canceled: store.FailureCancelled, ErrRunInterrupted: store.FailureInterrupted} {
		t.Run(string(want), func(t *testing.T) {
			wf, runs := enginefixture.CompileBotText(t, failingBot), &nodeRuns{}
			ctx, stop := context.WithCancelCause(context.Background())
			defer stop(nil)
			s := &joinReads{RunStore: tmpStore(t), first: func() error { stop(cause); return nil }}
			s.left.Store(2)
			x := countedStub(runs, nil, "side", "collect")
			x.on("prep", func(map[string]any) (map[string]any, error) { return nil, errors.New("exit 3") })
			err := New(wf, s, x).Run(ctx, "run", nil)
			if r := loadObserved(t, s, "run"); r.FailureCode != want || runs.of("collect") != 0 {
				t.Errorf("STOP_RECORDED_AS_A_FAILURE: status=%s code=%s collect=%d err=%v; want %s", r.Status, r.FailureCode, runs.of("collect"), err, want)
			}
		})
	}
}

// TestAWaitingChildIsFoundInALoopEnteredAgain: the outer loop enters the inner
// one again on a plain edge, which restarts the inner counter in memory alone.
// The child of that pass waits for its human under the restarted counter, not
// under the one of the cursor.
func TestAWaitingChildIsFoundInALoopEnteredAgain(t *testing.T) {
	bg := context.Background()
	bot := strings.NewReplacer("  side -> h\n  h -> collect\n", "  side -> collect\n", "human h:\n  interaction: human\n  output: decision\n  instructions: p\n", "agent check:\n  model: \"m\"\n  readonly: true\n  output: decision\nagent tail:\n  model: \"m\"\n  readonly: true\n  output: decision\n",
		"  kid -> collect\n", "  kid -> check\n  check -> kid as inner(5) when \"outputs.check.approve == false\"\n  check -> tail else\n  tail -> prep as outer(5) when \"outputs.tail.approve == false\"\n  tail -> collect else\n").Replace(childBot)
	wf, s, runs := enginefixture.CompileBotText(t, bot), tmpStore(t), &nodeRuns{}
	const waits = 3 // two passes of the inner loop, then the first of the next outer one
	runner := func(_ context.Context, req SubbotRequest) (map[string]any, error) {
		if runs.add("kid"); runs.of("kid") != waits {
			return map[string]any{}, nil
		}
		if _, err := store.AsParentedRunCreator(s).CreateChildRun(bg, "kid", "child", "run", nil); err != nil {
			t.Error(err)
		}
		if err := errors.Join(s.UpdateRunStatus(bg, "kid", store.RunStatusPausedWaitingHuman, ""), s.SetSubbotChild(bg, "run", req.ReattachKey, "kid")); err != nil {
			t.Error(err)
		}
		return nil, errors.New("load run: exit 3")
	}
	x := countedStub(runs, nil, "side", "prep", "collect")
	x.on("check", func(map[string]any) (map[string]any, error) {
		runs.add("check")
		return map[string]any{"approve": runs.of("check")%2 == 0}, nil
	})
	x.on("tail", func(map[string]any) (map[string]any, error) {
		runs.add("tail")
		return map[string]any{"approve": runs.of("tail") > 1}, nil
	})
	err := New(wf, s, x, WithSubbotRunner(runner)).Run(bg, "run", nil)
	if runs.of("kid") != waits || runs.of("tail") != 1 {
		t.Fatalf("NOT_THE_PASS: kid=%d tail=%d", runs.of("kid"), runs.of("tail"))
	}
	wantHeld(t, s, err, store.FailureExecutionFailed)
}

// TestAChildsOwnCapIsNotTheRunsBudget: a child dies of a cap of its own. Its
// branch failed by itself: it cuts no sibling, whose gate asks, and holds
// nothing. What the branch finished before the child does not run again.
//
// The end of a child that paused before it is read from its record, which keeps
// the code and no sentinel.
func TestAChildsOwnCapIsNotTheRunsBudget(t *testing.T) {
	for name, cause := range map[string]error{"live": ErrBudgetExceeded, "from its record": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			childReachesItsCap(t, &RuntimeError{Code: ErrCodeBudgetExceeded, Message: "budget exceeded: tokens (1000/1000)", Cause: cause})
		})
	}
}

func childReachesItsCap(t *testing.T, end error) {
	bg := context.Background()
	wf, s, runs := enginefixture.CompileBotText(t, childBot), tmpStore(t), &nodeRuns{}
	died := make(chan struct{})
	runner := func(context.Context, SubbotRequest) (map[string]any, error) {
		if runs.add("kid"); runs.of("kid") == 1 {
			defer close(died)
		}
		return nil, end
	}
	x := countedStub(runs, nil, "prep", "collect") // prep runs once: its cursor stands at kid
	x.on("side", func(map[string]any) (map[string]any, error) {
		runs.add("side")
		<-died
		time.Sleep(200 * time.Millisecond) // long enough for a cancellation to come
		return map[string]any{}, nil
	})
	if err := New(wf, s, x, WithSubbotRunner(runner)).Run(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("SIBLING_CUT: %v", err)
	}
	err := New(wf, s, x, WithSubbotRunner(runner)).Resume(bg, "run", map[string]any{"approve": true})
	if failed, joined := joinedWithout(t, s); err != nil || !joined || !slices.Equal(failed, []string{"branch_fan_prep"}) || runs.of("side") != 1 {
		t.Fatalf("JOIN_REFUSED: err=%v joined=%t without %v, side=%d", err, joined, failed, runs.of("side"))
	}
	if runs.of("prep") != 1 {
		t.Errorf("FINISHED_NODE_REPLAYED: prep ran %d times", runs.of("prep"))
	}
}

// TestAJoinQuotesTheItemThatFailed: b is skipped behind a. The run says what a
// ended on, once, whichever comes first.
func TestAJoinQuotesTheItemThatFailed(t *testing.T) {
	bot := strings.NewReplacer("  over: \"{{outputs.plan.items}}\"\n", "  over: \"{{outputs.plan.items}}\"\n  key: id\n  depends_on: deps\n",
		"  fan -> pick\n  pick -> h when \"outputs.pick.gate == true\"\n  pick -> collect else\n", "  fan -> after\n", "  h -> after\n", "",
		"human h:\n  interaction: human\n  output: decision\n  instructions: p\n", "", "agent pick:\n  model: \"m\"\n  readonly: true\n", "", "best_effort", "wait_all").Replace(slotGateBot)
	for _, spent := range []bool{false, true} {
		t.Run(fmt.Sprintf("spent=%t", spent), func(t *testing.T) {
			t.Parallel()
			wf, s, runs := enginefixture.CompileBotText(t, bot), tmpStore(t), &nodeRuns{}
			wf.Budget = &ir.Budget{MaxTokens: 1000}
			x := countedStub(runs, map[string]map[string]any{"plan": {"items": []any{map[string]any{"id": "b", "deps": []any{"a"}}, map[string]any{"id": "a"}}}}, "plan", "collect")
			want := `2 branch(es) failed: node "after" in branch branch_fan_1: exit 3`
			if spent {
				want = "1 of 2 branch(es) refused on a spent budget"
			}
			x.on("after", func(map[string]any) (map[string]any, error) {
				if spent {
					return map[string]any{"_tokens": 1000}, nil
				}
				return nil, errors.New("exit 3")
			})
			err := New(wf, s, x).Run(context.Background(), "run", nil)
			if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "skipped") {
				t.Fatalf("WRONG_ITEM: %v; want %q", err, want)
			}
		})
	}
}

// TestWhichFailedBranchHoldsTheJoin reads the rule off the cursor on record and
// the branch's end, one at a time.
func TestWhichFailedBranchHoldsTheJoin(t *testing.T) {
	const loopBot = `prompt p:
  Approve?
schema decision:
  approve: bool
router fan:
  mode: fan_out_all
human h:
  interaction: human
  output: decision
  instructions: p
agent fix:
  model: "m"
  readonly: true
agent last:
  model: "m"
  readonly: true
agent plain:
  model: "m"
  readonly: true
human collect:
  interaction: human
  output: decision
  instructions: p
  await: best_effort
workflow w:
  entry: fan
  worktree: none
  sandbox: none
  fan -> h
  fan -> plain
  h -> last when "outputs.h.approve == true"
  h -> fix else
  fix -> h as again(3)
  fix -> last when "loop.again.iteration >= 3"
  last -> collect
  plain -> collect
  collect -> done
`
	wf := enginefixture.CompileBotText(t, loopBot)
	e := New(wf, tmpStore(t), newStubExecutor())
	stop := &runCancelledError{ctxErr: context.Canceled}
	spent := fmt.Errorf("%w: tokens", ErrBudgetExceeded)
	own := errors.New("exit 3")
	child := &RuntimeError{Code: ErrCodeBudgetExceeded, Cause: &childEnd{spent}}
	capped := &RuntimeError{Code: ErrCodeNoOutgoingEdge, Cause: &LoopDeclined{Loop: "again", Reason: "loop_cap"}}
	for _, c := range []struct {
		name, cursor string
		pending      bool   // the cursor's node finished, its edge is to choose
		at           string // where the branch stood, "-" past a node no edge left; unset: it never started
		skipped      bool
		cut          bool
		err          error
		want         bool
	}{
		{name: "failed at the gate", cursor: "h", err: own, want: true},
		{name: "stopped at the gate, by nobody known", cursor: "h", err: stop, want: true},
		{name: "answered, no edge", cursor: "h", at: "-", err: capped},
		{name: "failed at the gate, its cursor behind", cursor: "fix", at: "h", err: own, want: true},
		{name: "failed past the gate, its cursor on it", cursor: "h", at: "last", err: own},
		{name: "a child reached its own cap short of the gate", cursor: "fix", at: "fix", cut: true, err: child},
		{name: "skipped behind a failed item", cursor: "h", skipped: true, err: own},
		{name: "skipped behind an item the budget cut", cursor: "h", skipped: true, cut: true, err: spent, want: true},
		{name: "skipped behind an item that panicked", cursor: "fix", skipped: true, cut: true, err: branchPanic("a", "a bug"), want: true},
		{name: "skipped behind an item whose child panicked", cursor: "fix", skipped: true, err: &RuntimeError{Cause: &childEnd{branchPanic("x", "a bug")}}},
		{name: "a child stopped by another than this run", cursor: "fix", at: "fix", cut: true, err: &RuntimeError{Cause: &childEnd{stop}}},
		{name: "panicked short of the gate", cursor: "fix", at: "fix", cut: true, err: branchPanic("b", "a bug")},
		{name: "spent short of the gate", cursor: "fix", cut: true, err: spent, want: true},
		{name: "cut short of the gate", cursor: "fix", cut: true, err: stop, want: true},
		{name: "a stop nothing sent", cursor: "fix", err: stop},
		{name: "failed short of the gate", cursor: "fix", cut: true, err: own},
		{name: "its own timeout, short of the gate", cursor: "fix", cut: true, err: context.DeadlineExceeded},
		{name: "cut past the gate", cursor: "last", cut: true, err: spent},
		{name: "cut with no gate but the join", cursor: "plain", cut: true, err: spent},
		{name: "cut at the join", cursor: "collect", cut: true, err: stop},
		{name: "answered, its edge to choose", cursor: "h", pending: true, err: spent, want: true},
		{name: "finished past the gate, its edge to choose", cursor: "last", pending: true, cut: true, err: spent},
	} {
		t.Run(c.name, func(t *testing.T) {
			rs := &runState{ctx: context.Background(), runID: "run", parallel: newParallelExecutionState(&store.ParallelCheckpoint{
				Branches: map[string]*store.BranchCheckpoint{"b": {BranchID: "b", CurrentNodeID: c.cursor, EdgesPending: c.pending}},
			})}
			if c.at != "" {
				rs.parallel.standAt("b", strings.TrimPrefix(c.at, "-"), nil)
			}
			if got := e.gateHolds(rs, &branchResult{branchID: "b", err: c.err, skipped: c.skipped}, "collect", c.cut, func() (map[string][]string, error) { return nil, nil }); got != c.want {
				t.Errorf("held=%t, want %t", got, c.want)
			}
		})
	}
}

// TestAHeldJoinQuotesNoOtherEnd: beside what holds the join stand ends that did
// not: a child's own cap, an item skipped behind another. The run quotes neither,
// and a child's cap cuts nobody.
func TestAHeldJoinQuotesNoOtherEnd(t *testing.T) {
	wf := enginefixture.CompileBotText(t, cutGateBot)
	e := New(wf, tmpStore(t), newStubExecutor())
	child := &RuntimeError{Code: ErrCodeBudgetExceeded, Message: "the child's cap", Cause: &childEnd{fmt.Errorf("%w: tokens", ErrBudgetExceeded)}}
	bug := branchPanic("a", "a bug")
	childBug := &RuntimeError{Code: ErrCodeExecutionFailed, Message: "the child's bug", Cause: &childEnd{bug}}
	for _, c := range []struct {
		name    string
		results []*branchResult // branch a stood at other, b at before, c at h, d at side
		want    string          // in the error; "" when the join goes on
	}{
		{"a gate that failed, and a child's cap", []*branchResult{{branchID: "a", err: child}, {branchID: "c", err: errors.New("exit 3")}}, "exit 3"},
		{"a stop of its own, and a child's panic", []*branchResult{{branchID: "a", err: childBug}, {branchID: "b", err: context.Canceled}}, ""},
		{"cut by a panic, and a child's panic", []*branchResult{{branchID: "a", err: childBug}, {branchID: "b", err: context.Canceled}, {branchID: "d", err: branchPanic("d", "a bug")}}, "failed: panic in branch d: a bug"},
		{"a stop of its own, and a child's cap", []*branchResult{{branchID: "a", err: child}, {branchID: "b", err: context.Canceled}}, ""},
		{"skipped behind a panic", []*branchResult{{branchID: "a", err: bug}, {branchID: "b", err: &skippedBehind{branchID: "b", end: bug}, skipped: true}}, "failed: panic in branch a: a bug"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rs := &runState{ctx: context.Background(), runID: "run", parallel: newParallelInvocation("fan", "k", map[string]string{"a": "other", "b": "before", "c": "h", "d": "side"}, nil)}
			err := e.heldAtGate(rs, "collect", c.results)
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "the child's")) {
				t.Errorf("WRONG_VERDICT: %v; want %q", err, c.want)
			}
		})
	}
	if skipped := (&skippedBehind{branchID: "b", end: bug}); !errors.Is(skipped, errBranchPanicked) || strings.Contains(skipped.Error(), "a bug") {
		t.Errorf("WRONG_VERDICT: %v; want the cause in the chain, its text once, on the item it ended", skipped)
	}
	undecided := &RuntimeError{Code: ErrCodeAmbiguousEffect, Message: "the call"}
	if got := firstAmbiguousBranchErr([]*branchResult{{branchID: "a", err: &skippedBehind{branchID: "a", end: undecided}, skipped: true}, {branchID: "b", err: undecided}}); got != error(undecided) {
		t.Errorf("WRONG_VERDICT: %v; want the item's own end", got)
	}
}
