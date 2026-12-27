package runtime

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/internal/gittest"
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
