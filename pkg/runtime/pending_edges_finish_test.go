package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The writes that record a finished node, and the answer an operator gave or
// corrected, land although a stop, a refused write or a sandbox that does not
// start comes in between.

// runEventsOf returns the run's events of typ.
func runEventsOf(t *testing.T, s store.RunStore, runID string, typ store.EventType) []*store.Event {
	t.Helper()
	readCtx, _, err := store.ObserveRun(context.Background(), s, runID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := s.LoadEvents(readCtx, runID)
	if err != nil {
		t.Fatal(err)
	}
	var out []*store.Event
	for _, ev := range events {
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}

// stopAtSaveStore fires the stop as the nth checkpoint write starts: the
// write, and every one after it, meets a stopped context.
type stopAtSaveStore struct {
	store.RunStore
	nth  int32
	seen atomic.Int32
	fire func()
}

func (s *stopAtSaveStore) Unwrap() store.RunStore { return s.RunStore }

func (s *stopAtSaveStore) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	if s.seen.Add(1) == s.nth {
		s.fire()
		if ctx.Done() != nil && ctx.Err() == nil {
			// A write that outlasts the stop reads a live context here.
			time.Sleep(time.Millisecond)
		}
	}
	return s.RunStore.SaveCheckpoint(ctx, id, cp)
}

// pausedAtGate is pausedAtHuman for a gate of either kind a human answers. The
// model half of an llm_or_human gate hands it over, and is asked once.
func pausedAtGate(t *testing.T, kind ir.InteractionMode, stop runStop) (*ir.Workflow, store.RunStore, *stubExecutor, *nodeRuns) {
	t.Helper()
	wf := enginefixture.CompileBotText(t, pendingHumanBot)
	wf.Nodes["h"].(*ir.HumanNode).Interaction = kind
	s := tmpStore(t)
	runs := &nodeRuns{}
	x := countedStub(runs, map[string]map[string]any{"h": {"needs_human_input": true}}, "h", "yes", "no")
	if err := New(wf, s, x).Run(context.Background(), "human", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatal(err)
	}
	ctx, fire := stop.start(context.Background())
	err := New(wf, s, x).Resume(&stopIn{Context: ctx, frame: ".selectEdgeRS(", fire: fire}, "human", map[string]any{"approve": true})
	if r := loadObserved(t, s, "human"); !stop.returned(err) || r.Checkpoint == nil || !r.Checkpoint.EdgesPending {
		t.Fatalf("stopped resume: err=%v status=%s checkpoint=%+v; want the %s's error and pending edges", err, r.Status, r.Checkpoint, stop.name)
	}
	return wf, s, x, runs
}

// TestPendingEdgesKeepTheRecordedCorrection: the operator corrects the answer
// of a gate whose edges are pending, and the resume ends before it chooses an
// edge — a second stop, wherever it lands once the run is claimed, or a sandbox
// that does not start. The run is stopped, not paused with nothing to ask, and
// the next resume, which carries no answer, takes the corrected answer's edge.
func TestPendingEdgesKeepTheRecordedCorrection(t *testing.T) {
	bg := context.Background()
	corrected := map[string]any{"approve": false}
	settle := func(t *testing.T, wf *ir.Workflow, s store.RunStore, x NodeExecutor, runs *nodeRuns) {
		t.Helper()
		if in, err := s.LoadInteraction(bg, "human", "human_h"); err != nil || in.Answers["approve"] != false {
			t.Fatalf("CORRECTION_UNRECORDED: the stop dropped the correction (%v, %v)", in, err)
		}
		if n := runs.of("yes") + runs.of("no"); n != 0 {
			t.Fatalf("%d successor(s) ran before the second stop: the test proves nothing", n)
		}
		if r := loadObserved(t, s, "human"); r.Status.IsPaused() {
			t.Fatalf("LEFT_PAUSED: the stopped correction left the run %s over the older answer's crossing (edges_pending=%t)", r.Status, r.Checkpoint.EdgesPending)
		}
		asked := runs.of("h")
		err := New(wf, s, x).Resume(bg, "human", nil)
		if r := loadObserved(t, s, "human"); err != nil || r.Status != store.RunStatusFinished || runs.of("yes") != 0 || runs.of("no") != 1 || runs.of("h") != asked {
			t.Fatalf("CORRECTION_LOST: err=%v status=%s yes=%d no=%d model=%d; want the corrected answer's edge, the model not asked again", err, r.Status, runs.of("yes"), runs.of("no"), runs.of("h"))
		}
	}
	quota := WithResumeCodemodeQuota(store.CodemodeScratchLimits{Entries: 7})
	for _, stop := range runStops {
		for _, tc := range []struct {
			name    string
			granted bool
			at      func(s store.RunStore, fire func()) store.RunStore
			opts    []EngineOption
		}{
			{name: "at the claim's checkpoint", at: func(s store.RunStore, fire func()) store.RunStore {
				return &stopAtSaveStore{RunStore: s, nth: 1, fire: fire}
			}},
			{name: "at the claim", at: func(s store.RunStore, fire func()) store.RunStore {
				return &stopAtEventStore{RunStore: s, typ: store.EventRunResumed, fire: fire}
			}},
			{name: "at the claim, under a grant", granted: true, at: func(s store.RunStore, fire func()) store.RunStore {
				return &stopAtEventStore{RunStore: s, typ: store.EventRunResumed, fire: fire}
			}},
			{name: "at the record", at: func(s store.RunStore, fire func()) store.RunStore {
				return &stopAtEventStore{RunStore: s, node: "h", typ: store.EventHumanAnswersRecorded, fire: fire}
			}},
			{name: "at the record, under a grant", granted: true, at: func(s store.RunStore, fire func()) store.RunStore {
				return &stopAtEventStore{RunStore: s, node: "h", typ: store.EventHumanAnswersRecorded, fire: fire}
			}},
			{name: "at the gate's finish, under a grant", granted: true, at: func(s store.RunStore, fire func()) store.RunStore {
				return &stopAtEventStore{RunStore: s, node: "h", typ: store.EventNodeFinished, fire: fire}
			}},
			{name: "at the record, under a quota handoff", opts: []EngineOption{quota}, at: func(s store.RunStore, fire func()) store.RunStore {
				return &stopAtEventStore{RunStore: s, node: "h", typ: store.EventHumanAnswersRecorded, fire: fire}
			}},
		} {
			for _, kind := range []ir.InteractionMode{ir.InteractionHuman, ir.InteractionLLMOrHuman} {
				t.Run(fmt.Sprintf("%s/%s/%s", tc.name, kind, stop.name), func(t *testing.T) {
					t.Parallel()
					wf, s, stub, runs := pausedAtGate(t, kind, stop)
					var x NodeExecutor = stub
					if tc.granted {
						x = preparedAccountingExecutor{stub}
					}
					ctx, fire := stop.start(bg)
					err := New(wf, tc.at(s, fire), x, tc.opts...).Resume(ctx, "human", corrected)
					if err == nil {
						t.Fatal("the corrected resume was not stopped: the test proves nothing")
					}
					t.Logf("stopped: %v", err)
					settle(t, wf, s, x, runs)
				})
			}
		}
		t.Run("a sandbox that does not start/"+stop.name, func(t *testing.T) {
			f := newWarmFixture(t)
			wf := enginefixture.CompileBotText(t, pendingHumanBot)
			wf.Sandbox = &ir.SandboxSpec{Mode: "inline", Image: "example.invalid/iterion-sandbox:test", HostState: "none"}
			runs := &nodeRuns{}
			for _, id := range []string{"yes", "no"} {
				f.x.on(id, func(map[string]any) (map[string]any, error) { runs.add(id); return map[string]any{}, nil })
			}
			if err := f.engine(wf).Run(bg, "human", nil); !errors.Is(err, ErrRunPaused) {
				t.Fatal(err)
			}
			ctx, fire := stop.start(bg)
			if err := f.engine(wf).Resume(&stopIn{Context: ctx, frame: ".selectEdgeRS(", fire: fire}, "human", map[string]any{"approve": true}); !stop.returned(err) {
				t.Fatalf("stop: %v", err)
			}
			drivers := func(d sandbox.Driver) EngineOption {
				return WithSandboxDrivers(map[string]sandbox.DriverConstructor{"docker": func() (sandbox.Driver, error) { return d, nil }})
			}
			parking := &startFailingDriver{Driver: f.d, fail: 1, err: errors.New("docker: no node fits the sandbox")}
			if err := New(wf, f.s, f.x, WithLogger(iterlog.Nop()), WithWorkDir(f.work), drivers(parking)).Resume(bg, "human", corrected); err == nil || parking.fail != 0 {
				t.Fatalf("the sandbox start did not fail (%v): the test proves nothing", err)
			}
			err := f.engine(wf).Resume(bg, "human", nil)
			if r := loadObserved(t, f.s, "human"); err != nil || r.Status != store.RunStatusFinished || runs.of("yes") != 0 || runs.of("no") != 1 {
				t.Fatalf("CORRECTION_LOST: err=%v status=%s yes=%d no=%d; want the corrected answer's edge", err, r.Status, runs.of("yes"), runs.of("no"))
			}
		})
	}
}

// TestPendingEdgesTakeAnLLMOrHumanGatesCorrection: the model half handed the
// gate over, the human answered, and a stop landed while its edges were
// chosen. The answer is the human's, so the operator's correction replaces it,
// without asking the model again; with no correction the recorded edge is
// taken.
func TestPendingEdgesTakeAnLLMOrHumanGatesCorrection(t *testing.T) {
	bg := context.Background()
	for _, stop := range runStops {
		for _, tc := range []struct {
			name    string
			answers map[string]any
			yes, no int
		}{{"corrected", map[string]any{"approve": false}, 0, 1}, {"plain", nil, 1, 0}} {
			t.Run(tc.name+"/"+stop.name, func(t *testing.T) {
				t.Parallel()
				wf := enginefixture.CompileBotText(t, pendingHumanBot)
				wf.Nodes["h"].(*ir.HumanNode).Interaction = ir.InteractionLLMOrHuman
				s := tmpStore(t)
				runs := &nodeRuns{}
				x := countedStub(runs, map[string]map[string]any{"h": {"needs_human_input": true}}, "h", "yes", "no")
				if err := New(wf, s, x).Run(bg, "auto", nil); !errors.Is(err, ErrRunPaused) {
					t.Fatal(err)
				}
				ctx, fire := stop.start(bg)
				err := New(wf, s, x).Resume(&stopIn{Context: ctx, frame: ".selectEdgeRS(", fire: fire}, "auto", map[string]any{"approve": true})
				if r := loadObserved(t, s, "auto"); !stop.returned(err) || !r.Checkpoint.EdgesPending {
					t.Fatalf("stop: err=%v checkpoint=%+v", err, r.Checkpoint)
				}
				err = New(wf, s, x).Resume(bg, "auto", tc.answers)
				if r := loadObserved(t, s, "auto"); err != nil || r.Status != store.RunStatusFinished || runs.of("h") != 1 || runs.of("yes") != tc.yes || runs.of("no") != tc.no {
					t.Fatalf("CORRECTION_DROPPED: err=%v status=%s h=%d yes=%d no=%d; want the model asked once, yes=%d no=%d", err, r.Status, runs.of("h"), runs.of("yes"), runs.of("no"), tc.yes, tc.no)
				}
			})
		}
	}
}

// TestAnAnsweredGateIsFinishedOnce: the gate's answer is recorded and
// published, and the resume ends before it reaches the edges — a stop at its
// claim, or a sandbox that does not start. The next resume chooses the edge,
// also when it brings the same answer again, as a delivery made twice does: the
// gate is not finished, nor its artifact published, a second time.
func TestAnAnsweredGateIsFinishedOnce(t *testing.T) {
	bg := context.Background()
	once := func(t *testing.T, s store.RunStore, runs *nodeRuns, err error) {
		t.Helper()
		finished, published := countNodeEvents(t, s, "human", "h", store.EventNodeFinished), countNodeEvents(t, s, "human", "h", store.EventArtifactWritten)
		if r := loadObserved(t, s, "human"); err != nil || r.Status != store.RunStatusFinished || runs.of("yes") != 1 || runs.of("no") != 0 || finished != 1 || published != 1 {
			t.Fatalf("GATE_PUBLISHED_TWICE: err=%v status=%s yes=%d no=%d node_finished=%d artifact_written=%d; want one each and the answer's edge", err, r.Status, runs.of("yes"), runs.of("no"), finished, published)
		}
	}
	for i, stop := range append(slices.Clone(runStops), runStops...) {
		granted := i >= len(runStops)
		for name, again := range map[string]map[string]any{"plain": nil, "the same answer": {"approve": "true"}} {
			t.Run(fmt.Sprintf("a stop/granted=%t/%s/%s", granted, stop.name, name), func(t *testing.T) {
				t.Parallel()
				wf := enginefixture.CompileBotText(t, pendingHumanBot)
				s := tmpStore(t)
				runs := &nodeRuns{}
				stub := countedStub(runs, nil, "yes", "no")
				var x NodeExecutor = stub
				at := &stopAtEventStore{RunStore: s, typ: store.EventRunResumed}
				if granted {
					x = preparedAccountingExecutor{stub}
					at.node, at.typ = "h", store.EventNodeFinished
				}
				if err := New(wf, s, x).Run(bg, "human", nil); !errors.Is(err, ErrRunPaused) {
					t.Fatal(err)
				}
				ctx, fire := stop.start(bg)
				at.fire = fire
				err := New(wf, at, x).Resume(ctx, "human", map[string]any{"approve": true})
				if err == nil || runs.of("yes") != 0 {
					t.Fatalf("the resume was not stopped (%v): the test proves nothing", err)
				}
				t.Logf("stopped: %v", err)
				once(t, s, runs, New(wf, s, x).Resume(bg, "human", again))
			})
		}
	}
	t.Run("a sandbox that does not start", func(t *testing.T) {
		f := newWarmFixture(t)
		wf := enginefixture.CompileBotText(t, pendingHumanBot)
		wf.Sandbox = &ir.SandboxSpec{Mode: "inline", Image: "example.invalid/iterion-sandbox:test", HostState: "none"}
		runs := &nodeRuns{}
		for _, id := range []string{"yes", "no"} {
			f.x.on(id, func(map[string]any) (map[string]any, error) { runs.add(id); return map[string]any{}, nil })
		}
		if err := f.engine(wf).Run(bg, "human", nil); !errors.Is(err, ErrRunPaused) {
			t.Fatal(err)
		}
		parking := &startFailingDriver{Driver: f.d, fail: 1, err: errors.New("docker: no node fits the sandbox")}
		if err := New(wf, f.s, f.x, WithLogger(iterlog.Nop()), WithWorkDir(f.work),
			WithSandboxDrivers(map[string]sandbox.DriverConstructor{"docker": func() (sandbox.Driver, error) { return parking, nil }}),
		).Resume(bg, "human", map[string]any{"approve": true}); err == nil || parking.fail != 0 {
			t.Fatalf("the sandbox start did not fail (%v): the test proves nothing", err)
		}
		once(t, f.s, runs, f.engine(wf).Resume(bg, "human", nil))
	})
}

const answerShapesBot = `prompt p:
  Approve?
schema decision:
  approve: bool
  n: int
  s: string
  j: json
human h:
  interaction: human
  output: decision
  instructions: p
workflow w:
  entry: h
  worktree: none
  sandbox: none
  h -> done
`

// TestTheSameAnswerIsReadAsTheSame: an answer delivered twice finishes its gate
// once, whatever a store changes of a value it keeps — a number past 2^53, text
// that is no UTF-8, the path the engine gave an upload. Another file is another
// answer.
func TestTheSameAnswerIsReadAsTheSame(t *testing.T) {
	bg := context.Background()
	file := func(name string) map[string]any { return map[string]any{"attachment": name, "filename": "t.mp3"} }
	for _, tc := range []struct {
		name   string
		answer func(second bool) map[string]any
		times  int
	}{
		{"a number past 2^53", func(bool) map[string]any { return map[string]any{"approve": true, "n": "9007199254740993"} }, 1},
		{"text that is no UTF-8", func(bool) map[string]any { return map[string]any{"approve": true, "s": "a\xff"} }, 1},
		{"an upload", func(bool) map[string]any { return map[string]any{"approve": true, "j": file("h.j")} }, 1},
		{"an upload beside the schema", func(bool) map[string]any {
			return map[string]any{"approve": true, answerUploadsKey: []any{file("h.j")}}
		}, 1},
		{"another upload", func(second bool) map[string]any {
			if second {
				return map[string]any{"approve": true, "j": file("h.k")}
			}
			return map[string]any{"approve": true, "j": file("h.j")}
		}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wf := enginefixture.CompileBotText(t, answerShapesBot)
			s, x := tmpStore(t), newStubExecutor()
			if err := New(wf, s, x).Run(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
				t.Fatal(err)
			}
			for _, name := range []string{"h.j", "h.k"} {
				writeTestAttachment(t, s, "run", name, "t.mp3", "bytes")
			}
			ctx, fire := runStops[0].start(bg)
			err := New(wf, &stopAtEventStore{RunStore: s, typ: store.EventRunResumed, fire: fire}, x).Resume(ctx, "run", tc.answer(false))
			if r := loadObserved(t, s, "run"); err == nil || !r.Checkpoint.EdgesPending {
				t.Fatalf("not stopped on its edges (%v, %s): the test proves nothing", err, r.Status)
			}
			err = New(wf, s, x).Resume(bg, "run", tc.answer(true))
			if n := countNodeEvents(t, s, "run", "h", store.EventNodeFinished); err != nil || n != tc.times {
				t.Fatalf("GATE_FINISHED_TWICE: err=%v node_finished=%d; want %d", err, n, tc.times)
			}
		})
	}
}

// verdictThenStop lands the run's finish or pause and answers the stop's
// error, as a driver whose reply is cut does.
type verdictThenStop struct {
	*store.FilesystemRunStore
	status store.RunStatus
	fire   func()
	fired  atomic.Bool
}

func (s *verdictThenStop) Unwrap() store.RunStore { return s.FilesystemRunStore }

func (s *verdictThenStop) after(ctx context.Context, status store.RunStatus, err error) error {
	if err == nil && status == s.status && !s.fired.Swap(true) {
		s.fire()
		return ctx.Err()
	}
	return err
}

func (s *verdictThenStop) UpdateRunStatus(ctx context.Context, id string, status store.RunStatus, reason string) error {
	return s.after(ctx, status, s.FilesystemRunStore.UpdateRunStatus(ctx, id, status, reason))
}

func (s *verdictThenStop) PauseRun(ctx context.Context, id string, cp *store.Checkpoint) error {
	return s.after(ctx, store.RunStatusPausedWaitingHuman, s.FilesystemRunStore.PauseRun(ctx, id, cp))
}

// TestALandedVerdictOutlastsItsStop: the finish or the pause landed, and the
// stop ate the write's answer. A drain or a deadline leaves the run what it is,
// not failed over it.
func TestALandedVerdictOutlastsItsStop(t *testing.T) {
	bg := context.Background()
	for _, landed := range []store.RunStatus{store.RunStatusFinished, store.RunStatusPausedWaitingHuman} {
		for _, stop := range runStops {
			if stop.wantStatus == store.RunStatusCancelled {
				continue // the operator's cancel takes a run that waits
			}
			t.Run(fmt.Sprintf("%s/%s", landed, stop.name), func(t *testing.T) {
				t.Parallel()
				wf := enginefixture.CompileBotText(t, answerShapesBot)
				s := &verdictThenStop{FilesystemRunStore: tmpStore(t).(*store.FilesystemRunStore), status: landed}
				var ctx context.Context
				ctx, s.fire = stop.start(bg)
				err := New(wf, s, newStubExecutor()).Run(ctx, "run", nil)
				if landed == store.RunStatusFinished {
					if !errors.Is(err, ErrRunPaused) {
						t.Fatal(err)
					}
					err = New(wf, s, newStubExecutor()).Resume(ctx, "run", map[string]any{"approve": true})
				}
				if r := loadObserved(t, s, "run"); !s.fired.Load() || r.Status != landed {
					t.Fatalf("VERDICT_OVERWRITTEN: fired=%t status=%s code=%s err=%v; want %s", s.fired.Load(), r.Status, r.FailureCode, err, landed)
				}
			})
		}
	}
}

// TestAStoppedReviewMergeIsTheStop: a stop that lands while a review gate's
// approved merge runs is recorded as that stop, not as the merge's failure.
func TestAStoppedReviewMergeIsTheStop(t *testing.T) {
	bg := context.Background()
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			t.Parallel()
			wf := enginefixture.CompileBotText(t, answerShapesBot)
			gate := wf.Nodes["h"].(*ir.HumanNode)
			gate.Interaction, gate.MaxTurns, gate.OutputSchema = ir.InteractionReview, 8, ""
			s, x := tmpStore(t), newStubExecutor()
			if err := New(wf, s, x).Run(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
				t.Fatal(err)
			}
			ctx, fire := stop.start(bg)
			err := New(wf, s, x).Resume(&stopIn{Context: ctx, frame: ".performGateMerge(", fire: fire}, "run", map[string]any{reviewActionKey: reviewActionApproveMerge})
			if r := loadObserved(t, s, "run"); !stop.returned(err) || r.Status != stop.wantStatus || r.FailureCode != stop.wantCode {
				t.Fatalf("STOP_AS_FAILURE: err=%v status=%s code=%s; want the %s's", err, r.Status, r.FailureCode, stop.name)
			}
		})
	}
}

// TestAGateUnderAQuotaHandoffKeepsTheCorrection: a gate answered by a resume
// that restates the codemode quotas is stopped, its correction is stopped once
// recorded, and the operator then cancels the parked run, which retires the
// handoff. The plain resume takes the corrected answer's edge.
func TestAGateUnderAQuotaHandoffKeepsTheCorrection(t *testing.T) {
	bg := context.Background()
	wf := enginefixture.CompileBotText(t, pendingHumanBot)
	s := tmpStore(t)
	runs := &nodeRuns{}
	x := countedStub(runs, nil, "yes", "no")
	if err := New(wf, s, x).Run(bg, "human", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatal(err)
	}
	stopped := func(typ store.EventType, approve bool, opts ...EngineOption) {
		t.Helper()
		ctx, fire := runStops[1].start(bg)
		at := &stopAtEventStore{RunStore: s, node: "h", typ: typ, fire: fire}
		err := New(wf, at, x, opts...).Resume(ctx, "human", map[string]any{"approve": approve})
		if r := loadObserved(t, s, "human"); err == nil || !at.fired.Load() || r.ResumePauseHandoff == nil {
			t.Fatalf("not parked with its handoff (%v, %s): the test proves nothing", err, r.Status)
		}
	}
	stopped(store.EventNodeFinished, true, WithResumeCodemodeQuota(store.CodemodeScratchLimits{Entries: 7}))
	stopped(store.EventHumanAnswersRecorded, false)
	if ok, err := s.UpdateRunStatusIfCoded(bg, "human", store.RunStatusCancelled, "run cancelled", store.FailureCancelled, []store.RunStatus{store.RunStatusFailedResumable}); err != nil || !ok {
		t.Fatalf("cancel: %v %v", ok, err)
	}
	if loadObserved(t, s, "human").ResumePauseHandoff != nil {
		t.Fatal("the cancel kept the handoff: the test proves nothing")
	}
	err := New(wf, s, x).Resume(bg, "human", nil)
	if r := loadObserved(t, s, "human"); err != nil || r.Status != store.RunStatusFinished || runs.of("yes") != 0 || runs.of("no") != 1 {
		t.Fatalf("CORRECTION_LOST: err=%v status=%s yes=%d no=%d; want the corrected answer's edge", err, r.Status, runs.of("yes"), runs.of("no"))
	}
}

// TestAnAnsweredAgentStillOwesItsWork: an answer to an agent's question is its
// input, not its output. A stop between the resume's claim and the
// re-invocation leaves the agent to run, never a finished node.
func TestAnAnsweredAgentStillOwesItsWork(t *testing.T) {
	bg := context.Background()
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			t.Parallel()
			s := tmpStore(t)
			wf, x, runs := askedAgent(t, finishPlainEdgeBot, "asked", s, questionPause(), nil)
			ctx, fire := stop.start(bg)
			at := &stopAtEventStore{RunStore: s, typ: store.EventRunResumed, fire: fire}
			if err := New(wf, at, x).Resume(ctx, "asked", map[string]any{delegate.AskUserQuestionKey: "staging"}); err == nil || !at.fired.Load() || runs.of("a") != 1 {
				t.Fatalf("the resume was not stopped before the re-invocation (%v, a=%d): the test proves nothing", err, runs.of("a"))
			}
			err := New(wf, s, x).Resume(bg, "asked", nil)
			if r := loadObserved(t, s, "asked"); err != nil || r.Status != store.RunStatusFinished || runs.of("a") != 2 || runs.of("b") != 1 {
				t.Fatalf("AGENT_SKIPPED: err=%v status=%s a=%d b=%d; want the question, its answer, then b", err, r.Status, runs.of("a"), runs.of("b"))
			}
		})
	}
}

const finishPlainEdgeBot = `schema s:
  go: bool
agent a:
  model: "m"
  output: s
agent b:
  model: "m"
workflow w:
  entry: a
  worktree: none
  sandbox: none
  a -> b
  b -> done
`

const plainHumanBot = `prompt p:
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
workflow w:
  entry: h
  worktree: none
  sandbox: none
  h -> yes
  yes -> done
`

// askedAgent runs finishPlainEdgeBot, or bot, until a pauses on ni, and
// returns the executor whose next call of a answers go=true.
func askedAgent(t *testing.T, bot, runID string, s store.RunStore, ni *model.ErrNeedsInteraction, onAnswer func()) (*ir.Workflow, *stubExecutor, *nodeRuns) {
	t.Helper()
	wf := enginefixture.CompileBotText(t, bot)
	wf.Nodes["a"].(*ir.AgentNode).Interaction = ir.InteractionHuman
	runs := &nodeRuns{}
	x := countedStub(runs, nil, "b", "fallback")
	x.on("a", func(map[string]any) (map[string]any, error) {
		runs.add("a")
		if runs.of("a") == 1 {
			return nil, ni
		}
		if onAnswer != nil && runs.of("a") == 2 {
			onAnswer()
		}
		return map[string]any{"go": true}, nil
	})
	if err := New(wf, s, x).Run(context.Background(), runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("pause: %v", err)
	}
	return wf, x, runs
}

func approvalPause() *model.ErrNeedsInteraction {
	return &model.ErrNeedsInteraction{NodeID: "a", Questions: map[string]any{"approval": "approve?"}, SessionID: "session-approval",
		Backend: delegate.BackendClaw, PermissionInput: json.RawMessage(`{"tool":"bash"}`)}
}

func questionPause() *model.ErrNeedsInteraction {
	return &model.ErrNeedsInteraction{NodeID: "a", Questions: map[string]any{delegate.AskUserQuestionKey: "which env?"}, Backend: delegate.BackendClaw,
		Conversation: json.RawMessage(`[{"role":"user","content":"hello"}]`), PendingToolUseID: "toolu_42"}
}

// spendApproval dispatches the approved call of runID's live claim.
func spendApproval(t *testing.T, s store.RunStore, runID string) {
	t.Helper()
	live := loadObserved(t, s, runID)
	if live.ToolApprovalClaim == nil {
		t.Fatal("missing approval claim")
	}
	if won, err := store.AsToolApprovalSpender(s).SpendToolApproval(context.Background(), runID, *live.ToolApprovalClaim); err != nil || !won {
		t.Fatalf("approval dispatch: won=%v err=%v", won, err)
	}
}

// TestAFinishedNodesSuccessorOutlastsTheStop: an edge with no expression meets
// no stop when it is chosen, so the write of the successor is what a stop at
// the node's finish reaches. Under an approval claim or a pause handoff that
// write is what retires the pause: it lands, and the resume runs the successor
// alone.
func TestAFinishedNodesSuccessorOutlastsTheStop(t *testing.T) {
	bg := context.Background()
	quota := WithResumeCodemodeQuota(store.CodemodeScratchLimits{Entries: 7})
	for _, stop := range runStops {
		for _, spent := range []bool{false, true} {
			t.Run(fmt.Sprintf("approval/spent=%t/%s", spent, stop.name), func(t *testing.T) {
				t.Parallel()
				s := tmpStore(t)
				answer, dispatch := "no", func() {}
				if spent {
					answer, dispatch = "yes", func() { spendApproval(t, s, "asked") }
				}
				wf, x, runs := askedAgent(t, finishPlainEdgeBot, "asked", s, approvalPause(), func() { dispatch() })
				ctx, fire := stop.start(bg)
				err := New(wf, s, x, WithOnNodeFinished(stopOnceAt("a", fire))).Resume(ctx, "asked", map[string]any{delegate.AskUserQuestionKey: answer})
				requireStopAt(t, s, "asked", stop, "b", err)
				err = New(wf, s, x).Resume(bg, "asked", nil)
				if r := loadObserved(t, s, "asked"); err != nil || r.Status != store.RunStatusFinished || runs.of("a") != 2 || runs.of("b") != 1 {
					t.Fatalf("FINISHED_NODE_REPLAYED: err=%v status=%s a=%d b=%d; want the request, its answer, then b", err, r.Status, runs.of("a"), runs.of("b"))
				}
			})
		}
		t.Run("handoff/delegate/"+stop.name, func(t *testing.T) {
			t.Parallel()
			s := tmpStore(t)
			wf, x, runs := askedAgent(t, finishPlainEdgeBot, "asked", s, questionPause(), nil)
			ctx, fire := stop.start(bg)
			err := New(wf, s, x, quota, WithOnNodeFinished(stopOnceAt("a", fire))).Resume(ctx, "asked", map[string]any{delegate.AskUserQuestionKey: "staging"})
			requireStopAt(t, s, "asked", stop, "b", err)
			err = New(wf, s, x).Resume(bg, "asked", nil)
			if r := loadObserved(t, s, "asked"); err != nil || r.Status != store.RunStatusFinished || runs.of("a") != 2 || runs.of("b") != 1 {
				t.Fatalf("FINISHED_NODE_REPLAYED: err=%v status=%s a=%d b=%d; want the question, its answer, then b", err, r.Status, runs.of("a"), runs.of("b"))
			}
		})
		t.Run("handoff/human/"+stop.name, func(t *testing.T) {
			t.Parallel()
			wf := enginefixture.CompileBotText(t, plainHumanBot)
			s := tmpStore(t)
			runs := &nodeRuns{}
			x := countedStub(runs, nil, "yes")
			if err := New(wf, s, x).Run(bg, "human", nil); !errors.Is(err, ErrRunPaused) {
				t.Fatal(err)
			}
			ctx, fire := stop.start(bg)
			err := New(wf, &stopAtEventStore{RunStore: s, typ: store.EventEdgeSelected, fire: fire}, x, quota).Resume(ctx, "human", map[string]any{"approve": true})
			requireStopAt(t, s, "human", stop, "yes", err)
			err = New(wf, s, x).Resume(bg, "human", nil)
			finished, published := countNodeEvents(t, s, "human", "h", store.EventNodeFinished), countNodeEvents(t, s, "human", "h", store.EventArtifactWritten)
			if r := loadObserved(t, s, "human"); err != nil || r.Status != store.RunStatusFinished || runs.of("yes") != 1 || finished != 1 || published != 1 {
				t.Fatalf("FINISHED_GATE_REPLAYED: err=%v status=%s yes=%d node_finished=%d artifact_written=%d; want one each", err, r.Status, runs.of("yes"), finished, published)
			}
		})
	}
}

// TestAPublishersCancelIsTheFinishedNodesOutcome: the cloud's cancel is on the
// document before it reaches the engine, so the write that commits a finished
// node's successor is refused. The resume hands the cancel back — the runner
// settles its delivery as one — never a resume another attempt superseded.
func TestAPublishersCancelIsTheFinishedNodesOutcome(t *testing.T) {
	bg := context.Background()
	quota := WithResumeCodemodeQuota(store.CodemodeScratchLimits{Entries: 7})
	for _, tc := range []struct {
		name   string
		pause  func() *model.ErrNeedsInteraction
		answer string
		opts   []EngineOption
	}{
		{"approval", approvalPause, "no", nil},
		{"handoff", questionPause, "staging", []EngineOption{quota}},
	} {
		for _, granted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/granted=%t", tc.name, granted), func(t *testing.T) {
				t.Parallel()
				s := tmpStore(t)
				wf, stub, runs := askedAgent(t, finishPlainEdgeBot, "asked", s, tc.pause(), nil)
				var x NodeExecutor = stub
				if granted {
					x = preparedAccountingExecutor{stub}
				}
				ctx, fire := runStops[0].start(bg)
				publish := stopOnceAt("a", func() {
					if ok, err := s.UpdateRunOutcome(bg, "asked", store.RunStatusCancelled, "cancelled by operator",
						store.RunOutcomeMeta{Code: store.FailureCancelled}, []store.RunStatus{store.RunStatusRunning}); err != nil || !ok {
						t.Errorf("publisher cancel: %v %v", ok, err)
					}
					fire()
				})
				err := New(wf, s, x, append(tc.opts, WithOnNodeFinished(publish))...).Resume(ctx, "asked", map[string]any{delegate.AskUserQuestionKey: tc.answer})
				if r := loadObserved(t, s, "asked"); !errors.Is(err, ErrRunCancelled) || errors.Is(err, ErrResumeSuperseded) || r.Status != store.RunStatusCancelled || runs.of("b") != 0 {
					t.Fatalf("CANCEL_READS_AS_SUPERSEDED: err=%v status=%s b=%d; want the cancel", err, r.Status, runs.of("b"))
				}
			})
		}
	}
}

// TestAClaimedPausesTimeIsConsumedUnderAStop: the claim of an approval closes
// its pause. A stop that lands on the write that clears the pause's time does
// not leave it for the next attempt's cause.
func TestAClaimedPausesTimeIsConsumedUnderAStop(t *testing.T) {
	bg := context.Background()
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			t.Parallel()
			s := tmpStore(t)
			wf, x, _ := askedAgent(t, finishPlainEdgeBot, "asked", s, approvalPause(), nil)
			if loadObserved(t, s, "asked").Checkpoint.PausedAt == nil {
				t.Fatal("the pause records no time: the test proves nothing")
			}
			ctx, fire := stop.start(bg)
			at := &stopAtSaveStore{RunStore: s, nth: 1, fire: fire}
			if err := New(wf, at, x).Resume(ctx, "asked", map[string]any{delegate.AskUserQuestionKey: "no"}); err == nil || at.seen.Load() == 0 {
				t.Fatalf("the resume was not stopped at a checkpoint (%v): the test proves nothing", err)
			}
			if at := loadObserved(t, s, "asked").Checkpoint.PausedAt; at != nil {
				t.Fatalf("PAUSE_TIME_KEPT: %v; want the claim to have consumed it", at)
			}
		})
	}
}

// refusedOnceStore refuses one write of a stop on a pause that carries a claim
// or a handoff: the claim's failure, the cancellation that follows it, or the
// handoff's finish.
type refusedOnceStore struct {
	store.RunStore
	store.ToolApprovalSpender
	store.ResumePauseHandoffStore
	at string
	refusedWrite
}

func (s *refusedOnceStore) Unwrap() store.RunStore { return s.RunStore }

func (s *refusedOnceStore) writeAt(at string, write func() error) error {
	if s.at != at {
		return write()
	}
	return s.run(write)
}

func (s *refusedOnceStore) FailOwnedToolApproval(ctx context.Context, id string, claim store.ToolApprovalClaim, cp *store.Checkpoint, reason string, code store.FailureCode) (recorded store.FailureCode, err error) {
	if err = s.writeAt("claim", func() (err error) {
		recorded, err = s.ToolApprovalSpender.FailOwnedToolApproval(ctx, id, claim, cp, reason, code)
		return err
	}); err != nil {
		return "", err
	}
	return recorded, nil
}

func (s *refusedOnceStore) UpdateRunStatusIfCoded(ctx context.Context, id string, status store.RunStatus, reason string, code store.FailureCode, from []store.RunStatus) (won bool, err error) {
	write := func() (err error) {
		won, err = s.RunStore.UpdateRunStatusIfCoded(ctx, id, status, reason, code, from)
		return err
	}
	if status == store.RunStatusCancelled {
		err = s.writeAt("cancel", write)
	} else {
		err = write()
	}
	return won && err == nil, err
}

func (s *refusedOnceStore) FinishResumePauseHandoff(ctx context.Context, id, handoff string, cp *store.Checkpoint) (won bool, err error) {
	err = s.writeAt("handoff", func() (err error) {
		won, err = s.ResumePauseHandoffStore.FinishResumePauseHandoff(ctx, id, handoff, cp)
		return err
	})
	return won && err == nil, err
}

// TestPendingEdgesSurviveOneRefusedPauseWrite is
// TestPendingEdgesSurviveOneRefusedStopWrite for the pauses whose stop other
// writers record: an approval claim's failure and the cancellation that
// follows it, and a quota handoff's finish. One refusal costs neither the
// stop's record nor the finished node, whether the refused write landed or not.
func TestPendingEdgesSurviveOneRefusedPauseWrite(t *testing.T) {
	bg := context.Background()
	for _, tc := range []struct {
		at     string
		pause  func() *model.ErrNeedsInteraction
		answer string
		opts   []EngineOption
	}{
		{at: "claim", pause: approvalPause, answer: "no"},
		{at: "cancel", pause: approvalPause, answer: "no"},
		{at: "handoff", pause: questionPause, answer: "staging", opts: []EngineOption{WithResumeCodemodeQuota(store.CodemodeScratchLimits{Entries: 7})}},
	} {
		for i, stop := range append(slices.Clone(runStops), runStops...) {
			landed := i >= len(runStops)
			if tc.at == "cancel" && stop.wantStatus != store.RunStatusCancelled {
				continue
			}
			t.Run(fmt.Sprintf("%s/%s/landed=%t", tc.at, stop.name, landed), func(t *testing.T) {
				t.Parallel()
				base := tmpStore(t)
				s := &refusedOnceStore{RunStore: base, ToolApprovalSpender: store.AsToolApprovalSpender(base), ResumePauseHandoffStore: store.AsResumePauseHandoffStore(base), at: tc.at, refusedWrite: refusedWrite{landed: landed}}
				wf, x, runs := askedAgent(t, whenStopLaunchBot, "asked", base, tc.pause(), nil)
				ctx, fire := stop.start(bg)
				err := New(wf, s, x, append(tc.opts, WithOnNodeFinished(stopOnceAt("a", func() { s.armed.Store(true); fire() })))...).Resume(ctx, "asked", map[string]any{delegate.AskUserQuestionKey: tc.answer})
				if s.refused.Load() == 0 {
					t.Fatal("no write was refused: the test proves nothing")
				}
				requireStopAt(t, base, "asked", stop, "a", err)
				err = New(wf, base, x).Resume(bg, "asked", nil)
				if r := loadObserved(t, base, "asked"); err != nil || r.Status != store.RunStatusFinished || runs.of("a") != 2 || runs.of("b") != 1 || runs.of("fallback") != 0 {
					t.Fatalf("FINISHED_NODE_REPLAYED: err=%v status=%s a=%d b=%d fallback=%d; want the pause, its answer, then b", err, r.Status, runs.of("a"), runs.of("b"), runs.of("fallback"))
				}
			})
		}
	}
}

// refusedParkStore refuses the resumable park of a budget preflight, which
// then records a terminal failure.
type refusedParkStore struct{ store.RunStore }

func (s refusedParkStore) Unwrap() store.RunStore { return s.RunStore }

func (s refusedParkStore) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	if _, parking := store.ModelCheckpointOwner(ctx); parking {
		return errors.New("injected store refusal")
	}
	return s.RunStore.SaveCheckpoint(ctx, id, cp)
}

// TestAFailureOverPendingEdgesNamesNoFailedNode: a run that fails while its
// checkpoint holds a finished node's pending edges says so on run_failed,
// whoever writes it: a spent approval's stop, a budget preflight, a refused
// spend.
func TestAFailureOverPendingEdgesNamesNoFailedNode(t *testing.T) {
	bg := context.Background()
	marked := func(t *testing.T, s store.RunStore, code store.FailureCode) {
		t.Helper()
		found := false
		for _, ev := range runEventsOf(t, s, "run", store.EventRunFailed) {
			if ev.Data["code"] != string(code) {
				continue
			}
			found = true
			if ev.NodeID != "a" || ev.Data["edges_pending"] != true {
				t.Fatalf("FINISHED_NODE_NAMED_FAILED: run_failed node=%q data=%v; want a with edges_pending", ev.NodeID, ev.Data)
			}
		}
		if !found {
			t.Fatalf("no run_failed carries %s: the test proves nothing", code)
		}
	}
	t.Run("a spent approval", func(t *testing.T) {
		s := tmpStore(t)
		wf, x, _ := askedAgent(t, whenStopLaunchBot, "run", s, approvalPause(), func() { spendApproval(t, s, "run") })
		ctx, fire := runStops[0].start(bg)
		if err := New(wf, s, x, WithOnNodeFinished(stopOnceAt("a", fire))).Resume(ctx, "run", map[string]any{delegate.AskUserQuestionKey: "yes"}); !IsAmbiguousEffect(err) {
			t.Fatalf("stopped resume: %v, want AMBIGUOUS_EFFECT", err)
		}
		marked(t, s, store.FailureAmbiguousEffect)
	})
	for _, stop := range runStops {
		if stop.wantStatus == store.RunStatusCancelled {
			continue // run_cancelled, which names no failure
		}
		t.Run("an approval nobody dispatched/"+stop.name, func(t *testing.T) {
			t.Parallel()
			s := tmpStore(t)
			wf, x, _ := askedAgent(t, whenStopLaunchBot, "run", s, approvalPause(), nil)
			ctx, fire := stop.start(bg)
			if err := New(wf, s, x, WithOnNodeFinished(stopOnceAt("a", fire))).Resume(ctx, "run", map[string]any{delegate.AskUserQuestionKey: "no"}); !stop.returned(err) {
				t.Fatalf("stopped resume: %v", err)
			}
			marked(t, s, stop.wantCode)
		})
	}
	stoppedAtEdges := func(t *testing.T, wf *ir.Workflow, s store.RunStore) *stubExecutor {
		t.Helper()
		x := countedStub(&nodeRuns{}, map[string]map[string]any{"a": {"go": true, "_tokens": 500}}, "a", "b", "fallback")
		ctx, fire := runStops[0].start(bg)
		if err := New(wf, s, x, WithOnNodeFinished(stopOnceAt("a", fire))).Run(ctx, "run", nil); !runStops[0].returned(err) {
			t.Fatalf("stop: %v", err)
		}
		return x
	}
	for _, terminal := range []bool{false, true} {
		t.Run(fmt.Sprintf("a budget preflight/terminal=%t", terminal), func(t *testing.T) {
			t.Parallel()
			wf := enginefixture.CompileBotText(t, whenStopLaunchBot)
			wf.Budget = &ir.Budget{MaxTokens: 100}
			s := tmpStore(t)
			x := stoppedAtEdges(t, wf, s)
			on := s
			want := store.RunStatusFailedResumable
			if terminal {
				on, want = refusedParkStore{s}, store.RunStatusFailed
			}
			if err := New(wf, on, x).Resume(bg, "run", nil); !errors.Is(err, ErrBudgetExceeded) {
				t.Fatalf("resume over a spent budget: %v", err)
			}
			if r := loadObserved(t, s, "run"); r.Status != want {
				t.Fatalf("status = %s, want %s: the test proves nothing", r.Status, want)
			}
			marked(t, s, store.FailureBudgetExceeded)
		})
	}
	t.Run("a refused spend", func(t *testing.T) {
		wf := enginefixture.CompileBotText(t, whenStopLaunchBot)
		s := tmpStore(t)
		x := stoppedAtEdges(t, wf, s)
		cp := *loadObserved(t, s, "run").Checkpoint
		cp.BudgetCostUSD = -1
		if err := s.SaveCheckpoint(bg, "run", &cp); err != nil {
			t.Fatal(err)
		}
		if err := New(wf, s, x).Resume(bg, "run", nil); err == nil {
			t.Fatal("a refused spend was resumed: the test proves nothing")
		}
		marked(t, s, store.FailureSpendRefused)
	})
}

// TestABranchNodesFinishOutlastsTheStop: a stop lands as a branch's node
// returns. Its output is in the branch's cursor and the resume does not run it
// again, so nothing else would ever say it finished.
func TestABranchNodesFinishOutlastsTheStop(t *testing.T) {
	bg := context.Background()
	for _, stop := range runStops {
		t.Run(stop.name, func(t *testing.T) {
			t.Parallel()
			wf := enginefixture.CompileBotText(t, whenStopBranchBot)
			s := tmpStore(t)
			runs := &nodeRuns{}
			x := countedStub(runs, map[string]map[string]any{"x": {"go": true}}, "x", "xb", "xfb", "y", "collect")
			ctx, fire := stop.start(bg)
			stopping := &stopAfterNode{stubExecutor: x, node: "x", fire: fire}
			if err := New(wf, s, stopping).Run(ctx, "branch", nil); !stop.returned(err) {
				t.Fatalf("stop: %v", err)
			}
			err := New(wf, s, x).Resume(bg, "branch", nil)
			finished := countNodeEvents(t, s, "branch", "x", store.EventNodeFinished)
			if r := loadObserved(t, s, "branch"); err != nil || r.Status != store.RunStatusFinished || runs.of("x") != 1 || finished != 1 {
				t.Fatalf("FINISH_LOST: err=%v status=%s x=%d node_finished=%d; want x run once and said so once", err, r.Status, runs.of("x"), finished)
			}
		})
	}
}

// stopAfterNode fires the stop once node's work is done, before the engine
// sees its output.
type stopAfterNode struct {
	*stubExecutor
	node string
	fire func()
}

func (x *stopAfterNode) Execute(ctx context.Context, n ir.Node, in map[string]any) (map[string]any, error) {
	out, err := x.stubExecutor.Execute(ctx, n, in)
	if n.NodeID() == x.node {
		x.fire()
		awaitStopped(ctx)
	}
	return out, err
}

// TestOutlastStop: the context carries no deadline while the run lives, so a
// slow store is not cut short, and ends within the write budget of the stop.
func TestOutlastStop(t *testing.T) {
	prev := resumeParkWriteBudget
	resumeParkWriteBudget = 50 * time.Millisecond
	t.Cleanup(func() { resumeParkWriteBudget = prev })
	parent, stop := context.WithCancel(context.Background())
	defer stop()
	ctx, done := outlastStop(parent)
	defer done()
	if _, bounded := ctx.Deadline(); bounded {
		t.Fatal("a deadline bounds the write of a run nobody stopped")
	}
	time.Sleep(2 * resumeParkWriteBudget)
	if err := ctx.Err(); err != nil {
		t.Fatalf("ended with no stop: %v", err)
	}
	stop()
	if err := ctx.Err(); err != nil {
		t.Fatalf("ended with the stop: %v", err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Minute):
		t.Fatal("a stopped run waits on a wedged store for ever")
	}
}
