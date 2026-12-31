package cloudpublisher

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// fakeGitHubPAT is shaped like a classic GitHub personal access token and
// is no token at all.
var fakeGitHubPAT = "ghp_" + strings.Repeat("A1b2", 9)

// launchVarTokenFixture is a publisher over a filesystem store whose
// workflow declares one string var, `note`.
func launchVarTokenFixture(t *testing.T) (*Publisher, *store.FilesystemRunStore, *[]*queue.RunMessage, *ir.Workflow) {
	t.Helper()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	published := &[]*queue.RunMessage{}
	p := &Publisher{
		store: st,
		publishRun: func(_ context.Context, msg *queue.RunMessage) error {
			*published = append(*published, msg)
			return nil
		},
	}
	wf := &ir.Workflow{Name: "notes", Vars: map[string]*ir.Var{"note": {Name: "note", Type: ir.VarString}}}
	return p, st, published, wf
}

func assertLaunchVarTokenRefusal(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrRunForgeCredentialRefused) || !errors.Is(err, connection.ErrRunValueForgeToken) {
		t.Fatalf("err = %v, want a refusal wrapping ErrRunForgeCredentialRefused and connection.ErrRunValueForgeToken", err)
	}
	if !strings.Contains(err.Error(), `launch var "note"`) || !strings.Contains(err.Error(), "GitHub-issued token (ghp_…)") {
		t.Fatalf("refusal = %q, want it to name the var and the token kind", err)
	}
	if strings.Contains(err.Error(), fakeGitHubPAT) {
		t.Fatalf("refusal echoes the token value: %q", err)
	}
}

// A launch var carrying a GitHub token is refused at the launch, before the
// run document exists or anything is queued; the same launch with a plain
// value is admitted.
func TestSubmitLaunch_RefusesALaunchVarCarryingAForgeToken(t *testing.T) {
	p, st, published, wf := launchVarTokenFixture(t)
	ctx := store.WithIdentity(context.Background(), "team", "user")
	spec := runview.LaunchSpec{
		FilePath: "notes.bot",
		Source:   "workflow notes:\n  start -> done\n",
		Vars:     map[string]string{"note": "push with " + fakeGitHubPAT + " please"},
	}
	_, err := p.SubmitLaunch(ctx, "run-token", spec, wf, &runview.CompiledSource{Hash: "hash"})
	assertLaunchVarTokenRefusal(t, err)
	if len(*published) != 0 {
		t.Fatalf("a refused launch published %d message(s)", len(*published))
	}
	if _, lerr := st.LoadRun(ctx, "run-token"); lerr == nil {
		t.Fatal("a refused launch left a run document behind")
	}

	spec.Vars = map[string]string{"note": "a plain note"}
	if _, err := p.SubmitLaunch(ctx, "run-plain", spec, wf, &runview.CompiledSource{Hash: "hash"}); err != nil {
		t.Fatalf("SubmitLaunch with a plain var = %v, want nil", err)
	}
	if len(*published) != 1 {
		t.Fatalf("published %d message(s), want 1", len(*published))
	}
}

// A run's stored inputs are judged on every resume: a value a fork supplied,
// or one stored before the launch judged it, never reaches the runner.
func TestSubmitResume_RefusesStoredInputsCarryingAForgeToken(t *testing.T) {
	p, st, published, wf := launchVarTokenFixture(t)
	ctx := store.WithIdentity(context.Background(), "team", "user")
	spec := runview.LaunchSpec{
		FilePath: "notes.bot",
		Source:   "workflow notes:\n  start -> done\n",
		Vars:     map[string]string{"note": "a plain note"},
	}
	if _, err := p.SubmitLaunch(ctx, "run-resume", spec, wf, &runview.CompiledSource{Hash: "hash"}); err != nil {
		t.Fatalf("SubmitLaunch: %v", err)
	}
	run, err := st.LoadRun(ctx, "run-resume")
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	run.Inputs["note"] = fakeGitHubPAT
	run.Status = store.RunStatusFailedResumable
	if err := st.SaveRun(ctx, run); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	err = p.SubmitResume(ctx, runview.ResumeSpec{RunID: "run-resume", Source: spec.Source}, wf, &runview.CompiledSource{Hash: "hash"})
	assertLaunchVarTokenRefusal(t, err)
	if len(*published) != 1 {
		t.Fatalf("published %d message(s), want only the launch's", len(*published))
	}
}

// A value that is not text is judged as its JSON encoding: a token inside a
// structured value is found too.
func TestRefuseLaunchVarForgeTokens_JudgesAStructuredValue(t *testing.T) {
	err := refuseLaunchVarForgeTokens("run-json", map[string]any{
		"note": map[string]any{"tokens": []any{"plain", fakeGitHubPAT}},
	})
	assertLaunchVarTokenRefusal(t, err)
	if err := refuseLaunchVarForgeTokens("run-json", map[string]any{"note": map[string]any{"n": 3}, "other": nil}); err != nil {
		t.Fatalf("a structured value with no token = %v, want nil", err)
	}
}
