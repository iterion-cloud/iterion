//go:build clilive

package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
)

func TestClaudeACPTurnsThroughDispatcher(t *testing.T) {
	node, adapter, cli := claudeBinaries(t)
	testDispatcher(t, ClaudeProvider, node, adapter, cli, Receipt{Model: mainClaudeModel, Input: 10, Output: 3})
}
func TestCodexACPTurnsThroughDispatcher(t *testing.T) {
	node, adapter, cli := codexBinaries(t)
	testDispatcher(t, CodexProvider, node, adapter, cli, Receipt{Model: codexFixtureModel, Input: 9, CacheRead: 2, Output: 5, Thinking: 1})
}

func codexBinaries(t *testing.T) (string, string, string) {
	t.Helper()
	adapter, cli := os.Getenv("ITERION_ACP_CODEX_ADAPTER"), os.Getenv("ITERION_ACP_CODEX_CLI")
	if adapter == "" || cli == "" {
		t.Skip("pinned Codex launcher required")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	return node, adapter, cli
}

// Run two independent, real agent processes against a one-request loopback
// gateway. Only the Iterion dispatcher can produce the second turn's witness.
func testDispatcher(t *testing.T, provider func(Provision) TurnProvider, node, adapter, cli string, receipt Receipt) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var calls, effects, released atomic.Int32
	p := provider(scriptedProvision(t, node, adapter, cli, receipt, &released, func(request ModelInput, _ int32) string {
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

// Each call starts a fresh CLI home and a new loopback endpoint. Only the
// scripted upstream and measurement counters survive an execution.
func scriptedProvision(t *testing.T, node, adapter, cli string, receipt Receipt, released *atomic.Int32, decide func(ModelInput, int32) string) Provision {
	t.Helper()
	var requests atomic.Int32
	return func(_ context.Context, pair Pair, limits Limits) (Sandbox, error) {
		server := httptest.NewUnstartedServer(nil)
		serve := func(_ context.Context, w http.ResponseWriter, request ModelInput) (ModelReply, error) {
			if request.Model != limits.Model || request.MaxTokens <= 0 {
				return ModelReply{}, ErrProtocol
			}
			n := requests.Add(1)
			text := decide(request, n)
			if request.Model == codexFixtureModel {
				codexReply(w, int(n), text)
			} else {
				scriptedDecision(w, text)
			}
			return ModelReply{Receipt: receipt, Text: text}, nil
		}
		home, work, temp := t.TempDir(), t.TempDir(), t.TempDir()
		return Sandbox{Node: node, Adapter: adapter, CLI: cli, Home: home, Work: work, Temp: temp, Gateway: "http://" + server.Listener.Addr().String(), Infer: serve,
			Start: func(ctx context.Context, program Program) (io.ReadWriteCloser, error) {
				server.Config.Handler = program.Handler
				server.Start()
				if program.Config != "" {
					dir := filepath.Join(home, ".codex")
					if err := os.Mkdir(dir, 0700); err != nil {
						return nil, err
					}
					if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(program.Config), 0600); err != nil {
						return nil, err
					}
				}
				version := exec.CommandContext(ctx, cli, "--version")
				version.Dir, version.Env = work, program.Env
				v, err := version.Output()
				want := map[string]string{
					"claude": pair.CLI.Version + " (Claude Code)",
					"codex":  "codex-cli " + pair.CLI.Version,
				}[pair.CLI.Name]
				if err != nil || want == "" || strings.TrimSpace(string(v)) != want {
					return nil, fmt.Errorf("unexpected CLI version for %s", pair.CLI.Name)
				}
				return StartStdio(ctx, program.Command)
			},
			Release: func() { server.Close(); released.Add(1) },
		}, nil
	}
}

func scriptedDecision(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	quoted, _ := json.Marshal(text)
	for _, event := range []string{
		`{"type":"message_start","message":{"id":"msg_fixture","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"stop_reason":null,"usage":{"input_tokens":10,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%s}}`, quoted),
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":3}}`,
		`{"type":"message_stop"}`,
	} {
		var e struct{ Type string }
		_ = json.Unmarshal([]byte(event), &e)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.Type, event)
	}
}
