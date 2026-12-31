package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A gate in one branch pauses the whole run while its siblings are at work.
// What they finished is on record under that pause, and a stop that refuses the
// pause is recorded as the stop.

const siblingGateBot = `prompt p:
  Approve?
schema decision:
  approve: bool
router fan:
  mode: fan_out_all
agent first:
  model: "m"
  readonly: true
agent second:
  model: "m"
  readonly: true
agent before:
  model: "m"
  readonly: true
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
  fan -> first
  fan -> before
  first -> second
  second -> collect
  before -> h
  h -> collect
  collect -> done
`

// pauseAfter lands the branch's pause once the sibling's first node finished,
// then calls landed. When it eats the answer, the write reads as the stop's.
type pauseAfter struct {
	store.RunStore
	finished chan struct{}
	once     sync.Once
	landed   func()
	eaten    bool
}

func (s *pauseAfter) Unwrap() store.RunStore { return s.RunStore }

func (s *pauseAfter) AppendEvent(ctx context.Context, id string, e store.Event) (*store.Event, error) {
	ev, err := s.RunStore.AppendEvent(ctx, id, e)
	if err == nil && e.Type == store.EventNodeStarted && e.NodeID == "second" {
		s.once.Do(func() { close(s.finished) })
	}
	return ev, err
}

func (s *pauseAfter) PauseRun(ctx context.Context, id string, cp *store.Checkpoint) error {
	select {
	case <-s.finished:
	case <-time.After(30 * time.Second):
		return errors.New("the sibling's second node never started")
	}
	err := s.RunStore.PauseRun(ctx, id, cp)
	s.landed()
	if err == nil && s.eaten {
		return ctx.Err()
	}
	return err
}

// TestASiblingsPauseKeepsWhatABranchFinished: first finished and second is at
// work when the other branch's gate pauses the run; a stop may follow at once,
// and eat the pause's answer. The resume that answers the gate does not run
// first again.
func TestASiblingsPauseKeepsWhatABranchFinished(t *testing.T) {
	bg := context.Background()
	for _, granted := range []bool{false, true} {
		for i := range 7 {
			stop, eaten := runStop{name: "no stop"}, i > 3
			if i > 0 {
				stop = runStops[(i-1)%3]
			}
			t.Run(fmt.Sprintf("granted=%t/%s/eaten=%t", granted, stop.name, eaten), func(t *testing.T) {
				t.Parallel()
				wf := enginefixture.CompileBotText(t, siblingGateBot)
				s, runs, release := tmpStore(t), &nodeRuns{}, make(chan struct{})
				stub := countedStub(runs, nil, "first", "before", "collect")
				stub.on("second", func(map[string]any) (map[string]any, error) {
					<-release
					runs.add("second")
					return map[string]any{}, nil
				})
				x := grantedOver(stub, granted)
				ctx, fire := bg, func() {}
				if stop.start != nil {
					ctx, fire = stop.start(bg)
				}
				at := &pauseAfter{RunStore: s, finished: make(chan struct{}), eaten: eaten, landed: func() {
					fire()
					time.AfterFunc(50*time.Millisecond, func() { close(release) })
				}}
				if err := New(wf, at, x).Run(ctx, "run", nil); err == nil {
					t.Fatal("the run did not pause")
				}
				if n := countNodeEvents(t, s, "run", "first", store.EventNodeFinished); n != 1 {
					t.Fatalf("first finished %d times before the pause: the test proves nothing", n)
				}
				if r := loadObserved(t, s, "run"); r.Status != store.RunStatusPausedWaitingHuman {
					if err := New(wf, s, x).Resume(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
						t.Fatalf("NOT_ASKED: status=%s err=%v", r.Status, err)
					}
				}
				err := New(wf, s, x).Resume(bg, "run", map[string]any{"approve": true})
				if r := loadObserved(t, s, "run"); err != nil || r.Status != store.RunStatusFinished {
					t.Fatalf("NOT_ENDED: err=%v status=%s", err, r.Status)
				}
				if n := runs.of("first"); n != 1 {
					t.Errorf("FINISHED_NODE_REPLAYED: first ran %d times", n)
				}
			})
		}
	}
}

// TestAPauseIsReadBackAsItsOwn: a pause whose write answered an error landed
// only if the run waits on that very interaction, at the epoch the write moved
// the run to: a successor may ask the same gate, under the same interaction ID.
func TestAPauseIsReadBackAsItsOwn(t *testing.T) {
	bg := context.Background()
	wf, s := enginefixture.CompileBotText(t, pendingHumanBot), tmpStore(t)
	e := New(wf, s, newStubExecutor())
	if err := e.Run(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatal(err)
	}
	r := loadObserved(t, s, "run")
	if r.ExecutionEpoch == "" {
		t.Fatal("the paused run has no epoch: the test proves nothing")
	}
	stopped, cancel := context.WithCancel(bg)
	cancel()
	for _, c := range []struct {
		name, interaction, epoch string
		want                     bool
	}{
		{"its own", r.Checkpoint.InteractionID, r.ExecutionEpoch, true},
		{"its own, no epoch", r.Checkpoint.InteractionID, "", true},
		{"a successor's", r.Checkpoint.InteractionID, "other", false},
		{"another gate's", "run_other", "", false},
	} {
		if got := e.pauseLanded(stopped, "run", c.interaction, store.RunExecutionAuthority{RunID: "run", Epoch: c.epoch}); got != c.want {
			t.Errorf("%s: landed=%t, want %t", c.name, got, c.want)
		}
	}
	if err := s.UpdateRunStatus(bg, "run", store.RunStatusRunning, ""); err != nil {
		t.Fatal(err)
	}
	if e.pauseLanded(bg, "run", r.Checkpoint.InteractionID, store.RunExecutionAuthority{}) {
		t.Error("landed=true on a run that waits on nothing")
	}
}

// gateHeld holds the first pause until both branches finished the node before
// their gate, and the other branch had time to come to its own.
type gateHeld struct {
	store.RunStore
	finished sync.WaitGroup
	paused   atomic.Bool
	fire     func()
}

func (s *gateHeld) Unwrap() store.RunStore { return s.RunStore }

func (s *gateHeld) AppendEvent(ctx context.Context, id string, e store.Event) (*store.Event, error) {
	ev, err := s.RunStore.AppendEvent(ctx, id, e)
	if err == nil && e.Type == store.EventNodeFinished && (e.NodeID == "a" || e.NodeID == "b") {
		s.finished.Done()
	}
	return ev, err
}

func (s *gateHeld) PauseRun(ctx context.Context, id string, cp *store.Checkpoint) error {
	if s.paused.Swap(true) {
		return s.RunStore.PauseRun(ctx, id, cp)
	}
	s.finished.Wait()
	time.Sleep(100 * time.Millisecond)
	err := s.RunStore.PauseRun(ctx, id, cp)
	s.fire()
	return err
}

const twoGatesAtOnceBot = `prompt p:
  Approve?
schema decision:
  approve: bool
router fan:
  mode: fan_out_all
agent a:
  model: "m"
  readonly: true
agent b:
  model: "m"
  readonly: true
human ga:
  interaction: human
  output: decision
  instructions: p
human gb:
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
  fan -> a
  fan -> b
  a -> ga
  b -> gb
  ga -> collect
  gb -> collect
  collect -> done
`

// TestAGateThatWaitsItsTurnKeepsItsBranch: two branches come to their gates
// together, the first pauses the run and a stop follows. The other branch waits
// its turn at its own gate, and what it finished does not run again.
func TestAGateThatWaitsItsTurnKeepsItsBranch(t *testing.T) {
	bg := context.Background()
	for _, granted := range []bool{false, true} {
		for _, stop := range runStops {
			t.Run(fmt.Sprintf("granted=%t/%s", granted, stop.name), func(t *testing.T) {
				t.Parallel()
				wf, s, runs := enginefixture.CompileBotText(t, twoGatesAtOnceBot), tmpStore(t), &nodeRuns{}
				x := grantedOver(countedStub(runs, nil, "a", "b", "collect"), granted)
				ctx, fire := stop.start(bg)
				at := &gateHeld{RunStore: s, fire: fire}
				at.finished.Add(2)
				err := New(wf, at, x).Run(ctx, "run", nil)
				for range 4 {
					var answers map[string]any
					r := loadObserved(t, s, "run")
					if r.Status == store.RunStatusFinished {
						break
					}
					if r.Status == store.RunStatusPausedWaitingHuman {
						answers = map[string]any{"approve": true}
					}
					if err = New(wf, s, x).Resume(bg, "run", answers); err != nil && !errors.Is(err, ErrRunPaused) {
						t.Fatalf("NOT_ENDED: %v", err)
					}
				}
				if r := loadObserved(t, s, "run"); r.Status != store.RunStatusFinished {
					t.Fatalf("NOT_ENDED: err=%v status=%s", err, r.Status)
				}
				if runs.of("a") != 1 || runs.of("b") != 1 || runs.of("collect") != 1 {
					t.Errorf("FINISHED_NODE_REPLAYED: a=%d b=%d collect=%d", runs.of("a"), runs.of("b"), runs.of("collect"))
				}
			})
		}
	}
}

// stopAtPause fires the stop as the run's first pause is written — before the
// write, or once it landed — and answers it as a driver whose context ended.
type stopAtPause struct {
	store.RunStore
	fire  func()
	lands bool
	fired atomic.Bool
}

func (s *stopAtPause) Unwrap() store.RunStore { return s.RunStore }

func (s *stopAtPause) PauseRun(ctx context.Context, id string, cp *store.Checkpoint) error {
	if !s.fired.Swap(true) {
		if s.lands {
			if err := s.RunStore.PauseRun(ctx, id, cp); err != nil {
				return err
			}
		}
		s.fire()
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return s.RunStore.PauseRun(ctx, id, cp)
}

// TestAStopOnAPauseIsTheStop: the stop refuses the write that pauses the run
// for a gate, in a branch or on the trunk. The run is recorded stopped, and its
// resume asks the question.
func TestAStopOnAPauseIsTheStop(t *testing.T) {
	bg := context.Background()
	for name, bot := range map[string]string{"branch": siblingGateBot, "trunk": pendingHumanBot} {
		for _, granted := range []bool{false, true} {
			for _, stop := range runStops {
				t.Run(fmt.Sprintf("%s/granted=%t/%s", name, granted, stop.name), func(t *testing.T) {
					t.Parallel()
					wf, s, x := enginefixture.CompileBotText(t, bot), tmpStore(t), grantedOver(newStubExecutor(), granted)
					ctx, fire := stop.start(bg)
					at := &stopAtPause{RunStore: s, fire: fire}
					err := New(wf, at, x).Run(ctx, "run", nil)
					if r := loadObserved(t, s, "run"); !at.fired.Load() || r.Status != stop.wantStatus || r.FailureCode != stop.wantCode {
						t.Fatalf("STOP_UNRECORDED: fired=%t err=%v status=%s code=%s; want %s %s", at.fired.Load(), err, r.Status, r.FailureCode, stop.wantStatus, stop.wantCode)
					}
					if err := New(wf, s, x).Resume(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
						t.Fatalf("NOT_ASKED: %v", err)
					}
				})
			}
		}
	}
}

// TestABranchsPauseThatLandedOutlastsItsStop: the pause of a granted run landed
// for a branch's gate and the stop ate the write's answer. The question stands,
// and its answer ends the run.
func TestABranchsPauseThatLandedOutlastsItsStop(t *testing.T) {
	bg := context.Background()
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			t.Parallel()
			wf, s, runs := enginefixture.CompileBotText(t, siblingGateBot), tmpStore(t), &nodeRuns{}
			x := grantedOver(countedStub(runs, nil, "first", "second", "before", "collect"), true)
			ctx, fire := stop.start(bg)
			at := &stopAtPause{RunStore: s, fire: fire, lands: true}
			err := New(wf, at, x).Run(ctx, "run", nil)
			if r := loadObserved(t, s, "run"); !at.fired.Load() || r.Status != store.RunStatusPausedWaitingHuman || r.Checkpoint.InteractionID == "" {
				t.Fatalf("PAUSE_LOST: fired=%t err=%v status=%s code=%s", at.fired.Load(), err, r.Status, r.FailureCode)
			}
			err = New(wf, s, x).Resume(bg, "run", map[string]any{"approve": true})
			if r := loadObserved(t, s, "run"); err != nil || r.Status != store.RunStatusFinished || runs.of("collect") != 1 {
				t.Fatalf("NOT_ENDED: err=%v status=%s collect=%d", err, r.Status, runs.of("collect"))
			}
		})
	}
}

// gateUnasked fails, once and with an ordinary store error, a write that puts a
// gate's question on record: the interaction, or the pause.
type gateUnasked struct {
	store.RunStore
	interaction bool
	once        atomic.Bool
}

func (s *gateUnasked) Unwrap() store.RunStore { return s.RunStore }

func (s *gateUnasked) WriteInteraction(ctx context.Context, in *store.Interaction) error {
	if s.interaction && !s.once.Swap(true) {
		return errors.New("store: connection reset")
	}
	return s.RunStore.WriteInteraction(ctx, in)
}

func (s *gateUnasked) PauseRun(ctx context.Context, id string, cp *store.Checkpoint) error {
	if !s.interaction && !s.once.Swap(true) {
		return errors.New("store: connection reset")
	}
	return s.RunStore.PauseRun(ctx, id, cp)
}

const eachGateBot = `prompt p:
  Approve?
schema plan:
  items: string[]
schema decision:
  approve: bool
agent plan:
  model: "m"
  output: plan
router fan:
  mode: fan_out_each
  over: "{{outputs.plan.items}}"
human h:
  interaction: human
  output: decision
  instructions: p
agent collect:
  model: "m"
  await: wait_all
workflow w:
  entry: plan
  worktree: none
  sandbox: none
  plan -> fan
  fan -> h
  h -> collect
  collect -> done
`

// TestNoJoinSkipsAGateThatCouldNotAsk: the store refuses the write that puts a
// branch's gate on record. Whatever the join tolerates, the run is recorded
// stopped before the node after it, its resume asks the question, and no node
// that finished runs again.
func TestNoJoinSkipsAGateThatCouldNotAsk(t *testing.T) {
	bg := context.Background()
	llmBot := strings.Replace(siblingGateBot, "mode: fan_out_all", "mode: llm\n  model: \"m\"\n  multi: true", 1)
	for name, bot := range map[string]string{"all": siblingGateBot, "each": eachGateBot, "llm": llmBot} {
		for _, await := range []string{"wait_all", "best_effort"} {
			for i := range 4 {
				granted, interaction := i%2 == 1, i > 1
				t.Run(fmt.Sprintf("%s/%s/granted=%t/interaction=%t", name, await, granted, interaction), func(t *testing.T) {
					t.Parallel()
					wf, s, runs := enginefixture.CompileBotText(t, strings.Replace(bot, "wait_all", await, 1)), tmpStore(t), &nodeRuns{}
					x := grantedOver(countedStub(runs, map[string]map[string]any{"plan": {"items": []any{"a"}}, "fan": {"selected_routes": []any{"first", "before"}}},
						"plan", "fan", "first", "second", "before", "collect"), granted)
					err := New(wf, &gateUnasked{RunStore: s, interaction: interaction}, x).Run(bg, "run", nil)
					if r := loadObserved(t, s, "run"); runs.of("collect") != 0 {
						t.Fatalf("GATE_SKIPPED: collect ran, h was never answered (err=%v status=%s)", err, r.Status)
					} else if err == nil || r.Status != store.RunStatusFailedResumable {
						t.Fatalf("PAUSE_UNRECORDED: err=%v status=%s", err, r.Status)
					}
					if err := New(wf, s, x).Resume(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
						t.Fatalf("NOT_ASKED: %v", err)
					}
					err = New(wf, s, x).Resume(bg, "run", map[string]any{"approve": true})
					if r := loadObserved(t, s, "run"); err != nil || r.Status != store.RunStatusFinished || runs.of("collect") != 1 || runs.of("before") > 1 {
						t.Fatalf("NOT_ENDED: err=%v status=%s collect=%d before=%d", err, r.Status, runs.of("collect"), runs.of("before"))
					}
				})
			}
		}
	}
}

// artifactRefused fails the run's first artifact write with an ordinary store
// error.
type artifactRefused struct {
	store.RunStore
	once atomic.Bool
}

func (s *artifactRefused) Unwrap() store.RunStore { return s.RunStore }

func (s *artifactRefused) WriteArtifact(ctx context.Context, a *store.Artifact) error {
	if !s.once.Swap(true) {
		return errors.New("store: connection reset")
	}
	return s.RunStore.WriteArtifact(ctx, a)
}

// TestNoJoinGoesOnPastAnUnpassedGate: a branch stops at its gate because the
// budget is spent at its door, or because the answer's artifact is refused. A
// join that tolerates failed branches waits for this one, once announced, and
// the resume comes back to the gate.
func TestNoJoinGoesOnPastAnUnpassedGate(t *testing.T) {
	bg := context.Background()
	bot := strings.Replace(strings.Replace(siblingGateBot, "wait_all", "best_effort", 1), "  instructions: p\n", "  instructions: p\n  publish: verdict\n", 1)
	approve := map[string]any{"approve": true}
	for _, granted := range []bool{false, true} {
		for _, spent := range []bool{false, true} {
			if spent && granted {
				continue // a granted run books what its accounting says, not an output's _tokens
			}
			t.Run(fmt.Sprintf("granted=%t/spent=%t", granted, spent), func(t *testing.T) {
				t.Parallel()
				wf, s, runs := enginefixture.CompileBotText(t, bot), tmpStore(t), &nodeRuns{}
				before := map[string]any{}
				if spent {
					// The resume comes back to the gate, not to the node before it.
					before["_tokens"], wf.Budget = 950, &ir.Budget{MaxTokens: 1000}
				}
				x := grantedOver(countedStub(runs, map[string]map[string]any{"before": before}, "first", "second", "before", "collect"), granted)
				err := New(wf, s, x).Run(bg, "run", nil)
				want := store.FailureBudgetExceeded
				if !spent {
					if !errors.Is(err, ErrRunPaused) {
						t.Fatal(err)
					}
					want = store.FailureNetworkTransient
					err = New(wf, &artifactRefused{RunStore: s}, x).Resume(bg, "run", approve)
				}
				r := loadObserved(t, s, "run")
				if runs.of("collect") != 0 {
					t.Fatalf("GATE_SKIPPED: collect ran (err=%v status=%s)", err, r.Status)
				}
				if failed := countNodeEvents(t, s, "run", "fan", store.EventRunFailed); err == nil || r.Status != store.RunStatusFailedResumable || r.FailureCode != want || failed != 1 {
					t.Fatalf("STOP_UNRECORDED: err=%v status=%s code=%s run_failed=%d; want one %s", err, r.Status, r.FailureCode, failed, want)
				}
				wf.Budget = nil
				if err := New(wf, s, x).Resume(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
					t.Fatalf("NOT_ASKED: %v", err)
				}
				err = New(wf, s, x).Resume(bg, "run", approve)
				if r := loadObserved(t, s, "run"); err != nil || r.Status != store.RunStatusFinished || runs.of("collect") != 1 || runs.of("before") != 1 {
					t.Fatalf("NOT_ENDED: err=%v status=%s collect=%d before=%d", err, r.Status, runs.of("collect"), runs.of("before"))
				}
			})
		}
	}
}

const passedGateBot = `prompt p:
  Approve?
schema decision:
  approve: bool
router fan:
  mode: fan_out_all
human h:
  interaction: human
  output: decision
  instructions: p
agent then:
  model: "m"
  readonly: true
agent no:
  model: "m"
  readonly: true
agent first:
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
  fan -> first
  h -> then when "outputs.h.approve == true"
  h -> no
  then -> collect
  no -> collect
  first -> collect
  collect -> done
`

// TestAJoinToleratesAFailurePastTheGate: the branch passed its gate, and the
// answer has no edge to go on by: a best_effort join goes on without it, as
// without any failed branch. The join is a gate itself, and asks.
func TestAJoinToleratesAFailurePastTheGate(t *testing.T) {
	bg := context.Background()
	wf, s, runs := enginefixture.CompileBotText(t, passedGateBot), tmpStore(t), &nodeRuns{}
	wf.Edges = slices.DeleteFunc(wf.Edges, func(e *ir.Edge) bool { return e.To == "no" })
	x := countedStub(runs, nil, "then", "no")
	x.on("first", func(map[string]any) (map[string]any, error) {
		if runs.add("first"); runs.of("first") == 1 {
			return nil, errors.New("not yet") // the resume brings this branch to the join
		}
		return map[string]any{}, nil
	})
	if err := New(wf, s, x).Run(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatal(err)
	}
	err := New(wf, s, x).Resume(bg, "run", map[string]any{"approve": false})
	if r := loadObserved(t, s, "run"); !errors.Is(err, ErrRunPaused) || r.Checkpoint.NodeID != "collect" || runs.of("then") != 0 {
		t.Fatalf("JOIN_REFUSED: err=%v status=%s at %s then=%d; want the join's own question", err, r.Status, r.Checkpoint.NodeID, runs.of("then"))
	}
	err = New(wf, s, x).Resume(bg, "run", map[string]any{"approve": true})
	if r := loadObserved(t, s, "run"); err != nil || r.Status != store.RunStatusFinished {
		t.Fatalf("NOT_ENDED: err=%v status=%s", err, r.Status)
	}
}

// TestAGateThatAskedOutranksOneThatCouldNot: one branch's gate cannot ask, and
// the other's pauses the run. The run is paused, and its resume comes back to
// the gate that could not ask.
func TestAGateThatAskedOutranksOneThatCouldNot(t *testing.T) {
	bg := context.Background()
	for _, granted := range []bool{false, true} {
		t.Run(fmt.Sprintf("granted=%t", granted), func(t *testing.T) {
			t.Parallel()
			wf, s, runs := enginefixture.CompileBotText(t, strings.Replace(twoGatesAtOnceBot, "wait_all", "best_effort", 1)), tmpStore(t), &nodeRuns{}
			x := grantedOver(countedStub(runs, nil, "a", "b", "collect"), granted)
			err := New(wf, &gateUnasked{RunStore: s}, x).Run(bg, "run", nil)
			if r := loadObserved(t, s, "run"); !errors.Is(err, ErrRunPaused) || r.Status != store.RunStatusPausedWaitingHuman {
				t.Fatalf("PAUSE_LOST: err=%v status=%s", err, r.Status)
			}
			approve := map[string]any{"approve": true}
			if err := New(wf, s, x).Resume(bg, "run", approve); !errors.Is(err, ErrRunPaused) || runs.of("collect") != 0 {
				t.Fatalf("GATE_SKIPPED: err=%v collect=%d; want the other gate's question", err, runs.of("collect"))
			}
			err = New(wf, s, x).Resume(bg, "run", approve)
			if r := loadObserved(t, s, "run"); err != nil || r.Status != store.RunStatusFinished || runs.of("collect") != 1 || runs.of("a") != 1 || runs.of("b") != 1 {
				t.Fatalf("NOT_ENDED: err=%v status=%s a=%d b=%d collect=%d", err, r.Status, runs.of("a"), runs.of("b"), runs.of("collect"))
			}
		})
	}
}

// reservesEffects is a granted executor whose agents reserve a model effect
// before they run, as claw's do.
type reservesEffects struct{ preparedAccountingExecutor }

func (x reservesEffects) Execute(ctx context.Context, n ir.Node, in map[string]any) (map[string]any, error) {
	if _, ok := n.(*ir.AgentNode); ok {
		if err := delegate.ArmModelEffect(ctx); err != nil {
			return nil, err
		}
	}
	return x.preparedAccountingExecutor.Execute(ctx, n, in)
}

// pausedAtFinish lands the pause, then the stop, while second's node_finished
// is being written: its result is known, and its successor is not on record.
type pausedAtFinish struct {
	store.RunStore
	finishing, landed chan struct{}
	paused            atomic.Bool
	fire              func()
}

func (s *pausedAtFinish) Unwrap() store.RunStore { return s.RunStore }

func (s *pausedAtFinish) AppendEvent(ctx context.Context, id string, e store.Event) (*store.Event, error) {
	if e.Type == store.EventNodeFinished && e.NodeID == "second" {
		close(s.finishing)
		<-s.landed
	}
	return s.RunStore.AppendEvent(ctx, id, e)
}

func (s *pausedAtFinish) PauseRun(ctx context.Context, id string, cp *store.Checkpoint) error {
	if s.paused.Swap(true) {
		return s.RunStore.PauseRun(ctx, id, cp)
	}
	defer close(s.landed)
	err := s.RunStore.PauseRun(ctx, id, cp)
	s.fire()
	return err
}

// TestAModelNodeThatFinishedUnderAPauseIsDecided: an agent that reserved a
// model effect finishes as the other branch's gate pauses the run, and a stop
// follows. Its effect is settled with its result: the answer to the gate is
// taken, and the agent does not run again.
func TestAModelNodeThatFinishedUnderAPauseIsDecided(t *testing.T) {
	bg := context.Background()
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			t.Parallel()
			wf, s, runs := enginefixture.CompileBotText(t, siblingGateBot), tmpStore(t), &nodeRuns{}
			ctx, fire := stop.start(bg)
			at := &pausedAtFinish{RunStore: s, finishing: make(chan struct{}), landed: make(chan struct{}), fire: fire}
			stub := countedStub(runs, nil, "first", "second", "collect")
			stub.on("before", func(map[string]any) (map[string]any, error) {
				<-at.finishing // the gate pauses the run no earlier than second's finish
				return map[string]any{}, nil
			})
			x := reservesEffects{preparedAccountingExecutor{stub}}
			err := New(wf, at, x).Run(ctx, "run", nil)
			if r := loadObserved(t, s, "run"); r.Status != store.RunStatusPausedWaitingHuman || len(r.PendingModelEffects) != 0 {
				t.Fatalf("EFFECT_UNDECIDED: err=%v status=%s pending=%d", err, r.Status, len(r.PendingModelEffects))
			}
			err = New(wf, s, x).Resume(bg, "run", map[string]any{"approve": true})
			if r := loadObserved(t, s, "run"); err != nil || r.Status != store.RunStatusFinished || runs.of("second") != 1 {
				t.Fatalf("NOT_ENDED: err=%v status=%s second=%d", err, r.Status, runs.of("second"))
			}
		})
	}
}

// slowUnderPause makes each checkpoint written once the pause landed take
// longer than a stopped or a booking write is given.
type slowUnderPause struct {
	*pausedAtFinish
	takes time.Duration
}

func (s *slowUnderPause) Unwrap() store.RunStore { return s.pausedAtFinish }

func (s *slowUnderPause) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	if s.paused.Load() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.takes):
		}
	}
	return s.RunStore.SaveCheckpoint(ctx, id, cp)
}

// TestASlowStoreUnderAPauseIsWaitedFor: no stop met the run, so the write that
// records what a branch finished under the other branch's pause has no deadline,
// however slow the store: the resume runs nothing again and refuses nothing.
func TestASlowStoreUnderAPauseIsWaitedFor(t *testing.T) {
	bg := context.Background()
	prevStop, prevBooking := resumeParkWriteBudget, bookingWriteTimeout
	resumeParkWriteBudget, bookingWriteTimeout = time.Second, time.Second
	t.Cleanup(func() { resumeParkWriteBudget, bookingWriteTimeout = prevStop, prevBooking })
	for _, effect := range []bool{false, true} {
		t.Run(fmt.Sprintf("effect=%t", effect), func(t *testing.T) {
			wf, s, runs := enginefixture.CompileBotText(t, siblingGateBot), tmpStore(t), &nodeRuns{}
			at := &slowUnderPause{&pausedAtFinish{RunStore: s, finishing: make(chan struct{}), landed: make(chan struct{}), fire: func() {}}, 2 * time.Second}
			stub := countedStub(runs, nil, "first", "second", "collect")
			stub.on("before", func(map[string]any) (map[string]any, error) {
				<-at.finishing
				return map[string]any{}, nil
			})
			var x NodeExecutor = stub
			if effect {
				x = reservesEffects{preparedAccountingExecutor{stub}}
			}
			if err := New(wf, at, x).Run(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
				t.Fatalf("WRITE_CUT: %v; want the pause", err)
			}
			err := New(wf, s, x).Resume(bg, "run", map[string]any{"approve": true})
			if r := loadObserved(t, s, "run"); err != nil || r.Status != store.RunStatusFinished || runs.of("first") != 1 || runs.of("second") != 1 {
				t.Fatalf("WRITE_CUT: err=%v status=%s first=%d second=%d", err, r.Status, runs.of("first"), runs.of("second"))
			}
		})
	}
}
