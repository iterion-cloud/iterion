package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A gate the run comes back to may find an earlier visit's interaction under
// the ID it would ask with. The checkpoint names the interaction the current
// visit asked, and no other answer decides its edges.

const foreachGateBot = `prompt p:
  Approve?
schema plan:
  items: string[]
schema decision:
  approve: bool
agent plan:
  model: "m"
  output: plan
human h:
  interaction: human
  output: decision
  instructions: p
agent act:
  model: "m"
workflow w:
  entry: plan
  worktree: none
  sandbox: none
  plan -> h
  h -> act with { ok: "{{outputs.h.approve}}" }
  act -> h as foreach it(item in "{{outputs.plan.items}}")
  act -> done
`

// The cycle back to h crosses redo then rounds: h is in neither's body.
const twoLoopsGateBot = `prompt p:
  Approve?
schema decision:
  approve: bool
schema s:
  again: bool
agent plan:
  model: "m"
agent work:
  model: "m"
human h:
  interaction: human
  output: decision
  instructions: p
agent act:
  model: "m"
  output: s
workflow w:
  entry: plan
  worktree: none
  sandbox: none
  plan -> work as redo(5)
  plan -> done
  work -> h
  h -> act with { ok: "{{outputs.h.approve}}" }
  act -> plan when "outputs.act.again == true" as rounds(5)
  act -> done
`

// gateVisits is a run paused at the second visit's door: the first visit's
// answer let act run once, and the run stopped as it came back to the gate.
type gateVisits struct {
	wf   *ir.Workflow
	s    store.RunStore
	x    *stubExecutor
	acts []any // the answers act ran on
}

func stoppedBeforeASecondVisit(t *testing.T, bot, before string, kind ir.InteractionMode, how string) *gateVisits {
	t.Helper()
	bg := context.Background()
	v := &gateVisits{wf: enginefixture.CompileBotText(t, bot), s: tmpStore(t), x: newStubExecutor()}
	v.wf.Nodes["h"].(*ir.HumanNode).Interaction = kind
	spend := false
	out := func(m map[string]any) map[string]any {
		if spend {
			m["_tokens"] = 500
		}
		return m
	}
	v.x.on("h", func(map[string]any) (map[string]any, error) { return map[string]any{"needs_human_input": true}, nil })
	v.x.on("plan", func(map[string]any) (map[string]any, error) { return map[string]any{"items": []any{"a", "b"}}, nil })
	v.x.on("work", func(map[string]any) (map[string]any, error) { return out(map[string]any{}), nil })
	v.x.on("act", func(in map[string]any) (map[string]any, error) {
		v.acts = append(v.acts, in["ok"])
		m := map[string]any{"again": len(v.acts) < 2}
		if before == "act" {
			m = out(m)
		}
		return m, nil
	})
	if err := New(v.wf, v.s, v.x).Run(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatal(err)
	}
	s, ctx, opts := v.s, bg, []EngineOption(nil)
	switch how {
	case "operator pause":
		sig := make(chan struct{})
		opts = append(opts, WithPauseSignal(sig), WithOnNodeFinished(func(_ context.Context, _, node string, _ map[string]any) {
			if node == before {
				close(sig)
			}
		}))
	case "budget":
		spend, v.wf.Budget = true, &ir.Budget{MaxTokens: 100}
	default:
		stop := runStops[slices.IndexFunc(runStops, func(r runStop) bool { return r.name == how })]
		at := &stopAtEventStore{RunStore: v.s, node: "h", typ: store.EventNodeStarted}
		ctx, at.fire = stop.start(bg)
		s = at
	}
	err := New(v.wf, s, v.x, opts...).Resume(ctx, "run", map[string]any{"approve": true})
	if r := loadObserved(t, v.s, "run"); err == nil || r.Status == store.RunStatusPausedWaitingHuman || r.Checkpoint.NodeID != "h" || len(v.acts) != 1 {
		t.Fatalf("the run did not stop on the gate's second visit (err=%v status=%s node=%s acts=%v): the test proves nothing", err, r.Status, r.Checkpoint.NodeID, v.acts)
	}
	spend, v.wf.Budget = false, nil
	return v
}

// TestAGateComeBackToAsksAgain: the first visit's answer never crosses the
// second one, whatever stopped the run in between; the second visit's own
// answer does, a stop later.
func TestAGateComeBackToAsksAgain(t *testing.T) {
	bg := context.Background()
	for _, bot := range []struct{ name, text, before string }{{"foreach", foreachGateBot, "act"}, {"two loops", twoLoopsGateBot, "work"}} {
		for _, kind := range []ir.InteractionMode{ir.InteractionHuman, ir.InteractionLLMOrHuman} {
			for _, how := range []string{"operator pause", "budget", "cancel", "interrupt", "deadline"} {
				t.Run(fmt.Sprintf("%s/%s/%s", bot.name, kind, how), func(t *testing.T) {
					t.Parallel()
					v := stoppedBeforeASecondVisit(t, bot.text, bot.before, kind, how)
					err := New(v.wf, v.s, v.x).Resume(bg, "run", nil)
					if !errors.Is(err, ErrRunPaused) || len(v.acts) != 1 {
						t.Fatalf("OLD_ANSWER: the second visit was not asked: err=%v acts=%v", err, v.acts)
					}
					ctx, fire := runStops[0].start(bg)
					if err := New(v.wf, &stopAtEventStore{RunStore: v.s, typ: store.EventRunResumed, fire: fire}, v.x).Resume(ctx, "run", map[string]any{"approve": false}); err == nil || len(v.acts) != 1 {
						t.Fatalf("the second answer's resume was not stopped (%v): the test proves nothing", err)
					}
					err = New(v.wf, v.s, v.x).Resume(bg, "run", nil)
					if r := loadObserved(t, v.s, "run"); err != nil || r.Status != store.RunStatusFinished || !slices.Equal(v.acts, []any{true, false}) {
						t.Fatalf("SECOND_ANSWER_LOST: err=%v status=%s acts=%v; want one act per visit, on its own answer", err, r.Status, v.acts)
					}
				})
			}
		}
	}
}

// cancelAtAnswer cancels the paused run as its answer is recorded, before the
// resume that brings it claims the run.
type cancelAtAnswer struct{ store.RunStore }

func (s *cancelAtAnswer) Unwrap() store.RunStore { return s.RunStore }

func (s *cancelAtAnswer) AppendEvent(ctx context.Context, id string, e store.Event) (*store.Event, error) {
	if e.Type == store.EventHumanAnswersRecorded {
		if ok, err := s.UpdateRunStatusIfCoded(ctx, id, store.RunStatusCancelled, "run cancelled", store.FailureCancelled, []store.RunStatus{store.RunStatusPausedWaitingHuman}); err != nil || !ok {
			return nil, fmt.Errorf("cancel: %v %w", ok, err)
		}
	}
	return s.RunStore.AppendEvent(ctx, id, e)
}

// TestAVisitsAnswerIsItsOwn: the answer the checkpoint's visit asked for
// replays although its resume never claimed the run; a checkpoint that names no
// interaction — one an engine older than the field wrote — asks again.
func TestAVisitsAnswerIsItsOwn(t *testing.T) {
	bg := context.Background()
	for _, named := range []bool{true, false} {
		t.Run(fmt.Sprintf("named=%t", named), func(t *testing.T) {
			wf := enginefixture.CompileBotText(t, pendingHumanBot)
			s := tmpStore(t)
			runs := &nodeRuns{}
			x := countedStub(runs, nil, "yes", "no")
			if err := New(wf, s, x).Run(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
				t.Fatal(err)
			}
			err := New(wf, &cancelAtAnswer{s}, x).Resume(bg, "run", map[string]any{"approve": true})
			r := loadObserved(t, s, "run")
			if err == nil || r.Status != store.RunStatusCancelled || runs.of("yes") != 0 {
				t.Fatalf("not cancelled over its answer (%v, %s): the test proves nothing", err, r.Status)
			}
			if !named {
				r.Checkpoint.InteractionID, r.Checkpoint.VisitInteractionID = "", ""
				if err := s.SaveRun(bg, r); err != nil {
					t.Fatal(err)
				}
			}
			err = New(wf, s, x).Resume(bg, "run", nil)
			r = loadObserved(t, s, "run")
			if named && (err != nil || r.Status != store.RunStatusFinished || runs.of("yes") != 1) {
				t.Fatalf("ANSWER_LOST: err=%v status=%s yes=%d", err, r.Status, runs.of("yes"))
			}
			if !named && (!errors.Is(err, ErrRunPaused) || runs.of("yes") != 0) {
				t.Fatalf("UNNAMED_ANSWER: err=%v status=%s yes=%d; want the gate to ask again", err, r.Status, runs.of("yes"))
			}
		})
	}
}

// TestAnAnsweredGateOutlastsACrash: the process dies once a resume has claimed
// the run and recorded the answer, before any other write. The next resume
// goes on with that answer — of a pause this engine wrote, and of one an engine
// older than the visit's name left, which the claim names.
func TestAnAnsweredGateOutlastsACrash(t *testing.T) {
	bg := context.Background()
	for _, older := range []bool{false, true} {
		t.Run(fmt.Sprintf("older=%t", older), func(t *testing.T) {
			wf := enginefixture.CompileBotText(t, pendingHumanBot)
			s := tmpStore(t)
			runs := &nodeRuns{}
			x := countedStub(runs, nil, "yes", "no")
			if err := New(wf, s, x).Run(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
				t.Fatal(err)
			}
			if older {
				r := loadObserved(t, s, "run")
				r.Checkpoint.VisitInteractionID = ""
				if err := s.SaveRun(bg, r); err != nil {
					t.Fatal(err)
				}
			}
			dead := filepath.Join(t.TempDir(), "s")
			at := &stopAtEventStore{RunStore: s, typ: store.EventRunResumed, fire: func() {
				if err := os.CopyFS(dead, os.DirFS(s.(*store.FilesystemRunStore).Root())); err != nil {
					t.Error(err)
				}
			}}
			if err := New(wf, at, x).Resume(bg, "run", map[string]any{"approve": true}); err != nil {
				t.Fatal(err)
			}
			left, err := store.New(dead)
			if err != nil {
				t.Fatal(err)
			}
			if r := loadObserved(t, left, "run"); r.Status != store.RunStatusRunning || r.Checkpoint.InteractionID != "" || r.Checkpoint.EdgesPending {
				t.Fatalf("the crash left status=%s checkpoint=%+v: the test proves nothing", r.Status, r.Checkpoint)
			}
			if err := left.UpdateRunStatus(bg, "run", store.RunStatusFailedResumable, "orphaned"); err != nil {
				t.Fatal(err)
			}
			err = New(wf, left, x).Resume(bg, "run", nil)
			if r := loadObserved(t, left, "run"); err != nil || r.Status != store.RunStatusFinished || runs.of("yes") != 2 || runs.of("no") != 0 {
				t.Fatalf("ANSWER_LOST: err=%v status=%s yes=%d no=%d", err, r.Status, runs.of("yes"), runs.of("no"))
			}
		})
	}
}

// TestAnOlderEnginesPauseIsNamedUnderAHandoff: a resume that restates the
// codemode quota claims the pause under a hand-off, is stopped once the answer
// is recorded, and the operator cancels the parked run, which retires the
// hand-off. The answer stands, also on a pause that named no visit and no time.
func TestAnOlderEnginesPauseIsNamedUnderAHandoff(t *testing.T) {
	bg := context.Background()
	for _, older := range []bool{false, true} {
		t.Run(fmt.Sprintf("older=%t", older), func(t *testing.T) {
			t.Parallel()
			wf := enginefixture.CompileBotText(t, pendingHumanBot)
			s, runs := tmpStore(t), &nodeRuns{}
			x := countedStub(runs, nil, "yes", "no")
			if err := New(wf, s, x).Run(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
				t.Fatal(err)
			}
			if older {
				r := loadObserved(t, s, "run")
				r.Checkpoint.VisitInteractionID, r.Checkpoint.PausedAt = "", nil
				if err := s.SaveRun(bg, r); err != nil {
					t.Fatal(err)
				}
			}
			ctx, fire := runStops[1].start(bg)
			at := &stopAtEventStore{RunStore: s, node: "h", typ: store.EventHumanAnswersRecorded, fire: fire}
			err := New(wf, at, x, quotaHandoff...).Resume(ctx, "run", map[string]any{"approve": true})
			if r := loadObserved(t, s, "run"); err == nil || r.Status != store.RunStatusFailedResumable || r.ResumePauseHandoff == nil {
				t.Fatalf("not parked under its hand-off (%v, %s, %v): the test proves nothing", err, r.Status, r.ResumePauseHandoff)
			}
			if ok, err := s.UpdateRunStatusIfCoded(bg, "run", store.RunStatusCancelled, "run cancelled", store.FailureCancelled, []store.RunStatus{store.RunStatusFailedResumable}); err != nil || !ok {
				t.Fatal(ok, err)
			}
			err = New(wf, s, x).Resume(bg, "run", nil)
			if r := loadObserved(t, s, "run"); err != nil || r.Status != store.RunStatusFinished || runs.of("yes") != 1 {
				t.Fatalf("ANSWER_LOST: err=%v status=%s yes=%d", err, r.Status, runs.of("yes"))
			}
		})
	}
}

const guardGateBot = `prompt p:
  Approve?
schema decision:
  approve: bool
human h:
  interaction: human
  output: decision
  instructions: p
fail refused:
  code: "REFUSED"
  message: "approve, then resume"
  resumable: true
agent act:
  model: "m"
workflow w:
  entry: h
  worktree: none
  sandbox: none
  h -> act when "outputs.h.approve == true"
  h -> refused
  act -> done
`

// TestAResumableFailHandsTheAnswerBack: the gate's answer routed the run to a
// resumable fail node, which hands it back to the gate. The visit is the same:
// a plain resume decides on the recorded answer again, and a corrected one is
// then taken — also when a stop met the run on its way to the fail node, or as
// that node parked the run.
func TestAResumableFailHandsTheAnswerBack(t *testing.T) {
	bg := context.Background()
	for _, kind := range []ir.InteractionMode{ir.InteractionHuman, ir.InteractionLLMOrHuman} {
		for _, c := range []struct {
			at      store.EventType
			node    string
			granted bool
		}{{}, {store.EventEdgeSelected, "", false}, {store.EventNodeStarted, "refused", true}, {store.EventNodeFinished, "refused", false}, {store.EventNodeFinished, "refused", true}} {
			t.Run(fmt.Sprintf("%s/stop=%s%s/granted=%t", kind, c.at, c.node, c.granted), func(t *testing.T) {
				t.Parallel()
				wf := enginefixture.CompileBotText(t, guardGateBot)
				wf.Nodes["h"].(*ir.HumanNode).Interaction = kind
				s, runs := tmpStore(t), &nodeRuns{}
				x := grantedOver(countedStub(runs, map[string]map[string]any{"h": {"needs_human_input": true}}, "h", "act"), c.granted)
				if err := New(wf, s, x).Run(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
					t.Fatal(err)
				}
				refused := map[string]any{"approve": false}
				if c.at != "" {
					ctx, fire := runStops[0].start(bg)
					err := New(wf, &stopAtEventStore{RunStore: s, typ: c.at, node: c.node, fire: fire}, x).Resume(ctx, "run", refused)
					if r := loadObserved(t, s, "run"); err == nil || r.Status != store.RunStatusCancelled || r.Checkpoint.NodeID != "refused" {
						t.Fatalf("not stopped at the fail node (%v, %s at %s): the test proves nothing", err, r.Status, r.Checkpoint.NodeID)
					}
					refused = nil
				}
				asked := runs.of("h")
				for _, answers := range []map[string]any{refused, nil} {
					err := New(wf, s, x).Resume(bg, "run", answers)
					if r := loadObserved(t, s, "run"); !errors.Is(err, ErrDeliberateFailure) || r.Status != store.RunStatusFailedResumable || r.FailureCode != "REFUSED" || r.Checkpoint.NodeID != "h" {
						t.Fatalf("ANSWER_LOST: err=%v status=%s code=%s node=%s; want the recorded refusal at the gate", err, r.Status, r.FailureCode, r.Checkpoint.NodeID)
					}
				}
				err := New(wf, s, x).Resume(bg, "run", map[string]any{"approve": true})
				if r := loadObserved(t, s, "run"); err != nil || r.Status != store.RunStatusFinished || runs.of("act") != 1 || runs.of("h") != asked {
					t.Fatalf("CORRECTION_DROPPED: err=%v status=%s act=%d h=%d; want the corrected answer's crossing", err, r.Status, runs.of("act"), runs.of("h")-asked)
				}
			})
		}
	}
}

// TestAPausedRunsWriteKeepsTheVisit: a write onto a run paused for a human
// keeps the pause it waits on, and the visit's name with it.
func TestAPausedRunsWriteKeepsTheVisit(t *testing.T) {
	cur := &store.Run{Status: store.RunStatusPausedWaitingHuman, Checkpoint: &store.Checkpoint{NodeID: "h", InteractionID: "run_h", VisitInteractionID: "run_h"}}
	if kept := pausePointerKept(&store.Checkpoint{NodeID: "h"}, cur); kept.InteractionID != "run_h" || kept.VisitInteractionID != "run_h" {
		t.Fatalf("the write dropped the pause: %+v", kept)
	}
}

// TestAnAgentsAnswerIsNoGatesOutput: an agent asks a question, the resume that
// brings its answer is stopped, and the source is edited so that the agent's ID
// names a human gate. The gate asks: what the agent was told is no decision.
func TestAnAgentsAnswerIsNoGatesOutput(t *testing.T) {
	bg := context.Background()
	gate := enginefixture.CompileBotText(t, pendingHumanBot)
	agent := enginefixture.CompileBotText(t, strings.Replace(pendingHumanBot, `human h:
  interaction: human
  output: decision
  instructions: p
`, `agent h:
  model: "m"
  interaction: human
  output: decision
`, 1))
	s := tmpStore(t)
	runs := &nodeRuns{}
	x := countedStub(runs, nil, "yes", "no")
	x.on("h", func(map[string]any) (map[string]any, error) {
		return nil, &model.ErrNeedsInteraction{NodeID: "h", Backend: "agent", SessionID: "sess", Questions: map[string]any{"approve": "Which plan?"}}
	})
	if err := New(agent, s, x).Run(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatal(err)
	}
	ctx, fire := runStops[0].start(bg)
	at := &stopAtEventStore{RunStore: s, typ: store.EventRunResumed, fire: fire}
	err := New(agent, at, x).Resume(ctx, "run", map[string]any{"approve": true})
	if r := loadObserved(t, s, "run"); err == nil || r.Checkpoint.NodeID != "h" {
		t.Fatalf("the resume was not stopped over the agent's answer (err=%v status=%s): the test proves nothing", err, r.Status)
	}
	err = New(gate, s, x, WithForceResume(true)).Resume(bg, "run", nil)
	if !errors.Is(err, ErrRunPaused) || runs.of("yes")+runs.of("no") != 0 {
		t.Fatalf("AGENT_ANSWER_CROSSED: err=%v yes=%d no=%d; want the gate to ask", err, runs.of("yes"), runs.of("no"))
	}
}

// TestAnAgentsQuestionEndsTheVisitsAnswer: a pause for an agent's question
// names no gate's interaction, not even one the visit asked before it.
func TestAnAgentsQuestionEndsTheVisitsAnswer(t *testing.T) {
	f := newStatusWriterFixture(t)
	f.rs.gateVisit = gateVisit{nodeID: "step", interactionID: "earlier"}
	if err := f.e.doPause(f.rs, "step", map[string]any{"question": "continue?"}, nil, pauseInfo{BackendName: "agent"}); err != nil {
		t.Fatal(err)
	}
	r, err := f.fs.LoadRun(context.Background(), statusWriterRun)
	if err != nil {
		t.Fatal(err)
	}
	if got := gateInteraction(r.Checkpoint); r.Checkpoint.InteractionID == "" || got != "" {
		t.Fatalf("the agent's question (%q) leaves the gate's visit named %q", r.Checkpoint.InteractionID, got)
	}
}
