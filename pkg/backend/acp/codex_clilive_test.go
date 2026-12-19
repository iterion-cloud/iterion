//go:build clilive

package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/sessionpack"
)

const codexFixtureModel = "gpt-5.4"

// codexCommand gives each adapter invocation fresh native state by default.
// Only the two explicit executables come from the operator.
func codexCommand(t *testing.T, serverURL string) Command {
	t.Helper()
	return codexFixtureCommand(t, serverURL, t.TempDir(), false)
}

func codexFixtureCommand(t *testing.T, serverURL, codex string, control bool) Command {
	t.Helper()
	adapter, cli := os.Getenv("ITERION_ACP_CODEX_ADAPTER"), os.Getenv("ITERION_ACP_CODEX_CLI")
	if adapter == "" && cli == "" {
		t.Skip("set ITERION_ACP_CODEX_ADAPTER and ITERION_ACP_CODEX_CLI for the pinned qualification pair")
	}
	if !filepath.IsAbs(adapter) || !filepath.IsAbs(cli) {
		t.Fatal("absolute paths required")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}

	home, work := t.TempDir(), t.TempDir()
	settings := codexSettings(codexFixtureModel, serverURL, control)
	if err := os.WriteFile(filepath.Join(codex, "config.toml"), []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}

	env := []string{
		"PATH=/usr/bin:/bin", "HOME=" + home, "TMPDIR=" + t.TempDir(),
		"CODEX_HOME=" + codex, "CODEX_PATH=" + cli,
		"MODEL_PROVIDER=iterion", "CODEX_ACP_PROMPT_SUGGESTIONS=false",
		"NO_PROXY=127.0.0.1,localhost",
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, cli, "--version")
	cmd.Env, cmd.Dir = env, work
	v, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(v)) != "codex-cli 0.178.0" {
		t.Fatalf("unexpected Codex CLI version (%T)", err)
	}

	return Command{Path: node, Args: []string{adapter}, Dir: work, Env: env}
}

// Use distinct item IDs for each stream. A duplicate assistant ID is a patch,
// not a new message attributable to the next prompt.
func codexReply(w http.ResponseWriter, n int, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	quoted, _ := json.Marshal(text)
	events := []string{
		`{"type":"response.created","response":{"id":"resp_#","status":"in_progress"}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_#","type":"message","role":"assistant","content":[],"phase":"final_answer"}}`,
		`{"type":"response.output_text.delta","item_id":"msg_#","output_index":0,"content_index":0,"delta":$}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_#","type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":$}]}}`,
		`{"type":"response.completed","response":{"id":"resp_#","status":"completed","usage":{"input_tokens":11,"output_tokens":5,"total_tokens":16,"input_tokens_details":{"cached_tokens":2},"output_tokens_details":{"reasoning_tokens":1}}}}`,
	}
	expand := strings.NewReplacer("#", fmt.Sprint(n), "$", string(quoted))
	for _, e := range events {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", expand.Replace(e))
	}
}

func launchCodex(t *testing.T, ctx context.Context, command Command) *Client {
	t.Helper()
	stream, err := StartStdio(ctx, command)
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient(stream, ClientOptions{})
	t.Cleanup(func() { _ = c.Close() })
	info, err := c.Initialize(ctx)
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if info.Info.Name != "@agentclientprotocol/codex-acp" || info.Info.Version != "2.16.1" {
		t.Fatal("unexpected adapter")
	}
	return c
}

// Real codex-acp and Codex app-server, scripted loopback Responses API ($0).
func TestCodexACPWithScriptedModel(t *testing.T) {
	for _, mode := range []codexScenario{autoTitle, nativeQuestion, restoreRollout, unavailableTool} {
		t.Run(string(mode), func(t *testing.T) { qualifyCodex(t, mode) })
	}
}

type codexScenario string

const (
	autoTitle       codexScenario = "automatic_title"
	nativeQuestion  codexScenario = "native_question_enabled"
	restoreRollout  codexScenario = "explicit_title_and_native_restore"
	unavailableTool codexScenario = "unavailable_native_tool"
)

func qualifyCodex(t *testing.T, mode codexScenario) {
	control := mode == nativeQuestion
	forceTool := mode == unavailableTool
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var calls, titles atomic.Int32
	titleDone := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model  string
			Input  json.RawMessage
			Stream bool
			Tools  []struct {
				Name  string
				Tools []struct{ Name string }
			}
		}
		if r.URL.Path != "/v1/responses" || r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&req) != nil || !req.Stream {
			t.Error("unexpected provider request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Model == "gpt-5.6-luna" && mode == autoTitle && titles.Add(1) == 1 {
			codexReply(w, 0, `{"title":"Local qualification"}`)
			close(titleDone)
			return
		}
		n := int(calls.Add(1))
		if req.Model != codexFixtureModel || n > 2 || ((control || mode == autoTitle) && n > 1) {
			t.Error("unrequested model or auxiliary call")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if control {
			if len(req.Tools) != 1 || req.Tools[0].Name != "message_user" || len(req.Tools[0].Tools) != 1 || req.Tools[0].Tools[0].Name != "request_user_input" {
				t.Error("control did not expose native request_user_input")
			}
		} else if len(req.Tools) != 0 {
			t.Error("unexpected native tools reached model")
		}
		input := string(req.Input)
		if !strings.Contains(input, "ACP-FIXTURE-SYSTEM") || !strings.Contains(input, "First fixture call") {
			t.Error("missing append or user prompt at provider")
		}
		if forceTool && n == 1 {
			// The provider asks for an unavailable command even though tools is empty.
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, `data: {"type":"response.created","response":{"id":"resp_tool","status":"in_progress"}}

data: {"type":"response.output_item.done","output_index":0,"item":{"id":"fc_test","type":"function_call","call_id":"call_test","name":"exec_command","arguments":"{\"cmd\":\"printf native-command\"}"}}

data: {"type":"response.completed","response":{"id":"resp_tool","status":"completed","usage":{"input_tokens":11,"output_tokens":5,"total_tokens":16}}}

`)
			return
		}
		if forceTool {
			if !strings.Contains(input, "unsupported call: exec_command") {
				t.Error("Codex did not report the tool unavailable")
			}
		} else if n == 2 && (!strings.Contains(input, "acp-codex-1") || !strings.Contains(input, "Continue fixture")) {
			t.Error("provider lost first response or new input on restored turn")
		}
		codexReply(w, n, fmt.Sprintf("acp-codex-%d", n))
	}))
	defer server.Close()
	root := t.TempDir()
	cmd := codexFixtureCommand(t, server.URL, root, control)
	c := launchCodex(t, ctx, cmd)
	defer c.Close()
	request := SessionRequest{Cwd: cmd.Dir, SystemPrompt: json.RawMessage(`{"mode":"append","content":[{"type":"text","text":"ACP-FIXTURE-SYSTEM"}]}`)}
	session, err := c.NewSession(ctx, request)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	id := session.SessionID
	if err := c.SetConfig(ctx, id, "model", "invalid-fixture-model"); !errors.Is(err, ErrUnsupported) {
		t.Fatal("invalid model accepted")
	}
	if mode != autoTitle {
		if err := c.SetTitle(ctx, id, "Fixture"); err != nil {
			t.Fatalf("title: %v", err)
		}
	}
	sub, err := c.Prompt(ctx, id, "First fixture call", "codex-fixture-key")
	if err != nil {
		t.Fatalf("prompt: %v", err)
	}
	result, err := sub.Wait(ctx)
	if err != nil || result.StopReason != "end_turn" || result.MessageID != sub.MessageID() {
		t.Fatalf("completion: %v", err)
	}
	if forceTool {
		if result.Text != "acp-codex-2" || calls.Load() != 2 {
			t.Error("missing turn following unavailable tool")
		}
		return
	}
	if result.Text != "acp-codex-1" || calls.Load() != 1 {
		t.Fatal("wrong output or provider call count")
	}
	if control {
		return
	}
	if mode == autoTitle {
		select {
		case <-titleDone:
		case <-ctx.Done():
			t.Fatal("control did not trigger a title")
		}
		return
	}

	snap, _ := c.Snapshot(id)
	var usage map[string]int
	if json.Unmarshal(snap.StateReport["usage"], &usage) != nil ||
		usage["totalTokens"] != 16 || usage["inputTokens"] != 9 || usage["cachedReadTokens"] != 2 ||
		usage["outputTokens"] != 5 || usage["thoughtTokens"] != 1 ||
		string(result.Usage["used"]) != "16" || len(result.Usage["cost"]) != 0 {
		t.Fatal("unexpected usage or cost")
	}
	checkDuplicate := func(c *Client) {
		t.Helper()
		dup, err := c.Prompt(ctx, id, "First fixture call", "codex-fixture-key")
		if !errors.Is(err, ErrAlreadyInserted) || dup == nil || dup.MessageID() != sub.MessageID() {
			t.Fatalf("duplicate submission: %v", err)
		}
		if _, err := dup.Wait(ctx); !errors.Is(err, ErrAlreadyInserted) {
			t.Fatal("duplicate attributed fresh output")
		}
	}
	checkDuplicate(c)
	if err := c.CloseSession(ctx, id); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()

	// New process, HOME, CODEX_HOME, TMPDIR and workspace. Transfer only the
	// session rollout, not the native database or any other local state.
	files, err := sessionpack.CollectBySessionID(root, id, "codex")
	if err != nil || len(files) != 1 {
		t.Fatalf("pack: %d files error=%T", len(files), err)
	}
	header := sessionpack.Header{SessionID: id, Backend: "acp-codex"}
	blob, err := sessionpack.Pack(header, files)
	if err != nil {
		t.Fatal(err)
	}
	emptyCmd := codexCommand(t, server.URL)
	empty := launchCodex(t, ctx, emptyCmd)
	request.Cwd = emptyCmd.Dir
	var missing *RPCError
	if err := empty.ResumeSession(ctx, id, request, true); !errors.As(err, &missing) {
		t.Fatalf("expected RPC refusal without rollout, got %v", err)
	}
	var details struct {
		SessionID string `json:"sessionId"`
	}
	if missing.Code != -32002 || json.Unmarshal(missing.Data, &details) != nil || details.SessionID != id {
		t.Fatalf("missing rollout did not return session-specific not found, code=%d", missing.Code)
	}
	_ = empty.Close()
	dest := t.TempDir()
	if err := sessionpack.Unpack(blob, header, dest); err != nil {
		t.Fatal(err)
	}
	nextCmd := codexFixtureCommand(t, server.URL, dest, false)
	resumed := launchCodex(t, ctx, nextCmd)
	request.Cwd = nextCmd.Dir
	if err := resumed.ResumeSession(ctx, id, request, true); err != nil {
		t.Fatalf("resume: %v", err)
	}
	state, _ := resumed.Snapshot(id)
	if !state.ReplayComplete || state.State != "idle" || len(snap.Messages) != 2 || len(state.Messages) != 2 || textOf(state.Messages["user_message:"+sub.MessageID()]) != "First fixture call" {
		t.Fatal("missing replay of user message")
	}
	for key, msg := range snap.Messages {
		if textOf(msg) != textOf(state.Messages[key]) {
			t.Fatal("message identity or content changed on replay")
		}
	}
	checkDuplicate(resumed)
	if calls.Load() != 1 {
		t.Fatal("unexpected provider work before continuation")
	}
	if err := resumed.SetTitle(ctx, id, "Fixture"); err != nil {
		t.Fatal(err)
	}
	sub2, err := resumed.Prompt(ctx, id, "Continue fixture", "new-key")
	if err != nil {
		t.Fatal(err)
	}
	result2, err := sub2.Wait(ctx)
	if err != nil || result2.Text != "acp-codex-2" || result2.StopReason != "end_turn" || calls.Load() != 2 {
		t.Fatalf("continuation: %v", err)
	}
	if err := resumed.CloseSession(ctx, id); err != nil {
		t.Fatal(err)
	}
	_ = resumed.Close()
}

// The Responses API keeps its stream open. Both the ACP idle snapshot and
// the provider's observation of disconnection must follow session/cancel.
func TestCodexACPCancelDuringStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	started, stopped := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model  string
			Stream bool
		}
		if calls.Add(1) != 1 || r.URL.Path != "/v1/responses" || json.NewDecoder(r.Body).Decode(&req) != nil || req.Model != codexFixtureModel || !req.Stream {
			t.Error("unexpected provider call")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_busy\",\"status\":\"in_progress\"}}\n\n")
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error("could not start provider stream")
			return
		}
		close(started)
		select {
		case <-r.Context().Done():
			close(stopped)
		case <-ctx.Done():
		}
	}))
	defer server.Close()
	cmd := codexCommand(t, server.URL)
	c := launchCodex(t, ctx, cmd)
	defer c.Close()
	session, err := c.NewSession(ctx, SessionRequest{Cwd: cmd.Dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetTitle(ctx, session.SessionID, "Fixture"); err != nil {
		t.Fatal(err)
	}
	sub, err := c.Prompt(ctx, session.SessionID, "Wait for cancellation.", "cancel-key")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("no stream")
	}
	select {
	case <-stopped:
		t.Fatal("stream ended before cancellation")
	default:
	}
	if err := sub.Cancel(ctx); err != nil {
		t.Fatal(err)
	}
	result, err := sub.Wait(ctx)
	if err != nil || result.StopReason != "cancelled" || result.Text != "" {
		t.Fatalf("missing cancellation: %v stop=%s", err, result.StopReason)
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("provider stream outlived cancellation")
	}
	if err := c.CloseSession(ctx, session.SessionID); err != nil {
		t.Fatal(err)
	}
}
