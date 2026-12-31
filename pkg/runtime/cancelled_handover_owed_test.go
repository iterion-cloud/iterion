package runtime

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// endedAsItResumes is one execution of run that end, a cancel, a drain, a
// failure or a crash, ends as it resumes, before any node.
func endedAsItResumes(t *testing.T, wf *ir.Workflow, fs *store.FilesystemRunStore, exec NodeExecutor, end string, force bool, answers map[string]any) {
	t.Helper()
	ctx, signal := context.WithCancelCause(context.Background())
	defer signal(nil)
	s := &afterEvent{fs, func(e store.Event) {
		if e.Type != store.EventRunResumed {
			return
		}
		switch end {
		case "cancel":
			revoke(t, fs, signal)
		case "drain":
			signal(ErrRunInterrupted)
		case "crash":
			panic("crash")
		}
	}}
	opts := []EngineOption{WithForceResume(force)}
	if end == "failure" {
		opts = append(opts, WithSandboxOverride("no-such-mode"))
	}
	func() {
		defer func() { _ = recover() }()
		_ = New(wf, s, exec, opts...).Resume(ctx, "run", answers)
	}()
	if end == "crash" {
		// The orphan's recovery parks it.
		if ok, err := fs.UpdateRunStatusIf(context.Background(), "run", store.RunStatusFailedResumable, "orphaned", []store.RunStatus{store.RunStatusRunning}); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
}

// TestAConsentOutlivesTheExecutions: the cancel cuts b, or its runner is killed
// there. The resume the operator forced ends before b began, and so, whatever
// ended it, does a plain one, by a cancel: the next one asks for b.
func TestAConsentOutlivesTheExecutions(t *testing.T) {
	bg := context.Background()
	wf := enginefixture.CompileBotText(t, handoverThreeBot)
	for _, c := range []struct {
		end    string
		killed bool
		parked bool // the last cancel meets no execution
	}{
		{"drain", false, false}, {"drain", false, true}, {"failure", false, false}, {"crash", false, false},
		{"drain", true, false}, {"drain", true, true}, {"failure", true, false}, {"crash", true, false},
	} {
		name := map[bool]string{false: "cut, ", true: "killed, "}[c.killed] + c.end + map[bool]string{true: ", cancelled while parked"}[c.parked]
		t.Run(name, func(t *testing.T) {
			fs, runs := tmpStore(t).(*store.FilesystemRunStore), &nodeRuns{}
			x := countedStub(runs, nil, "a", "c")
			ctx, signal := context.WithCancelCause(bg)
			defer signal(nil)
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
			dies := func(run func()) { defer func() { _ = recover() }(); run() }
			dies(func() { _ = New(wf, fs, exec).Run(ctx, "run", nil) })
			endedAsItResumes(t, wf, fs, exec, c.end, true, nil)
			if refusal := CheckOperatorReplay(loadObserved(t, fs, "run")); refusal != nil {
				t.Fatalf("CONSENT_FORGOTTEN: a %s asks: %v", c.end, refusal)
			}
			if c.parked {
				publisherCancel(t, fs)
			} else {
				endedAsItResumes(t, wf, fs, exec, "cancel", false, nil)
			}
			err := New(wf, fs, exec).Resume(bg, "run", nil)
			if named := strings.Contains(OperatorMessage(err), `in node "b"`); !IsAmbiguousEffect(err) || runs.of("b") != 1 || named == c.killed {
				t.Fatalf("CONSENT_WITHDRAWN_UNHEARD: %v; b ran %d", err, runs.of("b"))
			}
			if err = New(wf, fs, exec, WithForceResume(true)).Resume(bg, "run", nil); err != nil || runs.of("c") != 1 {
				t.Fatalf("NOT_RESUMED: %v; c ran %d", err, runs.of("c"))
			}
		})
	}
}

// TestADebtIsOnRecordBeforeTheFirstNode: a is to start over, answered without a
// session to go on with, or cut before the run's first checkpoint. The resume
// that takes it up ends before a began, and so does a plain one, by a cancel:
// the next one asks for a.
func TestADebtIsOnRecordBeforeTheFirstNode(t *testing.T) {
	bg := context.Background()
	answer := map[string]any{delegate.AskUserQuestionKey: "staging"}
	for _, c := range []struct {
		name, end string
		answers   map[string]any // none: a runner killed in a
	}{
		{"answered, then a drain", "drain", answer},
		{"answered, then a failure", "failure", answer},
		{"answered, then a crash", "crash", answer},
		{"answered, then a cancel", "cancel", answer},
		{"killed before the first checkpoint, then a failure", "failure", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			wf := enginefixture.CompileBotText(t, whenStopLaunchBot)
			wf.Nodes["a"].(*ir.AgentNode).Interaction = ir.InteractionHuman
			fs, runs := tmpStore(t).(*store.FilesystemRunStore), &nodeRuns{}
			x := countedStub(runs, nil, "b")
			x.on("a", func(map[string]any) (map[string]any, error) {
				if runs.add("a"); runs.of("a") > 1 {
					return map[string]any{"go": true}, nil
				}
				if c.answers == nil {
					publisherCancel(t, fs)
					panic("killed")
				}
				return nil, questionPause()
			})
			exec := preparedAccountingExecutor{x}
			func() { defer func() { _ = recover() }(); _ = New(wf, fs, exec).Run(bg, "run", nil) }()
			endedAsItResumes(t, wf, fs, exec, c.end, c.answers == nil, c.answers)
			if c.end != "cancel" {
				endedAsItResumes(t, wf, fs, exec, "cancel", false, nil)
			}
			if err := New(wf, fs, exec).Resume(bg, "run", nil); !IsAmbiguousEffect(err) || runs.of("a") != 1 {
				t.Fatalf("CONSENT_WITHDRAWN_UNHEARD: %v; a ran %d", err, runs.of("a"))
			}
			if err := New(wf, fs, exec, WithForceResume(true)).Resume(bg, "run", nil); err != nil || runs.of("a") != 2 || runs.of("b") != 1 {
				t.Fatalf("NOT_RESUMED: %v; a ran %d, b %d", err, runs.of("a"), runs.of("b"))
			}
		})
	}
}

// cancelledAround lets the publisher's cancel land around the pause of an
// execution: as it lands, in the teardown that follows, or just before the
// record is asked to take that execution's last checkpoint.
type cancelledAround struct {
	*store.FilesystemRunStore
	t    *testing.T
	when string
}

func (s *cancelledAround) at(when string) {
	if s.when == when {
		publisherCancel(s.t, s.FilesystemRunStore)
	}
}

func (s *cancelledAround) PauseRun(ctx context.Context, id string, cp *store.Checkpoint) error {
	defer s.at("as the pause lands")
	return s.FilesystemRunStore.PauseRun(ctx, id, cp)
}

func (s *cancelledAround) AppendEvent(ctx context.Context, id string, e store.Event) (*store.Event, error) {
	if e.Type == store.EventRunPaused {
		defer s.at("in the teardown")
	}
	return s.FilesystemRunStore.AppendEvent(ctx, id, e)
}

func (s *cancelledAround) HandOverCancelledCheckpoint(ctx context.Context, owner store.RunExecutionAuthority, cp *store.Checkpoint, owed map[string]string) (bool, error) {
	s.at("at the last act")
	return s.FilesystemRunStore.HandOverCancelledCheckpoint(ctx, owner, cp, owed)
}

// TestAPauseOutlivesTheExecutionThatRecordedIt: a run that owes a replay nobody
// can name pauses on a's question. Cancelled as the pause lands, while the
// execution that recorded it tears down, at its last act or once it is over, a
// goes on in its session, and the refusal does not say that a runner is stopping.
func TestAPauseOutlivesTheExecutionThatRecordedIt(t *testing.T) {
	bg := context.Background()
	bot := strings.NewReplacer("  entry: a\n", "  entry: first\n", "agent a:\n", "tool first:\n  command: \"true\"\nagent a:\n", "  a -> b when", "  first -> a\n  a -> b when").Replace(whenStopLaunchBot)
	for _, when := range []string{"as the pause lands", "in the teardown", "at the last act", "at rest"} {
		t.Run(when, func(t *testing.T) {
			wf := enginefixture.CompileBotText(t, bot)
			wf.Nodes["a"].(*ir.AgentNode).Interaction = ir.InteractionHuman
			fs, runs := tmpStore(t).(*store.FilesystemRunStore), &nodeRuns{}
			x := countedStub(runs, nil, "b")
			var sessions []any
			x.on("a", func(in map[string]any) (map[string]any, error) {
				if sessions = append(sessions, in[delegate.SessionIDKey]); len(sessions) > 1 {
					return map[string]any{"go": true}, nil
				}
				q := questionPause()
				q.Backend, q.SessionID, q.Conversation, q.PendingToolUseID = delegate.BackendClaudeCode, "sess-1", nil, ""
				return nil, q
			})
			x.on("first", func(map[string]any) (map[string]any, error) {
				if runs.add("first"); runs.of("first") == 1 {
					publisherCancel(t, fs)
					panic("killed")
				}
				return map[string]any{}, nil
			})
			exec := preparedAccountingExecutor{x}
			func() { defer func() { _ = recover() }(); _ = New(wf, fs, exec).Run(bg, "run", nil) }()
			s := &cancelledAround{fs, t, when}
			if err := New(wf, s, exec, WithForceResume(true)).Resume(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
				t.Fatalf("fixture: %v", err)
			}
			if loadObserved(t, fs, "run").Status == store.RunStatusPausedWaitingHuman {
				publisherCancel(t, fs)
			}
			said := OperatorMessage(New(wf, fs, exec).Resume(bg, "run", nil))
			if !strings.Contains(said, "if its runner is still stopping") {
				t.Errorf("NOBODY_IS_STOPPING: %q", said)
			}
			err := New(wf, fs, exec, WithForceResume(true)).Resume(bg, "run", nil)
			if last := sessions[len(sessions)-1]; err != nil || len(sessions) != 2 || last != "sess-1" {
				t.Fatalf("SESSION_LOST: %v; a was called in sessions %v", err, sessions)
			}
		})
	}
}

const pausedSiblingBot = `prompt ask:
  Approve?
schema decision:
  approve: bool
schema s:
  bad: bool
router fan:
  mode: fan_out_all
tool x:
  command: "true"
  output: s
fail refused:
  message: "refused"
agent y:
  model: "m"
  readonly: true
agent z:
  model: "m"
  readonly: true
agent g:
  model: "m"
  readonly: true
human h:
  interaction: human
  output: decision
  instructions: ask
agent collect:
  model: "m"
  readonly: true
  await: best_effort
workflow w:
  entry: fan
  worktree: none
  sandbox: none
  fan -> x
  fan -> g
  fan -> z
  x -> refused when "outputs.x.bad == true"
  x -> y
  y -> collect
  g -> h
  z -> collect
  h -> collect
  collect -> done
`

// pausedAt runs when the run's pause is on record.
type pausedAt struct {
	*store.FilesystemRunStore
	then func()
}

func (s *pausedAt) PauseRun(ctx context.Context, id string, cp *store.Checkpoint) error {
	err := s.FilesystemRunStore.PauseRun(ctx, id, cp)
	if then := s.then; err == nil && then != nil {
		s.then = nil
		then()
	}
	return err
}

// TestAPauseKeepsWhatItsSiblingsFinished: x finished, then y after it is at work,
// or its branch ended at a fail node, when a sibling's gate pauses the run. The
// answer or a cancel takes the run before that branch has unwound: x does not
// run again. Neither asks: a pause is no cancel.
func TestAPauseKeepsWhatItsSiblingsFinished(t *testing.T) {
	bg := context.Background()
	answers := map[string]any{"approve": true}
	for _, c := range []struct {
		name                    string
		granted, cancel, refuse bool
		other                   bool // another sibling writes its own cursor first
	}{
		{"answered", true, false, false, false},
		{"answered after another sibling unwound", true, false, false, true},
		{"answered, without a grant", false, false, false, false},
		{"cancelled", true, true, false, false},
		{"cancelled, without a grant", false, true, false, false},
		{"answered past a refusal", true, false, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			wf := enginefixture.CompileBotText(t, pausedSiblingBot)
			fs, runs := tmpStore(t).(*store.FilesystemRunStore), &nodeRuns{}
			reached, zReached := make(chan struct{}), make(chan struct{})
			unwinds, paused := make(chan struct{}), make(chan struct{})
			x := countedStub(runs, nil, "collect")
			x.on("x", func(map[string]any) (map[string]any, error) {
				runs.add("x")
				return map[string]any{"bad": c.refuse}, nil
			})
			x.on("y", func(map[string]any) (map[string]any, error) {
				if runs.add("y"); runs.of("y") == 1 {
					close(reached)
					<-unwinds
					return nil, context.Canceled
				}
				return map[string]any{}, nil
			})
			x.on("z", func(map[string]any) (map[string]any, error) {
				if runs.add("z"); runs.of("z") > 1 {
					return map[string]any{}, nil
				}
				if close(zReached); c.other {
					<-paused
					return nil, context.Canceled
				}
				return map[string]any{}, nil
			})
			x.on("g", func(map[string]any) (map[string]any, error) { <-reached; <-zReached; return map[string]any{}, nil })
			var exec NodeExecutor = x
			if c.granted {
				exec = preparedAccountingExecutor{x}
			}
			ctx, signal := context.WithCancelCause(bg)
			defer signal(nil)
			var err error
			taken := func() {
				if c.cancel {
					revoke(t, fs, signal)
				} else {
					err = New(wf, fs, exec).Resume(bg, "run", answers)
				}
				close(unwinds)
			}
			first := &afterBranch{pausedAt: &pausedAt{fs, taken}}
			if c.refuse {
				first.over = map[string]func(){"x": func() { close(reached) }}
			}
			if c.other {
				first.then = func() { close(paused) }
				first.over = map[string]func(){"z": taken}
			}
			_ = New(wf, first, exec).Run(ctx, "run", nil)
			if c.cancel {
				if err = New(wf, fs, exec).Resume(bg, "run", nil); errors.Is(err, ErrRunPaused) {
					err = New(wf, fs, exec).Resume(bg, "run", answers)
				}
			}
			if err != nil || runs.of("x") != 1 || runs.of("collect") != 1 {
				t.Fatalf("FINISHED_NODE_REPLAYED: %v; x ran %d, collect %d", err, runs.of("x"), runs.of("collect"))
			}
		})
	}
}

// afterBranch calls over's function once the branch that starts at its node ended.
type afterBranch struct {
	*pausedAt
	over map[string]func()
}

func (s *afterBranch) AppendEvent(ctx context.Context, id string, e store.Event) (*store.Event, error) {
	out, err := s.pausedAt.AppendEvent(ctx, id, e)
	if over := s.over[e.NodeID]; over != nil && e.Type == store.EventBranchFinished {
		over()
	}
	return out, err
}

// TestABranchsAnswerOnRecordIsKept: the operator answered a branch's gate and
// the answer is on record when the cancel lands. Nobody is asked again.
func TestABranchsAnswerOnRecordIsKept(t *testing.T) {
	bg := context.Background()
	wf := enginefixture.CompileBotText(t, pausedSiblingBot)
	fs, runs := tmpStore(t).(*store.FilesystemRunStore), &nodeRuns{}
	exec := preparedAccountingExecutor{countedStub(runs, nil, "x", "y", "z", "g", "collect")}
	if err := New(wf, fs, exec).Run(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatal(err)
	}
	ctx, signal := context.WithCancelCause(bg)
	defer signal(nil)
	s := &afterEvent{fs, func(e store.Event) {
		if e.Type == store.EventHumanAnswersRecorded {
			revoke(t, fs, signal)
		}
	}}
	err := New(wf, s, exec).Resume(ctx, "run", map[string]any{"approve": true})
	if rerr := New(wf, fs, exec).Resume(bg, "run", nil); rerr != nil || runs.of("collect") != 1 {
		t.Fatalf("ANSWER_LOST: %v (%v)", rerr, err)
	}
}

// TestNoNodeNobodyCutIsNamed: the cancel cuts x while the other branch has not
// begun. The forced resume runs x to its end and is cancelled before that other
// branch begins: nothing is owed any more.
func TestNoNodeNobodyCutIsNamed(t *testing.T) {
	bg := context.Background()
	wf := enginefixture.CompileBotText(t, handoverBranchBot)
	wf.Budget = &ir.Budget{MaxParallelBranches: 2}
	fs, runs := tmpStore(t).(*store.FilesystemRunStore), &nodeRuns{}
	x := countedStub(runs, nil, "y", "z", "collect")
	x.on("x", func(map[string]any) (map[string]any, error) {
		if runs.add("x"); runs.of("x") == 1 {
			return nil, context.Canceled
		}
		return map[string]any{}, nil
	})
	exec := preparedAccountingExecutor{x}
	// until runs one execution, z's branch held until the cancel at ends it.
	until := func(at func(store.Event) bool, start func(store.RunStore, context.Context) error) string {
		ctx, signal := context.WithCancelCause(bg)
		defer signal(nil)
		over := make(chan struct{})
		_ = start(&afterEvent{fs, func(e store.Event) {
			if e.Type == store.EventBranchStarted && e.NodeID == "z" {
				<-over
			}
			if at(e) {
				revoke(t, fs, signal)
				close(over)
			}
		}}, ctx)
		return OperatorMessage(CheckOperatorReplay(loadObserved(t, fs, "run")))
	}
	said := until(func(e store.Event) bool { return e.Type == store.EventNodeStarted && e.NodeID == "x" }, func(s store.RunStore, ctx context.Context) error {
		return New(wf, s, exec).Run(ctx, "run", nil)
	})
	if !strings.Contains(said, `in node "x"`) {
		t.Errorf("ASKED_FOR_A_NODE_NOBODY_CUT: %q, want x alone", said)
	}
	said = until(func(e store.Event) bool { return e.Type == store.EventNodeFinished && e.NodeID == "x" }, func(s store.RunStore, ctx context.Context) error {
		return New(wf, s, exec, WithForceResume(true)).Resume(ctx, "run", nil)
	})
	if said != "" || runs.of("x") != 2 || runs.of("z") != 0 {
		t.Errorf("ASKED_FOR_A_NODE_NOBODY_CUT: %q; x ran %d, z %d", said, runs.of("x"), runs.of("z"))
	}
}

// TestABranchsRouterIsNotCut: a condition router in a branch goes through the
// executor, and dispatches nothing: a cancel landing there asks for nothing.
func TestABranchsRouterIsNotCut(t *testing.T) {
	bg := context.Background()
	bot := strings.Replace(handoverBranchBot, "tool y:\n  command: \"true\"\n", "router y:\n  mode: condition\n", 1)
	wf := enginefixture.CompileBotText(t, bot)
	fs, runs := tmpStore(t).(*store.FilesystemRunStore), &nodeRuns{}
	x := countedStub(runs, nil, "x", "z", "collect")
	x.on("y", func(map[string]any) (map[string]any, error) {
		if runs.add("y"); runs.of("y") == 1 {
			publisherCancel(t, fs)
			return nil, context.Canceled
		}
		return map[string]any{}, nil
	})
	exec := preparedAccountingExecutor{x}
	err := New(wf, fs, exec).Run(bg, "run", nil)
	if refusal := CheckOperatorReplay(loadObserved(t, fs, "run")); refusal != nil && strings.Contains(OperatorMessage(refusal), `"y"`) || runs.of("y") != 1 {
		t.Fatalf("ASKED_FOR_A_NODE_NOBODY_CUT: %v; y ran %d (%v)", refusal, runs.of("y"), err)
	}
}
