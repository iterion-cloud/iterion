//go:build clilive

package acp_test

import (
	"context"
	"encoding/json"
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

func TestClaudeACPTurnsThroughDispatcher(t *testing.T) {
	node, adapter, cli := acprunnertest.Binaries(t, os.Getenv("ITERION_ACP_CLAUDE_ADAPTER"), os.Getenv("ITERION_ACP_CLAUDE_CLI"))
	testDispatcher(t, acp.ClaudeProvider, node, adapter, cli, acp.Receipt{Model: acprunnertest.ClaudeModel, Input: 10, Output: 3})
}
func TestCodexACPTurnsThroughDispatcher(t *testing.T) {
	node, adapter, cli := acprunnertest.Binaries(t, os.Getenv("ITERION_ACP_CODEX_ADAPTER"), os.Getenv("ITERION_ACP_CODEX_CLI"))
	testDispatcher(t, acp.CodexProvider, node, adapter, cli, acp.Receipt{Model: acprunnertest.CodexModel, Input: 9, CacheRead: 2, Output: 5, Thinking: 1})
}

// Run two independent, real agent processes against a one-request loopback
// gateway. Only the Iterion dispatcher can produce the second turn's witness.
func testDispatcher(t *testing.T, provider func(acp.Provision) acp.TurnProvider, node, adapter, cli string, receipt acp.Receipt) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var calls, effects, released atomic.Int32
	p := provider(acptest.ScriptedProvision(t, node, adapter, cli, receipt, &released, func(request acp.ModelInput, _ int32) string {
		n := calls.Add(1)
		history := string(request.Messages)
		system := string(request.System)
		if !strings.Contains(system+history, "iterion-system-witness") || !strings.Contains(history, "probe") || !strings.Contains(history, "fixture-user") {
			t.Errorf("system=%v input-system=%v tool=%v user=%v", strings.Contains(system, "iterion-system-witness"), strings.Contains(history, "iterion-system-witness"), strings.Contains(history, "probe"), strings.Contains(history, "fixture-user"))
		}
		text := `{"calls":[{"name":"probe","arguments":{"value":"fixture"}}]}`
		if n == 2 {
			if !strings.Contains(history, "dispatcher-witness") || effects.Load() != 1 {
				t.Error("lost executed tool result")
			}
			text = `{"text":"finished"}`
		}
		return text
	}))
	reg := model.NewRegistry()
	reg.Register("acp", func(string) (api.APIClient, error) { return &p, nil })
	backend := model.NewClawBackend(reg, model.EventHooks{}, model.RetryPolicy{MaxAttempts: 1})
	res, err := backend.Execute(ctx, delegate.Task{
		NodeID: "qualify", Model: "acp/" + receipt.Model, UserPrompt: "fixture-user", SystemPrompt: "iterion-system-witness",
		HasTools: true, ToolMaxSteps: 3, ToolDefs: []delegate.ToolDef{{
			Name: "probe", Description: "Return a known value", InputSchema: json.RawMessage(`{"type":"object","properties":{"value":{"const":"fixture"}},"required":["value"]}`),
			Execute: func(_ context.Context, input json.RawMessage) (string, error) {
				if string(input) != `{"value":"fixture"}` {
					t.Error("altered tool arguments")
				}
				effects.Add(1)
				return "dispatcher-witness", nil
			},
		}},
	})
	if err != nil || released.Load() != 2 || calls.Load() != 2 || effects.Load() != 1 || res.Output["text"] != "finished" || res.Tokens != 2*(receipt.Input+receipt.Output) || res.UnreportedCalls != 0 {
		t.Fatalf("dispatcher: err=%v requests=%d effects=%d tokens=%d unreported=%d", err, calls.Load(), effects.Load(), res.Tokens, res.UnreportedCalls)
	}
}
