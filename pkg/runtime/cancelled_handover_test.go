package runtime

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The cloud's cancel is two acts: the publisher records it and revokes the
// execution's grant, then a signal ends the runner's context. The tests here
// land the first anywhere in an execution, with the second right behind it or
// lost, and hold what the operator is owed: no finished node runs again, and
// the resume asks exactly when the cancel cut a node, which it names.

// publisherCancel records the publisher's cancel, and reports whether it
// revoked an execution.
func publisherCancel(t *testing.T, s store.RunStore) bool {
	t.Helper()
	var from []store.RunStatus
	for _, status := range store.AllRunStatuses {
		if status.CanBeCancelled() {
			from = append(from, status)
		}
	}
	if _, err := s.UpdateRunOutcome(context.Background(), "run", store.RunStatusCancelled, "cancelled by user", store.RunOutcomeMeta{Code: store.FailureCancelled, PublisherCancel: true}, from); err != nil && !errors.Is(err, store.ErrRunNotFound) {
		t.Errorf("publisher cancel: %v", err)
	}
	_, r, err := store.ObserveRun(context.Background(), s, "run")
	return err == nil && r.CancelledActiveExecution
}

// cancelSteps is what an execution does to its run, step by step. It fires
// once, at the step the test chose; with none it lists the places met: the
// first step of each act on each kind of node.
type cancelSteps struct {
	*store.FilesystemRunStore
	wf   *ir.Workflow
	at   string
	fire func()

	mu     sync.Mutex
	fired  bool
	places []string
}

func (s *cancelSteps) step(act, node string) {
	if n, ok := s.wf.Nodes[node]; ok {
		act += " " + n.NodeKind().String()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.Contains(s.places, act) {
		s.places = append(s.places, act)
	}
	if act == s.at && !s.fired {
		s.fired = true
		s.fire()
	}
}

func (s *cancelSteps) AcquireRunExecutionIf(ctx context.Context, id string, want store.RunExecutionExpectation, intent store.RunExecutionIntent) (store.RunExecutionAuthority, bool, error) {
	defer s.step("claimed", "")
	return s.FilesystemRunStore.AcquireRunExecutionIf(ctx, id, want, intent)
}

func (s *cancelSteps) SaveCheckpoint(ctx context.Context, id string, cp *store.Checkpoint) error {
	s.step("before the checkpoint", cp.NodeID)
	defer s.step("after the checkpoint", cp.NodeID)
	return s.FilesystemRunStore.SaveCheckpoint(ctx, id, cp)
}

func (s *cancelSteps) AppendEvent(ctx context.Context, id string, e store.Event) (*store.Event, error) {
	defer s.step(string(e.Type), e.NodeID)
	return s.FilesystemRunStore.AppendEvent(ctx, id, e)
}

func (s *cancelSteps) ReserveInitialUsageIf(ctx context.Context, id string, a store.RunExecutionAuthority, r store.OutputCorrectionReservation) (bool, error) {
	s.step("before a receipt is reserved", "")
	return s.FilesystemRunStore.ReserveInitialUsageIf(ctx, id, a, r)
}

func (s *cancelSteps) UpdateRunOutcomeIf(ctx context.Context, id string, want store.RunOutcomeExpectation, status store.RunStatus, msg string, meta store.RunOutcomeMeta, from []store.RunStatus) (bool, string, error) {
	s.step("before the outcome "+string(status), "")
	return s.FilesystemRunStore.UpdateRunOutcomeIf(ctx, id, want, status, msg, meta, from)
}

// call is a node's work, the cancel landing in the middle of it: it is counted
// as it starts and answers the stop it was told of.
func (s *cancelSteps) call(ctx context.Context, runs *nodeRuns, node string, out map[string]any) (map[string]any, error) {
	runs.add(node)
	s.step("during the call", node)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

const handoverTokens = 10

// steppedNodes answers out[node] with a spend, each call a step of s.
type steppedNodes struct {
	s    *cancelSteps
	runs *nodeRuns
	out  map[string]map[string]any
}

func (x steppedNodes) Execute(ctx context.Context, n ir.Node, _ map[string]any) (map[string]any, error) {
	out := map[string]any{"_tokens": handoverTokens}
	for k, v := range x.out[n.NodeID()] {
		out[k] = v
	}
	return x.s.call(ctx, x.runs, n.NodeID(), out)
}

// correctingStub settles each node's spend through a receipt on the run.
type correctingStub struct{ NodeExecutor }

func (correctingStub) CorrectOutput(context.Context, ir.Node, map[string]any, error) (map[string]any, error) {
	return nil, errors.New("nothing to correct")
}

// nodeFinishes counts the finishes of each node on the run's record: not a
// failure's, nor the answer that closes the visit an agent asked in.
func nodeFinishes(t *testing.T, s store.RunStore) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, ev := range runEventsOf(t, s, "run", store.EventNodeFinished) {
		_, failed := ev.Data["error"]
		if answer, _ := ev.Data[nodeFinishedAnswered].(bool); !failed && !answer {
			out[ev.NodeID]++
		}
	}
	return out
}

// requireHandedOver holds a cancelled run to its cut node, "" for none: the
// plain resume goes on, or asks and names it.
func requireHandedOver(t *testing.T, s store.RunStore, cut string, resume func(opts ...EngineOption) error, when string) error {
	t.Helper()
	r := loadObserved(t, s, "run")
	if r.Status != store.RunStatusCancelled || r.ExecutionGrantEpoch != "" {
		t.Errorf("NOT_HANDED_OVER: status=%s, %s", r.Status, when)
	}
	if r.CancelledActiveExecution != (cut != "") {
		t.Errorf("WRONG_CONSENT: asks=%v, cut node %q, %s", r.CancelledActiveExecution, cut, when)
	}
	err := resume()
	if cut == "" {
		return err
	}
	if !IsAmbiguousEffect(err) || !strings.Contains(OperatorMessage(err), fmt.Sprintf("%q", cut)) || !strings.Contains(RemedyOf(err).Hint, fmt.Sprintf("%q", cut)) {
		t.Errorf("CUT_NODE_UNNAMED: %v, want a refusal that names %q, %s", err, cut, when)
	}
	return resume(WithForceResume(true))
}

const handoverSubbotBot = `schema s:
  go: bool
tool a:
  command: "true"
subbot kid:
  source: "kid.bot"
  output: s
tool b:
  command: "true"
workflow w:
  entry: a
  worktree: none
  sandbox: none
  a -> kid
  kid -> b
  b -> done
`

const handoverRefusedBot = `router fan:
  mode: fan_out_all
tool deploy:
  command: "true"
agent z1:
  model: "m"
  readonly: true
agent z2:
  model: "m"
  readonly: true
fail refused:
  message: "refused"
agent collect:
  model: "m"
  readonly: true
  await: best_effort
workflow w:
  entry: fan
  worktree: none
  sandbox: none
  fan -> deploy
  fan -> z1
  deploy -> refused
  z1 -> z2
  z2 -> collect
  collect -> done
`

const handoverRoutesBot = `prompt p:
  route
router pick:
  mode: llm
  model: "m"
  system: p
  multi: true
agent x:
  model: "m"
  readonly: true
agent y:
  model: "m"
  readonly: true
agent collect:
  model: "m"
  readonly: true
  await: wait_all
workflow w:
  entry: pick
  worktree: none
  sandbox: none
  pick -> x
  pick -> y
  x -> collect
  y -> collect
  collect -> done
`

// TestAPublishersCancelIsResumedFromWhereItStopped lands the cancel at each
// place of each execution.
func TestAPublishersCancelIsResumedFromWhereItStopped(t *testing.T) {
	bg := context.Background()
	approve := map[string]any{"approve": true}
	launch := func(e *Engine, ctx context.Context) error { return e.Run(ctx, "run", nil) }
	tools := strings.ReplaceAll(strings.ReplaceAll(stopLaunchTrunkBot, "agent ", "tool "), `model: "m"`, `command: "true"`)
	for scenario, c := range []struct {
		name, bot   string
		answers     map[string]any // the run is parked, and resumed with them
		spends      bool           // the engine reads the stub's tokens
		want, never []string
	}{
		{"tools under receipts", tools, nil, true, []string{"a", "b"}, []string{"fallback"}},
		{"agents", stopLaunchTrunkBot, nil, false, []string{"a", "b"}, []string{"fallback"}},
		{"subbot", handoverSubbotBot, nil, true, []string{"a", "kid", "b"}, nil},
		{"tolerated refusal", handoverRefusedBot, nil, false, []string{"deploy", "z1", "z2", "collect"}, nil},
		{"chosen routes", handoverRoutesBot, nil, false, []string{"pick", "x", "y", "collect"}, nil},
		{"answered gate", pendingHumanBot, approve, false, []string{"yes"}, []string{"no"}},
		{"answered branch gate", branchGateBot, approve, false, []string{"yes", "collect"}, []string{"no"}},
		{"answered agent", whenStopLaunchBot, map[string]any{delegate.AskUserQuestionKey: "staging"}, false, []string{"a", "b"}, []string{"fallback"}},
	} {
		wf := func(t *testing.T) *ir.Workflow {
			wf := enginefixture.CompileBotText(t, c.bot)
			wf.Budget = &ir.Budget{MaxTokens: 1000} // counts the spend
			if a, ok := wf.Nodes["a"].(*ir.AgentNode); ok && c.answers != nil {
				a.Interaction = ir.InteractionHuman
			}
			return wf
		}
		start := launch
		if c.answers != nil {
			start = answering(c.answers)
		}
		// open is a copy of the run, and the engine over it.
		p := parkedRun{dir: t.TempDir(), wf: wf, executor: func(*testing.T, store.RunStore) (NodeExecutor, *nodeRuns) { return nil, &nodeRuns{} }}
		open := func(t *testing.T) (*cancelSteps, *nodeRuns, func(...EngineOption) *Engine) {
			wf, fs, _, runs := p.open(t)
			s := &cancelSteps{FilesystemRunStore: fs.(*store.FilesystemRunStore), wf: wf}
			nodes := steppedNodes{s, runs, map[string]map[string]any{"a": {"go": true}, "x": {"go": true},
				"pick": {"selected_routes": []any{"x", "y"}, "reasoning": "both"}}}
			var x NodeExecutor = preparedAccountingExecutor{nodes}
			if c.name == "tools under receipts" {
				x = correctingStub{nodes}
			}
			kid := func(ctx context.Context, _ SubbotRequest) (map[string]any, error) {
				return s.call(ctx, runs, "kid", map[string]any{"go": true})
			}
			return s, runs, func(opts ...EngineOption) *Engine {
				return New(wf, s, x, append(opts, WithSubbotRunner(kid), WithOutputValidation(c.name == "tools under receipts"))...)
			}
		}
		if c.answers != nil {
			s, asks := tmpStore(t), newStubExecutor()
			asks.on("a", func(map[string]any) (map[string]any, error) { return nil, questionPause() })
			asks.on("y", func(map[string]any) (map[string]any, error) { return map[string]any{}, nil })
			if err := New(wf(t), s, preparedAccountingExecutor{asks}).Run(bg, "run", nil); !errors.Is(err, ErrRunPaused) {
				t.Fatal(err)
			}
			p.dir = s.(*store.FilesystemRunStore).Root()
		}
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dry, _, engine := open(t)
			if err := start(engine(), bg); err != nil {
				t.Fatalf("the run no cancel meets: %v", err)
			}
			cuts, met := 0, 0
			for i, place := range dry.places {
				for _, signalled := range []bool{true, false} {
					// One stop per place: the scenarios take the signal in turn.
					if (scenario+i)%2 == 0 == signalled && !strings.HasPrefix(place, "during the call") {
						continue
					}
					s, runs, engine := open(t)
					ctx, signal := context.WithCancelCause(bg)
					revoked := false
					s.at, s.fire = place, func() {
						if revoked = publisherCancel(t, s.FilesystemRunStore); signalled {
							signal(ErrRunCancelled)
						}
					}
					err := start(engine(), ctx)
					signal(nil)
					if !revoked {
						continue
					}
					met++
					when := fmt.Sprintf("cancelled at %q signalled=%v, as %v", place, signalled, err)
					cut, finished, before := "", nodeFinishes(t, s), map[string]int{}
					for node := range s.wf.Nodes {
						if before[node] = runs.of(node); before[node] > finished[node] {
							cut = node
						}
					}
					if c.name == "answered agent" && runs.of("a") == 0 {
						cut = "a" // its pending call was all it had to go on with
					}
					if cut != "" {
						cuts++
					}
					rerr := requireHandedOver(t, s, cut, func(opts ...EngineOption) error {
						err := engine(opts...).Resume(bg, "run", nil)
						if errors.Is(err, ErrRunPaused) && loadInteractionAnswer(t, s) == nil {
							// The cancel took the run before the answer was recorded.
							err = engine(opts...).Resume(bg, "run", c.answers)
						}
						return err
					}, when)
					r, calls := loadObserved(t, s, "run"), runs.of("y")
					if rerr != nil || r.Status != store.RunStatusFinished {
						t.Errorf("NOT_RESUMED: %v, %s", rerr, when)
						continue
					}
					for _, node := range c.want {
						if node != "y" {
							calls += runs.of(node)
						}
						if finished[node] > 0 && runs.of(node) != before[node] {
							t.Errorf("FINISHED_NODE_REPLAYED: %s, %s", node, when)
						}
						if runs.of(node) == 0 {
							t.Errorf("NODE_SKIPPED: %s, %s", node, when)
						}
					}
					for _, node := range c.never {
						if runs.of(node) != 0 {
							t.Errorf("WRONG_EDGE: %s, %s", node, when)
						}
					}
					// A call the signal cut answers no spend, nor does a subbot.
					if signalled && cut != "" {
						calls--
					}
					if cut != "kid" {
						calls -= runs.of("kid")
					}
					if c.spends && cut != "kid" && r.Checkpoint.BudgetTokensUsed != calls*handoverTokens {
						t.Errorf("SPEND_MISCOUNTED: %d tokens for %d calls, %s", r.Checkpoint.BudgetTokensUsed, calls, when)
					}
				}
			}
			t.Logf("%d places, %d cancels met the execution, %d cut a node", len(dry.places), met, cuts)
			if cuts == 0 || met < len(dry.places)-2 {
				t.Error("the walk proves little")
			}
		})
	}
}

// loadInteractionAnswer is what the gate h was answered on record, nil while
// it was not.
func loadInteractionAnswer(t *testing.T, s store.RunStore) map[string]any {
	t.Helper()
	ids, err := s.ListInteractions(context.Background(), "run")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if in, err := s.LoadInteraction(context.Background(), "run", id); err == nil && in.AnsweredAt != nil {
			return in.Answers
		}
	}
	return nil
}

// TestACutBranchIsReplayedAlone: the cancel cuts y while x's branch has run to
// the join. The resume asks for y, and runs neither x nor xb again.
func TestACutBranchIsReplayedAlone(t *testing.T) {
	bg := context.Background()
	wf := enginefixture.CompileBotText(t, strings.ReplaceAll(whenStopBranchBot, `model: "m"`, "model: \"m\"\n  readonly: true"))
	s, runs, joined := tmpStore(t), &nodeRuns{}, make(chan struct{})
	x := countedStub(runs, map[string]map[string]any{"x": {"go": true}}, "x", "xb", "xfb", "collect")
	x.on("y", func(map[string]any) (map[string]any, error) {
		if runs.add("y"); runs.of("y") > 1 {
			return map[string]any{}, nil
		}
		<-joined
		publisherCancel(t, s)
		return nil, errors.New("killed")
	})
	exec := preparedAccountingExecutor{x}
	finished := func(_ context.Context, _, node string, _ map[string]any) {
		if node == "xb" {
			close(joined)
		}
	}
	err := New(wf, s, exec, WithOnNodeFinished(finished)).Run(bg, "run", nil)
	rerr := requireHandedOver(t, s, "y", func(opts ...EngineOption) error {
		return New(wf, s, exec, opts...).Resume(bg, "run", nil)
	}, fmt.Sprint(err))
	if rerr != nil || runs.of("x") != 1 || runs.of("xb") != 1 || runs.of("y") != 2 || runs.of("collect") != 1 {
		t.Fatalf("resume: %v x=%d xb=%d y=%d collect=%d; want y alone again", rerr, runs.of("x"), runs.of("xb"), runs.of("y"), runs.of("collect"))
	}
}

// outcomesRefused is a store that takes no outcome from its engine.
type outcomesRefused struct{ *store.FilesystemRunStore }

func (s outcomesRefused) UpdateRunOutcomeIf(context.Context, string, store.RunOutcomeExpectation, store.RunStatus, string, store.RunOutcomeMeta, []store.RunStatus) (bool, string, error) {
	return false, "", errors.New("the database is away")
}

const undecidedToolBot = `tool first:
  command: "true"
tool a:
  command: "true"
workflow w:
  entry: first
  worktree: none
  sandbox: none
  first -> a
  a -> done
`

// TestAnUndecidedEffectKeepsItsConsent: a call that reserved its effect, or
// whose end is unknown, is handed over as every cut node is, and nothing
// clears what it left undecided.
func TestAnUndecidedEffectKeepsItsConsent(t *testing.T) {
	bg := context.Background()
	for _, c := range []struct {
		name     string
		bot      string
		reserves bool // a's call reserves a model effect, as ACP does
		end      error
		away     bool // the store refuses the engine's outcomes
		teardown bool // the cancel comes after a's own end
		status   store.RunStatus
	}{
		{name: "a reserved call is cut", bot: strings.ReplaceAll(undecidedToolBot, "tool a:\n  command: \"true\"", "agent a:\n  model: \"m\""), reserves: true, end: context.Canceled, status: store.RunStatusCancelled},
		{name: "a command's end is unknown", bot: undecidedToolBot, end: nestedUndecidedErr{}, status: store.RunStatusFailedResumable},
		{name: "and its record is refused", bot: undecidedToolBot, end: nestedUndecidedErr{}, away: true, status: store.RunStatusCancelled},
		{name: "before a cancel in the teardown", bot: undecidedToolBot, end: nestedUndecidedErr{}, away: true, teardown: true, status: store.RunStatusCancelled},
	} {
		t.Run(c.name, func(t *testing.T) {
			fs, runs, x := tmpStore(t).(*store.FilesystemRunStore), &nodeRuns{}, newStubExecutor()
			cancel := func() {
				if !publisherCancel(t, fs) {
					t.Error("the cancel revoked nothing")
				}
			}
			x.on("first", func(map[string]any) (map[string]any, error) { runs.add("first"); return map[string]any{}, nil })
			x.on("a", func(map[string]any) (map[string]any, error) {
				if runs.add("a"); !c.teardown {
					cancel()
				}
				return nil, c.end
			})
			var s store.RunStore = fs
			if c.away {
				s = outcomesRefused{fs}
			}
			var exec NodeExecutor = preparedAccountingExecutor{x}
			if c.reserves {
				exec = reservesEffects{preparedAccountingExecutor{x}}
			}
			if c.teardown {
				exec = cancelAtTeardown{preparedAccountingExecutor{x}, cancel}
			}
			wf := enginefixture.CompileBotText(t, c.bot)
			err := New(wf, s, exec).Run(bg, "run", nil)
			r := loadObserved(t, fs, "run")
			if err == nil || r.Status != c.status || !r.CancelledActiveExecution || r.ExecutionGrantEpoch != "" || checkpointNode(r) != "a" || (len(r.PendingModelEffects) != 0) != c.reserves {
				t.Fatalf("UNDECIDED_SETTLED: err=%v status=%s mark=%v checkpoint=%q pending=%d; want a handed over with the mark kept", err, r.Status, r.CancelledActiveExecution, checkpointNode(r), len(r.PendingModelEffects))
			}
			if err := New(wf, fs, preparedAccountingExecutor{x}).Resume(bg, "run", nil); !IsAmbiguousEffect(err) || runs.of("a") != 1 {
				t.Fatalf("REPLAYED_WITHOUT_CONSENT: %v a=%d", err, runs.of("a"))
			}
			x.on("a", func(map[string]any) (map[string]any, error) { runs.add("a"); return map[string]any{}, nil })
			err = New(wf, fs, preparedAccountingExecutor{x}, WithForceResume(true)).Resume(bg, "run", nil)
			if c.reserves != IsAmbiguousEffect(err) || runs.of("first") != 1 || !c.reserves && (err != nil || runs.of("a") != 2) {
				t.Fatalf("forced resume: %v first=%d a=%d; want a alone again, unless its effect is reserved", err, runs.of("first"), runs.of("a"))
			}
		})
	}
}

// reviewsAt is a review gate's companion that stops the run while it reviews.
type reviewsAt struct {
	preparedAccountingExecutor
	during func()
}

func (x reviewsAt) ExecuteReviewCompanion(ctx context.Context, _ *ir.HumanNode, _, _ string) (map[string]any, error) {
	x.during()
	return map[string]any{"needs_human_input": true}, ctx.Err()
}

// cancelAtMerge cancels the run once the gate's merge is on record.
type cancelAtMerge struct {
	*store.FilesystemRunStore
	during func()
}

func (s cancelAtMerge) SaveRun(ctx context.Context, r *store.Run) error {
	err := s.FilesystemRunStore.SaveRun(ctx, r)
	if r.MergeStatus != "" {
		s.during()
	}
	return err
}

// TestACancelAtAReviewGateAsksForItsWork: the companion's review and the merge
// are the gate's work, and one under way asks before it runs again. The
// operator's own verdict is not: once it is on record, the resume goes on.
func TestACancelAtAReviewGateAsksForItsWork(t *testing.T) {
	bg := context.Background()
	for _, c := range []struct{ name, action, cut string }{
		{"companion", reviewActionReply, "gate"},
		{"merge", reviewActionApproveMerge, "gate"},
		{"verdict", reviewActionRequestChanges, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			wf := enginefixture.CompileBotText(t, whenStopReviewBot)
			repo, originalTip := initBareishRepo(t)
			wt := filepath.Join(t.TempDir(), "wt")
			gittest.Run(t, repo, "worktree", "add", wt, "HEAD")
			t.Cleanup(func() { _, _ = gittest.Try(repo, "worktree", "remove", "--force", wt) })
			gittest.Run(t, wt, "commit", "--allow-empty", "-m", "work")
			fs := tmpStore(t).(*store.FilesystemRunStore)
			r, err := fs.CreateRun(bg, "run", "wf", nil)
			if err != nil {
				t.Fatal(err)
			}
			r.Worktree, r.WorkDir, r.RepoRoot, r.BaseCommit = true, wt, repo, originalTip
			if err := fs.SaveRun(bg, r); err != nil {
				t.Fatal(err)
			}
			if err := fs.PauseRun(bg, "run", &store.Checkpoint{NodeID: "gate", InteractionID: "run_gate", Outputs: map[string]map[string]any{}}); err != nil {
				t.Fatal(err)
			}
			ctx, signal := context.WithCancelCause(bg)
			defer signal(nil)
			cancel := sync.OnceFunc(func() {
				if !publisherCancel(t, fs) {
					t.Error("the cancel revoked nothing")
				}
				signal(ErrRunCancelled)
			})
			var s store.RunStore = fs
			switch c.name {
			case "merge":
				s = cancelAtMerge{fs, cancel}
			case "verdict":
				s = &cancelSteps{FilesystemRunStore: fs, wf: wf, at: "node_finished human", fire: cancel}
			}
			err = New(wf, s, reviewsAt{preparedAccountingExecutor{newStubExecutor()}, cancel}, WithRunName("r"), WithWorkDir(repo)).Resume(ctx, "run", map[string]any{reviewActionKey: c.action})
			if r = loadObserved(t, fs, "run"); err == nil || r.Status != store.RunStatusCancelled || r.ExecutionGrantEpoch != "" || r.CancelledActiveExecution != (c.cut != "") {
				t.Fatalf("WRONG_CONSENT: err=%v status=%s mark=%v checkpoint=%q; cut node %q", err, r.Status, r.CancelledActiveExecution, checkpointNode(r), c.cut)
			}
			if refusal := CheckOperatorReplay(r); c.cut != "" && !strings.Contains(OperatorMessage(refusal), `"gate"`) || c.cut == "" && refusal != nil {
				t.Fatalf("CUT_NODE_UNNAMED: %v", refusal)
			}
		})
	}
}

// artifactsAway fails the artifacts a run publishes while away.
type artifactsAway struct {
	*store.FilesystemRunStore
	away bool
}

func (s *artifactsAway) WriteArtifact(ctx context.Context, a *store.Artifact) error {
	if s.away {
		return errors.New("the bucket is away")
	}
	return s.FilesystemRunStore.WriteArtifact(ctx, a)
}

type cancelAtTeardown struct {
	preparedAccountingExecutor
	cancel func()
}

func (x cancelAtTeardown) EvictRun(string) { x.cancel() }

// TestACancelDuringTheTeardownIsHandedOver: an execution that ends on a store
// error leaves its run running. A cancel that lands while it tears down still
// gets the checkpoint it stopped on.
func TestACancelDuringTheTeardownIsHandedOver(t *testing.T) {
	bg := context.Background()
	wf := enginefixture.CompileBotText(t, "agent a:\n  model: \"m\"\nagent b:\n  model: \"m\"\n  publish: doc\nworkflow w:\n  entry: a\n  worktree: none\n  sandbox: none\n  a -> b\n  b -> done\n")
	s, runs := &artifactsAway{FilesystemRunStore: tmpStore(t).(*store.FilesystemRunStore), away: true}, &nodeRuns{}
	x := preparedAccountingExecutor{countedStub(runs, nil, "a", "b")}
	err := New(wf, s, cancelAtTeardown{x, func() {
		if !publisherCancel(t, s) {
			t.Error("the cancel met no live execution")
		}
	}}).Run(bg, "run", nil)
	r := loadObserved(t, s, "run")
	if err == nil || r.CancelledActiveExecution || checkpointNode(r) != "b" {
		t.Fatalf("NOT_HANDED_OVER: err=%v status=%s mark=%v checkpoint=%q", err, r.Status, r.CancelledActiveExecution, checkpointNode(r))
	}
	s.away = false
	if err := New(wf, s, x).Resume(bg, "run", nil); err != nil || runs.of("a") != 1 || runs.of("b") != 2 {
		t.Fatalf("resume: %v a=%d b=%d; want b alone again", err, runs.of("a"), runs.of("b"))
	}
}

// cancelAtOverrun cancels the run as its overrun is announced.
type cancelAtOverrun struct {
	*store.FilesystemRunStore
	t *testing.T
}

func (s cancelAtOverrun) AppendEvent(ctx context.Context, id string, e store.Event) (*store.Event, error) {
	if e.Type == store.EventBudgetExceeded {
		publisherCancel(s.t, s.FilesystemRunStore)
	}
	return s.FilesystemRunStore.AppendEvent(ctx, id, e)
}

// TestAHandedOverOverrunKeepsItsSuccessor: a node that finished over the run's
// cap ends the run on the node after it. So does the cancel that comes before
// that end is on record.
func TestAHandedOverOverrunKeepsItsSuccessor(t *testing.T) {
	wf := enginefixture.CompileBotText(t, "tool a:\n  command: \"true\"\ntool b:\n  command: \"true\"\nworkflow w:\n  entry: a\n  worktree: none\n  sandbox: none\n  a -> b\n  b -> done\n")
	wf.Budget = &ir.Budget{MaxTokens: 1}
	s, runs := tmpStore(t).(*store.FilesystemRunStore), &nodeRuns{}
	spent := map[string]map[string]any{"a": {"_tokens": handoverTokens}}
	err := New(wf, cancelAtOverrun{s, t}, preparedAccountingExecutor{countedStub(runs, spent, "a", "b")}).Run(context.Background(), "run", nil)
	if r := loadObserved(t, s, "run"); err == nil || r.Status != store.RunStatusCancelled || r.CancelledActiveExecution || checkpointNode(r) != "b" || runs.of("a") != 1 {
		t.Fatalf("SUCCESSOR_LOST: err=%v status=%s mark=%v checkpoint=%q; want b, a having finished", err, r.Status, r.CancelledActiveExecution, checkpointNode(r))
	}
}

// TestAPanicHandsNothingOver: a panic stops the engine anywhere, so the
// checkpoint on record is not known to be its last.
func TestAPanicHandsNothingOver(t *testing.T) {
	s, x := tmpStore(t), newStubExecutor()
	x.on("a", func(map[string]any) (map[string]any, error) { publisherCancel(t, s); panic("lost") })
	func() {
		defer func() { _ = recover() }()
		_ = New(enginefixture.CompileBotText(t, whenStopLaunchBot), s, preparedAccountingExecutor{x}).Run(context.Background(), "run", nil)
	}()
	if r := loadObserved(t, s, "run"); r.Status != store.RunStatusCancelled || !r.CancelledActiveExecution {
		t.Fatalf("HANDED_OVER_BY_A_PANIC: status=%s mark=%v", r.Status, r.CancelledActiveExecution)
	}
}
