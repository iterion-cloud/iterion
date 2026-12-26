//go:build clilive

package acp_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acprunnertest"
	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
)

func TestACPIsolatedRunner(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, tc := range []struct {
		name     string
		provider func(acp.Provision) acp.TurnProvider
		receipt  acp.Receipt
	}{
		{"claude", acp.ClaudeProvider, acp.Receipt{Model: acprunnertest.ClaudeModel, Input: 10, Output: 3}},
		{"codex", acp.CodexProvider, acp.Receipt{Model: acprunnertest.CodexModel, Input: 9, CacheRead: 2, Output: 5, Thinking: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := "ITERION_ACP_" + strings.ToUpper(tc.name)
			node, adapter, cli := acprunnertest.Binaries(t, os.Getenv(prefix+"_ADAPTER"), os.Getenv(prefix+"_CLI"))
			t.Run("read", func(t *testing.T) {
				testIsolatedRunner(t, node, adapter, cli, tc.provider, tc.receipt)
			})
			t.Run("pause_and_resume", func(t *testing.T) {
				testPauseOnDisk(t, tc.provider, node, adapter, cli, tc.receipt, true)
			})
		})
	}
}

func testIsolatedRunner(t *testing.T, node, adapter, cli string, provider func(acp.Provision) acp.TurnProvider, receipt acp.Receipt) {
	const witness = "acp-container-only-file-witness"
	run := acprunnertest.NewIsolatedRunner(t, os.Getenv("ITERION_ACP_RUNNER"), "brief", witness)
	var calls, released, reads atomic.Int32
	p := provider(acptest.ScriptedProvision(t, node, adapter, cli, receipt, &released, func(req acp.ModelInput, step int32) string {
		calls.Add(1)
		history := string(req.Messages)
		switch step {
		case 1:
			if !strings.Contains(history, "read_file") || strings.Contains(history, witness) {
				t.Error("expected the tool declaration and no file contents in the first request")
			}
			return `{"calls":[{"name":"read_file","arguments":{"path":"brief"}}]}`
		case 2:
			if strings.Count(history, witness) != 1 {
				t.Error("missing or duplicated container read in the second request")
			}
			return `{"text":"verified"}`
		default:
			t.Error("unexpected inference")
			return `{"text":"unexpected"}`
		}
	}))
	p.RelayMaxCalls = 2
	reg := model.NewRegistry()
	reg.Register("acp", func(string) (api.APIClient, error) { return &p, nil })
	hooks := model.EventHooks{OnToolCall: func(_ string, info model.LLMToolCallInfo) {
		if info.ToolName != "read_file" || info.ToolUseID == "" || info.Error != nil || info.Output != witness {
			t.Error("missing successful read from the isolated workspace")
		}
		reads.Add(1)
	}}
	backend := model.NewClawBackend(reg, hooks, model.RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	result, err := backend.Execute(ctx, delegate.Task{
		NodeID: "qualify", Model: "acp/" + receipt.Model, UserPrompt: "Read the brief.",
		Values: delegate.ExactValueContract(), WorkDir: t.TempDir(), Sandbox: run, HasTools: true, ToolMaxSteps: 3,
		ToolDefs: []delegate.ToolDef{{
			Name: "read_file", Description: "Read a workspace file.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
			Execute: func(context.Context, json.RawMessage) (string, error) {
				t.Error("read_file was executed on the launcher")
				return "", errors.New("host read refused")
			},
		}},
	})
	if err != nil || result.Output["text"] != "verified" || calls.Load() != 2 || released.Load() != 2 || reads.Load() != 1 ||
		result.ToolTurns != 1 || result.Tokens != 2*(receipt.Input+receipt.Output) || result.UnreportedCalls != 0 {
		t.Fatalf("isolated runner: err=%v requests=%d released=%d reads=%d turns=%d tokens=%d unreported=%d",
			err, calls.Load(), released.Load(), reads.Load(), result.ToolTurns, result.Tokens, result.UnreportedCalls)
	}
}
