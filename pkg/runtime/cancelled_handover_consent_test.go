package runtime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// afterEvent calls after once each event is on record.
type afterEvent struct {
	*store.FilesystemRunStore
	after func(e store.Event)
}

func (s *afterEvent) AppendEvent(ctx context.Context, id string, e store.Event) (*store.Event, error) {
	out, err := s.FilesystemRunStore.AppendEvent(ctx, id, e)
	s.after(e)
	return out, err
}

// revoke is the publisher's cancel with its signal right behind it.
func revoke(t *testing.T, s store.RunStore, signal context.CancelCauseFunc) {
	t.Helper()
	publisherCancel(t, s)
	signal(ErrRunCancelled)
}

const handoverBranchBot = `router fan:
  mode: fan_out_all
tool x:
  command: "true"
tool y:
  command: "true"
agent z:
  model: "m"
  readonly: true
agent collect:
  model: "m"
  readonly: true
  await: wait_all
workflow w:
  entry: fan
  worktree: none
  sandbox: none
  fan -> x
  fan -> z
  x -> y
  y -> collect
  z -> collect
  collect -> done
`

// TestABranchIsHandedOverWhereItStands: x finished, then the cancel meets y,
// after it in the branch. However y ends, the refusal names y and the replay
// runs y alone; a y whose end came past the branch's grace has nothing to ask.
func TestABranchIsHandedOverWhereItStands(t *testing.T) {
	prev := branchCancelGracePeriod
	t.Cleanup(func() { branchCancelGracePeriod = prev })
	bg := context.Background()
	for _, c := range []struct {
		name string
		end  error // y's
		late bool  // y ends once its branch was given up
	}{
		{"undecided", nestedUndecidedErr{}, false},
		{"by itself", errors.New("exit status 1"), false},
		{"past its grace", nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if branchCancelGracePeriod = time.Minute; c.late {
				branchCancelGracePeriod = 50 * time.Millisecond
			}
			wf := enginefixture.CompileBotText(t, handoverBranchBot)
			fs, runs := tmpStore(t).(*store.FilesystemRunStore), &nodeRuns{}
			ctx, signal := context.WithCancelCause(bg)
			defer signal(nil)
			zOver, givenUp, ended, over := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			yEnds, giveUp := sync.OnceFunc(func() { close(ended) }), sync.OnceFunc(func() { close(givenUp) })
			s := &afterEvent{fs, func(e store.Event) {
				switch {
				case e.Type == store.EventBranchFinished && e.NodeID == "z":
					close(zOver)
				case e.Type == store.EventBranchFinished:
					yEnds()
				case e.Type == store.EventBranchAbandoned:
					giveUp()
					<-ended
				}
			}}
			x := countedStub(runs, nil, "x", "z", "collect")
			first := true
			x.on("z", func(map[string]any) (map[string]any, error) { runs.add("z"); return map[string]any{}, nil })
			x.on("y", func(map[string]any) (map[string]any, error) {
				if runs.add("y"); !first {
					return map[string]any{}, nil
				}
				first = false
				<-zOver
				revoke(t, fs, signal)
				if c.late {
					<-givenUp
				}
				return map[string]any{}, c.end
			})
			exec := preparedAccountingExecutor{x}
			finished := func(_ context.Context, _, node string, _ map[string]any) {
				if node == "y" {
					yEnds()
					<-over // the branch goes no further before the engine is done
				}
			}
			err := New(wf, s, exec, WithOnNodeFinished(finished)).Run(ctx, "run", nil)
			close(over)
			r, y := loadObserved(t, fs, "run"), 2
			resume := func(opts ...EngineOption) error { return New(wf, fs, exec, opts...).Resume(bg, "run", nil) }
			refusal := CheckOperatorReplay(r)
			if c.late {
				if y = 1; refusal != nil {
					t.Errorf("CONSENT_ASKED_FOR_NOTHING: %v (%v)", refusal, err)
				}
			} else if !strings.Contains(OperatorMessage(refusal), `in node "y"`) {
				t.Errorf("CUT_NODE_UNNAMED: %v (%v); want y", refusal, err)
			}
			if rerr := resume(WithForceResume(refusal != nil)); rerr != nil || runs.of("x") != 1 || runs.of("y") != y {
				t.Errorf("FINISHED_NODE_REPLAYED: %v x=%d y=%d, want 1 and %d (%v)", rerr, runs.of("x"), runs.of("y"), y, err)
			}
		})
	}
}

const handoverGuardBot = `schema s:
  bad: bool
router fan:
  mode: fan_out_all
tool first:
  command: "true"
  output: s
tool x:
  command: "true"
  output: s
agent z:
  model: "m"
  readonly: true
fail refused:
  message: "refused"
agent collect:
  model: "m"
  readonly: true
  await: wait_all
workflow w:
  entry: fan
  worktree: none
  sandbox: none
  fan -> first
  fan -> z
  first -> x when "outputs.first.bad == outputs.first.bad"
  first -> collect
  x -> refused when "outputs.x.bad == true"
  x -> collect
  z -> collect
  collect -> done
`

// TestARefusedBranchEndsTheRunAsItWouldHave: x routes its branch to a fail node
// after the cancel landed on it, or on first before it. Whatever else is
// cancelled in between, the plain resume runs no finished node again and ends on
// that refusal, as the run would have. The next one runs the guard x again, and x
// alone, which may decide otherwise.
func TestARefusedBranchEndsTheRunAsItWouldHave(t *testing.T) {
	bg := context.Background()
	for _, at := range []string{"first", "x"} {
		t.Run(at, func(t *testing.T) {
			wf := enginefixture.CompileBotText(t, handoverGuardBot)
			fs, runs := tmpStore(t).(*store.FilesystemRunStore), &nodeRuns{}
			x, zOver := countedStub(runs, nil, "z", "collect"), make(chan struct{})
			var once sync.Once
			s := &afterEvent{fs, func(e store.Event) {
				if e.Type == store.EventBranchFinished && e.NodeID == "z" {
					once.Do(func() { close(zOver) })
				}
			}}
			ctx, signal := context.WithCancelCause(bg)
			defer func() { signal(nil) }()
			refuses := true
			for _, node := range []string{"first", "x"} {
				x.on(node, func(map[string]any) (map[string]any, error) {
					if runs.add(node); node == at && runs.of(node) == 1 {
						<-zOver
						publisherCancel(t, fs)
						if at == "first" {
							signal(ErrRunCancelled) // before its edge is chosen; else x's leads on
						}
					}
					return map[string]any{"bad": refuses}, nil
				})
			}
			exec := preparedAccountingExecutor{x}
			settled := func(err error) {
				t.Helper()
				if r := loadObserved(t, fs, "run"); r.Status != store.RunStatusCancelled || r.CancelledActiveExecution {
					t.Fatalf("NOT_SETTLED: %v status=%s mark=%v", err, r.Status, r.CancelledActiveExecution)
				}
			}
			settled(New(wf, s, exec).Run(ctx, "run", nil))
			ctx, signal = context.WithCancelCause(bg)
			again := &afterEvent{fs, func(e store.Event) {
				if e.Type == store.EventBranchStarted {
					revoke(t, fs, signal)
				}
			}}
			settled(New(wf, again, exec).Resume(ctx, "run", nil))
			err := New(wf, fs, exec).Resume(bg, "run", nil)
			if err == nil || !strings.Contains(err.Error(), "refused") || runs.of("first") != 1 || runs.of("x") != 1 || loadObserved(t, fs, "run").Status != store.RunStatusFailedResumable {
				t.Fatalf("FINISHED_NODE_REPLAYED: %v first=%d x=%d; want the refusal, each having run once", err, runs.of("first"), runs.of("x"))
			}
			refuses = false
			if err = New(wf, fs, exec).Resume(bg, "run", nil); err != nil || runs.of("x") != 2 || runs.of("first") != 1 {
				t.Fatalf("REFUSED_FOR_EVER: %v x=%d first=%d; want x again, alone", err, runs.of("x"), runs.of("first"))
			}
		})
	}
}

const handoverThreeBot = `tool a:
  command: "true"
tool b:
  command: "true"
tool c:
  command: "true"
workflow w:
  entry: a
  worktree: none
  sandbox: none
  a -> b
  b -> c
  c -> done
`

// TestAWithdrawnConsentIsAskedAgain: b was cut, or its runner killed, and the
// resume the operator forced is cancelled in its turn. Until b has begun again
// the consent is unused, and the next resume asks for it. One given over a
// killed runner never says which nodes it was for: it asks until the run ends.
//
// again: b comes back to itself, its replay over, when the cancel lands.
func TestAWithdrawnConsentIsAskedAgain(t *testing.T) {
	bg := context.Background()
	for _, c := range []struct {
		place  string // of the second cancel
		killed bool
		asks   bool
		again  bool
	}{
		{"queued", false, true, false}, {"queued", true, true, false},
		{"claimed", false, true, false}, {"claimed", true, true, false},
		{string(store.EventNodeStarted) + " tool", false, true, false},
		{string(store.EventNodeFinished) + " tool", false, false, false},
		{string(store.EventNodeFinished) + " tool", true, true, false},
		{string(store.EventEdgeSelected), false, false, true},
	} {
		t.Run(fmt.Sprintf("%s/killed=%t", c.place, c.killed), func(t *testing.T) {
			bot := handoverThreeBot
			if c.again {
				bot = strings.Replace(bot, "  b -> c\n", "  b -> b as again(1)\n  b -> c\n", 1)
			}
			wf := enginefixture.CompileBotText(t, bot)
			fs, runs, x := tmpStore(t).(*store.FilesystemRunStore), &nodeRuns{}, newStubExecutor()
			ctx, signal := context.WithCancelCause(bg)
			defer signal(nil)
			for _, node := range []string{"a", "c"} {
				x.on(node, func(map[string]any) (map[string]any, error) { runs.add(node); return map[string]any{}, nil })
			}
			x.on("b", func(map[string]any) (map[string]any, error) {
				if runs.add("b"); runs.of("b") > 1 {
					return map[string]any{}, nil
				}
				revoke(t, fs, signal)
				if c.killed {
					panic("killed")
				}
				return nil, context.Canceled
			})
			exec := preparedAccountingExecutor{x}
			func() {
				defer func() { _ = recover() }()
				_ = New(wf, fs, exec).Run(ctx, "run", nil)
			}()
			var err error
			if r := loadObserved(t, fs, "run"); c.place == "queued" {
				if _, ok, ferr := fs.FlipAcknowledgedRevisionToQueued(bg, "run", r.Status, time.Now(), r.CASVersion); ferr != nil || !ok {
					t.Fatal(ok, ferr)
				}
				publisherCancel(t, fs)
			} else {
				ctx, signal := context.WithCancelCause(bg)
				defer signal(nil)
				s := &cancelSteps{FilesystemRunStore: fs, wf: wf, at: c.place, fire: func() { revoke(t, fs, signal) }}
				err = New(wf, s, exec, WithForceResume(true)).Resume(ctx, "run", nil)
			}
			ran := runs.of("b")
			rerr := New(wf, fs, exec).Resume(bg, "run", nil)
			if IsAmbiguousEffect(rerr) != c.asks || c.asks && runs.of("b") != ran {
				t.Fatalf("CONSENT_WITHDRAWN_UNHEARD: asked=%v, want %v: %v; b ran %d then %d (cancelled as %v)", IsAmbiguousEffect(rerr), c.asks, rerr, ran, runs.of("b"), err)
			}
			if c.asks {
				rerr = New(wf, fs, exec, WithForceResume(true)).Resume(bg, "run", nil)
			}
			if rerr != nil || loadObserved(t, fs, "run").Status != store.RunStatusFinished {
				t.Fatalf("NOT_RESUMED: %v", rerr)
			}
		})
	}
}

// TestHalfAConsentIsAskedAgain: the cancel cuts x and z. The forced resume runs
// one of them to its end and is cancelled before the other begins, or drained,
// and the plain resume behind it cancelled as it claims: the next one asks for
// that other, and not for the one that ran.
func TestHalfAConsentIsAskedAgain(t *testing.T) {
	bg := context.Background()
	for _, drained := range []bool{false, true} {
		t.Run(fmt.Sprintf("drained=%t", drained), func(t *testing.T) {
			fs, runs := tmpStore(t).(*store.FilesystemRunStore), &nodeRuns{}
			ctx, signal := context.WithCancelCause(bg)
			defer signal(nil)
			x := countedStub(runs, nil, "y", "collect")
			var both sync.WaitGroup
			both.Add(2)
			cut := sync.OnceFunc(func() { revoke(t, fs, signal) })
			for _, node := range []string{"x", "z"} {
				x.on(node, func(map[string]any) (map[string]any, error) {
					if runs.add(node); runs.of(node) == 1 {
						both.Done()
						both.Wait()
						cut()
						return nil, context.Canceled
					}
					return map[string]any{}, nil
				})
			}
			exec := preparedAccountingExecutor{x}
			wf := enginefixture.CompileBotText(t, handoverBranchBot)
			_ = New(wf, fs, exec).Run(ctx, "run", nil)
			if refusal := OperatorMessage(CheckOperatorReplay(loadObserved(t, fs, "run"))); !strings.Contains(refusal, `nodes "x", "z"`) {
				t.Fatalf("CUT_NODE_UNNAMED: %s", refusal)
			}
			wf.Budget = &ir.Budget{MaxParallelBranches: 1}
			ctx, signal = context.WithCancelCause(bg)
			defer signal(nil)
			first := ""
			var once sync.Once
			finished := func(_ context.Context, _, node string, _ map[string]any) {
				once.Do(func() {
					if first = node; drained {
						signal(ErrRunInterrupted)
					} else {
						revoke(t, fs, signal)
					}
				})
			}
			_ = New(wf, fs, exec, WithForceResume(true), WithOnNodeFinished(finished)).Resume(ctx, "run", nil)
			if drained {
				ctx, signal := context.WithCancelCause(bg)
				defer signal(nil)
				s := &afterEvent{fs, func(e store.Event) {
					if e.Type == store.EventRunResumed {
						revoke(t, fs, signal)
					}
				}}
				_ = New(wf, s, exec).Resume(ctx, "run", nil)
			}
			other := map[string]string{"x": "z", "z": "x"}[first]
			refusal := CheckOperatorReplay(loadObserved(t, fs, "run"))
			// The branch that ran may stand at its next node by now.
			if said := OperatorMessage(refusal); runs.of(other) != 1 || !strings.Contains(said, fmt.Sprintf("%q", other)) || strings.Contains(said, fmt.Sprintf("%q", first)) {
				t.Fatalf("CONSENT_WITHDRAWN_UNHEARD: %v; %s ran %d times and %s finished", refusal, other, runs.of(other), first)
			}
			err := New(wf, fs, exec, WithForceResume(true)).Resume(bg, "run", nil)
			if err != nil || runs.of(first) != 2 || runs.of(other) != 2 {
				t.Fatalf("FINISHED_NODE_REPLAYED: %v %s=%d %s=%d", err, first, runs.of(first), other, runs.of(other))
			}
		})
	}
}

// TestAResumedChildAtDoneIsHandedOver: a child in its parent's workspace
// publishes its finish in the teardown. Resumed, it has walked to done when the
// cancel lands, and nothing of it runs again.
func TestAResumedChildAtDoneIsHandedOver(t *testing.T) {
	bg := context.Background()
	wf := enginefixture.CompileBotText(t, handoverThreeBot)
	fs, runs := tmpStore(t).(*store.FilesystemRunStore), &nodeRuns{}
	if _, err := fs.CreateRun(bg, "parent", "wf", nil); err != nil {
		t.Fatal(err)
	}
	x := countedStub(runs, nil, "a", "b")
	x.on("c", func(map[string]any) (map[string]any, error) {
		if runs.add("c"); runs.of("c") == 1 {
			return nil, errors.New("exit status 1")
		}
		return map[string]any{}, nil
	})
	exec, opts := preparedAccountingExecutor{x}, []EngineOption{WithParentRunID("parent"), WithWorkDir(t.TempDir())}
	if err := New(wf, fs, exec, opts...).Run(bg, "run", nil); err == nil {
		t.Fatal("c did not fail")
	}
	s := &afterEvent{fs, func(e store.Event) {
		if e.Type == store.EventNodeFinished && e.NodeID == "done" {
			publisherCancel(t, fs)
		}
	}}
	err := New(wf, s, exec, opts...).Resume(bg, "run", nil)
	if r := loadObserved(t, fs, "run"); r.Status != store.RunStatusCancelled || r.CancelledActiveExecution || checkpointNode(r) != "done" {
		t.Errorf("NOT_HANDED_OVER: %v status=%s mark=%v checkpoint=%q, want done", err, r.Status, r.CancelledActiveExecution, checkpointNode(r))
	}
	if err := New(wf, fs, exec, opts...).Resume(bg, "run", nil); err != nil || runs.of("c") != 2 {
		t.Fatalf("FINISHED_NODE_REPLAYED: %v c=%d", err, runs.of("c"))
	}
}

// TestAnAnsweredAgentKeepsItsSession: the operator answered, and the cancel
// lands before the agent is called again or in that call. The agent goes on in
// the session it asked from.
func TestAnAnsweredAgentKeepsItsSession(t *testing.T) {
	bg := context.Background()
	for _, during := range []bool{false, true} {
		t.Run(fmt.Sprintf("during the call=%t", during), func(t *testing.T) {
			wf := enginefixture.CompileBotText(t, whenStopLaunchBot)
			wf.Nodes["a"].(*ir.AgentNode).Interaction = ir.InteractionHuman
			fs, x := tmpStore(t).(*store.FilesystemRunStore), newStubExecutor()
			ctx, signal := context.WithCancelCause(bg)
			defer signal(nil)
			var sessions []any
			cut := false
			x.on("a", func(in map[string]any) (map[string]any, error) {
				if sessions = append(sessions, in[delegate.SessionIDKey]); len(sessions) == 1 {
					q := questionPause()
					q.Backend, q.SessionID, q.Conversation, q.PendingToolUseID = delegate.BackendClaudeCode, "sess-1", nil, ""
					return nil, q
				}
				if during && !cut {
					cut = true
					revoke(t, fs, signal)
					return nil, context.Canceled
				}
				return map[string]any{"go": true}, nil
			})
			exec := preparedAccountingExecutor{x}
			if err := New(wf, fs, exec).Run(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
				t.Fatal(err)
			}
			s := &afterEvent{fs, func(e store.Event) {
				if e.Type == store.EventRunResumed && !during {
					publisherCancel(t, fs)
				}
			}}
			err := New(wf, s, exec).Resume(ctx, "run", map[string]any{delegate.AskUserQuestionKey: "staging"})
			if r := loadObserved(t, fs, "run"); r.CancelledActiveExecution != during {
				t.Fatalf("WRONG_CONSENT: %v mark=%v", err, r.CancelledActiveExecution)
			}
			err = New(wf, fs, exec, WithForceResume(during)).Resume(bg, "run", nil)
			if last := sessions[len(sessions)-1]; err != nil || len(sessions) < 2 || last != "sess-1" {
				t.Fatalf("SESSION_LOST: %v; a was called in sessions %v", err, sessions)
			}
		})
	}
}

// TestABranchStandsPastItsRecord: a hand-over takes a branch from where it
// stands, except where the record knows more: a finished branch, a gate's
// answer, and the spend of a call that failed since.
func TestABranchStandsPastItsRecord(t *testing.T) {
	p := newParallelExecutionState(&store.ParallelCheckpoint{Branches: map[string]*store.BranchCheckpoint{
		"behind":   {CurrentNodeID: "record", CostUSD: 2},
		"finished": {CurrentNodeID: "record", Completed: true},
		"answered": {CurrentNodeID: "record", ResumeAnswered: true},
		"unmoved":  {CurrentNodeID: "record"},
	}})
	for _, id := range []string{"behind", "finished", "answered"} {
		p.standAt(id, "stand", &store.BranchCheckpoint{CurrentNodeID: "stand", CostUSD: 1})
	}
	p.standAt("unmoved", "stand", nil)
	got := p.standing().Branches
	for id, want := range map[string]string{"behind": "stand", "finished": "record", "answered": "record", "unmoved": "record"} {
		if got[id].CurrentNodeID != want {
			t.Errorf("%s at %q, want the %s", id, got[id].CurrentNodeID, want)
		}
	}
	if got["behind"].CostUSD != 2 {
		t.Errorf("SPEND_LOST: %v, want 2", got["behind"].CostUSD)
	}
	// The join and a terminal node are none the branch runs.
	e := &Engine{workflow: &ir.Workflow{Nodes: map[string]ir.Node{"join": &ir.AgentNode{}, "refused": &ir.FailNode{}}}}
	granted := &runState{ctx: context.WithValue(context.Background(), correctionExecutionKey{}, &correctionExecution{})}
	for _, node := range []string{"join", "refused"} {
		e.standBranchAt(granted, &branchResult{branchID: "over"}, node, "join", false, p)
		if stand := p.stands["over"]; stand.at != node || stand.cursor != nil {
			t.Errorf("HANDED_OVER_AT_A_NODE_IT_DOES_NOT_RUN: %+v", stand)
		}
	}
	// Without a grant nothing is handed over, and no cursor is copied.
	e.standBranchAt(&runState{}, &branchResult{branchID: "unowned"}, "x", "", true, p)
	if stand := p.stands["unowned"]; stand.at != "x" || stand.cursor != nil {
		t.Errorf("CURSOR_COPIED_FOR_NOBODY: %+v", stand)
	}
}

// TestAConsentIsOwedUntilItsNodeIsLeft: a node may be passed without beginning
// (the source changed, best_effort gave its branch up). Once its branch or the
// trunk stands elsewhere no resume runs it again, and nothing is owed. Nodes
// nobody named stay owed.
func TestAConsentIsOwedUntilItsNodeIsLeft(t *testing.T) {
	const x, y = "branch_fan_x", "branch_fan_y"
	e := &Engine{workflow: &ir.Workflow{Nodes: map[string]ir.Node{}}}
	both := map[string]string{x: "x", y: "y"}
	unknown := map[string]string{store.ReplayOwedUnknown: ""}
	for _, c := range []struct {
		name       string
		owed, left map[string]string
		move       func(trunk, branch *runState)
	}{
		{"stands where it was cut", both, both, func(trunk, branch *runState) {
			trunk.standAt("fan")
			e.standBranchAt(branch, &branchResult{branchID: x}, "x", "", false, nil)
		}},
		{"its branch is past it", both, map[string]string{y: "y"}, func(_, branch *runState) {
			e.standBranchAt(branch, &branchResult{branchID: x}, "after", "", false, nil)
		}},
		{"the trunk is past the fan-out", both, nil, func(trunk, _ *runState) { trunk.standAt("collect") }},
		{"nobody knows", unknown, unknown, func(trunk, branch *runState) {
			branch.beginNode()
			trunk.standAt("collect")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			exec := &correctionExecution{}
			ctx := context.WithValue(context.Background(), correctionExecutionKey{}, exec)
			exec.handover.owe(&store.Run{Checkpoint: &store.Checkpoint{NodeID: "fan", ReplayOwed: c.owed}})
			c.move(&runState{ctx: ctx}, &runState{ctx: ctx, correctionScope: x})
			if got := exec.handover.owing(); !maps.Equal(got, c.left) {
				t.Errorf("WRONG_DEBT: %v, want %v", got, c.left)
			}
		})
	}
}

// TestWhatAResumeOwes reads a run's record as a resume does. Writers older than
// Checkpoint.ReplayOwed left the mark, the grant and the cursors alone.
func TestWhatAResumeOwes(t *testing.T) {
	unknown := map[string]string{store.ReplayOwedUnknown: ""}
	trunk := map[string]string{store.ReplayOwedTrunk: "b"}
	marked := func(grant string, cp *store.Checkpoint) *store.Run {
		return &store.Run{CancelledActiveExecution: true, ExecutionGrantEpoch: grant, Checkpoint: cp}
	}
	asked := func(cp store.Checkpoint) *store.Run {
		cp.NodeID = "b"
		return &store.Run{Checkpoint: &cp}
	}
	for _, c := range []struct {
		name string
		r    *store.Run
		owed map[string]string
	}{
		{"nothing", &store.Run{Checkpoint: &store.Checkpoint{NodeID: "b"}}, nil},
		{"no checkpoint", &store.Run{}, nil},
		{"a record, marked over a live grant", marked("g", &store.Checkpoint{NodeID: "fan", ReplayOwed: trunk}), trunk},
		{"no record, nothing handed over", marked("g", &store.Checkpoint{NodeID: "b"}), unknown},
		{"no record, handed over", marked("", &store.Checkpoint{NodeID: "b"}), trunk},
		{"no record, no node left to run", marked("", &store.Checkpoint{NodeID: "b", EdgesPending: true}), unknown},
		{"no checkpoint, marked", marked("", nil), unknown},
		{"an answered agent", asked(store.Checkpoint{InteractionID: "i", BackendName: "claw"}), trunk},
		{"an answered agent of a killed runner", asked(store.Checkpoint{InteractionID: "i", BackendName: "claw", ReplayOwed: unknown}), unknown},
		{"an answered agent with a session", asked(store.Checkpoint{InteractionID: "i", BackendName: "codex", BackendSessionID: "s"}), nil},
		{"an answered gate", asked(store.Checkpoint{InteractionID: "i"}), nil},
		{"an agent nobody asked", asked(store.Checkpoint{BackendName: "claw"}), nil},
	} {
		var h handover
		if h.owe(c.r); !maps.Equal(h.owing(), c.owed) {
			t.Errorf("WRONG_DEBT: %s: %v, want %v", c.name, h.owing(), c.owed)
		}
	}
}
