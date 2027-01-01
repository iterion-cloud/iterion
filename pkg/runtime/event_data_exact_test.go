//go:build iterion_exact

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/compatgw"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The exact value format refuses an event whose data is not plain JSON, or
// whose text is not UTF-8, and a refused event is lost or stops the run. No
// test calls t.Parallel: each holds the process-wide exact-births grant
// (exactPolicy).

// exactEvents are the events of an Exact × Incarnation run, by type.
func exactEvents(t *testing.T, s store.RunStore, id string) map[store.EventType][]*store.Event {
	t.Helper()
	ctx, run, err := store.ObserveRun(context.Background(), s, id)
	if err != nil {
		t.Fatal(err)
	}
	requireBornExact(t, run)
	evs, err := s.LoadEvents(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	out := map[store.EventType][]*store.Event{}
	for _, ev := range evs {
		out[ev.Type] = append(out[ev.Type], ev)
	}
	return out
}

// A node served through a gateway finishes, and its finish names the catalog
// that priced it.
func TestAGatewayNodeOfAnExactRunFinishes(t *testing.T) {
	t.Setenv("OPENAI_COMPATIBLE_MODELS", `{"gw/m":{"context_window":123456,"input_usd_per_mtok":1,"output_usd_per_mtok":2}}`)
	t.Setenv("OPENAI_COMPATIBLE_CATALOG_PROVIDER", "")
	t.Setenv("OPENAI_COMPATIBLE_BASE_URL", "https://198.51.100.7")
	t.Setenv("OPENAI_COMPATIBLE_API_KEY", "sk-test")
	compatgw.ResetCatalogCaches()
	t.Cleanup(compatgw.ResetCatalogCaches)
	s := exactCountingStore(t)
	wf := enginefixture.CompileBotText(t, gwPlainBot)
	ws := t.TempDir()
	reg := model.NewRegistry()
	mock := &askMock{scripts: [][]api.StreamEvent{routerTextEvents("42")}}
	reg.Register("openai_compatible", func(string) (api.APIClient, error) { return mock, nil })
	br := delegate.NewRegistry()
	br.Register(delegate.BackendClaw, model.NewClawBackend(reg, model.EventHooks{}, model.RetryPolicy{MaxAttempts: 1}))
	exec := model.NewClawExecutor(reg, wf, model.WithWorkDir(ws), model.WithToolRegistry(tool.NewRegistry()),
		model.WithBackendRegistry(br), model.WithDefaultBackend(delegate.BackendClaw))
	t.Cleanup(func() { _ = exec.Close() })
	if err := New(wf, s, exec, WithWorkDir(ws), WithSandboxOverride("none")).Run(t.Context(), "gw-exact", nil); err != nil {
		t.Fatalf("a gateway node stopped its Exact run: %v", err)
	}
	for _, ev := range exactEvents(t, s, "gw-exact")[store.EventNodeFinished] {
		if ev.NodeID != "gw" {
			continue
		}
		out, _ := ev.Data["output"].(map[string]any)
		spec, _ := json.Marshal(out["_gateway_spec"])
		if !strings.Contains(string(spec), `"source":"operator"`) || !strings.Contains(string(spec), `"context_window":123456`) {
			t.Errorf("the finish carries _gateway_spec %s, want the operator's record", spec)
		}
		return
	}
	t.Fatal("scenario broken: gw never finished")
}

// speakingCompanion is a review companion that says one thing and hands over.
type speakingCompanion struct{ *stubExecutor }

func (speakingCompanion) ExecuteReviewCompanion(context.Context, *ir.HumanNode, string, string) (map[string]any, error) {
	return map[string]any{"message": "looks fine", "needs_human_input": true}, nil
}

// A review gate announces its pause with the dialogue: that event is what the
// studio draws the review card from.
func TestAReviewGateOfAnExactRunAnnouncesItsDialogue(t *testing.T) {
	s := exactCountingStore(t)
	e := New(minimalReviewWorkflow(), s, speakingCompanion{newStubExecutor()}, WithWorkDir(t.TempDir()))
	if err := e.Run(t.Context(), "rg-exact", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("scenario broken: %v", err)
	}
	asked := exactEvents(t, s, "rg-exact")[store.EventHumanInputRequested]
	if len(asked) != 1 {
		t.Fatalf("the gate paused with %d human_input_requested events, want 1", len(asked))
	}
	turns, _ := asked[0].Data["turns"].([]any)
	if len(turns) != 1 || turns[0].(map[string]any)["content"] != "looks fine" {
		t.Errorf("the event carries turns %v, want the companion's message", asked[0].Data["turns"])
	}
}

// What a program prints is, in an Exact run, the text a legacy record reads
// back: the nodes after it, its events and the checkpoint hold the same value.
// So is an answer typed in another encoding. Neither stops the run.
func TestAnExactRunHoldsItsBytesAsText(t *testing.T) {
	const answer, note = "d\xe9j\xe0 vu", "d\ufffdj\ufffd vu"
	for _, c := range []struct {
		name, decl, printed string
		want                map[string]any
	}{
		{"a command", printsAFile, "caf\xe9 \xff\xfe", map[string]any{"result": "caf\ufffd \ufffd\ufffd"}},
		{"an object, two of its names read the same", printsAFile, `{"result":"caf` + "\xe9" + `","k` + "\xe9" + `":1,"k` + "\xe8" + `":2}`,
			map[string]any{"result": "caf\ufffd", "k\ufffd": json.Number("2")}},
		{"a script", "tool t:\n  language: sh\n  script: `cat printed`\n", "caf\xe9", map[string]any{"result": "caf\ufffd"}},
		{"a goal that holds already", "tool t:\n  command: \"false\"\n  goal: \"it is printed\"\n  postcondition: \"cat printed\"\n", "caf\xe9", map[string]any{"result": "caf\ufffd"}},
		{"a sub-bot", "subbot t:\n  source: \"child.bot\"\n  output: printed\n", "caf\xe9", map[string]any{"result": "caf\ufffd"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := exactCountingStore(t)
			tr := runPrinted(t, s, "bytes-exact", c.decl, c.printed, answer)
			requireBornExact(t, tr.paused)
			for where, got := range map[string]map[string]any{
				"the nodes after t": ownFields(tr.live["t"]),
				"t's event":         tr.finish(t, "t"),
				"the checkpoint":    ownFields(tr.paused.Checkpoint.Outputs["t"]),
			} {
				if !reflect.DeepEqual(got, c.want) {
					t.Errorf("%s: t's output is %q, want %q", where, got, c.want)
				}
			}
			if got := tr.gate.Questions["said"]; got != c.want["result"] {
				t.Errorf("the gate quotes %q, want %q", got, c.want["result"])
			}
			recorded := tr.events[store.EventHumanAnswersRecorded]
			if len(recorded) != 1 {
				t.Fatalf("%d human_answers_recorded events, want 1", len(recorded))
			}
			answers, _ := recorded[0].Data["answers"].(map[string]any)
			for where, got := range map[string]any{
				"the node after the gate": tr.live["after"]["note"],
				"its event":               tr.finish(t, "after")["note"],
				"the answers' event":      answers["note"],
				"the interaction":         tr.gate.Answers["note"],
				"the artifact":            tr.artifact.Data["note"],
			} {
				if got != note {
					t.Errorf("%s: the answer is %q, want %q", where, got, note)
				}
			}
			if tr.finished.Status != store.RunStatusFinished {
				t.Errorf("the run is %s: %s", tr.finished.Status, tr.finished.Error)
			}
		})
	}
}

// A run whose program failed on such bytes says so.
func TestAnExactRunSaysWhyAProgramFailed(t *testing.T) {
	s := exactCountingStore(t)
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "printed"), []byte("caf\xe9"), 0o600); err != nil {
		t.Fatal(err)
	}
	wf := enginefixture.CompileBotText(t, "tool t:\n  command: \"cat printed >&2; exit 3\"\n\nworkflow w:\n  worktree: none\n  sandbox: none\n  entry: t\n  t -> done\n")
	if err := New(wf, s, toolsExecutor(t, wf, ws), WithWorkDir(ws), WithSandboxOverride("none")).Run(t.Context(), "failed", nil); err == nil {
		t.Fatal("fixture: the run did not fail")
	}
	failed := exactEvents(t, s, "failed")[store.EventRunFailed]
	if len(failed) != 1 {
		t.Fatalf("%d run_failed events, want 1", len(failed))
	}
	if said, _ := failed[0].Data["error"].(string); !strings.Contains(said, "caf\ufffd") {
		t.Errorf("the event says %q, want what the program printed", said)
	}
}

// pausedInteraction is what run id waits on, with the context its resume enters
// under.
func pausedInteraction(t *testing.T, s store.RunStore, id string) (context.Context, *store.Run, *store.Interaction) {
	t.Helper()
	bound, run, err := store.ObserveRun(context.Background(), s, id)
	if err != nil {
		t.Fatal(err)
	}
	requireBornExact(t, run)
	in, err := s.LoadInteraction(bound, id, run.Checkpoint.InteractionID)
	if err != nil {
		t.Fatal(err)
	}
	return bound, run, in
}

// A recovery pause quotes the error it waits on, whatever its bytes.
func TestAnExactRunPausesOnAnErrorThatIsNotText(t *testing.T) {
	s := exactCountingStore(t)
	exec := &flakyExecutor{target: "agent_a", failErr: &RuntimeError{Code: ErrCodeAuthFailed, Message: "refus\xe9", Hint: "cl\xe9"}, failures: 1}
	e := New(newRecoveryGateWorkflow(), s, exec, WithRecoveryDispatch(pauseForHumanOn(ErrCodeAuthFailed)))
	if err := e.Run(t.Context(), "recovery", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run = %v, want the recovery pause", err)
	}
	bound, _, in := pausedInteraction(t, s, "recovery")
	said, _ := in.Questions["last_error"].(string)
	details, _ := in.Questions["last_error_details"].(map[string]any)
	if !strings.Contains(said, "refus\ufffd") || details["hint"] != "cl\ufffd" {
		t.Errorf("the pause quotes %q", in.Questions)
	}
	if err := e.Resume(bound, "recovery", map[string]any{"acknowledge_recovery": "r\xe9gl\xe9"}); err != nil {
		t.Fatalf("Resume: %v", err)
	}
}

// rawInbox is a store whose inbox hands a message's bytes on as they were given,
// as a BSON string does.
type rawInbox struct {
	*countingRunStore
	text string
}

func (s *rawInbox) Unwrap() store.RunStore { return s.countingRunStore }

func (s *rawInbox) LoadPendingQueuedMessages(ctx context.Context, id string) ([]store.QueuedUserMessage, error) {
	msgs, err := s.countingRunStore.LoadPendingQueuedMessages(ctx, id)
	for i := range msgs {
		msgs[i].Text = s.text
	}
	return msgs, err
}

const branchBytesBot = `schema note:
  note: string

prompt ask:
  Go on?

router fan:
  mode: fan_out_all

agent before:
  model: "m"
  readonly: true

agent beside:
  model: "m"
  readonly: true

human h:
  interaction: human
  output: note
  instructions: ask

human join:
  interaction: human
  output: note
  instructions: ask
  await: best_effort

workflow w:
  worktree: none
  sandbox: none
  entry: fan
  fan -> before
  fan -> beside
  before -> h
  h -> join
  beside -> join
  join -> done
`

// A gate inside a branch quotes an operator's message and takes an answer, and
// the join after it lists the branch it goes on without: none of their bytes
// stops the run.
func TestAnExactRunsBranchesHoldTheirBytesAsText(t *testing.T) {
	s := &rawInbox{exactCountingStore(t), "press\xe9"}
	storetest.SetExactBirthsLedger(t, s, store.ExactBirthsApplied)
	exec := newStubExecutor()
	exec.on("beside", func(map[string]any) (map[string]any, error) { return nil, errors.New("rat\xe9") })
	e := New(enginefixture.CompileBotText(t, branchBytesBot), s, exec, append(numericContractOptions(t), WithOnNodeFinished(func(ctx context.Context, id, nodeID string, _ map[string]any) {
		if nodeID != "before" {
			return
		}
		if err := s.AppendQueuedMessage(ctx, id, store.QueuedUserMessage{ID: store.NewQueuedMessageID(), Text: "hurry"}); err != nil {
			t.Errorf("queue the operator's message: %v", err)
		}
	}))...)
	if err := e.Run(t.Context(), "branches", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run = %v, want the branch's gate", err)
	}
	bound, run, in := pausedInteraction(t, s, "branches")
	if run.Checkpoint.Parallel == nil || in.NodeID != "h" {
		t.Fatalf("scenario broken: the run waits on %s, want h inside its branch", in.NodeID)
	}
	if got := in.Questions[delegate.QueuedOperatorMessagesKey]; !reflect.DeepEqual(got, []any{"press\ufffd"}) {
		t.Errorf("the branch's gate quotes %q", got)
	}
	if err := e.Resume(bound, "branches", map[string]any{"note": "d\xe9j\xe0"}); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Resume = %v, want the join's own gate", err)
	}
	bound, run, in = pausedInteraction(t, s, "branches")
	if got := run.Checkpoint.Outputs["h"]["note"]; in.NodeID != "join" || got != "d\ufffdj\ufffd" {
		t.Errorf("the run waits on %s and the branch's answer is %q", in.NodeID, got)
	}
	failed, _ := run.Checkpoint.Outputs["join"]["_failed_branches"].([]any)
	if len(failed) != 1 || !strings.Contains(fmt.Sprint(failed[0]), "rat\ufffd") {
		t.Errorf("the checkpoint lists the failed branches %q", failed)
	}
	if err := e.Resume(bound, "branches", map[string]any{"note": "ok"}); err != nil {
		t.Fatalf("Resume past the join: %v", err)
	}
}

// A reply to a review gate, and the verdict that ends it, in another encoding.
func TestAReviewGateOfAnExactRunTakesAReplyThatIsNotText(t *testing.T) {
	s := exactCountingStore(t)
	e := New(minimalReviewWorkflow(), s, speakingCompanion{newStubExecutor()}, WithWorkDir(t.TempDir()))
	if err := e.Run(t.Context(), "reply", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("scenario broken: %v", err)
	}
	bound, _, _ := pausedInteraction(t, s, "reply")
	if err := e.Resume(bound, "reply", map[string]any{reviewActionKey: reviewActionReply, reviewReplyKey: "revu \xe0 moiti\xe9"}); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("the reply: %v, want the gate to ask again", err)
	}
	bound, _, in := pausedInteraction(t, s, "reply")
	asked := exactEvents(t, s, "reply")[store.EventHumanInputRequested]
	turns, _ := asked[len(asked)-1].Data["turns"].([]any)
	const said = "revu \ufffd moiti\ufffd"
	if len(asked) != 2 || len(in.Turns) != 3 || in.Turns[1].Content != said || len(turns) != 3 || turns[1].(map[string]any)["content"] != said {
		t.Errorf("%d pauses, dialogue %+v, last event %v; want the reply in both", len(asked), in.Turns, turns)
	}
	if err := e.Resume(bound, "reply", map[string]any{reviewActionKey: reviewActionRequestChanges, reviewMessageKey: "\xe9"}); err != nil {
		t.Fatalf("the verdict: %v", err)
	}
	if _, run, err := store.ObserveRun(context.Background(), s, "reply"); err != nil || run.Status != store.RunStatusFinished {
		t.Errorf("the run is %s (%v), want finished", run.Status, err)
	}
}

const askLabelBot = `agent ask:
  backend: claw
  model: "anthropic/claude-sonnet-4-6"
  interaction: human
  user: "Ask."

workflow w:
  worktree: none
  sandbox: none
  entry: ask
  ask -> done
`

// An agent's question whose option label is longer than its bound is asked.
func TestAnExactRunAsksAnOptionCutShort(t *testing.T) {
	s := exactCountingStore(t)
	wf := enginefixture.CompileBotText(t, askLabelBot)
	ws := t.TempDir()
	in, err := json.Marshal(map[string]any{"question": "Deploy?", "options": []any{
		map[string]any{"id": "y", "label": strings.Repeat("a", 199) + "é" + strings.Repeat("b", 20)},
		map[string]any{"id": "n", "label": "No"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	mock := &askMock{scripts: [][]api.StreamEvent{askToolUse("t1", "ask_user", string(in))}}
	reg := model.NewRegistry()
	reg.Register("anthropic", func(string) (api.APIClient, error) { return mock, nil })
	tr := tool.NewRegistry()
	if err := tool.RegisterAskUser(tr, nil); err != nil {
		t.Fatal(err)
	}
	if err := tool.RegisterClawTodo(tr); err != nil {
		t.Fatal(err)
	}
	br := delegate.NewRegistry()
	br.Register(delegate.BackendClaw, model.NewClawBackend(reg, model.EventHooks{}, model.RetryPolicy{MaxAttempts: 1}))
	exec := model.NewClawExecutor(reg, wf, model.WithWorkDir(ws), model.WithToolRegistry(tr),
		model.WithBackendRegistry(br), model.WithDefaultBackend(delegate.BackendClaw))
	t.Cleanup(func() { _ = exec.Close() })
	if err := New(wf, s, exec, WithWorkDir(ws), WithSandboxOverride("none")).Run(t.Context(), "ask", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("Run = %v, want the agent's question", err)
	}
	_, _, asked := pausedInteraction(t, s, "ask")
	questions, err := json.Marshal(asked.Questions)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(questions), strings.Repeat("a", 199)) || strings.Contains(string(questions), "\ufffd") {
		t.Errorf("the question asks %s, want the label cut before the character its bound splits", questions)
	}
}

// Every tool call of an Exact run ends in its events, whatever it printed.
func TestAnExactRunRecordsWhatItsToolsPrinted(t *testing.T) {
	s := exactCountingStore(t)
	e := New(minimalReviewWorkflow(), s, speakingCompanion{newStubExecutor()}, WithWorkDir(t.TempDir()))
	bound, born := bornLaunch(t, context.Background(), s, e, store.Run{ID: "tools"})
	requireBornExact(t, born)
	hooks := model.NewStoreEventHooks(bound, s, "tools", iterlog.Nop(), nil, nil)
	for _, c := range []struct{ id, printed, output, preview string }{
		{"short", "caf\xe9", "caf\ufffd", ""},
		{"binary", "\x89PNG\r\n\x1a\n\x00\xff", "\ufffdPNG\r\n\x1a\n\x00\ufffd", ""},
		{"long", strings.Repeat("a", 4095) + "é" + strings.Repeat("b", 900), "", strings.Repeat("a", 4095)},
		{"long-binary", strings.Repeat("\xe9", 5000), "", strings.Repeat("\ufffd", 4096)},
	} {
		hooks.OnToolCall("n", model.LLMToolCallInfo{ToolName: "bash", ToolUseID: c.id, Output: c.printed})
		i := slices.IndexFunc(exactEvents(t, s, "tools")[store.EventToolCalled], func(ev *store.Event) bool { return ev.Data["tool_use_id"] == c.id })
		if i < 0 {
			t.Errorf("%s: no tool_called event", c.id)
			continue
		}
		data := exactEvents(t, s, "tools")[store.EventToolCalled][i].Data
		if output, _ := data["output"].(string); output != c.output {
			t.Errorf("%s: the event holds the output %q, want %q", c.id, output, c.output)
		}
		if preview, _ := data["output_preview"].(string); preview != c.preview {
			t.Errorf("%s: the event holds a preview of %d bytes, want %d", c.id, len(preview), len(c.preview))
		}
	}
}

// An asynchronous question is answered in another encoding.
func TestAnExactRunTakesAnAsyncAnswerThatIsNotText(t *testing.T) {
	s := exactCountingStore(t)
	e := New(minimalReviewWorkflow(), s, speakingCompanion{newStubExecutor()}, WithWorkDir(t.TempDir()))
	bound, born := bornLaunch(t, context.Background(), s, e, store.Run{ID: "async"})
	requireBornExact(t, born)
	question := &store.Interaction{ID: "async_n_async_1", RunID: "async", NodeID: "n", Kind: store.InteractionKindAsync, Questions: map[string]any{delegate.AskUserQuestionKey: "Which?"}}
	if err := s.WriteInteraction(bound, question); err != nil {
		t.Fatal(err)
	}
	answered, delivered, err := model.RecordAsyncAnswer(bound, s, nil, "async", question.ID, "caf\xe9")
	if err != nil {
		t.Fatalf("the answer is refused: %v", err)
	}
	recorded := exactEvents(t, s, "async")[store.EventInteractionAnswered]
	if len(recorded) != 1 || recorded[0].Data["answer"] != "caf\ufffd" {
		t.Errorf("the events hold %v", recorded)
	}
	if answered.Answers[delegate.AskUserQuestionKey] != "caf\ufffd" || !strings.Contains(delivered, "caf\ufffd") {
		t.Errorf("the interaction holds %q and the node is told %q", answered.Answers, delivered)
	}
}

// hostMessage and hostRun have the shapes pkg/server hands over in process: a
// message of a chat's history, and the run an assistant's watch reports.
type hostMessage struct {
	Role string `json:"role"`
	Text string `json:"text"`
	Seq  int64  `json:"seq,omitempty"`
}

type hostRun struct {
	ID     string          `json:"id"`
	Status store.RunStatus `json:"status"`
	At     time.Time       `json:"at"`
}

const hostedChatBot = `schema turn:
  message: string

prompt ask:
  What next?

human chat:
  interaction: human
  instructions: ask

tool t:
  command: "printf ok"

workflow w:
  worktree: none
  sandbox: none
  entry: chat
  chat -> t
  t -> chat as talk(5)
`

// The Go values a host hands over with an answer are the JSON a queue would
// have carried of them: an Exact run records them, and its next turn is
// answered like the first.
func TestAnExactRunReadsTheGoValuesItsHostHandsOver(t *testing.T) {
	at := time.Date(2026, 6, 23, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name          string
		answers, host map[string]any
		want          string
	}{
		{"a chat's history", map[string]any{"message": "go"}, map[string]any{"history": []hostMessage{{"assistant", "caf\xe9?", 4}}}, "\"history\":[{\"role\":\"assistant\",\"seq\":4,\"text\":\"caf\ufffd?\"}]"},
		{"a watch's report", map[string]any{"message": "go", "report": &hostRun{ID: "r1", Status: store.RunStatusFailed, At: at}}, nil, `"report":{"at":"2026-06-23T12:00:00Z","id":"r1","status":"failed"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := exactCountingStore(t)
			ws := t.TempDir()
			wf := enginefixture.CompileBotText(t, hostedChatBot)
			build := func() *Engine {
				return New(wf, s, toolsExecutor(t, wf, ws), WithWorkDir(ws), WithSandboxOverride("none"))
			}
			if err := build().Run(t.Context(), "chat", nil); !errors.Is(err, ErrRunPaused) {
				t.Fatalf("scenario broken: %v", err)
			}
			for turn := 1; turn <= 2; turn++ {
				bound, _, err := store.ObserveRun(context.Background(), s, "chat")
				if err != nil {
					t.Fatal(err)
				}
				if err := build().ResumeWithHostInputs(bound, "chat", c.answers, c.host); !errors.Is(err, ErrRunPaused) {
					t.Fatalf("turn %d: %v, want the chat paused for its next answer", turn, err)
				}
				_, run, err := store.ObserveRun(context.Background(), s, "chat")
				if err != nil {
					t.Fatal(err)
				}
				if run.Status != store.RunStatusPausedWaitingHuman || run.Checkpoint == nil {
					t.Fatalf("turn %d leaves the run %s, checkpoint %v", turn, run.Status, run.Checkpoint)
				}
				out, err := json.Marshal(run.Checkpoint.Outputs["chat"])
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(out), c.want) {
					t.Errorf("turn %d records %s, want %s", turn, out, c.want)
				}
			}
		})
	}
}
