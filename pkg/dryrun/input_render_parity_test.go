package dryrun

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

type feedbackBackend struct {
	prompts []string
}

func (b *feedbackBackend) Execute(_ context.Context, task delegate.Task) (delegate.Result, error) {
	b.prompts = append(b.prompts, task.UserPrompt)
	return delegate.Result{Output: map[string]any{"notes": "revise"}}, nil
}

// The same compiled bot goes through validate --exec and the real executor.
// Only the back-edge delivers notes, even though start also outputs that field.
func TestUnmappedInputRendersEmptyUntilTheBackEdgeMapsIt(t *testing.T) {
	wf := compileBot(t, `schema feedback:
  notes: string

compute start:
  output: feedback
  expr:
    notes: "'not mapped'"

prompt instructions:
  Notes=[{{input.notes}}] / [{{ !  input.notes }}]

agent draft:
  backend: claw
  model: "test/test-model"
  input: feedback
  user: instructions
  output: feedback

workflow edit:
  worktree: none
  sandbox: none
  entry: start
  start -> draft
  draft -> draft as again(1) with { notes: "{{outputs.draft.notes}}" }
  draft -> done
`)
	report, err := Run(t.Context(), wf, Options{})
	if err != nil {
		t.Fatal(err)
	}
	found := findingsOf(report, KindUnmappedOnPath)
	if !report.Clean() || len(found) != 2 || found[0].Node != "draft" || found[1].Node != "draft" ||
		!strings.Contains(found[0].Detail+found[1].Detail, "{{input.notes}}") {
		t.Errorf("want path-only warnings for draft's notes:\n%s", report.Render())
	}

	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	backend := &feedbackBackend{}
	reg := delegate.NewRegistry()
	reg.Register(delegate.BackendClaw, backend)
	exec := model.NewClawExecutor(model.NewRegistry(), wf, model.WithBackendRegistry(reg), model.WithWorkDir(dir))
	eng := runtime.New(wf, st, exec, runtime.WithWorkDir(dir))
	if err := eng.Run(t.Context(), "run-feedback", nil); err != nil {
		t.Fatal(err)
	}
	if want := []string{"Notes=[] / []", "Notes=[revise] / [revise]"}; !slices.Equal(backend.prompts, want) {
		t.Fatalf("user prompts = %q, want %q", backend.prompts, want)
	}
}
