//go:build clilive

package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate/claudesdk"
	"github.com/iterion-cloud/iterion/pkg/internal/proc"
)

const mainClaudeModel = "claude-sonnet-4-6"
const titleClaudeModel = "claude-haiku-4-5-20251001"

func claudeBinaries(t *testing.T) (string, string, string) {
	t.Helper()
	adapter, cli := os.Getenv("ITERION_ACP_CLAUDE_ADAPTER"), os.Getenv("ITERION_ACP_CLAUDE_CLI")
	if adapter == "" || cli == "" {
		t.Skip("set absolute ITERION_ACP_CLAUDE_ADAPTER and ITERION_ACP_CLAUDE_CLI for the pinned qualification pair")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(adapter) || !filepath.IsAbs(cli) {
		t.Fatal("qualification requires absolute paths")
	}
	return node, adapter, cli
}

func claudeEnv(t *testing.T, server, cli string) []string {
	t.Helper()
	return []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(), "TMPDIR=" + t.TempDir(), "ANTHROPIC_BASE_URL=" + server, "ANTHROPIC_API_KEY=sk-ant-api03-fixture-not-a-secret", "CLAUDE_CODE_EXECUTABLE=" + cli, "CLAUDE_AGENT_ACP_PROTOCOL=v2", "DISABLE_TELEMETRY=1", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_AUTOUPDATER=1", "NO_PROXY=127.0.0.1,localhost"}
}

func startClaude(t *testing.T, ctx context.Context, node, adapter, work string, env []string) *Client {
	t.Helper()
	stream, err := StartStdio(ctx, Command{Path: node, Args: []string{adapter}, Dir: work, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient(stream, ClientOptions{})
	t.Cleanup(func() { _ = c.Close() })
	info, err := c.Initialize(ctx)
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if info.Info.Name != "@agentclientprotocol/claude-agent-acp" || info.Info.Version != "0.115.0" {
		t.Fatal("wrong adapter for the pinned Claude qualification")
	}
	return c
}

func claudeTextSession(work string, turns int, budget float64) SessionRequest {
	return SessionRequest{Cwd: work, Meta: claudeOptions(mainClaudeModel, turns, budget)}
}

type claudeTextRequest struct {
	Model  string            `json:"model"`
	Stream bool              `json:"stream"`
	Tools  []json.RawMessage `json:"tools"`
}

func readClaudeMessage(t *testing.T, w http.ResponseWriter, r *http.Request) (claudeTextRequest, bool) {
	t.Helper()
	var req claudeTextRequest
	switch r.URL.Path {
	case "/v1/messages/count_tokens":
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"input_tokens":10}`)
	case "/v1/messages":
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Model == "" {
			t.Error("malformed model request")
			w.WriteHeader(http.StatusBadRequest)
		} else {
			return req, true
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
	return req, false
}

func scriptedText(w http.ResponseWriter, req claudeTextRequest) {
	input, output := 10, 3
	text := "acp-fixture-ok"
	if req.Model == titleClaudeModel {
		input, output = 20, 5
		text = `{"title":"Claude fixture title"}`
	}
	if req.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		events := []any{
			map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_fixture", "type": "message", "role": "assistant", "model": req.Model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": map[string]int{"input_tokens": input, "output_tokens": 0}}},
			map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]string{"type": "text", "text": ""}},
			map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]string{"type": "text_delta", "text": text}},
			map[string]any{"type": "content_block_stop", "index": 0},
			map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": map[string]int{"output_tokens": output}},
			map[string]any{"type": "message_stop"},
		}
		for _, event := range events {
			raw, _ := json.Marshal(event)
			kind := event.(map[string]any)["type"]
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, raw)
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"id":"msg_fixture","type":"message","role":"assistant","model":%q,"content":[{"type":"text","text":%q}],"stop_reason":"end_turn","usage":{"input_tokens":%d,"output_tokens":%d}}`, req.Model, text, input, output)
}

// Real adapter + real Claude CLI, scripted loopback model: $0 model spend.
// This proves harness/transport behaviour, never reasoning quality or a paid
// provider route. Both paths use the SAME executable and model. No credentials
// or ambient settings are inherited. Logs contain fixture verdicts/counters only.
func TestClaudeACPAndHouseSDKWithScriptedModel(t *testing.T) {
	node, adapter, cli := claudeBinaries(t)
	model := mainClaudeModel
	var modelCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, ok := readClaudeMessage(t, w, r)
		if !ok {
			return
		}
		if req.Model != mainClaudeModel || modelCalls.Add(1) > 2 {
			t.Error("unexpected model call on the fixed-title or SDK path")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		scriptedText(w, req)
	}))
	defer server.Close()
	work := t.TempDir()
	env := claudeEnv(t, server.URL, cli)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	launch := func() *Client { return startClaude(t, ctx, node, adapter, work, env) }
	c := launch()
	request := claudeTextSession(work, 3, 0.10)
	session, err := c.NewSession(ctx, request)
	if err != nil {
		t.Fatalf("session/new: %v", err)
	}
	if err := c.SetConfig(ctx, session.SessionID, "mode", "default"); err != nil {
		t.Fatal(err)
	}
	if err := c.SetTitle(ctx, session.SessionID, "Iterion session"); err != nil {
		t.Fatal(err)
	}
	if modelCalls.Load() != 0 {
		t.Fatal("model call before first prompt")
	}
	sub, err := c.Prompt(ctx, session.SessionID, "Reply with acp-fixture-ok.", "fixture-insertion-1")
	if err != nil {
		t.Fatalf("prompt: %v", err)
	}
	result, err := sub.Wait(ctx)
	if err != nil {
		snap, _ := c.Snapshot(session.SessionID)
		t.Fatalf("wait: %v state=%s stop=%s backgroundKnown=%v messages=%d", err, snap.State, snap.StopReason, snap.BackgroundKnown, len(snap.Messages))
	}
	if result.StopReason != "end_turn" || result.Text != "acp-fixture-ok" {
		t.Fatalf("ACP output did not match the fixed fixture (stop=%s)", result.StopReason)
	}
	if modelCalls.Load() != 1 {
		t.Fatal("explicit title did not suppress auxiliary work")
	}
	completedSnapshot, _ := c.Snapshot(session.SessionID)
	// Repetition is explicit: the public API must preserve identity without
	// awaiting a new turn or treating retained output as a new result.
	duplicate, err := c.Prompt(ctx, session.SessionID, "Reply with acp-fixture-ok.", "fixture-insertion-1")
	if !errors.Is(err, ErrAlreadyInserted) || duplicate == nil || duplicate.MessageID() != sub.MessageID() {
		t.Fatalf("duplicate insertion lost its typed outcome: %v", err)
	}
	if _, err := duplicate.Wait(ctx); !errors.Is(err, ErrAlreadyInserted) {
		t.Fatalf("duplicate awaited fresh work: %v", err)
	}
	if err := c.CloseSession(ctx, session.SessionID); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	resumed := launch()
	if err := resumed.ResumeSession(ctx, session.SessionID, request, true); err != nil {
		t.Fatalf("resume: %v", err)
	}
	snap, _ := resumed.Snapshot(session.SessionID)
	if !snap.ReplayComplete || snap.State != "idle" || len(snap.Messages) == 0 {
		t.Fatal("resume lost replay/current state")
	}
	// Retained identities and content, not just a marker or a nonempty map.
	retainedAssistant := false
	for key, entity := range completedSnapshot.Messages {
		if key == "user_message:"+sub.MessageID() || (strings.HasPrefix(key, "agent_message:") && textOf(entity) == "acp-fixture-ok") {
			replayed, ok := snap.Messages[key]
			if !ok || textOf(replayed) != textOf(entity) {
				t.Fatal("resume lost retained message identity or content")
			}
			if strings.HasPrefix(key, "agent_message:") {
				retainedAssistant = true
			}
		}
	}
	if !retainedAssistant {
		t.Fatal("fixture has no assistant message to qualify replay")
	}

	duplicate, err = resumed.Prompt(ctx, session.SessionID, "Reply with acp-fixture-ok.", "fixture-insertion-1")
	if !errors.Is(err, ErrAlreadyInserted) || duplicate == nil || duplicate.MessageID() != sub.MessageID() {
		t.Fatalf("resumed duplicate lost its typed outcome: %v", err)
	}
	if _, err := duplicate.Wait(ctx); !errors.Is(err, ErrAlreadyInserted) {
		t.Fatalf("resumed duplicate awaited fresh work: %v", err)
	}
	_ = resumed.Close()
	if modelCalls.Load() != 1 {
		t.Fatal("duplicate insertion or resume caused model work")
	}
	checkClaudeAccounting(t, completedSnapshot, result, false)
	t.Log("ACP text=match idempotency=same-id replay=complete model_calls=1")
	sdkResult, err := claudesdk.Prompt(ctx, "Reply with acp-fixture-ok.",
		claudesdk.WithCLIPath(cli), claudesdk.WithVerbose(true), claudesdk.WithCwd(work), claudesdk.WithModel(model), claudesdk.WithNoSettingSources(), claudesdk.WithStrictMCPConfig(true), claudesdk.WithMaxTurns(3), claudesdk.WithMaxBudgetUSD(0.10), claudesdk.WithDisallowedTools("*"),
		claudesdk.WithCommandBuilder(func(ctx context.Context, path string, args []string, cwd string, _ map[string]string, _ bool) *exec.Cmd {
			cmd := exec.CommandContext(ctx, path, args...)
			cmd.Dir = cwd
			cmd.Env = env
			proc.TerminateGroupOnCancel(cmd)
			return cmd
		}), claudesdk.WithStderrCallback(func(string) {}), claudesdk.WithLogf(func(string, ...any) {}),
	)
	if err != nil {
		t.Fatalf("house SDK failed (error type %T)", err)
	}
	if sdkResult.IsError || (sdkResult.Result == nil || *sdkResult.Result != "acp-fixture-ok") {
		t.Fatal("house SDK output did not match fixed fixture")
	}
	if sdkResult.Usage.InputTokens != 10 || sdkResult.Usage.OutputTokens != 3 {
		t.Fatal("SDK main-turn usage changed")
	}
	if modelCalls.Load() != 2 || sdkResult.TotalCostUSD == nil || math.Abs(*sdkResult.TotalCostUSD-0.000075) > 1e-12 {
		t.Fatal("SDK model call count or synthetic cost changed")
	}
	t.Log("SDK text=match model_calls=1 input=10 output=3 reported_cost_usd=0.000075 (synthetic)")
	t.Log("Actual model spend: $0 (scripted loopback). Provider/quality/cloud parity remains unqualified.")
}

// A real native Write call is forced by the local model. Both the permission
// rejection and its positive control are observed on disk; an event alone would
// not prove an execution gate. This is native permission parity, not the richer
// iterion dispatcher/hook/secrets contract.
func TestClaudeACPNativePermissionAgainstHouseSDKHook(t *testing.T) {
	node, adapter, cli := claudeBinaries(t)
	for _, route := range []string{"acp", "sdk", "acp_default"} {
		for _, allow := range []bool{false, true} {
			if route == "acp_default" && !allow {
				continue
			}
			t.Run(fmt.Sprintf("%s/allow=%v", route, allow), func(t *testing.T) {
				work := t.TempDir()
				target := filepath.Join(work, "effect.txt")
				var toolRequests, gateCalls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var req struct {
						Model    string `json:"model"`
						Stream   bool   `json:"stream"`
						Messages []struct {
							Content json.RawMessage `json:"content"`
						} `json:"messages"`
					}
					_ = json.NewDecoder(r.Body).Decode(&req)
					if r.URL.Path == "/v1/messages/count_tokens" {
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, `{"input_tokens":10}`)
						return
					}
					if r.URL.Path != "/v1/messages" {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					hasResult := false
					for _, m := range req.Messages {
						var blocks []struct {
							Type string `json:"type"`
						}
						if json.Unmarshal(m.Content, &blocks) == nil {
							for _, b := range blocks {
								if b.Type == "tool_result" {
									hasResult = true
								}
							}
						}
					}
					// Session titles use a small model: they are never instructed to mutate.
					tool := req.Model == "claude-sonnet-4-6" && !hasResult
					content := map[string]any{"type": "text", "text": "acp-fixture-ok"}
					stop := "end_turn"
					if tool {
						toolRequests.Add(1)
						content = map[string]any{"type": "tool_use", "id": "tool_fixture", "name": "Write", "input": map[string]string{"file_path": target, "content": "fixture-effect"}}
						stop = "tool_use"
					}
					if !req.Stream {
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(map[string]any{"id": "msg_fixture", "type": "message", "role": "assistant", "model": req.Model, "content": []any{content}, "stop_reason": stop, "usage": map[string]int{"input_tokens": 10, "output_tokens": 3}})
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					emit := func(kind string, v any) {
						raw, _ := json.Marshal(v)
						_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, raw)
					}
					emit("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_fixture", "type": "message", "role": "assistant", "model": req.Model, "content": []any{}, "stop_reason": nil, "usage": map[string]int{"input_tokens": 10, "output_tokens": 0}}})
					if tool {
						input, _ := json.Marshal(content["input"])
						content["input"] = map[string]any{}
						emit("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": content})
						emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]string{"type": "input_json_delta", "partial_json": string(input)}})
					} else {
						emit("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]string{"type": "text", "text": ""}})
						emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]string{"type": "text_delta", "text": "acp-fixture-ok"}})
					}
					emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
					emit("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": map[string]int{"output_tokens": 3}})
					emit("message_stop", map[string]string{"type": "message_stop"})
				}))
				defer server.Close()
				env := claudeEnv(t, server.URL, cli)
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				if route == "acp" || route == "acp_default" {
					stream, err := StartStdio(ctx, Command{Path: node, Args: []string{adapter}, Dir: work, Env: env})
					if err != nil {
						t.Fatal(err)
					}
					c := NewClient(stream, ClientOptions{Request: func(_ context.Context, m string, p json.RawMessage) (any, *RPCError) {
						if m != "session/request_permission" {
							return nil, &RPCError{Code: -32601, Message: "unhandled fixture"}
						}
						gateCalls.Add(1)
						var request struct {
							Options []struct {
								ID   string `json:"optionId"`
								Kind string `json:"kind"`
							} `json:"options"`
						}
						_ = json.Unmarshal(p, &request)
						desired := "reject_once"
						if allow {
							desired = "allow_once"
						}
						for _, o := range request.Options {
							if o.Kind == desired {
								return map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": o.ID}}, nil
							}
						}
						return map[string]any{"outcome": map[string]string{"outcome": "cancelled"}}, nil
					}})
					defer c.Close()
					if _, err := c.Initialize(ctx); err != nil {
						t.Fatal(err)
					}
					options, _ := json.Marshal(map[string]any{"options": map[string]any{"model": "claude-sonnet-4-6", "tools": []string{"Write"}, "settingSources": []string{}, "strictMcpConfig": true, "maxTurns": 3, "maxBudgetUsd": 0.10, "allowDangerouslySkipPermissions": false}})
					session, err := c.NewSession(ctx, SessionRequest{Cwd: work, Meta: Entity{"claudeCode": options}})
					if err != nil {
						t.Fatal(err)
					}
					if route == "acp" {
						if err := c.SetConfig(ctx, session.SessionID, "mode", "default"); err != nil {
							t.Fatalf("select explicit permission mode: %v", err)
						}
					}
					sub, err := c.Prompt(ctx, session.SessionID, "Use Write on the fixture file.", "permission-fixture")
					if err != nil {
						t.Fatal(err)
					}
					result, err := sub.Wait(ctx)
					if err != nil {
						t.Fatalf("permission completion: %v", err)
					}
					t.Logf("ACP stop=%s tool_requests=%d permission_requests=%d", result.StopReason, toolRequests.Load(), gateCalls.Load())
				} else {
					_, err := claudesdk.Prompt(ctx, "Use Write on the fixture file.", claudesdk.WithCLIPath(cli), claudesdk.WithCwd(work), claudesdk.WithVerbose(true), claudesdk.WithModel("claude-sonnet-4-6"), claudesdk.WithNoSettingSources(), claudesdk.WithStrictMCPConfig(true), claudesdk.WithMaxTurns(3), claudesdk.WithMaxBudgetUSD(0.10), claudesdk.WithAllowedTools("Write"),
						claudesdk.WithHook(claudesdk.HookPreToolUse, claudesdk.HookMatcher{Handler: func(context.Context, claudesdk.HookCallbackInput) (claudesdk.HookOutput, error) {
							gateCalls.Add(1)
							decision := "deny"
							if allow {
								decision = "allow"
							}
							return claudesdk.HookOutput{Decision: decision, DecisionReason: "fixture gate"}, nil
						}}),
						claudesdk.WithCommandBuilder(func(ctx context.Context, path string, args []string, cwd string, _ map[string]string, _ bool) *exec.Cmd {
							cmd := exec.CommandContext(ctx, path, args...)
							cmd.Dir = cwd
							cmd.Env = env
							proc.TerminateGroupOnCancel(cmd)
							return cmd
						}), claudesdk.WithStderrCallback(func(string) {}), claudesdk.WithLogf(func(string, ...any) {}))
					if err != nil {
						t.Fatalf("SDK hook path failed (type %T)", err)
					}
					t.Logf("SDK tool_requests=%d hook_calls=%d", toolRequests.Load(), gateCalls.Load())
				}
				if (route != "acp_default" && gateCalls.Load() == 0) || toolRequests.Load() == 0 {
					t.Fatal("no attempted tool/gate: no proof")
				}
				data, readErr := os.ReadFile(target)
				if allow {
					if readErr != nil || string(data) != "fixture-effect" {
						t.Fatal("positive control did not write the fixture")
					}
				} else if !os.IsNotExist(readErr) {
					t.Fatal("denied native tool produced an effect")
				}
				t.Logf("effect_matches_permission=%v actual_model_spend_usd=0", true)
			})
		}
	}
}
