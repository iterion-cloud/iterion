package cli_test

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/clitest"
	"github.com/iterion-cloud/iterion/internal/detecttest"
	"github.com/iterion-cloud/iterion/pkg/cli"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const cliGatewayModel = "openai_compatible/scaleway/deepseek-v4.1-flash"

func cliOverrideBot(t *testing.T, route string) string {
	t.Helper()
	src := strings.Replace(minimalWorkflow, `  model: "test-model"`, "  backend: \"claw\"\n"+route, 1)
	src = strings.Replace(src, "  entry: reviewer", "  worktree: none\n  repo_devbox: off\n  entry: reviewer", 1)
	return writeFixture(t, t.TempDir(), "review.bot", src)
}

const cliVendorRoute = `  model: "anthropic/claude-opus-5"
  provider: "anthropic"`

func requireCLIOverrideRefusal(t *testing.T, err error, want ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected a refusal before executing the run")
	}
	for _, part := range want {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("refusal %q does not name %q", err, part)
		}
	}
}

// An injected executor deliberately bypasses the dispatcher's build checks.
// A refusal here must come from the CLI before the run is even born.
func TestCLIOverrideScreenRun(t *testing.T) {
	detecttest.StageClaudeCodeHost(t)
	for _, tc := range []struct {
		name, route            string
		models, backends, want []string
		vars                   map[string]string
	}{
		{
			name: "model against vendor hint", route: cliVendorRoute,
			models: []string{"reviewer=" + cliGatewayModel},
			want:   []string{"--model", "reviewer", "anthropic", "names another wire"},
		},
		{
			name: "model against resolved provider",
			route: `  model: "anthropic/claude-opus-5"
  provider: "{{vars.description}}"`,
			vars:   map[string]string{"description": "anthropic"},
			models: []string{"reviewer=" + cliGatewayModel},
			want:   []string{"--model", "reviewer", "{{vars.description}}"},
		},
		{
			name: "backend against enabled gateway fallback", route: `  model: "anthropic/claude-opus-5"
  fallbacks:
    rescue:
      when: "vars.description == 'rescue'"
      model: "` + cliGatewayModel + `"`,
			vars:     map[string]string{"description": "rescue"},
			backends: []string{"reviewer#rescue=claude_code"},
			want:     []string{"--backend", "reviewer#rescue", "claude_code", "claw"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p, _ := clitest.NewTestPrinter(cli.OutputHuman)
			const id = "refused-launch"
			err := cli.RunRun(t.Context(), cli.RunOptions{
				File: cliOverrideBot(t, tc.route), RunID: id, StoreDir: dir,
				Executor: &approveExecutor{}, Sandbox: noSandbox,
				ModelFor: tc.models, BackendFor: tc.backends, Vars: tc.vars,
			}, p)
			requireCLIOverrideRefusal(t, err, tc.want...)
			if strings.Contains(tc.route, "{{vars.description}}") && strings.Contains(err.Error(), tc.vars["description"]) {
				t.Fatal("refusal exposed a resolved CLI input")
			}
			st, err := store.New(dir)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.LoadRun(t.Context(), id); !errors.Is(err, store.ErrRunNotFound) {
				t.Fatalf("refusal should leave no run, got %v", err)
			}
		})
	}
}

func TestCLIOverrideScreenValidGatewayRun(t *testing.T) {
	detecttest.StageClaudeCodeHost(t)
	p, _ := clitest.NewTestPrinter(cli.OutputHuman)
	if err := cli.RunRun(t.Context(), cli.RunOptions{
		File: cliOverrideBot(t, `  model: "anthropic/claude-opus-5"`), StoreDir: t.TempDir(),
		Executor: &approveExecutor{}, Sandbox: noSandbox,
		ModelFor: []string{"reviewer=" + cliGatewayModel}, BackendFor: []string{"reviewer=claw"},
	}, p); err != nil {
		t.Fatal(err)
	}
}

// A run recorded before the launch check can carry an impossible combination.
// Name the offending field's source, and let an attempt replace that field.
func TestCLIOverrideScreenResume(t *testing.T) {
	detecttest.StageClaudeCodeHost(t)
	hermeticSandbox(t)
	path := cliOverrideBot(t, cliVendorRoute)
	for _, from := range []string{"--model", "recorded"} {
		t.Run(from, func(t *testing.T) {
			dir := t.TempDir()
			st, err := store.New(dir)
			if err != nil {
				t.Fatal(err)
			}
			const id = "paused-run"
			r := &store.Run{ID: id, Status: store.RunStatusPausedOperator}
			opts := cli.ResumeOptions{RunID: id, StoreDir: dir, Executor: &approveExecutor{}}
			if from == "recorded" {
				r.ModelOverrides = []store.RunModelOverride{{Selector: "reviewer", Model: cliGatewayModel}}
			} else {
				opts.ModelFor = []string{"reviewer=" + cliGatewayModel}
			}
			if err := st.SaveRun(t.Context(), r); err != nil {
				t.Fatal(err)
			}
			if err := st.SaveCheckpoint(t.Context(), id, &store.Checkpoint{NodeID: "reviewer"}); err != nil {
				t.Fatal(err)
			}
			p, _ := clitest.NewTestPrinter(cli.OutputHuman)
			err = cli.RunResumeWithFile(t.Context(), path, opts, p)
			requireCLIOverrideRefusal(t, err, from, "reviewer", "anthropic", "names another wire")
			if got, err := st.LoadRun(t.Context(), id); err != nil || got.Status != r.Status || len(got.Attempts) != 0 {
				t.Fatalf("refusal must leave the paused run untouched, load error %v", err)
			}

			// A fresh glob outranks even an exact selector on the run.
			opts.ModelFor = []string{"*=anthropic/claude-sonnet-4-5"}
			if err := cli.RunResumeWithFile(t.Context(), path, opts, p); err != nil {
				t.Fatalf("resume with a valid replacement: %v", err)
			}
		})
	}
}

// The selector reaches only the child. Screen it against that bot before
// even its first tool runs, and warn about the root miss only once.
func TestCLIOverrideScreenSubbot(t *testing.T) {
	detecttest.StageClaudeCodeHost(t)
	tr := newLaunchRowsTree(t)
	src, err := os.ReadFile(tr.childPath)
	if err != nil {
		t.Fatal(err)
	}
	child := strings.Replace(string(src), `  model: "claude-sonnet-4-5"`, cliVendorRoute, 1)
	if err := os.WriteFile(tr.childPath, []byte(child), 0o644); err != nil {
		t.Fatal(err)
	}
	const id = "refused-child"
	p, out := clitest.NewTestPrinter(cli.OutputHuman)
	err = cli.RunRun(t.Context(), cli.RunOptions{
		File: tr.parentPath, RunID: id, StoreDir: tr.storeDir,
		ModelFor: []string{"act=" + cliGatewayModel},
	}, p)
	requireCLIOverrideRefusal(t, err, "child.bot", "--model", "act", "anthropic", "names another wire")
	if len(tr.load(t, id).SubbotChildren) != 0 {
		t.Error("the rejected child was recorded")
	}
	if n := strings.Count(out.String(), `the launch's own override row "act"`); n != 1 {
		t.Errorf("got %d warnings about the root miss, want one", n)
	}
}
