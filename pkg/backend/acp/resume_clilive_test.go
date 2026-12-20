//go:build clilive

package acp_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acprunnertest"
	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestClaudeACPPauseOnDisk(t *testing.T) {
	node, adapter, cli := acprunnertest.Binaries(t, os.Getenv("ITERION_ACP_CLAUDE_ADAPTER"), os.Getenv("ITERION_ACP_CLAUDE_CLI"))
	testPauseOnDisk(t, acp.ClaudeProvider, node, adapter, cli, acp.Receipt{Model: acprunnertest.ClaudeModel, Input: 10, Output: 3}, false)
}

func TestCodexACPPauseOnDisk(t *testing.T) {
	node, adapter, cli := acprunnertest.Binaries(t, os.Getenv("ITERION_ACP_CODEX_ADAPTER"), os.Getenv("ITERION_ACP_CODEX_CLI"))
	testPauseOnDisk(t, acp.CodexProvider, node, adapter, cli, acp.Receipt{Model: acprunnertest.CodexModel, Input: 9, CacheRead: 2, Output: 5, Thinking: 1}, false)
}

// Every decision goes through the pinned CLI. The first executes a read
// and asks a question in the same batch. After a restart only the saved
// conversation can carry the first file's content into the new workspace.
func testPauseOnDisk(t *testing.T, provider func(acp.Provision) acp.TurnProvider, node, adapter, cli string, receipt acp.Receipt, isolated bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	const id = "acp-disk"
	root := t.TempDir()
	var reads, questions, released atomic.Int32
	invoke := func(resume bool) error {
		t.Helper()
		wf := enginefixture.CompileBotText(t, fmt.Sprintf(`agent check:
  backend: claw
  model: "acp/%s"
  interaction: human
  tools: [read_file]
  tool_max_steps: 4
  user: "Check the selection."
  publish: verdict
workflow w:
  worktree: none
  entry: check
  budget:
    max_tokens: 1000
  check -> done
`, receipt.Model))
		runs, err := store.New(root)
		if err != nil {
			t.Fatal(err)
		}
		ws := t.TempDir()
		name, content := "brief", "first-workspace-witness"
		if resume {
			name, content = "selection", "second-workspace-witness"
		}
		// Keep the workflow neutral. A sandbox declaration on the
		// workflow would override adoption of the isolated runner.
		placement := runtime.WithSandboxOverride("none")
		if isolated {
			placement = runtime.WithSharedSandbox(&runtime.SharedSandbox{
				Run: acprunnertest.NewIsolatedRunner(t, os.Getenv("ITERION_ACP_RUNNER"), name, content), WorkspaceFolder: "/workspace",
			})
		} else if err := os.WriteFile(filepath.Join(ws, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		tr := tool.NewRegistry()
		if err := tool.RegisterClawBuiltins(tr, ws); err != nil {
			t.Fatal(err)
		}
		if err := tool.RegisterClawTodo(tr); err != nil {
			t.Fatal(err)
		}
		if err := tool.RegisterAskUser(tr, nil); err != nil {
			t.Fatal(err)
		}
		p := provider(acptest.ScriptedProvision(t, node, adapter, cli, receipt, &released, func(req acp.ModelInput, step int32) string {
			history := string(req.Messages)
			if !resume && step == 1 {
				return `{"calls":[{"name":"read_file","arguments":{"path":"brief"}},{"name":"ask_user","arguments":{"question":"Keep this selection?"}}]}`
			}
			if !resume || strings.Count(history, "first-workspace-witness") != 1 || strings.Count(history, "operator-confirmation") != 1 || strings.Count(history, "Keep this selection?") != 1 {
				t.Errorf("incomplete or duplicate history, resumed=%v step=%d reads=%d answers=%d questions=%d", resume, step,
					strings.Count(history, "first-workspace-witness"), strings.Count(history, "operator-confirmation"), strings.Count(history, "Keep this selection?"))
				return `{"text":"invalid"}`
			}
			if step == 1 {
				return `{"calls":[{"name":"read_file","arguments":{"path":"selection"}}]}`
			}
			if step != 2 || strings.Count(history, "second-workspace-witness") != 1 {
				t.Error("missing resumed file read")
			}
			return `{"text":"verified"}`
		}))
		if isolated {
			p.RelayMaxCalls = 2
		}
		reg := model.NewRegistry()
		reg.Register("acp", func(string) (api.APIClient, error) { return &p, nil })
		hooks := model.EventHooks{OnToolCall: func(_ string, info model.LLMToolCallInfo) {
			if info.ToolName == "read_file" && (info.Error != nil || info.Output != content) {
				t.Error("read_file did not read the witness from this invocation's workspace")
			}
		}, OnToolStarted: func(_ string, info model.LLMToolStartedInfo) {
			switch info.ToolName {
			case "read_file":
				reads.Add(1)
			case "ask_user":
				questions.Add(1)
			}
		}}
		br := delegate.NewRegistry()
		br.Register(delegate.BackendClaw, model.NewClawBackend(reg, hooks, model.RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1}))
		exec := model.NewClawExecutor(reg, wf, model.WithBackendRegistry(br), model.WithToolRegistry(tr), model.WithWorkDir(ws), model.WithLogger(iterlog.Nop()))
		defer func() { _ = exec.Close() }()
		engine := runtime.New(wf, runs, exec, runtime.WithWorkDir(ws), placement, runtime.WithLogger(iterlog.Nop()))
		if !resume {
			return engine.Run(ctx, id, nil)
		}
		return engine.Resume(ctx, id, map[string]any{delegate.AskUserQuestionKey: "operator-confirmation"})
	}
	if err := invoke(false); !errors.Is(err, runtime.ErrRunPaused) {
		t.Fatalf("expected pause, got %v", err)
	}
	runs, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	check := func(status store.RunStatus, calls, files int) {
		t.Helper()
		run, err := runs.LoadRun(ctx, id)
		if err != nil || run.Status != status || run.Checkpoint == nil {
			t.Fatalf("missing checkpoint for %s: %v", status, err)
		}
		cp := run.Checkpoint
		if status == store.RunStatusPausedWaitingHuman && bytes.Count(cp.BackendConversation, []byte("first-workspace-witness")) != 1 {
			t.Error("the first read must appear exactly once in the checkpoint")
		}
		if cp.BudgetTokensUsed != calls*(receipt.Input+receipt.Output) || cp.BudgetUnreportedCalls != 0 || int(released.Load()) != calls || int(reads.Load()) != files || questions.Load() != 1 {
			t.Fatalf("calls=%d reads=%d questions=%d tokens=%d unknown=%d", released.Load(), reads.Load(), questions.Load(), cp.BudgetTokensUsed, cp.BudgetUnreportedCalls)
		}
	}
	check(store.RunStatusPausedWaitingHuman, 1, 1)
	if err := invoke(true); err != nil {
		t.Fatal(err)
	}
	check(store.RunStatusFinished, 3, 2)
	out, err := runs.LoadLatestArtifact(ctx, id, "check")
	if err != nil || out.Data["text"] != "verified" {
		t.Fatalf("missing final result: %v", err)
	}
}
