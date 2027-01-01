package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Text that is not UTF-8 (ADR-181). A program prints what bytes it likes, and an
// operator answers from a terminal of any encoding. A record holds U+FFFD for
// each byte that starts no UTF-8 sequence, whatever the run's format. Under the
// legacy contract a live value keeps the bytes until a resume reads the record;
// under the exact one it is the record's text from the start.

// printedBot runs node t, declared by decl, then pauses at a gate that quotes
// what t printed. The answer is the gate's output, which the node after it
// reads, and a published artifact.
func printedBot(decl string) string {
	return `schema printed:
  result: string

schema note:
  note: string

prompt ask:
  Go on?

` + decl + `
human h:
  interaction: human
  output: note
  instructions: ask
  publish: answer

compute after:
  output: note
  expr:
    note: "outputs.h.note"

workflow w:
  worktree: none
  sandbox: none
  entry: t
  t -> h with { said: "{{outputs.t.result}}" }
  h -> after
  after -> done
`
}

// printedChildBot is the child of a t that is a sub-bot.
const printedChildBot = `tool c:
  command: "cat printed"

workflow c:
  worktree: none
  sandbox: none
  entry: c
  c -> done
`

// printedTrace is what one run of printedBot showed: the outputs its nodes
// handed on, the run at its gate, its events, and what the store holds of the
// gate once answered.
type printedTrace struct {
	mu       sync.Mutex
	live     map[string]map[string]any
	paused   *store.Run
	finished *store.Run
	events   map[store.EventType][]*store.Event
	gate     *store.Interaction
	artifact *store.Artifact
}

func (tr *printedTrace) nodeFinished(_ context.Context, _, nodeID string, out map[string]any) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.live[nodeID] = out
}

// finish is the output nodeID's node_finished event carries, without what the
// engine adds under an underscore.
func (tr *printedTrace) finish(t *testing.T, nodeID string) map[string]any {
	t.Helper()
	for _, ev := range tr.events[store.EventNodeFinished] {
		if ev.NodeID == nodeID {
			out, _ := ev.Data["output"].(map[string]any)
			return ownFields(out)
		}
	}
	t.Fatalf("no node_finished event of %s", nodeID)
	return nil
}

// ownFields is out without the fields the engine adds (`_verified_action`).
func ownFields(out map[string]any) map[string]any {
	own := map[string]any{}
	for name, value := range out {
		if !strings.HasPrefix(name, "_") {
			own[name] = value
		}
	}
	return own
}

// toolsExecutor runs wf's tool nodes in ws, as production does.
func toolsExecutor(t *testing.T, wf *ir.Workflow, ws string) NodeExecutor {
	t.Helper()
	exec := model.NewClawExecutor(model.NewRegistry(), wf, model.WithWorkDir(ws), model.WithToolRegistry(tool.NewRegistry()), model.WithBackendRegistry(delegate.NewRegistry()))
	t.Cleanup(func() { _ = exec.Close() })
	return exec
}

// runPrinted launches printedBot(decl) on s, whose policy gives the run its
// format, in a workspace whose file `printed` holds printed, and answers its
// gate with answer.
func runPrinted(t *testing.T, s store.RunStore, runID, decl, printed, answer string) *printedTrace {
	t.Helper()
	bg := context.Background()
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "printed"), []byte(printed), 0o600); err != nil {
		t.Fatal(err)
	}
	wf, child := enginefixture.CompileBotText(t, printedBot(decl)), enginefixture.CompileBotText(t, printedChildBot)
	tr := &printedTrace{live: map[string]map[string]any{}, events: map[store.EventType][]*store.Event{}}
	opts := []EngineOption{WithLogger(iterlog.Nop()), WithWorkDir(ws), WithSandboxOverride("none")}
	runner := func(ctx context.Context, req SubbotRequest) (map[string]any, error) {
		return runChild(ctx, s, toolsExecutor(t, child, ws), child, req, opts)
	}
	e := New(wf, s, toolsExecutor(t, wf, ws), append(opts, WithSubbotRunner(runner), WithOnNodeFinished(tr.nodeFinished))...)
	if err := e.Run(bg, runID, nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("the launch of %s = %v, want a pause at its gate", runID, err)
	}
	bound, paused, err := store.ObserveRun(bg, s, runID)
	if err != nil {
		t.Fatal(err)
	}
	tr.paused = paused
	if err := e.Resume(bound, runID, map[string]any{"note": answer}); err != nil {
		t.Fatalf("the answer to %s's gate: %v", runID, err)
	}
	if _, tr.finished, err = store.ObserveRun(bg, s, runID); err != nil {
		t.Fatal(err)
	}
	events, err := s.LoadEvents(bound, runID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		tr.events[ev.Type] = append(tr.events[ev.Type], ev)
	}
	if tr.gate, err = s.LoadInteraction(bound, runID, paused.Checkpoint.InteractionID); err != nil {
		t.Fatal(err)
	}
	if tr.artifact, err = s.LoadArtifact(bound, runID, "h", 0); err != nil {
		t.Fatal(err)
	}
	return tr
}

const printsAFile = "tool t:\n  command: \"cat printed\"\n"

// A legacy run's live values keep the bytes they were given; what its records
// hold reads U+FFFD.
func TestALegacyRunKeepsItsBytes(t *testing.T) {
	t.Parallel()
	const printed, answer = "caf\xe9 \xff\xfe", "d\xe9j\xe0 vu"
	tr := runPrinted(t, tmpStore(t), "bytes-legacy", printsAFile, printed, answer)
	if tr.paused.FormatVersion > int(store.LegacyValueFormat) {
		t.Fatalf("fixture: run born format %d, want legacy", tr.paused.FormatVersion)
	}
	if got := tr.live["t"]["result"]; got != printed {
		t.Errorf("the nodes after t read %q, want the bytes it printed", got)
	}
	if got := tr.live["after"]["note"]; got != answer {
		t.Errorf("the node after the gate reads %q, want the bytes of the answer", got)
	}
	if got := tr.paused.Checkpoint.Outputs["t"]["result"]; got != "caf\ufffd \ufffd\ufffd" {
		t.Errorf("the checkpoint holds %q", got)
	}
	if got := tr.finish(t, "t")["result"]; got != "caf\ufffd \ufffd\ufffd" {
		t.Errorf("the event holds %q", got)
	}
	if got := tr.gate.Answers["note"]; got != "d\ufffdj\ufffd vu" || tr.finished.Status != store.RunStatusFinished {
		t.Errorf("the gate holds the answer %q and the run is %s, want finished", got, tr.finished.Status)
	}
}

func TestTheValueContractReadsText(t *testing.T) {
	t.Parallel()
	given := func() map[string]any {
		return map[string]any{"caf\xe9": "\xff", "deep": []any{map[string]any{"k": "\xe9"}}, "n": json.Number("1.10")}
	}
	exact, legacy, values := valueContract{exact: true}, valueContract{}, given()
	if got, want := exact.texts(values), (map[string]any{"caf\ufffd": "\ufffd", "deep": []any{map[string]any{"k": "\ufffd"}}, "n": json.Number("1.10")}); !reflect.DeepEqual(got, want) {
		t.Errorf("the exact contract reads %q, want %q", got, want)
	}
	if !reflect.DeepEqual(values, given()) {
		t.Errorf("the caller's map now holds %q", values)
	}
	if got := legacy.texts(values); !reflect.DeepEqual(got, given()) {
		t.Errorf("the legacy contract reads %q, want the bytes", got)
	}
	if got := exact.texts(nil); got != nil {
		t.Errorf("the exact contract reads no values as %v", got)
	}
	if got := [2]string{exact.text("caf\xe9"), legacy.text("caf\xe9")}; got != [2]string{"caf\ufffd", "caf\xe9"} {
		t.Errorf("the contracts read %q", got)
	}
}

// oneAttachment is a store whose runs hold one attachment.
type oneAttachment struct{ store.RunStore }

func (oneAttachment) ListAttachments(context.Context, string) ([]store.AttachmentRecord, error) {
	return []store.AttachmentRecord{{Name: "gate.music", OriginalFilename: "track.mp3", StorageRef: "ref"}}, nil
}

// The path of an attachment, named by a reference or resolved in an operator's
// file answer, follows its run's contract.
func TestAnAttachmentsPathFollowsTheValueContract(t *testing.T) {
	t.Parallel()
	for format, dir := range map[store.ValueFormat]string{store.LegacyValueFormat: "/caf\xe9", store.ExactValueFormat: "/caf\ufffd"} {
		e, rs := attachmentScope(t)
		rs.values = valueContract{exact: format == store.ExactValueFormat}
		spec := rs.attachments["spec"]
		spec.Path = "/caf\xe9/spec.md"
		rs.attachments["spec"] = spec
		if got := e.resolveRef(refsOf(t, "{{attachments.spec.path}}")[0], rs.scope()); got != dir+"/spec.md" {
			t.Errorf("format %d: the reference reads %q", format, got)
		}
		ctx, err := store.WithRunValueFormat(t.Context(), store.RunValueFormat{RunID: "att", Format: format})
		if err != nil {
			t.Fatal(err)
		}
		answers := map[string]any{"music": map[string]any{answerAttachmentKey: "gate.music"}}
		(&Engine{store: oneAttachment{}, sandboxSettled: true, attachmentsContainerDir: "/caf\xe9"}).resolveFileAnswers(ctx, "att", answers)
		if got := answers["music"].(map[string]any)["path"]; got != dir+"/gate.music/track.mp3" {
			t.Errorf("format %d: the file answer's path is %q", format, got)
		}
	}
}

// The diff a review companion reads, and the event that quotes it, ends on a
// character wherever its bound falls.
func TestAReviewDiffIsCutOnACharacter(t *testing.T) {
	repo, base := initBareishRepo(t)
	for shift := range utf8.UTFMax {
		head := addCommit(t, repo, "guide.md", strings.Repeat("x", shift)+strings.Repeat("😀", 5000)+"\n", "guide")
		if diff := reviewDiffContext(repo, base, head); !strings.HasSuffix(diff, "😀\n… (diff truncated)") {
			t.Errorf("shift %d: the diff ends on %q", shift, diff[max(0, len(diff)-32):])
		}
	}
}
