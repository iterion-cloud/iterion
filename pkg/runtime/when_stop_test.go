package runtime

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A run that stops while a node's edges are being chosen — an operator's
// cancel, a drain, the deadline — stops there: no evaluation the stop ended
// reads as a verdict, so the crossing never goes to a sibling, an `else` or
// an unconditional fallback, and the stop is recorded with the checkpoint on
// the node whose edges were being chosen. Each test lands the stop at the
// from-node's completion, before its selection, for each way a run's
// context ends (runStops), and reads the run's record, its checkpoint and
// which nodes ran.

// nodeRuns counts each node's executions; the executor and the branch
// goroutines report into it concurrently.
type nodeRuns struct {
	mu sync.Mutex
	n  map[string]int
}

func (c *nodeRuns) add(node string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[string]int{}
	}
	c.n[node]++
}

func (c *nodeRuns) of(node string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[node]
}

// countedStub is a stub executor whose every node answers out[node]
// (an empty output when absent) and is counted.
func countedStub(runs *nodeRuns, out map[string]map[string]any, nodes ...string) *stubExecutor {
	x := newStubExecutor()
	for _, id := range nodes {
		x.on(id, func(map[string]any) (map[string]any, error) {
			runs.add(id)
			o := map[string]any{}
			for k, v := range out[id] {
				o[k] = v
			}
			return o, nil
		})
	}
	return x
}

// stopOnceAt returns an onNodeFinished hook that fires the stop the first
// time node finishes, and returns once the hook's context reads it.
func stopOnceAt(node string, fire func()) func(context.Context, string, string, map[string]any) {
	var once sync.Once
	return func(ctx context.Context, _, finished string, _ map[string]any) {
		if finished == node {
			once.Do(func() { fire(); awaitStopped(ctx) })
		}
	}
}

// awaitStopped returns once ctx, a context the engine derived from the
// stopped one, reads its end. A context derived under a value context from
// one it cannot hook into (deadlineAtWill) learns of the end from a
// goroutine, after fire returns; a selection that ran first would read a
// live context. Bounded: a context that never ends leaves the selection
// live, which the test's assertions name.
func awaitStopped(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-time.After(time.Minute):
	}
}

// requireStopAt asserts the stopped run's record: the stop's status and
// code, the error the stop returns, a checkpoint on node, and one stop event
// on the timeline naming node.
func requireStopAt(t *testing.T, s store.RunStore, runID string, stop runStop, node string, err error) *store.Run {
	t.Helper()
	readCtx, r, loadErr := store.ObserveRun(context.Background(), s, runID)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	cp := ""
	if r.Checkpoint != nil {
		cp = r.Checkpoint.NodeID
	}
	if r.Status != stop.wantStatus || r.FailureCode != stop.wantCode || !stop.returned(err) {
		t.Fatalf("STOP_READ_AS_A_VERDICT: status=%s code=%q err=%v checkpoint=%q; want %s/%q, the %s's error, at %q",
			r.Status, r.FailureCode, err, cp, stop.wantStatus, stop.wantCode, stop.name, node)
	}
	if cp != node {
		t.Fatalf("STOP_CHECKPOINTED_ELSEWHERE: checkpoint at %q, want %q, the node whose edges were being chosen", cp, node)
	}
	events, evErr := s.LoadEvents(readCtx, runID)
	if evErr != nil {
		t.Fatal(evErr)
	}
	var stops []*store.Event
	for _, ev := range events {
		if ev.Type == store.EventRunCancelled || ev.Type == store.EventRunFailed {
			stops = append(stops, ev)
		}
	}
	if len(stops) != 1 || stops[0].Type != stop.wantEvent || stops[0].NodeID != node {
		t.Fatalf("stop events = %v, want one %s on %q", stops, stop.wantEvent, node)
	}
	return r
}

const whenStopLaunchBot = `schema s:
  go: bool
agent a:
  model: "m"
  output: s
agent b:
  model: "m"
agent fallback:
  model: "m"
workflow w:
  entry: a
  worktree: none
  sandbox: none
  a -> b when "outputs.a.go == true"
  a -> fallback
  b -> done
  fallback -> done
`

// TestWhenStopOnTheLaunchPathIsTheStop: on the trunk's launch path, a stop
// at a's completion lands while a's `when` is evaluated. The expression would
// choose b; read as a false `when` it handed the crossing to the
// unconditional fallback and checkpointed the stop there, so the resume ran
// the fallback. The stop is the stop: recorded at a, the fallback never runs,
// and the resume goes on from a — re-executing it, then choosing b.
func TestWhenStopOnTheLaunchPathIsTheStop(t *testing.T) {
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			wf := enginefixture.CompileBotText(t, whenStopLaunchBot)
			s := tmpStore(t)
			runs := &nodeRuns{}
			x := countedStub(runs, map[string]map[string]any{"a": {"go": true}}, "a", "b", "fallback")
			ctx, fire := stop.start(context.Background())
			err := New(wf, s, x, WithOnNodeFinished(stopOnceAt("a", fire))).Run(ctx, "launch", nil)
			requireStopAt(t, s, "launch", stop, "a", err)
			if runs.of("fallback") != 0 || runs.of("b") != 0 {
				t.Fatalf("after the stop: fallback ran %d, b ran %d; want neither", runs.of("fallback"), runs.of("b"))
			}

			if err := New(wf, s, x).Resume(context.Background(), "launch", nil); err != nil {
				t.Fatalf("resume: %v", err)
			}
			r, loadErr := s.LoadRun(context.Background(), "launch")
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if r.Status != store.RunStatusFinished || runs.of("fallback") != 0 || runs.of("b") != 1 || runs.of("a") != 2 {
				t.Fatalf("resume: status=%s a=%d b=%d fallback=%d; want finished through a again, then b, never the fallback",
					r.Status, runs.of("a"), runs.of("b"), runs.of("fallback"))
			}
		})
	}
}

const whenStopBranchBot = `schema s:
  go: bool
router fan:
  mode: fan_out_all
agent x:
  model: "m"
  output: s
agent xb:
  model: "m"
agent xfb:
  model: "m"
agent y:
  model: "m"
agent collect:
  model: "m"
  await: wait_all
workflow w:
  entry: fan
  worktree: none
  sandbox: none
  fan -> x
  fan -> y
  x -> xb when "outputs.x.go == true"
  x -> xfb
  xb -> collect
  xfb -> collect
  y -> collect
  collect -> done
`

// TestWhenStopInABranchIsTheStop: inside a fan-out branch, a stop at x's
// completion lands while x's `when` is evaluated. The branch stops at x — its
// durable cursor names x, never the fallback xfb — and the run records the
// stop at the router; the resume restarts the branch from x and takes xb.
func TestWhenStopInABranchIsTheStop(t *testing.T) {
	const branch = "branch_fan_x"
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			wf := enginefixture.CompileBotText(t, whenStopBranchBot)
			s := tmpStore(t)
			runs := &nodeRuns{}
			x := countedStub(runs, map[string]map[string]any{"x": {"go": true}}, "x", "xb", "xfb", "y", "collect")
			ctx, fire := stop.start(context.Background())
			err := New(wf, s, x, WithOnNodeFinished(stopOnceAt("x", fire))).Run(ctx, "branch", nil)
			r := requireStopAt(t, s, "branch", stop, "fan", err)
			if r.Checkpoint.Parallel == nil || r.Checkpoint.Parallel.Branches[branch] == nil {
				t.Fatalf("the stopped fan-out left no cursor for %s: %+v", branch, r.Checkpoint.Parallel)
			}
			if got := r.Checkpoint.Parallel.Branches[branch].CurrentNodeID; got != "x" {
				t.Fatalf("STOP_CHECKPOINTED_ELSEWHERE: branch %s cursor at %q, want %q, the node whose edges were being chosen", branch, got, "x")
			}
			if runs.of("xfb") != 0 || runs.of("xb") != 0 {
				t.Fatalf("after the stop: xfb ran %d, xb ran %d; want neither", runs.of("xfb"), runs.of("xb"))
			}

			if err := New(wf, s, x).Resume(context.Background(), "branch", nil); err != nil {
				t.Fatalf("resume: %v", err)
			}
			r, loadErr := s.LoadRun(context.Background(), "branch")
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if r.Status != store.RunStatusFinished || runs.of("xfb") != 0 || runs.of("xb") != 1 || runs.of("x") != 2 {
				t.Fatalf("resume: status=%s x=%d xb=%d xfb=%d; want finished through x again, then xb, never xfb",
					r.Status, runs.of("x"), runs.of("xb"), runs.of("xfb"))
			}
		})
	}
}

const whenStopLoopBot = `schema s:
  again: bool
agent a:
  model: "m"
  output: s
agent exit:
  model: "m"
workflow w:
  entry: a
  worktree: none
  sandbox: none
  a -> a when "outputs.a.again == true" as retry(3)
  a -> exit
  exit -> done
`

// TestWhenStopAtALoopBackEdgeIsTheStop: a conditional loop back-edge is
// consulted before the loop's bookkeeping (edgeConditionHolds). A stop at
// a's completion lands in that consultation: read as a false `when`, the
// back-edge was no candidate and the exhaustion exit took the crossing. The
// stop is recorded at a, exit never runs, and the resume crosses the loop.
func TestWhenStopAtALoopBackEdgeIsTheStop(t *testing.T) {
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			wf := enginefixture.CompileBotText(t, whenStopLoopBot)
			s := tmpStore(t)
			runs := &nodeRuns{}
			x := newStubExecutor()
			x.on("a", func(map[string]any) (map[string]any, error) {
				runs.add("a")
				// Two passes ask for another: the stopped one and the one the
				// resume re-executes; the loop then leaves by its exit.
				return map[string]any{"again": runs.of("a") <= 2}, nil
			})
			x.on("exit", func(map[string]any) (map[string]any, error) { runs.add("exit"); return map[string]any{}, nil })
			ctx, fire := stop.start(context.Background())
			err := New(wf, s, x, WithOnNodeFinished(stopOnceAt("a", fire))).Run(ctx, "loop", nil)
			r := requireStopAt(t, s, "loop", stop, "a", err)
			if runs.of("exit") != 0 {
				t.Fatalf("after the stop: exit ran %d; want never", runs.of("exit"))
			}
			if r.Checkpoint.LoopCounters["retry"] != 0 {
				t.Fatalf("the stopped crossing counted an iteration: %v", r.Checkpoint.LoopCounters)
			}

			if err := New(wf, s, x).Resume(context.Background(), "loop", nil); err != nil {
				t.Fatalf("resume: %v", err)
			}
			r, loadErr := s.LoadRun(context.Background(), "loop")
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if r.Status != store.RunStatusFinished || runs.of("a") != 3 || runs.of("exit") != 1 {
				t.Fatalf("resume: status=%s a=%d exit=%d; want a re-executed, one crossing, then exit", r.Status, runs.of("a"), runs.of("exit"))
			}
		})
	}
}

const whenStopCapBot = `vars:
  n: int = 3
agent a:
  model: "m"
agent exit:
  model: "m"
workflow w:
  entry: a
  worktree: none
  sandbox: none
  a -> a as retry("vars.n")
  a -> exit
  exit -> done
`

// TestWhenStopAtALoopCapIsTheStop: an expression cap is evaluated at each
// attempted crossing, under the run's context. A stop at a's completion
// lands in that evaluation: it is the stop, recorded with its own outcome at
// a — never EXPRESSION_FAILED, the code of a cap that cannot resolve.
func TestWhenStopAtALoopCapIsTheStop(t *testing.T) {
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			wf := enginefixture.CompileBotText(t, whenStopCapBot)
			s := tmpStore(t)
			runs := &nodeRuns{}
			x := countedStub(runs, nil, "a", "exit")
			ctx, fire := stop.start(context.Background())
			err := New(wf, s, x, WithOnNodeFinished(stopOnceAt("a", fire))).Run(ctx, "cap", nil)
			requireStopAt(t, s, "cap", stop, "a", err)
			if runs.of("exit") != 0 {
				t.Fatalf("after the stop: exit ran %d; want never", runs.of("exit"))
			}
		})
	}
}

// standInRecorder is a simulation's Invented seam that answers every
// expression failure with a false stand-in, recording the errors it was
// handed.
type standInRecorder struct {
	mu   sync.Mutex
	errs []error
}

func (r *standInRecorder) Inconclusive(f ExpressionFailure) (any, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errs = append(r.errs, f.Err)
	return false, true
}

// TestWhenStopNeverReachesTheSimulationStandIn: in a simulation, a failed
// `when` resting on an invented value is decided by the stand-in. A stop is
// no such failure: it reaches no stand-in, which would decide the edge in
// the program's place, and the simulated run stops at a like a real one.
func TestWhenStopNeverReachesTheSimulationStandIn(t *testing.T) {
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			wf := enginefixture.CompileBotText(t, whenStopLaunchBot)
			s := tmpStore(t)
			runs := &nodeRuns{}
			x := countedStub(runs, map[string]map[string]any{"a": {"go": true}}, "a", "b", "fallback")
			invented := &standInRecorder{}
			ctx, fire := stop.start(context.Background())
			err := New(wf, s, x, WithSimulation(Simulation{Invented: invented}), WithOnNodeFinished(stopOnceAt("a", fire))).Run(ctx, "sim", nil)
			invented.mu.Lock()
			asked := append([]error(nil), invented.errs...)
			invented.mu.Unlock()
			for _, e := range asked {
				if errors.Is(e, context.Canceled) || errors.Is(e, context.DeadlineExceeded) {
					t.Fatalf("STOP_HANDED_TO_THE_STAND_IN: the simulation was asked to decide %v", e)
				}
			}
			requireStopAt(t, s, "sim", stop, "a", err)
			if runs.of("fallback") != 0 || runs.of("b") != 0 {
				t.Fatalf("after the stop: fallback ran %d, b ran %d; want neither", runs.of("fallback"), runs.of("b"))
			}
		})
	}
}

const whenStopReviewBot = `schema v:
  decision: string
agent impl:
  model: "test-model"
  output: v
human gate:
  interaction: review
  model: "test-model"
  output: v
workflow wf:
  entry: impl
  worktree: auto
  impl -> gate
  gate -> done when "decision == 'approved'"
  gate -> impl when "decision == 'changes_requested'" as fix_loop(3)
  gate -> fail
`

// stopAtNodeFinishedStore fires a stop once node's node_finished event has
// landed: the review gate's resume path emits that event before it chooses
// the gate's edges, and runs no onNodeFinished hook.
type stopAtNodeFinishedStore struct {
	store.RunStore
	node string
	once sync.Once
	fire func()
}

func (s *stopAtNodeFinishedStore) AppendEvent(ctx context.Context, id string, e store.Event) (*store.Event, error) {
	appended, err := s.RunStore.AppendEvent(ctx, id, e)
	if err == nil && e.Type == store.EventNodeFinished && e.NodeID == s.node {
		s.once.Do(func() { s.fire(); awaitStopped(ctx) })
	}
	return appended, err
}

// TestWhenStopAtAReviewGateResumeIsTheStop: the operator requests changes at
// a review gate; the resume records the verdict, emits the gate's
// node_finished, then chooses the gate's edges — and a stop lands there. Read
// as false `when`s, the stop handed the crossing to the unconditional `fail`,
// where the next resume ended the run FAIL_NODE although the verdict routes to
// impl. The stop is recorded at the gate and neither impl nor fail runs. A
// review gate's verdict is not replayed (answeredHumanGateReplay replays the
// blocking human interaction only): the next resume restarts the gate, which
// pauses for the human again.
func TestWhenStopAtAReviewGateResumeIsTheStop(t *testing.T) {
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			const id = "review"
			wf := enginefixture.CompileBotText(t, whenStopReviewBot)
			repo, originalTip := initBareishRepo(t)
			wt := filepath.Join(t.TempDir(), "wt")
			gittest.Run(t, repo, "worktree", "add", wt, "HEAD")
			t.Cleanup(func() { _, _ = gittest.Try(repo, "worktree", "remove", "--force", wt) })

			base := tmpStore(t)
			bg := context.Background()
			r, err := base.CreateRun(bg, id, "wf", nil)
			if err != nil {
				t.Fatal(err)
			}
			r.Worktree, r.WorkDir, r.RepoRoot, r.BaseCommit = true, wt, repo, originalTip
			if err := base.SaveRun(bg, r); err != nil {
				t.Fatal(err)
			}
			if err := base.PauseRun(bg, id, &store.Checkpoint{NodeID: "gate", InteractionID: id + "_gate", Outputs: map[string]map[string]any{}}); err != nil {
				t.Fatal(err)
			}
			runs := &nodeRuns{}
			x := countedStub(runs, nil, "impl")

			ctx, fire := stop.start(bg)
			s := &stopAtNodeFinishedStore{RunStore: base, node: "gate", fire: fire}
			err = New(wf, s, x, WithRunName("review-run"), WithWorkDir(repo)).Resume(ctx, id, map[string]any{reviewActionKey: reviewActionRequestChanges})
			requireStopAt(t, base, id, stop, "gate", err)
			requireNeverReached(t, base, id, "fail")
			if runs.of("impl") != 0 {
				t.Fatalf("after the stop: impl ran %d; want never", runs.of("impl"))
			}

			err = New(wf, base, x, WithRunName("review-run"), WithWorkDir(repo)).Resume(bg, id, nil)
			after, loadErr := base.LoadRun(bg, id)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			requireNeverReached(t, base, id, "fail")
			if !errors.Is(err, ErrRunPaused) || after.Status != store.RunStatusPausedWaitingHuman || after.Checkpoint == nil || after.Checkpoint.NodeID != "gate" || runs.of("impl") != 0 {
				t.Fatalf("next resume: err=%v status=%s impl=%d; want the gate paused for the human again", err, after.Status, runs.of("impl"))
			}
		})
	}
}

// stopAtRead is a context that ends at a read of its error: the first n
// reads see it live, every later one context.Canceled. A stop another
// goroutine posts while a selection runs lands between two of the
// selection's reads; n chooses which two.
type stopAtRead struct {
	context.Context
	n     int32
	reads atomic.Int32
	done  chan struct{}
	once  sync.Once
}

func newStopAtRead(n int32) *stopAtRead {
	return &stopAtRead{Context: context.Background(), n: n, done: make(chan struct{})}
}

func (c *stopAtRead) Err() error {
	if c.reads.Add(1) > c.n {
		c.once.Do(func() { close(c.done) })
		return context.Canceled
	}
	return nil
}

func (c *stopAtRead) Done() <-chan struct{} { return c.done }

const whenStopNestedCapBot = `schema s:
  n: int
agent a:
  model: "m"
  output: s
agent b:
  model: "m"
agent fallback:
  model: "m"
workflow w:
  entry: a
  worktree: none
  sandbox: none
  a -> b when "%s"
  a -> fallback
  b -> a as retry("outputs.a.n + 0")
  b -> done
  fallback -> done
`

// TestWhenStopLandingInAWhenEvaluationIsTheStop: the stop lands between two
// of the selection's reads of the run's context, each pair in turn. Once the
// `when`'s evaluation has read a live context, a read nested in it — the
// `loop.retry.max` cap, evaluated under the run's context — turns the stop
// into a value or an error the evaluation does not check again: the cap
// resolves to 0, `loop.retry.max > 0` reads false, `10 / loop.retry.max`
// divides by zero, and either handed the crossing to the unconditional
// fallback (in a simulation, through the stand-in). Wherever the stop lands,
// the selection returns it, and the stand-in is never asked; a selection no
// stop overtakes takes b.
func TestWhenStopLandingInAWhenEvaluationIsTheStop(t *testing.T) {
	for _, when := range []struct{ name, src string }{
		{"value", "loop.retry.max > 0"},
		{"error", "10 / loop.retry.max >= 1"},
	} {
		for _, simulated := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/simulated=%t", when.name, simulated), func(t *testing.T) {
				wf := enginefixture.CompileBotText(t, fmt.Sprintf(whenStopNestedCapBot, when.src))
				selectAt := func(n int32) (string, int32, int, error) {
					invented := &standInRecorder{}
					var opts []EngineOption
					if simulated {
						opts = append(opts, WithSimulation(Simulation{Invented: invented}))
					}
					e := New(wf, tmpStore(t), newStubExecutor(), opts...)
					rs := e.newRunState("nested", nil)
					rs.outputs["a"] = map[string]any{"n": 3}
					ctx := newStopAtRead(n)
					rs.ctx = ctx
					edge, err := e.evaluateEdgesWithLoopsRS("a", "main", rs.outputs["a"], rs)
					to := ""
					if edge != nil {
						to = edge.To
					}
					invented.mu.Lock()
					defer invented.mu.Unlock()
					return to, ctx.reads.Load(), len(invented.errs), err
				}

				to, reads, asked, err := selectAt(math.MaxInt32)
				if err != nil || to != "b" || asked != 0 {
					t.Fatalf("live selection: to=%q err=%v stand-in asked %d; want b", to, err, asked)
				}
				if reads < 2 {
					t.Fatalf("the selection read its context %d time(s); a stop between two reads needs two", reads)
				}
				for n := range reads {
					to, _, asked, err := selectAt(n)
					if to != "" || !errors.Is(err, context.Canceled) {
						t.Fatalf("STOP_READ_AS_A_VERDICT: the stop at read %d of %d: to=%q err=%v; want the stop, never the fallback", n+1, reads, to, err)
					}
					if asked != 0 {
						t.Fatalf("STOP_HANDED_TO_THE_STAND_IN: the stop at read %d of %d asked the stand-in %d time(s)", n+1, reads, asked)
					}
				}
			})
		}
	}
}

const whenStopSiblingPauseBot = `prompt p:
  Approve?
schema s:
  go: bool
schema decision:
  approve: bool
router fan:
  mode: fan_out_all
agent x:
  model: "m"
  output: s
agent xb:
  model: "m"
agent xfb:
  model: "m"
agent g:
  model: "m"
human h:
  interaction: human
  output: decision
  instructions: p
agent collect:
  model: "m"
  await: wait_all
workflow w:
  entry: fan
  worktree: none
  sandbox: none
  fan -> x
  fan -> g
  x -> xb when "outputs.x.go == true"
  x -> xfb
  g -> h
  xb -> collect
  xfb -> collect
  h -> collect
  collect -> done
`

// branchCancelledAt returns an onNodeFinished hook that, the first time node
// finishes, runs before, then waits for the hook's context — the branch's —
// to end, and records in ended whether it did: a selection made under a live
// branch context proves nothing about a cancelled one.
func branchCancelledAt(node string, before func(), ended *atomic.Bool) func(context.Context, string, string, map[string]any) {
	var once sync.Once
	return func(ctx context.Context, _, finished string, _ map[string]any) {
		if finished != node {
			return
		}
		once.Do(func() {
			before()
			select {
			case <-ctx.Done():
				ended.Store(true)
			case <-time.After(time.Minute):
			}
		})
	}
}

// branchCursor is the node a fan-out branch's durable cursor names in r's
// checkpoint, failing the test when the checkpoint holds no such branch.
func branchCursor(t *testing.T, r *store.Run, branch string) string {
	t.Helper()
	if r.Checkpoint == nil || r.Checkpoint.Parallel == nil || r.Checkpoint.Parallel.Branches[branch] == nil {
		t.Fatalf("the fan-out left no cursor for %s: %+v", branch, r.Checkpoint)
	}
	return r.Checkpoint.Parallel.Branches[branch].CurrentNodeID
}

// TestWhenAtASiblingPauseIsChosen: no operator stop — a sibling branch pauses
// at a human interaction, which cancels the fan-out's other branches, and x
// finishes in that window (g, ahead of h, waits for x to run), so x's edges
// are chosen once its branch's context has ended. That cancellation stops
// work in flight and decides nothing about x's edges: x's `when` reads x's
// output and chooses xb. The run pauses with x's branch cursor on xb — never
// on xfb, the fallback a failed `when` hands the crossing to, nor on x, which
// the resume would run again — and the resume runs xb, never x again nor xfb.
func TestWhenAtASiblingPauseIsChosen(t *testing.T) {
	const branch = "branch_fan_x"
	wf := enginefixture.CompileBotText(t, whenStopSiblingPauseBot)
	s := tmpStore(t)
	runs := &nodeRuns{}
	xRan := make(chan struct{})
	var xOnce sync.Once
	x := countedStub(runs, nil, "xb", "xfb", "collect")
	x.on("x", func(map[string]any) (map[string]any, error) {
		runs.add("x")
		xOnce.Do(func() { close(xRan) })
		return map[string]any{"go": true}, nil
	})
	x.on("g", func(map[string]any) (map[string]any, error) {
		runs.add("g")
		select {
		case <-xRan:
		case <-time.After(time.Minute):
		}
		return map[string]any{}, nil
	})
	var cancelled atomic.Bool
	err := New(wf, s, x, WithOnNodeFinished(branchCancelledAt("x", func() {}, &cancelled))).Run(context.Background(), "sibling", nil)
	if !cancelled.Load() {
		t.Fatal("x's branch context was live when its edges were chosen: the sibling's pause never cancelled it")
	}
	r, loadErr := s.LoadRun(context.Background(), "sibling")
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if !errors.Is(err, ErrRunPaused) || r.Status != store.RunStatusPausedWaitingHuman {
		t.Fatalf("err=%v status=%s; want the sibling's pause", err, r.Status)
	}
	if got := branchCursor(t, r, branch); got != "xb" {
		t.Fatalf("CANCELLATION_READ_AS_A_DECISION: branch %s cursor at %q, want %q, the edge x's `when` chose", branch, got, "xb")
	}
	if runs.of("x") != 1 || runs.of("xb") != 0 || runs.of("xfb") != 0 {
		t.Fatalf("at the pause: x=%d xb=%d xfb=%d; want x once, neither xb nor xfb", runs.of("x"), runs.of("xb"), runs.of("xfb"))
	}

	if err := New(wf, s, x).Resume(context.Background(), "sibling", map[string]any{"approve": true}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	r, loadErr = s.LoadRun(context.Background(), "sibling")
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if r.Status != store.RunStatusFinished || runs.of("x") != 1 || runs.of("xb") != 1 || runs.of("xfb") != 0 {
		t.Fatalf("resume: status=%s x=%d xb=%d xfb=%d; want finished through xb, x never again, never xfb",
			r.Status, runs.of("x"), runs.of("xb"), runs.of("xfb"))
	}
	requireNeverReached(t, s, "sibling", "xfb")
}

// clawPrompts counts the model calls of each claw agent, told apart by the
// marker its `user:` prompt carries; the provider answers concurrent
// branches. A call that carries no marker, or more than one, counts under "?".
type clawPrompts struct {
	markers map[string]string
	mu      sync.Mutex
	n       map[string]int
}

func newClawPrompts(markers map[string]string) *clawPrompts {
	return &clawPrompts{markers: markers, n: map[string]int{}}
}

// record counts req under its agent and returns the agent.
func (p *clawPrompts) record(req api.CreateMessageRequest) string {
	node := ""
	for marker, id := range p.markers {
		for _, m := range req.Messages {
			for _, c := range m.Content {
				if strings.Contains(c.Text, marker) && node != id {
					if node != "" {
						node = "?"
					} else {
						node = id
					}
				}
			}
		}
	}
	if node == "" {
		node = "?"
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.n[node]++
	return node
}

func (p *clawPrompts) of(node string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.n[node]
}

func (p *clawPrompts) String() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return fmt.Sprint(p.n)
}

const whenSiblingClawBot = `router fan:
  mode: fan_out_all
agent a:
  backend: claw
  model: "acp/test-model"
  user: "PROMPT-A"
agent other:
  backend: claw
  model: "acp/test-model"
  user: "PROMPT-OTHER"
human gate:
  interaction: human
agent collect:
  backend: claw
  model: "acp/test-model"
  user: "PROMPT-COLLECT"
  await: wait_all
workflow w:
  entry: fan
  worktree: none
  sandbox: none
  budget:
    max_parallel_branches: 2
  fan -> a
  fan -> gate
  a -> collect when "length(outputs.a.text) > 0"
  a -> other
  other -> collect
  gate -> collect
  collect -> done
`

var whenSiblingClawMarkers = map[string]string{"PROMPT-A": "a", "PROMPT-OTHER": "other", "PROMPT-COLLECT": "collect", "PROMPT-BOOM": "boom"}

// TestWhenAtASiblingPauseCommitsTheClawContinuation: the same window with a
// claw agent, whose finished model call has no durable continuation until
// one is written on its successor. The sibling's gate pauses the run and
// cancels a's branch once a finished; a's `when` still chooses collect, and
// a's continuation is flushed on collect under the elected pause: the run
// pauses — never AMBIGUOUS_EFFECT — with no model effect pending, and the
// resume calls a never again, nor its fallback.
func TestWhenAtASiblingPauseCommitsTheClawContinuation(t *testing.T) {
	const id, branch = "sibling-claw", "branch_fan_a"
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pauses := &siblingPauseStore{s, make(chan struct{}), make(chan struct{})}
	prompts := newClawPrompts(whenSiblingClawMarkers)
	answer := func(req api.CreateMessageRequest) string { prompts.record(req); return `{"text":"ok"}` }
	first := acpEffectEngine(t, pauses, whenSiblingClawBot, answer)
	var cancelled atomic.Bool
	first.onNodeFinished = branchCancelledAt("a", func() {
		close(pauses.ready)
		select {
		case <-pauses.paused:
		case <-ctx.Done():
		}
	}, &cancelled)
	runErr := first.Run(ctx, id, nil)
	if !cancelled.Load() {
		t.Fatal("a's branch context was live when its edges were chosen: the sibling's pause never cancelled it")
	}
	r, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(runErr, ErrRunPaused) || r.Status != store.RunStatusPausedWaitingHuman || len(r.PendingModelEffects) != 0 {
		t.Fatalf("PAUSE_TURNED_AMBIGUOUS: err=%v status=%s code=%q pending=%d; want the sibling's pause with no model effect pending",
			runErr, r.Status, r.FailureCode, len(r.PendingModelEffects))
	}
	if got := branchCursor(t, r, branch); got != "collect" {
		t.Fatalf("CONTINUATION_ELSEWHERE: branch %s cursor at %q, want %q, the edge a's `when` chose", branch, got, "collect")
	}
	if prompts.of("a") != 1 || prompts.of("other") != 0 || prompts.of("?") != 0 {
		t.Fatalf("at the pause: prompts %v; want a once, never other", prompts)
	}

	if err := acpEffectEngine(t, s, whenSiblingClawBot, answer).Resume(ctx, id, map[string]any{}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	r, err = s.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != store.RunStatusFinished || prompts.of("a") != 1 || prompts.of("collect") != 1 || prompts.of("other") != 0 || prompts.of("?") != 0 {
		t.Fatalf("resume: status=%s prompts %v; want finished through collect, a never called again, never other", r.Status, prompts)
	}
	requireNeverReached(t, s, id, "other")
}

const whenSiblingFailClawBot = `router fan:
  mode: fan_out_all
agent a:
  backend: claw
  model: "acp/test-model"
  user: "PROMPT-A"
agent other:
  backend: claw
  model: "acp/test-model"
  user: "PROMPT-OTHER"
agent boom:
  backend: claw
  model: "acp/test-model"
  user: "PROMPT-BOOM"
agent collect:
  backend: claw
  model: "acp/test-model"
  user: "PROMPT-COLLECT"
  await: wait_all
workflow w:
  entry: fan
  worktree: none
  sandbox: none
  budget:
    max_parallel_branches: 2
  fan -> a
  fan -> boom
  a -> collect when "length(outputs.a.text) > 0"
  a -> other
  other -> collect
  boom -> fail
  collect -> done
`

// TestWhenAtAWaitAllSiblingFailureCommitsTheClawContinuation: under
// wait_all, a sibling reaching `fail` cancels a's branch once a finished; a's
// `when` still chooses collect, and a's continuation is written there. The
// run fails on the sibling's verdict, FAIL_NODE — never AMBIGUOUS_EFFECT —
// with no model effect pending, and a resume fails on that verdict again
// without calling a again or its fallback.
func TestWhenAtAWaitAllSiblingFailureCommitsTheClawContinuation(t *testing.T) {
	const id, branch = "sibling-fail-claw", "branch_fan_a"
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	aFinished := make(chan struct{})
	prompts := newClawPrompts(whenSiblingClawMarkers)
	answer := func(req api.CreateMessageRequest) string {
		if prompts.record(req) == "boom" {
			select {
			case <-aFinished:
			case <-ctx.Done():
			}
		}
		return `{"text":"ok"}`
	}
	first := acpEffectEngine(t, s, whenSiblingFailClawBot, answer)
	var cancelled atomic.Bool
	first.onNodeFinished = branchCancelledAt("a", func() { close(aFinished) }, &cancelled)
	runErr := first.Run(ctx, id, nil)
	if !cancelled.Load() {
		t.Fatal("a's branch context was live when its edges were chosen: the sibling's failure never cancelled it")
	}
	r, err := s.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if IsAmbiguousEffect(runErr) || r.FailureCode != store.FailureFailNode || len(r.PendingModelEffects) != 0 {
		t.Fatalf("FAILURE_TURNED_AMBIGUOUS: err=%v status=%s code=%q pending=%d; want the sibling's FAIL_NODE with no model effect pending",
			runErr, r.Status, r.FailureCode, len(r.PendingModelEffects))
	}
	if got := branchCursor(t, r, branch); got != "collect" {
		t.Fatalf("CONTINUATION_ELSEWHERE: branch %s cursor at %q, want %q, the edge a's `when` chose", branch, got, "collect")
	}
	if prompts.of("a") != 1 || prompts.of("other") != 0 || prompts.of("?") != 0 {
		t.Fatalf("after the failure: prompts %v; want a once, never other", prompts)
	}

	resumeErr := acpEffectEngine(t, s, whenSiblingFailClawBot, answer).Resume(ctx, id, nil)
	r, err = s.LoadRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if IsAmbiguousEffect(resumeErr) || r.FailureCode != store.FailureFailNode || prompts.of("a") != 1 || prompts.of("other") != 0 || prompts.of("?") != 0 {
		t.Fatalf("resume: err=%v code=%q prompts %v; want the sibling's FAIL_NODE again, a never called again, never other", resumeErr, r.FailureCode, prompts)
	}
	requireNeverReached(t, s, id, "other")
}

const whenStopSubbotBot = `schema out:
  go: bool
subbot kid:
  source: "kid.bot"
  output: out
agent b:
  model: "m"
agent fallback:
  model: "m"
workflow w:
  entry: kid
  worktree: none
  sandbox: none
  kid -> b when "outputs.kid.go == true"
  kid -> fallback
  b -> done
  fallback -> done
`

// TestWhenStopAtASubbotRunsTheChildAgain: a stop at a subbot node's
// completion lands while its `when` is evaluated. It is recorded at kid, and
// the resume goes on from kid: it calls the subbot runner for a child run
// again before it chooses b — the cost of a stop that lands there.
func TestWhenStopAtASubbotRunsTheChildAgain(t *testing.T) {
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			wf := enginefixture.CompileBotText(t, whenStopSubbotBot)
			s := tmpStore(t)
			runs := &nodeRuns{}
			x := countedStub(runs, nil, "b", "fallback")
			runner := func(context.Context, SubbotRequest) (map[string]any, error) {
				runs.add("kid")
				return map[string]any{"go": true}, nil
			}
			ctx, fire := stop.start(context.Background())
			err := New(wf, s, x, WithSubbotRunner(runner), WithOnNodeFinished(stopOnceAt("kid", fire))).Run(ctx, "subbot", nil)
			requireStopAt(t, s, "subbot", stop, "kid", err)
			if runs.of("kid") != 1 || runs.of("b") != 0 || runs.of("fallback") != 0 {
				t.Fatalf("after the stop: children=%d b=%d fallback=%d; want one child, neither b nor the fallback", runs.of("kid"), runs.of("b"), runs.of("fallback"))
			}

			if err := New(wf, s, x, WithSubbotRunner(runner)).Resume(context.Background(), "subbot", nil); err != nil {
				t.Fatalf("resume: %v", err)
			}
			r, loadErr := s.LoadRun(context.Background(), "subbot")
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if r.Status != store.RunStatusFinished || runs.of("kid") != 2 || runs.of("b") != 1 || runs.of("fallback") != 0 {
				t.Fatalf("resume: status=%s children=%d b=%d fallback=%d; want a second child, then b, never the fallback",
					r.Status, runs.of("kid"), runs.of("b"), runs.of("fallback"))
			}
		})
	}
}

// requireNeverReached fails when the run's timeline holds an event of node.
func requireNeverReached(t *testing.T, s store.RunStore, runID, node string) {
	t.Helper()
	events, err := s.LoadEvents(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if ev.NodeID == node {
			t.Fatalf("FALLBACK_TAKEN: the run reached %q (%s), which the verdict never chose", node, ev.Type)
		}
	}
}
