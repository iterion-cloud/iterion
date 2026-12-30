package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A checkpoint whose edges are pending names a node that finished: a resume
// chooses its edges and never runs it again. These tests hold the other half
// of that contract — when the marker must give way (a routing failure, a
// corrected answer, a source that made the node a router), and what every
// writer and reader of such a stop records.

// stopIn fires the stop the first time the context is read under a call of
// frame, a function name as it reads in a stack (".selectEdgeRS(").
type stopIn struct {
	context.Context
	frame string
	fire  func()
}

func (c *stopIn) Err() error {
	if strings.Contains(string(debug.Stack()), c.frame) {
		c.fire()
	}
	return c.Context.Err()
}

func (c *stopIn) Done() <-chan struct{} { _ = c.Err(); return c.Context.Done() }

// nthFinish returns an onNodeFinished hook that fires the stop the nth time
// node finishes.
func nthFinish(node string, n int32, fire func()) func(context.Context, string, string, map[string]any) {
	var seen atomic.Int32
	return func(ctx context.Context, _, finished string, _ map[string]any) {
		if finished == node && seen.Add(1) == n {
			fire()
			awaitStopped(ctx)
		}
	}
}

// countNodeEvents counts the run's events of typ on node.
func countNodeEvents(t *testing.T, s store.RunStore, runID, node string, typ store.EventType) int {
	t.Helper()
	readCtx, _, err := store.ObserveRun(context.Background(), s, runID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := s.LoadEvents(readCtx, runID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range events {
		if ev.Type == typ && ev.NodeID == node {
			n++
		}
	}
	return n
}

func loadObserved(t *testing.T, s store.RunStore, runID string) *store.Run {
	t.Helper()
	_, r, err := store.ObserveRun(context.Background(), s, runID)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

const pendingLoopBot = `schema s:
  ok: bool
agent a:
  model: "m"
  output: s
agent b:
  model: "m"
workflow w:
  entry: a
  worktree: none
  sandbox: none
  a -> b when "outputs.a.ok == true"
  a -> a as retry(1)
  b -> done
`

const pendingBranchLoopBot = `schema s:
  ok: bool
agent a:
  model: "m"
  output: s
agent b:
  model: "m"
agent right:
  model: "m"
agent collect:
  model: "m"
  await: wait_all
router fan:
  mode: fan_out_all
workflow w:
  entry: fan
  worktree: none
  sandbox: none
  fan -> a
  fan -> right
  a -> b when "outputs.a.ok == true"
  a -> a as retry(1)
  b -> collect
  right -> collect
  collect -> done
`

// TestPendingEdgesGiveWayToARoutingFailure: a's second answer finds no edge —
// the loop is spent — and a stop landed on that selection. The resume makes
// the selection, which fails: that failure is the node's own, so the resume
// after it runs a again, as it does when no stop was ever there. A marker
// kept past the failure would fail the same selection for ever.
func TestPendingEdgesGiveWayToARoutingFailure(t *testing.T) {
	bg := context.Background()
	for _, where := range []struct{ name, bot string }{{"trunk", pendingLoopBot}, {"branch", pendingBranchLoopBot}} {
		t.Run(where.name, func(t *testing.T) {
			t.Parallel()
			wf := enginefixture.CompileBotText(t, where.bot)
			s := tmpStore(t)
			runs := &nodeRuns{}
			x := countedStub(runs, nil, "b", "right", "collect")
			x.on("a", func(map[string]any) (map[string]any, error) {
				runs.add("a")
				return map[string]any{"ok": runs.of("a") >= 3}, nil
			})
			ctx, fire := runStops[1].start(bg)
			if err := New(wf, s, x, WithOnNodeFinished(nthFinish("a", 2, fire))).Run(ctx, "spent", nil); !errors.Is(err, ErrRunInterrupted) {
				t.Fatalf("stop: %v", err)
			}
			if err := New(wf, s, x).Resume(bg, "spent", nil); err == nil || runs.of("a") != 2 {
				t.Fatalf("the selection a stop left: err=%v a=%d; want its routing failure, a not run again", err, runs.of("a"))
			}
			err := New(wf, s, x).Resume(bg, "spent", nil)
			if r := loadObserved(t, s, "spent"); err != nil || r.Status != store.RunStatusFinished || runs.of("a") != 3 || runs.of("b") != 1 {
				t.Fatalf("PENDING_EDGES_WEDGED: err=%v status=%s code=%s a=%d b=%d; want a third a, then b", err, r.Status, r.FailureCode, runs.of("a"), runs.of("b"))
			}
		})
	}
}

const pendingHumanBot = `prompt p:
  Approve?
schema decision:
  approve: bool
human h:
  interaction: human
  output: decision
  instructions: p
  publish: verdict
agent yes:
  model: "m"
agent no:
  model: "m"
workflow w:
  entry: h
  worktree: none
  sandbox: none
  h -> yes when "outputs.h.approve == true"
  h -> no
  yes -> done
  no -> done
`

// pausedAtHuman runs the human bot to its question, answers it with
// approve=true and stops that resume while h's edges are chosen.
func pausedAtHuman(t *testing.T, stop runStop, opts ...EngineOption) (*ir.Workflow, store.RunStore, *stubExecutor, *nodeRuns) {
	t.Helper()
	wf := enginefixture.CompileBotText(t, pendingHumanBot)
	s := tmpStore(t)
	runs := &nodeRuns{}
	x := countedStub(runs, nil, "yes", "no")
	if err := New(wf, s, x).Run(context.Background(), "human", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatal(err)
	}
	ctx, fire := stop.start(context.Background())
	err := New(wf, s, x, opts...).Resume(&stopIn{Context: ctx, frame: ".selectEdgeRS(", fire: fire}, "human", map[string]any{"approve": true})
	if r := loadObserved(t, s, "human"); !stop.returned(err) || r.Checkpoint == nil || !r.Checkpoint.EdgesPending {
		t.Fatalf("stopped resume: err=%v status=%s checkpoint=%+v; want the %s's error and pending edges", err, r.Status, r.Checkpoint, stop.name)
	}
	return wf, s, x, runs
}

// TestPendingEdgesTakeACorrectedAnswer: the operator answered, stopped the
// run — once, or again over the same crossing — and resumes with another answer. The
// correction is the answer: the gate is replayed with it, and the crossing the
// first answer left pending is not taken.
func TestPendingEdgesTakeACorrectedAnswer(t *testing.T) {
	bg := context.Background()
	for _, stop := range runStops {
		for _, stops := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/stops=%d", stop.name, stops), func(t *testing.T) {
				t.Parallel()
				wf, s, x, runs := pausedAtHuman(t, stop)
				if stops == 2 {
					ctx, fire := stop.start(bg)
					err := New(wf, s, x).Resume(&stopIn{Context: ctx, frame: ".selectEdgeRS(", fire: fire}, "human", nil)
					if r := loadObserved(t, s, "human"); !stop.returned(err) || !r.Checkpoint.EdgesPending || r.Checkpoint.NodeID != "h" {
						t.Fatalf("the second stop left err=%v checkpoint=%+v: the test proves nothing", err, r.Checkpoint)
					}
				}
				err := New(wf, s, x).Resume(bg, "human", map[string]any{"approve": false})
				if r := loadObserved(t, s, "human"); err != nil || r.Status != store.RunStatusFinished || runs.of("yes") != 0 || runs.of("no") != 1 {
					t.Fatalf("CORRECTION_DROPPED: err=%v status=%s yes=%d no=%d; want the corrected answer's crossing", err, r.Status, runs.of("yes"), runs.of("no"))
				}
			})
		}
	}
}

// TestPendingEdgesRetireTheQuotaHandoff: a resume that answers and raises the
// codemode quota at once carries a pause handoff until its node's successor is
// durable. A stop on the selection retires it: a handoff left behind sends the
// next resume back through the pause, which runs the finished node again.
func TestPendingEdgesRetireTheQuotaHandoff(t *testing.T) {
	bg := context.Background()
	quota := WithResumeCodemodeQuota(store.CodemodeScratchLimits{Entries: 7})
	for _, stop := range runStops {
		t.Run("human/"+stop.name, func(t *testing.T) {
			t.Parallel()
			wf, s, x, runs := pausedAtHuman(t, stop, quota)
			err := New(wf, s, x).Resume(bg, "human", nil)
			finished, published := countNodeEvents(t, s, "human", "h", store.EventNodeFinished), countNodeEvents(t, s, "human", "h", store.EventArtifactWritten)
			if r := loadObserved(t, s, "human"); err != nil || r.Status != store.RunStatusFinished || runs.of("yes") != 1 || finished != 1 || published != 1 {
				t.Fatalf("FINISHED_GATE_REPLAYED: err=%v status=%s yes=%d node_finished=%d artifact_written=%d; want one each", err, r.Status, runs.of("yes"), finished, published)
			}
		})
		t.Run("delegate/"+stop.name, func(t *testing.T) {
			t.Parallel()
			wf := enginefixture.CompileBotText(t, whenStopLaunchBot)
			wf.Nodes["a"].(*ir.AgentNode).Interaction = ir.InteractionHuman
			s := tmpStore(t)
			runs := &nodeRuns{}
			x := countedStub(runs, nil, "b", "fallback")
			x.on("a", func(map[string]any) (map[string]any, error) {
				runs.add("a")
				if runs.of("a") == 1 {
					return nil, &model.ErrNeedsInteraction{NodeID: "a", Questions: map[string]any{delegate.AskUserQuestionKey: "which env?"}, Backend: delegate.BackendClaw,
						Conversation: json.RawMessage(`[{"role":"user","content":"hello"}]`), PendingToolUseID: "toolu_42"}
				}
				return map[string]any{"go": true}, nil
			})
			if err := New(wf, s, x).Run(bg, "asked", nil); !errors.Is(err, ErrRunPaused) {
				t.Fatalf("pause: %v", err)
			}
			ctx, fire := stop.start(bg)
			if err := New(wf, s, x, quota, WithOnNodeFinished(stopOnceAt("a", fire))).Resume(ctx, "asked", map[string]any{delegate.AskUserQuestionKey: "staging"}); !stop.returned(err) {
				t.Fatalf("stopped resume: %v", err)
			}
			err := New(wf, s, x).Resume(bg, "asked", nil)
			if r := loadObserved(t, s, "asked"); err != nil || r.Status != store.RunStatusFinished || runs.of("a") != 2 || runs.of("b") != 1 || runs.of("fallback") != 0 {
				t.Fatalf("FINISHED_DELEGATE_REPLAYED: err=%v status=%s a=%d b=%d fallback=%d; want the question, its answer, then b", err, r.Status, runs.of("a"), runs.of("b"), runs.of("fallback"))
			}
		})
	}
}

// supersededSpender lets another resume take the run between the failure of
// the approval claim and the cancellation that follows it.
type supersededSpender struct {
	store.RunStore
	store.ToolApprovalSpender
	take func()
}

func (s *supersededSpender) Unwrap() store.RunStore { return s.RunStore }

func (s *supersededSpender) FailOwnedToolApproval(ctx context.Context, id string, claim store.ToolApprovalClaim, cp *store.Checkpoint, reason string, code store.FailureCode) (store.FailureCode, error) {
	code, err := s.ToolApprovalSpender.FailOwnedToolApproval(ctx, id, claim, cp, reason, code)
	s.take()
	return code, err
}

// pausedForApproval runs a to a tool approval, under an execution grant when
// granted, and returns the executor whose next call of a answers go=true
// without dispatching the approved tool.
func pausedForApproval(t *testing.T, granted bool) (*ir.Workflow, store.RunStore, NodeExecutor, *nodeRuns) {
	t.Helper()
	wf := enginefixture.CompileBotText(t, whenStopLaunchBot)
	wf.Nodes["a"].(*ir.AgentNode).Interaction = ir.InteractionHuman
	s := tmpStore(t)
	runs := &nodeRuns{}
	stub := countedStub(runs, nil, "b", "fallback")
	stub.on("a", func(map[string]any) (map[string]any, error) {
		runs.add("a")
		if runs.of("a") == 1 {
			return nil, &model.ErrNeedsInteraction{NodeID: "a", Questions: map[string]any{"approval": "approve?"}, SessionID: "session-approval",
				Backend: delegate.BackendClaw, PermissionInput: json.RawMessage(`{"tool":"bash"}`)}
		}
		return map[string]any{"go": true}, nil
	})
	var x NodeExecutor = stub
	if granted {
		x = preparedAccountingExecutor{stub}
	}
	if err := New(wf, s, x).Run(context.Background(), "approval", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("approval pause: %v", err)
	}
	return wf, s, x, runs
}

// TestPendingEdgesUnderAnUnspentApproval: the operator answered an approval,
// the node finished without dispatching the approved call, and the run stops
// while its edges are chosen. The claim establishes no dispatch, so the stop is
// recorded as itself, and a plain resume goes on without running a again.
func TestPendingEdgesUnderAnUnspentApproval(t *testing.T) {
	bg := context.Background()
	for _, granted := range []bool{false, true} {
		for _, stop := range runStops {
			t.Run(fmt.Sprintf("%s/granted=%t", stop.name, granted), func(t *testing.T) {
				t.Parallel()
				wf, s, x, runs := pausedForApproval(t, granted)
				ctx, fire := stop.start(bg)
				err := New(wf, s, x, WithOnNodeFinished(stopOnceAt("a", fire))).Resume(ctx, "approval", map[string]any{delegate.AskUserQuestionKey: "no"})
				requireStopAt(t, s, "approval", stop, "a", err)
				err = New(wf, s, x).Resume(bg, "approval", nil)
				if r := loadObserved(t, s, "approval"); err != nil || r.Status != store.RunStatusFinished || runs.of("a") != 2 || runs.of("b") != 1 || runs.of("fallback") != 0 {
					t.Fatalf("resume: err=%v status=%s a=%d b=%d fallback=%d; want b alone", err, r.Status, runs.of("a"), runs.of("b"), runs.of("fallback"))
				}
			})
		}
	}
}

// TestPendingEdgesApprovalStopMeetsAnotherWriter: the claim's stop reads the
// document another writer moved first. The publisher's cancel is the operator's
// stop, announced once; a run another resume took is no cancellation of ours,
// before the claim's failure or after it.
func TestPendingEdgesApprovalStopMeetsAnotherWriter(t *testing.T) {
	bg := context.Background()
	move := func(t *testing.T, s store.RunStore, to, from store.RunStatus, code store.FailureCode) {
		if ok, err := s.UpdateRunStatusIfCoded(bg, "approval", to, "moved", code, []store.RunStatus{from}); err != nil || !ok {
			t.Errorf("move to %s: %v %v", to, ok, err)
		}
	}
	for _, tc := range []struct {
		name       string
		before     store.RunStatus // moved before the claim's failure
		after      store.RunStatus // moved after it
		want       error
		wantEvents int
	}{
		{"publisher cancel", store.RunStatusCancelled, "", ErrRunCancelled, 1},
		{"publisher cancel after the failure", "", store.RunStatusCancelled, ErrRunCancelled, 1},
		{"another resume after the failure", "", store.RunStatusQueued, ErrResumeSuperseded, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wf, base, x, _ := pausedForApproval(t, false)
			s := &supersededSpender{RunStore: base, ToolApprovalSpender: store.AsToolApprovalSpender(base), take: func() {
				if tc.after != "" {
					move(t, base, tc.after, store.RunStatusFailedResumable, store.FailureCancelled)
				}
			}}
			ctx, fire := runStops[0].start(bg)
			stop := func() {
				if tc.before != "" {
					move(t, base, tc.before, store.RunStatusRunning, store.FailureCancelled)
				}
				fire()
			}
			err := New(wf, s, x, WithOnNodeFinished(stopOnceAt("a", stop))).Resume(ctx, "approval", map[string]any{delegate.AskUserQuestionKey: "no"})
			other := ErrResumeSuperseded
			if errors.Is(tc.want, ErrResumeSuperseded) {
				other = ErrRunCancelled
			}
			if got := countNodeEvents(t, base, "approval", "a", store.EventRunCancelled); !errors.Is(err, tc.want) || errors.Is(err, other) || got != tc.wantEvents {
				t.Fatalf("OUTCOME_MISREAD: err=%v run_cancelled=%d; want %v and %d", err, got, tc.want, tc.wantEvents)
			}
		})
	}
}

// TestPendingEdgesStopOverABudgetOverrun: a overspent its cap within the grace
// an undisturbed run is delivered under, and a stop lands on its selection. The
// stop is the record, never the budget, and the resume delivers the run.
func TestPendingEdgesStopOverABudgetOverrun(t *testing.T) {
	bg := context.Background()
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			t.Parallel()
			wf := enginefixture.CompileBotText(t, whenStopLaunchBot)
			wf.Budget = &ir.Budget{MaxTokens: 100}
			s := tmpStore(t)
			runs := &nodeRuns{}
			x := countedStub(runs, map[string]map[string]any{"a": {"go": true, "_tokens": 102}}, "a", "b", "fallback")
			ctx, fire := stop.start(bg)
			err := New(wf, s, x, WithOnNodeFinished(stopOnceAt("a", fire))).Run(ctx, "over", nil)
			requireStopAt(t, s, "over", stop, "a", err)
			err = New(wf, s, x).Resume(bg, "over", nil)
			if r := loadObserved(t, s, "over"); err != nil || r.Status != store.RunStatusFinished || runs.of("a") != 1 || runs.of("b") != 1 {
				t.Fatalf("resume: err=%v status=%s code=%s a=%d b=%d; want the run delivered", err, r.Status, r.FailureCode, runs.of("a"), runs.of("b"))
			}
		})
	}
}

// refusedWrite answers one armed write with an error: the write is refused, or
// it lands and only its answer is lost.
type refusedWrite struct {
	landed  bool
	armed   atomic.Bool
	refused atomic.Int32
}

func (w *refusedWrite) run(write func() error) error {
	if !w.armed.Load() || w.refused.Add(1) != 1 {
		return write()
	}
	if w.landed {
		if err := write(); err != nil {
			return err
		}
	}
	return errors.New("injected store refusal")
}

// oneRefusedStopWrite refuses the first checkpoint or park write that follows
// the stop.
type oneRefusedStopWrite struct {
	store.RunStore
	refusedWrite
}

func (s *oneRefusedStopWrite) Unwrap() store.RunStore { return s.RunStore }

func (s *oneRefusedStopWrite) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	write := func() error { return s.RunStore.SaveCheckpoint(ctx, id, cp) }
	if ctx.Err() != nil {
		return write()
	}
	return s.run(write)
}

func (s *oneRefusedStopWrite) FailRunResumable(ctx context.Context, id string, cp *store.Checkpoint, msg string, code store.FailureCode) error {
	return s.run(func() error { return s.RunStore.FailRunResumable(ctx, id, cp, msg, code) })
}

// TestPendingEdgesSurviveOneRefusedStopWrite: every stop tries the write that
// records its pending edges once more, with an execution grant and without one.
// The stale cursor a lost write leaves would run the finished node again. A
// first write that landed is the stop's record all the same.
func TestPendingEdgesSurviveOneRefusedStopWrite(t *testing.T) {
	bg := context.Background()
	for i, stop := range append(slices.Clone(runStops), runStops...) {
		landed := i >= len(runStops)
		for _, granted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/granted=%t/landed=%t", stop.name, granted, landed), func(t *testing.T) {
				t.Parallel()
				wf := enginefixture.CompileBotText(t, whenStopLaunchBot)
				base := tmpStore(t)
				s := &oneRefusedStopWrite{RunStore: base, refusedWrite: refusedWrite{landed: landed}}
				runs := &nodeRuns{}
				var x NodeExecutor = countedStub(runs, map[string]map[string]any{"a": {"go": true}}, "a", "b", "fallback")
				if granted {
					x = preparedAccountingExecutor{x}
				}
				ctx, fire := stop.start(bg)
				err := New(wf, s, x, WithOnNodeFinished(stopOnceAt("a", func() { s.armed.Store(true); fire() }))).Run(ctx, "refused", nil)
				if s.refused.Load() == 0 {
					t.Fatal("no write was refused: the test proves nothing")
				}
				requireStopAt(t, base, "refused", stop, "a", err)
				err = New(wf, base, x).Resume(bg, "refused", nil)
				if r := loadObserved(t, base, "refused"); err != nil || r.Status != store.RunStatusFinished || runs.of("a") != 1 || runs.of("b") != 1 {
					t.Fatalf("resume: err=%v status=%s a=%d b=%d; want a once, then b", err, r.Status, runs.of("a"), runs.of("b"))
				}
			})
		}
	}
}

// stopAtEventStore fires the stop once node's first typ event has landed.
type stopAtEventStore struct {
	store.RunStore
	node  string
	typ   store.EventType
	fired atomic.Bool
	fire  func()
}

func (s *stopAtEventStore) Unwrap() store.RunStore { return s.RunStore }

func (s *stopAtEventStore) AppendEvent(ctx context.Context, id string, e store.Event) (*store.Event, error) {
	appended, err := s.RunStore.AppendEvent(ctx, id, e)
	if err == nil && e.Type == s.typ && e.NodeID == s.node && !s.fired.Swap(true) {
		s.fire()
		// A write that outlasts the stop goes on under a live context.
		select {
		case <-ctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
	}
	return appended, err
}

const pendingRoundRobinBot = `agent a:
  model: "m"
agent b:
  model: "m"
router rr:
  mode: round_robin
workflow w:
  entry: rr
  worktree: none
  sandbox: none
  rr -> a
  rr -> b
  a -> done
  b -> done
`

const pendingLLMRouterBot = `prompt pick:
  Pick one.
agent a:
  model: "m"
agent b:
  model: "m"
router r:
  mode: llm
  model: "m"
  system: pick
workflow w:
  entry: r
  worktree: none
  sandbox: none
  r -> a
  r -> b
  a -> done
  b -> done
`

// TestStopAtARouterKeepsItsTurn: a stop on a router's own events leaves the
// target it chose to the resume — the rotation does not turn past it, and a
// model that answered is not asked again.
func TestStopAtARouterKeepsItsTurn(t *testing.T) {
	bg := context.Background()
	for _, stop := range runStops {
		for _, typ := range []store.EventType{store.EventNodeStarted, store.EventNodeFinished} {
			t.Run(fmt.Sprintf("round_robin/%s/%s", typ, stop.name), func(t *testing.T) {
				t.Parallel()
				wf := enginefixture.CompileBotText(t, pendingRoundRobinBot)
				s := tmpStore(t)
				runs := &nodeRuns{}
				x := countedStub(runs, nil, "a", "b")
				ctx, fire := stop.start(bg)
				if err := New(wf, &stopAtEventStore{RunStore: s, node: "rr", typ: typ, fire: fire}, x).Run(ctx, "turn", nil); !stop.returned(err) {
					t.Fatalf("stop: %v", err)
				}
				if err := New(wf, s, x).Resume(bg, "turn", nil); err != nil || runs.of("a") != 1 || runs.of("b") != 0 {
					t.Fatalf("TURN_LOST: err=%v a=%d b=%d; want the first turn's target, a", err, runs.of("a"), runs.of("b"))
				}
			})
		}
		t.Run("llm/"+stop.name, func(t *testing.T) {
			t.Parallel()
			wf := enginefixture.CompileBotText(t, pendingLLMRouterBot)
			s := tmpStore(t)
			runs := &nodeRuns{}
			x := countedStub(runs, nil, "a", "b")
			x.on("r", func(map[string]any) (map[string]any, error) {
				runs.add("r")
				route := "a"
				if runs.of("r") > 1 {
					route = "b"
				}
				return map[string]any{"selected_route": route, "reasoning": "because"}, nil
			})
			ctx, fire := stop.start(bg)
			if err := New(wf, &stopAtEventStore{RunStore: s, node: "r", typ: store.EventNodeFinished, fire: fire}, x).Run(ctx, "turn", nil); !stop.returned(err) {
				t.Fatalf("stop: %v", err)
			}
			if err := New(wf, s, x).Resume(bg, "turn", nil); err != nil || runs.of("r") != 1 || runs.of("a") != 1 || runs.of("b") != 0 {
				t.Fatalf("ROUTER_ASKED_AGAIN: err=%v r=%d a=%d b=%d; want the recorded answer, a", err, runs.of("r"), runs.of("a"), runs.of("b"))
			}
		})
	}
}

const pendingChoiceBot = `schema s:
  ok: bool
agent a:
  model: "m"
  output: s
agent b:
  model: "m"
agent c:
  model: "m"
workflow w:
  entry: a
  worktree: none
  sandbox: none
  a -> b when "outputs.a.ok == true"
  a -> c else
  b -> done
  c -> done
`

const pendingFanOutBot = `router a:
  mode: fan_out_all
agent b:
  model: "m"
agent c:
  model: "m"
agent j:
  model: "m"
  await: wait_all
workflow w:
  entry: a
  worktree: none
  sandbox: none
  a -> b
  a -> c
  b -> j
  c -> j
  j -> done
`

// TestPendingEdgesOfANodeThatIsNowARouter: under a forced source change the
// stopped node's id names a fan-out. The crossing left pending is not the
// router's: it runs, and takes every edge.
func TestPendingEdgesOfANodeThatIsNowARouter(t *testing.T) {
	bg := context.Background()
	s := tmpStore(t)
	runs := &nodeRuns{}
	x := countedStub(runs, map[string]map[string]any{"a": {"ok": true}}, "a", "b", "c", "j")
	ctx, fire := runStops[1].start(bg)
	if err := New(enginefixture.CompileBotText(t, pendingChoiceBot), s, x, WithWorkflowHash("v1"), WithOnNodeFinished(stopOnceAt("a", fire))).Run(ctx, "edited", nil); !errors.Is(err, ErrRunInterrupted) {
		t.Fatalf("stop: %v", err)
	}
	err := New(enginefixture.CompileBotText(t, pendingFanOutBot), s, x, WithWorkflowHash("v2"), WithForceResume(true)).Resume(bg, "edited", nil)
	if err != nil || runs.of("b") != 1 || runs.of("c") != 1 || runs.of("j") != 1 {
		t.Fatalf("FAN_OUT_CROSSED_AS_ONE_EDGE: err=%v b=%d c=%d j=%d; want one each", err, runs.of("b"), runs.of("c"), runs.of("j"))
	}
}

// TestPendingEdgesWithoutTheNodesOutput: a checkpoint moved by a binary that
// does not know the marker carries it onto a node that never ran. The node
// runs.
func TestPendingEdgesWithoutTheNodesOutput(t *testing.T) {
	bg := context.Background()
	wf := enginefixture.CompileBotText(t, whenStopLaunchBot)
	s := tmpStore(t)
	runs := &nodeRuns{}
	x := countedStub(runs, map[string]map[string]any{"a": {"go": true}}, "a", "b", "fallback")
	ctx, fire := runStops[1].start(bg)
	if err := New(wf, s, x, WithOnNodeFinished(stopOnceAt("a", fire))).Run(ctx, "moved", nil); !errors.Is(err, ErrRunInterrupted) {
		t.Fatalf("stop: %v", err)
	}
	cp := loadObserved(t, s, "moved").Checkpoint
	if !cp.EdgesPending {
		t.Fatalf("checkpoint: %+v; want pending edges", cp)
	}
	delete(cp.Outputs, "a")
	if err := s.SaveCheckpoint(bg, "moved", cp); err != nil {
		t.Fatal(err)
	}
	if err := New(wf, s, x).Resume(bg, "moved", nil); err != nil || runs.of("a") != 2 || runs.of("b") != 1 {
		t.Fatalf("resume: err=%v a=%d b=%d; want a again, then b", err, runs.of("a"), runs.of("b"))
	}
}

// TestPendingBranchEdgesWithoutTheNodesOutput is its twin in a fan-out branch.
// The unguarded edge skips b: a selection made without a's output takes it,
// where the retry loop would run a again and hide the difference.
func TestPendingBranchEdgesWithoutTheNodesOutput(t *testing.T) {
	bg := context.Background()
	wf := enginefixture.CompileBotText(t, strings.Replace(pendingBranchLoopBot, "a -> a as retry(1)", "a -> collect", 1))
	s := tmpStore(t)
	runs := &nodeRuns{}
	x := countedStub(runs, map[string]map[string]any{"a": {"ok": true}}, "a", "b", "right", "collect")
	ctx, fire := runStops[1].start(bg)
	if err := New(wf, s, x, WithOnNodeFinished(stopOnceAt("a", fire))).Run(ctx, "moved", nil); !errors.Is(err, ErrRunInterrupted) {
		t.Fatalf("stop: %v", err)
	}
	cp := loadObserved(t, s, "moved").Checkpoint
	var cursor *store.BranchCheckpoint
	for _, b := range cp.Parallel.Branches {
		if b.EdgesPending {
			cursor = b
		}
	}
	if cursor == nil || cursor.CurrentNodeID != "a" {
		t.Fatalf("branches: %+v; want a's edges pending", cp.Parallel.Branches)
	}
	delete(cursor.Outputs, "a")
	if err := s.SaveCheckpoint(bg, "moved", cp); err != nil {
		t.Fatal(err)
	}
	if err := New(wf, s, x).Resume(bg, "moved", nil); err != nil || runs.of("a") != 2 || runs.of("b") != 1 {
		t.Fatalf("resume: err=%v a=%d b=%d; want a again, then b", err, runs.of("a"), runs.of("b"))
	}
}
