package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
)

// forkRefusalHelperEnv makes this test binary the runner of
// TestTheSandboxRunnerRelaysAForkReplayRefusalTyped.
const forkRefusalHelperEnv = "CLAW_RUNNER_FORK_REFUSAL_HELPER"

// TestClawRunnerForkRefusalHelperProcess is the sandboxed runner of the
// crossing below: the real runClawRunner on this process's stdio, exiting as
// the iterion binary does on a command's error. A no-op in a normal test run.
func TestClawRunnerForkRefusalHelperProcess(t *testing.T) {
	if os.Getenv(forkRefusalHelperEnv) != "1" {
		t.Skip("helper process")
	}
	if err := runClawRunner(context.Background(), os.Stdin, os.Stdout, os.Stderr); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// forkRefusalRunnerSandbox is the sandbox double of the crossing: its runner
// is this test binary re-executed as TestClawRunnerForkRefusalHelperProcess,
// under an environment that holds no credential, so no model call could
// spend anything.
type forkRefusalRunnerSandbox struct{ home string }

func (forkRefusalRunnerSandbox) Driver() string { return "fork-refusal-runner-double" }
func (s forkRefusalRunnerSandbox) Command(ctx context.Context, argv []string, _ sandbox.ExecOpts) *exec.Cmd {
	if n := len(argv); n < 2 || argv[n-2] != "iterion" || argv[n-1] != "__claw-runner" {
		return exec.CommandContext(ctx, "false")
	}
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestClawRunnerForkRefusalHelperProcess$") // #nosec G204 -- the test binary itself
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + s.home, "TMPDIR=" + s.home, forkRefusalHelperEnv + "=1"}
	return cmd
}
func (forkRefusalRunnerSandbox) Exec(context.Context, []string, sandbox.ExecOpts) (sandbox.ExecResult, error) {
	return sandbox.ExecResult{}, nil
}
func (forkRefusalRunnerSandbox) Cleanup(context.Context) error { return nil }

// A sandboxed node's fork replay is refused by the runner in the container,
// and the refusal reaches the engine typed: the crossing is the real
// launcher (model.ClawBackend) and the real runner (runClawRunner, this test
// binary re-executed), and the error the launcher returns classifies
// RESUME_INVALID, as the in-process refusal does. A runner's other refusal
// stays what it was.
func TestTheSandboxRunnerRelaysAForkReplayRefusalTyped(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	prompt := api.Message{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "Write the notes."}}}
	call := api.Message{Role: "assistant", Content: []api.ContentBlock{{Type: "tool_use", ID: "toolu_1", Name: "write_file", Input: map[string]any{"path": "a.txt"}}}}
	result := api.Message{Role: "user", Content: []api.ContentBlock{api.ToolResult{ToolUseID: "toolu_1", Content: "wrote a.txt"}.ToContentBlock()}}
	answer := api.Message{Role: "assistant", Content: []api.ContentBlock{{Type: "text", Text: "done"}}}
	for _, tc := range []struct {
		name         string
		conversation []api.Message
		tools        []delegate.ToolDef
		refusal      string
		kind         model.ForkReplayRefusalKind
	}{
		{"the pinned conversation does not replay", []api.Message{prompt, call, result, answer}, nil, "does not replay as is", model.ForkReplayConversation},
		{"the node holds the command tool", []api.Message{prompt, call, result}, []delegate.ToolDef{{Name: "command"}}, "cannot carry the workspace command narrowing", model.ForkReplayCommandTool},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.conversation)
			if err != nil {
				t.Fatal(err)
			}
			b := model.NewClawBackend(model.NewRegistry(), model.EventHooks{}, model.RetryPolicy{MaxAttempts: 1})
			_, err = b.Execute(context.Background(), delegate.Task{
				NodeID: "work", Model: "anthropic/claude-sonnet-4-6", UserPrompt: "not sent", WorkDir: t.TempDir(),
				ResumeConversation: raw, ToolDefs: tc.tools, HasTools: len(tc.tools) > 0,
				Sandbox: forkRefusalRunnerSandbox{home: t.TempDir()},
			})
			if err == nil || !strings.Contains(err.Error(), tc.refusal) {
				t.Fatalf("the crossing answered %v, want the runner's refusal naming %q", err, tc.refusal)
			}
			if got := model.ForkReplayRefusalKindOf(err); got != tc.kind {
				t.Errorf("the refusal crossed with kind %q, want %q: %v", got, tc.kind, err)
			}
			if got := runtime.ClassifyError(err); got != runtime.ErrCodeResumeInvalid {
				t.Errorf("the crossed refusal classifies %s, want %s", got, runtime.ErrCodeResumeInvalid)
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Errorf("the crossing's error %v does not carry the runner's exit status 1", err)
			}
		})
	}
	t.Run("another refusal of the runner", func(t *testing.T) {
		b := model.NewClawBackend(model.NewRegistry(), model.EventHooks{}, model.RetryPolicy{MaxAttempts: 1})
		_, err := b.Execute(context.Background(), delegate.Task{
			NodeID: "n", Model: "test/test-model", UserPrompt: "go", WorkDir: t.TempDir(),
			Sandbox: refusingRunnerSandbox{},
		})
		if err == nil || !strings.Contains(err.Error(), "workspace trust mismatch") {
			t.Fatalf("the crossing answered %v, want the runner's own refusal", err)
		}
		if model.IsForkReplayRefusal(err) || runtime.ClassifyError(err) == runtime.ErrCodeResumeInvalid {
			t.Errorf("a runner refusal that is no fork refusal crossed as one: %v", err)
		}
	})
}

// The runner's half of the crossing: the result envelope carries the kind
// beside the refusal's text, and only for a refusal.
func TestClawRunnerResultFlagsAForkReplayRefusal(t *testing.T) {
	refusal := &model.ForkReplayRefusal{Kind: model.ForkReplayCommandTool, Err: errors.New(`claw backend: node "work": ` + model.ErrForkReplayDropsCommandNarrowing.Error())}
	for _, tc := range []struct {
		name string
		err  error
		want model.ForkReplayRefusalKind
	}{
		{"a refusal", refusal, model.ForkReplayCommandTool},
		{"a wrapped refusal", errors.Join(errors.New("claw backend"), refusal), model.ForkReplayCommandTool},
		{"its words without the type", errors.New(refusal.Error()), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := json.Marshal(clawRunnerResult(delegate.Result{}, tc.err))
			if err != nil {
				t.Fatal(err)
			}
			var crossed delegate.IOResult
			if err := json.Unmarshal(encoded, &crossed); err != nil {
				t.Fatal(err)
			}
			if crossed.ForkReplayRefusal != string(tc.want) || crossed.Error != tc.err.Error() {
				t.Errorf("crossed %s, want fork_replay_refusal=%q beside the error", encoded, tc.want)
			}
		})
	}
}
