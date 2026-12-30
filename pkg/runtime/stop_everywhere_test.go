package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// An engine learns of a stop by looking at the context its caller gave it. The
// tests here stop a resume at every place it looks from, one resume per place,
// and hold what the operator is owed wherever the stop lands: a finished node
// is not run again, the answer that was taken is the one that decides, and a
// plain resume ends the run.

// lookPlace is where the engine takes a look from: its own calls on the stack,
// innermost first. What it calls — the store above all — is one place, whose
// first look finds nothing done yet and whose last finds the call's work done.
// The record codec looks once per value it encodes and writes nothing: it is no
// place, and lookPlace returns "".
func lookPlace(near nearLook) string {
	encodes, ok := lookPlaces.Load(near)
	if !ok {
		f, _ := goruntime.CallersFrames(near[:]).Next()
		encodes = strings.Contains(f.Function, "/pkg/recordcodec.")
		lookPlaces.Store(near, encodes)
	}
	if encodes.(bool) {
		return ""
	}
	var pcs [128]uintptr
	n := goruntime.Callers(4, pcs[:])
	if at, ok := lookPlaces.Load(pcs); ok {
		return at.(string)
	}
	frames := goruntime.CallersFrames(pcs[:n])
	var b strings.Builder
	for {
		f, more := frames.Next()
		if strings.HasPrefix(f.Function, "github.com/iterion-cloud/iterion/pkg/runtime.") && !strings.HasSuffix(f.File, "_test.go") {
			fmt.Fprintf(&b, "%s:%d\n", f.Function[strings.LastIndex(f.Function, "/")+1:], f.Line)
		}
		if !more {
			break
		}
	}
	lookPlaces.Store(pcs, b.String())
	return b.String()
}

// nearLook is the end of the stack nearest a look.
type nearLook [3]uintptr

// lookPlaces spells a stack out once: [128]uintptr to its place, and a
// nearLook to whether the codec takes it.
var lookPlaces sync.Map

// stopFrom fires the stop at the nth look taken from place; with no place it
// counts the looks taken from each, in the order the places were met, and
// keeps where the looks of each were taken from.
type stopFrom struct {
	context.Context
	place string
	nth   int
	from  map[nearLook]bool
	fire  func()

	mu     sync.Mutex
	fired  bool
	looks  map[string]int
	places []string
	near   map[string]map[nearLook]bool
}

func (c *stopFrom) look() {
	var near nearLook
	goruntime.Callers(3, near[:])
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fired || c.place != "" && !c.from[near] {
		return
	}
	at := lookPlace(near)
	if at == "" {
		return
	}
	if c.looks == nil {
		c.looks, c.near = map[string]int{}, map[string]map[nearLook]bool{}
	}
	if c.looks[at]++; c.looks[at] == 1 {
		c.places, c.near[at] = append(c.places, at), map[nearLook]bool{}
	}
	c.near[at][near] = true
	if at == c.place && c.looks[at] == c.nth {
		c.fired = true
		c.fire()
	}
}

func (c *stopFrom) Err() error            { c.look(); return c.Context.Err() }
func (c *stopFrom) Done() <-chan struct{} { c.look(); return c.Context.Done() }
func (c *stopFrom) Value(key any) any     { c.look(); return c.Context.Value(key) }

// parkedRun is a run at rest. Every stop meets its own copy of it.
type parkedRun struct {
	dir string
	wf  func(t *testing.T) *ir.Workflow
	// executor goes on from the parked run.
	executor func(t *testing.T, s store.RunStore) (NodeExecutor, *nodeRuns)
}

func (p parkedRun) open(t *testing.T) (*ir.Workflow, store.RunStore, NodeExecutor, *nodeRuns) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "s")
	if err := os.CopyFS(dir, os.DirFS(p.dir)); err != nil {
		t.Fatal(err)
	}
	s, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	x, runs := p.executor(t, s)
	return p.wf(t), s, x, runs
}

// Under -race a walk takes one stop in raceStride: where a stop lands is not a
// race, and the sample keeps the engines' concurrency under the detector.
// raceFullEnv, set to any value, walks them all there too.
const (
	raceStride  = 16
	raceFullEnv = "RUNTIME_RACE_FULL"
)

// stopWriteGrace replaces, in a walk, the five seconds a stop leaves its own
// writes and the branches it cancels: a walk's stops share one disk, which takes
// that long under load.
const stopWriteGrace = time.Minute

// outlastTheDisk gives the writes that outlast a stop, and the cancelled
// branches, stopWriteGrace until t ends. t runs beside no other test: both
// budgets are the package's.
func outlastTheDisk(t *testing.T) {
	writes, branches := resumeParkWriteBudget, branchCancelGracePeriod
	resumeParkWriteBudget, branchCancelGracePeriod = stopWriteGrace, stopWriteGrace
	t.Cleanup(func() { resumeParkWriteBudget, branchCancelGracePeriod = writes, branches })
}

// stopEverywhere starts copies of p, stops each at the first or at the last
// look the engine takes from one place, and hands what is left to check.
func stopEverywhere(t *testing.T, p parkedRun, start func(e *Engine, ctx context.Context) error, opts []EngineOption, check func(t *testing.T, wf *ir.Workflow, s store.RunStore, x NodeExecutor, runs *nodeRuns, err error)) {
	t.Helper()
	opts = append(slices.Clone(opts), WithTerminationWriteTimeout(stopWriteGrace))
	wf, s, x, _ := p.open(t)
	dry := &stopFrom{Context: context.Background()}
	if err := start(New(wf, s, x, opts...), dry); err != nil {
		t.Fatalf("the run no stop meets: %v", err)
	}
	var met atomic.Int64
	walked, tried := 0, 0
	t.Run("stop", func(t *testing.T) {
		for i, place := range dry.places {
			for _, nth := range slices.Compact([]int{1, dry.looks[place]}) {
				stop := runStops[walked%len(runStops)]
				if walked++; raceEnabled && os.Getenv(raceFullEnv) == "" && walked%raceStride != 0 {
					continue
				}
				tried++
				t.Run(fmt.Sprintf("%d.%d/%s", i, nth, stop.name), func(t *testing.T) {
					t.Parallel()
					wf, s, x, runs := p.open(t)
					was := stopOnRecord(t, s)
					ctx, fire := stop.start(context.Background())
					at := &stopFrom{Context: ctx, place: place, nth: nth, from: dry.near[place], fire: fire}
					err := start(New(wf, s, x, opts...), at)
					at.mu.Lock()
					stopped := at.fired
					at.mu.Unlock()
					if !stopped {
						return
					}
					met.Add(1)
					defer func() {
						if t.Failed() {
							t.Logf("stopped (%v) at look %d from:\n%s", err, nth, place)
						}
					}()
					if got, want := stopOnRecord(t, s), (recordedStop{stop.wantStatus, stop.wantCode}); got != (recordedStop{}) && got != was && got != want {
						t.Errorf("WRONG_STOP: %v on record for a %s, want %v (%v)", got, stop.name, want, err)
					}
					check(t, wf, s, x, runs, err)
				})
			}
		}
	})
	t.Logf("%d places, %d of %d stops met", len(dry.places), met.Load(), tried)
	// Branches interleave: a place the first run met may not be met again.
	if len(dry.places) < 40 || met.Load() < int64(tried)*9/10-1 {
		t.Errorf("%d places, %d of %d stops met: the walk proves little", len(dry.places), met.Load(), tried)
	}
}

type recordedStop struct {
	status store.RunStatus
	code   store.FailureCode
}

// stopOnRecord is the stop the run records: the zero value for a run that is
// absent, held, paused or finished, and for the two records no stop decides —
// an approved call whose effect is unknown, and an unfinished handoff, parked
// the same whatever ended it.
func stopOnRecord(t *testing.T, s store.RunStore) recordedStop {
	t.Helper()
	ctx, _, err := store.ObserveRun(context.Background(), s, "run")
	if err != nil {
		return recordedStop{}
	}
	r, err := s.LoadRun(ctx, "run")
	if err != nil {
		t.Fatal(err)
	}
	switch r.Status {
	case store.RunStatusCancelled, store.RunStatusFailed, store.RunStatusFailedResumable:
		if r.ResumePauseHandoff == nil && r.FailureCode != ErrCodeAmbiguousEffect {
			return recordedStop{r.Status, r.FailureCode}
		}
	}
	return recordedStop{}
}

// answering starts an engine on its resume with answers.
func answering(answers map[string]any) func(*Engine, context.Context) error {
	return func(e *Engine, ctx context.Context) error { return e.Resume(ctx, "run", answers) }
}

func grantedOver(x NodeExecutor, granted bool) NodeExecutor {
	if granted {
		return preparedAccountingExecutor{x}
	}
	return x
}

var quotaHandoff = []EngineOption{WithResumeCodemodeQuota(store.CodemodeScratchLimits{Entries: 7})}

// stoppableSpend refuses a stopped read of the day's spend, as a database does.
type stoppableSpend struct{ store.SpendStore }

func (s stoppableSpend) LoadDailySpend(ctx context.Context, day string) (*store.DailySpend, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.SpendStore.LoadDailySpend(ctx, day)
}

// gateRun parks a run at its gate and, when answered, leaves it with
// approve=true recorded and only the gate's edges to choose.
func gateRun(t *testing.T, kind ir.InteractionMode, answered, granted bool) parkedRun {
	t.Helper()
	p := parkedRun{
		wf: func(t *testing.T) *ir.Workflow {
			wf := enginefixture.CompileBotText(t, pendingHumanBot)
			wf.Nodes["h"].(*ir.HumanNode).Interaction = kind
			return wf
		},
		executor: func(_ *testing.T, _ store.RunStore) (NodeExecutor, *nodeRuns) {
			runs := &nodeRuns{}
			return grantedOver(countedStub(runs, map[string]map[string]any{"h": {"needs_human_input": true}}, "h", "yes", "no"), granted), runs
		},
	}
	s := tmpStore(t)
	x, _ := p.executor(t, s)
	if err := New(p.wf(t), s, x).Run(context.Background(), "run", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatal(err)
	}
	if answered {
		ctx, fire := runStops[0].start(context.Background())
		err := New(p.wf(t), s, x).Resume(&stopIn{Context: ctx, frame: ".selectEdgeRS(", fire: fire}, "run", map[string]any{"approve": true})
		if r := loadObserved(t, s, "run"); err == nil || r.Checkpoint == nil || !r.Checkpoint.EdgesPending {
			t.Fatalf("stopped resume: err=%v status=%s checkpoint=%+v; want pending edges", err, r.Status, r.Checkpoint)
		}
	}
	p.dir = s.(*store.FilesystemRunStore).Root()
	return p
}

// TestAGatesAnswerOutlastsEveryStop: an operator answers a gate, corrects the
// answer of one whose edges are pending, or gives the same answer again. Where
// the resume had claimed the run, the answer is on record and the plain resume
// takes its edge without asking the gate's model again; where it had not, the
// run is as it was.
func TestAGatesAnswerOutlastsEveryStop(t *testing.T) {
	outlastTheDisk(t)
	bg := context.Background()
	for _, c := range []struct {
		name            string
		kind            ir.InteractionMode
		answered, given bool
		granted         bool
		opts            []EngineOption
	}{
		{"first answer", ir.InteractionLLMOrHuman, false, true, true, nil},
		{"correction", ir.InteractionHuman, true, false, true, nil},
		{"same answer", ir.InteractionHuman, true, true, false, nil},
		{"first answer under a handoff", ir.InteractionHuman, false, true, false, quotaHandoff},
		{"correction under a handoff", ir.InteractionLLMOrHuman, true, false, true, quotaHandoff},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			opts := c.opts
			if c.granted {
				// The claim reads the day's spend back as well.
				opts = append(slices.Clone(opts), WithDailyCap(NewDailyCapGuard(stoppableSpend{store.AsSpendStore(tmpStore(t))}, nil, DailyCapConfig{MaxCostPerDayUSD: 100})))
			}
			stopEverywhere(t, gateRun(t, c.kind, c.answered, c.granted), answering(map[string]any{"approve": c.given}), opts, func(t *testing.T, wf *ir.Workflow, s store.RunStore, x NodeExecutor, runs *nodeRuns, err error) {
				r := loadObserved(t, s, "run")
				if r.Status == store.RunStatusRunning || c.answered && r.Status.IsPaused() {
					t.Fatalf("STOP_UNRECORDED: status=%s err=%v", r.Status, err)
				}
				in, ierr := s.LoadInteraction(bg, "run", "run_h")
				if ierr != nil {
					t.Fatal(ierr)
				}
				decision, taken := in.Answers["approve"].(bool)
				taken = taken && in.AnsweredAt != nil
				// The claim takes the run off its pause, or retires the crossing
				// the first answer left, before it emits run_resumed.
				claims, claimed := 0, !r.Status.IsPaused()
				if c.answered {
					claims, claimed = 1, !r.Checkpoint.EdgesPending
				}
				claimed = claimed || countNodeEvents(t, s, "run", "", store.EventRunResumed) > claims
				if claimed && (!taken || decision != c.given) {
					t.Fatalf("ANSWER_UNRECORDED: the claimed resume left approve=%v (status=%s err=%v)", in.Answers["approve"], r.Status, err)
				}
				ran, asked := runs.of("yes")+runs.of("no"), runs.of("h")
				if r.Status == store.RunStatusFinished {
					if ran != 1 {
						t.Fatalf("finished with yes=%d no=%d (%v)", runs.of("yes"), runs.of("no"), err)
					}
					return
				}
				if !taken {
					if decision = true; !r.Status.IsPaused() {
						if err := New(wf, s, x).Resume(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
							t.Fatalf("ANSWER_UNRECORDED: the gate does not ask again: err=%v status=%s", err, loadObserved(t, s, "run").Status)
						}
					}
					err = New(wf, s, x).Resume(bg, "run", map[string]any{"approve": true})
				} else {
					err = New(wf, s, x).Resume(bg, "run", nil)
					if runs.of("h") != asked {
						t.Errorf("GATE_ASKED_AGAIN: the model of an answered gate ran %d more times", runs.of("h")-asked)
					}
				}
				right, wrong := "yes", "no"
				if !decision {
					right, wrong = wrong, right
				}
				if r := loadObserved(t, s, "run"); err != nil || r.Status != store.RunStatusFinished || runs.of(right) == 0 || runs.of(wrong) != 0 || runs.of(right) > ran+1 {
					t.Errorf("ANSWER_LOST: err=%v status=%s %s=%d %s=%d; want %s alone", err, r.Status, right, runs.of(right), wrong, runs.of(wrong), right)
				}
			})
		})
	}
}

const branchGateBot = `prompt p:
  Approve?
schema decision:
  approve: bool
router fan:
  mode: fan_out_all
human h:
  interaction: human
  output: decision
  instructions: p
  publish: verdict
agent yes:
  model: "m"
  readonly: true
agent no:
  model: "m"
  readonly: true
agent y:
  model: "m"
  readonly: true
agent collect:
  model: "m"
  await: wait_all
workflow w:
  entry: fan
  worktree: none
  sandbox: none
  fan -> h
  fan -> y
  h -> yes when "outputs.h.approve == true"
  h -> no
  yes -> collect
  no -> collect
  y -> collect
  collect -> done
`

// TestABranchGatesAnswerOutlastsEveryStop: the gate an operator answers stands
// in a fan-out's branch. Once the resume has claimed the run, a plain resume
// goes on with that answer and runs no finished node again.
func TestABranchGatesAnswerOutlastsEveryStop(t *testing.T) {
	outlastTheDisk(t)
	bg := context.Background()
	for _, c := range []struct {
		name    string
		granted bool
		opts    []EngineOption
	}{{"plain", false, nil}, {"under a grant", true, nil}, {"under a handoff", false, quotaHandoff}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			p := parkedRun{
				wf: func(t *testing.T) *ir.Workflow { return enginefixture.CompileBotText(t, branchGateBot) },
				executor: func(*testing.T, store.RunStore) (NodeExecutor, *nodeRuns) {
					runs := &nodeRuns{}
					return grantedOver(countedStub(runs, nil, "yes", "no", "y", "collect"), c.granted), runs
				},
			}
			s := tmpStore(t)
			x, _ := p.executor(t, s)
			if err := New(p.wf(t), s, x).Run(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
				t.Fatal(err)
			}
			p.dir = s.(*store.FilesystemRunStore).Root()
			stopEverywhere(t, p, answering(map[string]any{"approve": true}), c.opts, func(t *testing.T, wf *ir.Workflow, s store.RunStore, x NodeExecutor, runs *nodeRuns, err error) {
				r := loadObserved(t, s, "run")
				if r.Status == store.RunStatusRunning {
					t.Fatalf("STOP_UNRECORDED: %v", err)
				}
				// The claim takes the run off its pause before it emits run_resumed.
				if r.Status.IsPaused() || r.Status == store.RunStatusFinished {
					return
				}
				finished, before := map[string]bool{}, map[string]int{}
				for _, node := range []string{"yes", "y", "collect"} {
					finished[node], before[node] = countNodeEvents(t, s, "run", node, store.EventNodeFinished) > 0, runs.of(node)
				}
				err = New(wf, s, x).Resume(bg, "run", nil)
				if r := loadObserved(t, s, "run"); err != nil || r.Status != store.RunStatusFinished || runs.of("no") != 0 || runs.of("yes") == 0 {
					t.Fatalf("ANSWER_LOST: err=%v status=%s yes=%d no=%d", err, r.Status, runs.of("yes"), runs.of("no"))
				}
				for node, done := range finished {
					if done && runs.of(node) != before[node] {
						t.Errorf("NODE_RUN_TWICE: %s", node)
					}
				}
			})
		})
	}
}

const twoBranchGatesBot = `prompt p:
  Approve?
schema decision:
  approve: bool
router fan:
  mode: fan_out_all
human h:
  interaction: human
  output: decision
  instructions: p
agent yes:
  model: "m"
  readonly: true
agent then:
  model: "m"
  readonly: true
agent no:
  model: "m"
  readonly: true
agent y:
  model: "m"
  readonly: true
human g:
  interaction: human
  output: decision
  instructions: p
agent z:
  model: "m"
  readonly: true
agent collect:
  model: "m"
  await: wait_all
workflow w:
  entry: fan
  worktree: none
  sandbox: none
  fan -> h
  fan -> y
  h -> yes when "outputs.h.approve == true"
  h -> no
  yes -> then
  then -> collect
  no -> collect
  y -> g
  g -> z
  z -> collect
  collect -> done
`

// TestTwoBranchesGatesOutlastEveryStop: the resume that answers one branch's
// gate runs its successors while the other branch comes to its own gate and
// pauses the run. Wherever the stop lands, no answered gate asks again, and no
// finished node of either branch runs again.
func TestTwoBranchesGatesOutlastEveryStop(t *testing.T) {
	outlastTheDisk(t)
	bg := context.Background()
	pending := func(r *store.Run) string {
		if !r.Status.IsPaused() || r.Checkpoint == nil || r.Checkpoint.Parallel == nil {
			return ""
		}
		return r.Checkpoint.Parallel.PendingNodeID
	}
	approve := map[string]any{"approve": true}
	for _, granted := range []bool{false, true} {
		t.Run(fmt.Sprintf("granted=%t", granted), func(t *testing.T) {
			t.Parallel()
			stub := func() (*stubExecutor, *nodeRuns) {
				runs := &nodeRuns{}
				x := countedStub(runs, nil, "yes", "no", "y", "z", "collect")
				x.on("then", func(map[string]any) (map[string]any, error) {
					runs.add("then")
					time.Sleep(20 * time.Millisecond) // at work when g pauses the run
					return map[string]any{}, nil
				})
				return x, runs
			}
			p := parkedRun{
				wf: func(t *testing.T) *ir.Workflow { return enginefixture.CompileBotText(t, twoBranchGatesBot) },
				executor: func(*testing.T, store.RunStore) (NodeExecutor, *nodeRuns) {
					x, runs := stub()
					return grantedOver(x, granted), runs
				},
			}
			s := tmpStore(t)
			x, _ := stub()
			x.on("y", func(map[string]any) (map[string]any, error) {
				for range 2000 { // h pauses the run first
					if pending(loadObserved(t, s, "run")) != "" {
						break
					}
					time.Sleep(5 * time.Millisecond)
				}
				return map[string]any{}, nil
			})
			if err := New(p.wf(t), s, grantedOver(x, granted)).Run(bg, "run", nil); !errors.Is(err, ErrRunPaused) || pending(loadObserved(t, s, "run")) != "h" {
				t.Fatalf("not parked at h: %v", err)
			}
			p.dir = s.(*store.FilesystemRunStore).Root()
			answerH := func(e *Engine, ctx context.Context) error {
				if err := e.Resume(ctx, "run", approve); !errors.Is(err, ErrRunPaused) {
					return err
				}
				return nil
			}
			stopEverywhere(t, p, answerH, nil, func(t *testing.T, wf *ir.Workflow, s store.RunStore, x NodeExecutor, runs *nodeRuns, err error) {
				r := loadObserved(t, s, "run")
				if r.Status == store.RunStatusRunning {
					t.Fatalf("STOP_UNRECORDED: %v", err)
				}
				answered := map[string]bool{"h": pending(r) != "h" || countNodeEvents(t, s, "run", "", store.EventRunResumed) > 0}
				finished, before := map[string]bool{}, map[string]int{}
				for _, node := range []string{"yes", "then", "y", "z", "collect"} {
					finished[node], before[node] = countNodeEvents(t, s, "run", node, store.EventNodeFinished) > 0, runs.of(node)
				}
				for range 6 {
					if r = loadObserved(t, s, "run"); r.Status == store.RunStatusFinished {
						break
					}
					gate, answers := pending(r), map[string]any(nil)
					if gate != "" {
						if answered[gate] {
							t.Fatalf("ANSWER_LOST: %s asks again", gate)
						}
						answered[gate], answers = true, approve
					}
					if err = New(wf, s, x).Resume(bg, "run", answers); err != nil && !errors.Is(err, ErrRunPaused) {
						t.Fatalf("NOT_ENDED: %v", err)
					}
				}
				if r = loadObserved(t, s, "run"); r.Status != store.RunStatusFinished || runs.of("no") != 0 {
					t.Fatalf("NOT_ENDED: err=%v status=%s no=%d", err, r.Status, runs.of("no"))
				}
				for node, done := range finished {
					if done && runs.of(node) != before[node] {
						t.Errorf("NODE_RUN_TWICE: %s", node)
					}
				}
			})
		})
	}
}

// agentRun parks a run whose agent a waits for an answer. The call that
// answers it dispatches the approved tool when dispatches.
func agentRun(t *testing.T, pause *model.ErrNeedsInteraction, dispatches, granted bool) parkedRun {
	t.Helper()
	stub := func(t *testing.T, s store.RunStore, calls int) (*stubExecutor, *nodeRuns) {
		runs := &nodeRuns{}
		for range calls {
			runs.add("a")
		}
		x := countedStub(runs, nil, "b", "fallback")
		x.on("a", func(map[string]any) (map[string]any, error) {
			runs.add("a")
			if runs.of("a") == 1 {
				return nil, pause
			}
			if dispatches && loadObserved(t, s, "run").ToolApprovalClaim != nil {
				runs.add("approved call")
				spendApproval(t, s, "run")
			}
			return map[string]any{"go": true}, nil
		})
		return x, runs
	}
	p := parkedRun{
		wf: func(t *testing.T) *ir.Workflow {
			wf := enginefixture.CompileBotText(t, whenStopLaunchBot)
			wf.Nodes["a"].(*ir.AgentNode).Interaction = ir.InteractionHuman
			return wf
		},
		executor: func(t *testing.T, s store.RunStore) (NodeExecutor, *nodeRuns) {
			x, runs := stub(t, s, 1)
			return grantedOver(x, granted), runs
		},
	}
	s := tmpStore(t)
	x, _ := stub(t, s, 0)
	if err := New(p.wf(t), s, grantedOver(x, granted)).Run(context.Background(), "run", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("pause: %v", err)
	}
	p.dir = s.(*store.FilesystemRunStore).Root()
	return p
}

// TestAnAgentsAnswerOutlastsEveryStop: an operator answers an agent's question
// or its request for a tool. Wherever the stop lands, an agent that finished is
// not run again, one whose approved call may have run is refused until the
// operator accepts the replay, and every other plain resume ends the run on the
// answer's edge.
func TestAnAgentsAnswerOutlastsEveryStop(t *testing.T) {
	outlastTheDisk(t)
	bg := context.Background()
	for _, c := range []struct {
		name                string
		pause               func() *model.ErrNeedsInteraction
		answer              string
		dispatches, granted bool
		opts                []EngineOption
	}{
		{"question", questionPause, "staging", false, true, nil},
		{"question under a handoff", questionPause, "staging", false, false, quotaHandoff},
		{"approval refused", approvalPause, "no", false, false, nil},
		{"approval given", approvalPause, "yes", true, true, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			answers := map[string]any{delegate.AskUserQuestionKey: c.answer}
			stopEverywhere(t, agentRun(t, c.pause(), c.dispatches, c.granted), answering(answers), c.opts, func(t *testing.T, wf *ir.Workflow, s store.RunStore, x NodeExecutor, runs *nodeRuns, err error) {
				r := loadObserved(t, s, "run")
				if r.Status == store.RunStatusRunning {
					t.Fatalf("STOP_UNRECORDED: status=%s err=%v", r.Status, err)
				}
				if r.Status == store.RunStatusFinished {
					if runs.of("a") != 2 || runs.of("b") != 1 || runs.of("fallback") != 0 {
						t.Fatalf("finished with a=%d b=%d fallback=%d (%v)", runs.of("a"), runs.of("b"), runs.of("fallback"), err)
					}
					return
				}
				called, dispatched := runs.of("a"), runs.of("approved call") > 0
				finished := slices.ContainsFunc(runEventsOf(t, s, "run", store.EventNodeFinished), func(ev *store.Event) bool {
					// The answer closes the visit that asked; it is no output of a.
					answer, _ := ev.Data[nodeFinishedAnswered].(bool)
					return ev.NodeID == "a" && !answer
				})
				bFinished, bRan := countNodeEvents(t, s, "run", "b", store.EventNodeFinished) > 0, runs.of("b")
				given := map[string]any(nil)
				if r.Status.IsPaused() {
					given = answers
				}
				err = New(wf, s, x).Resume(bg, "run", given)
				if dispatched && runs.of("a") != called {
					t.Errorf("APPROVED_CALL_REPLAYED: err=%v a=%d; want the replay refused", err, runs.of("a"))
				}
				if dispatched && IsAmbiguousEffect(err) {
					err = New(wf, s, x, WithForceResume(true)).Resume(bg, "run", nil)
				}
				if err != nil && strings.Contains(err.Error(), "needs the answer to its original pause") {
					err = New(wf, s, x).Resume(bg, "run", answers)
				}
				if finished && runs.of("a") != called {
					t.Errorf("FINISHED_NODE_REPLAYED: a ran %d more times", runs.of("a")-called)
				}
				if bFinished && runs.of("b") != bRan {
					t.Errorf("FINISHED_NODE_REPLAYED: b ran %d more times", runs.of("b")-bRan)
				}
				if r := loadObserved(t, s, "run"); err != nil || r.Status != store.RunStatusFinished || runs.of("b") == 0 || runs.of("fallback") != 0 {
					t.Errorf("RUN_NOT_ENDED: err=%v status=%s code=%s a=%d b=%d fallback=%d", err, r.Status, r.FailureCode, runs.of("a"), runs.of("b"), runs.of("fallback"))
				}
			})
		})
	}
}

const stopLaunchTrunkBot = `schema s:
  go: bool
agent a:
  model: "m"
  output: s
compute c:
  output: s
  expr:
    go: "outputs.a.go"
agent b:
  model: "m"
agent fallback:
  model: "m"
workflow w:
  entry: a
  worktree: none
  sandbox: none
  a -> c when "outputs.a.go == true"
  a -> fallback
  c -> b when "outputs.c.go == true"
  c -> fallback
  b -> done
  fallback -> done
`

// TestAFinishedNodeOutlastsEveryStopOfItsRun: wherever a stop lands in a
// launch, a plain resume ends the run on the edges its outputs choose, and runs
// no node whose finish is on record again.
func TestAFinishedNodeOutlastsEveryStopOfItsRun(t *testing.T) {
	outlastTheDisk(t)
	bg := context.Background()
	for _, c := range []struct {
		name, bot   string
		granted     bool
		want, never []string
	}{
		{"trunk", stopLaunchTrunkBot, true, []string{"a", "b"}, []string{"fallback"}},
		{"branches", whenStopBranchBot, false, []string{"x", "xb", "y", "collect"}, []string{"xfb"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			p := parkedRun{
				dir: t.TempDir(),
				wf:  func(t *testing.T) *ir.Workflow { return enginefixture.CompileBotText(t, c.bot) },
				executor: func(*testing.T, store.RunStore) (NodeExecutor, *nodeRuns) {
					runs := &nodeRuns{}
					return grantedOver(countedStub(runs, map[string]map[string]any{"a": {"go": true}, "x": {"go": true}}, append(slices.Clone(c.never), c.want...)...), c.granted), runs
				},
			}
			launch := func(e *Engine, ctx context.Context) error { return e.Run(ctx, "run", nil) }
			stopEverywhere(t, p, launch, nil, func(t *testing.T, wf *ir.Workflow, s store.RunStore, x NodeExecutor, runs *nodeRuns, err error) {
				if _, _, lerr := store.ObserveRun(bg, s, "run"); lerr != nil {
					if err == nil || len(runs.n) != 0 {
						t.Errorf("no run on record: launch err=%v, nodes run %v (%v)", err, runs.n, lerr)
					}
					return
				}
				r := loadObserved(t, s, "run")
				if r.Status == store.RunStatusRunning {
					if countNodeEvents(t, s, "run", "", store.EventRunStarted) == 0 {
						// Stopped between the document's birth and the engine's
						// hold on it: the orphan reconcile ends that run.
						return
					}
					t.Fatalf("STOP_UNRECORDED: status=%s err=%v", r.Status, err)
				}
				finished := map[string]int{}
				for _, ev := range runEventsOf(t, s, "run", store.EventNodeFinished) {
					if _, failed := ev.Data["error"]; !failed {
						finished[ev.NodeID] = runs.of(ev.NodeID)
					}
				}
				if r.Status != store.RunStatusFinished {
					err = New(wf, s, x).Resume(bg, "run", nil)
				}
				for node, ran := range finished {
					if runs.of(node) != ran {
						t.Errorf("FINISHED_NODE_REPLAYED: %s ran %d more times", node, runs.of(node)-ran)
					}
				}
				if r := loadObserved(t, s, "run"); r.Status != store.RunStatusFinished {
					t.Errorf("RUN_NOT_ENDED: err=%v status=%s code=%s nodes run %v", err, r.Status, r.FailureCode, runs.n)
				}
				for _, node := range c.want {
					if runs.of(node) == 0 {
						t.Errorf("NODE_SKIPPED: %s never ran", node)
					}
				}
				for _, node := range c.never {
					if runs.of(node) != 0 {
						t.Errorf("WRONG_EDGE: %s ran", node)
					}
				}
			})
		})
	}
}
