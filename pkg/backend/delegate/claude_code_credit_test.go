package delegate

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SocialGouv/iterion/pkg/backend/delegate/claudesdk"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
)

// #4155: Claude Code returned a successful result containing only this
// notice, with zero tokens. It must park as an account spend refusal before
// formatting or schema correction can mistake it for a model answer.
func TestClaudeCreditBalanceRender(t *testing.T) {
	b := &ClaudeCodeBackend{Logger: iterlog.Nop()}
	for _, text := range []string{
		"Credit balance is too low",
		"  Credit balance is too low.\n",
		"Your credit balance is too low to access the Anthropic API.",
	} {
		t.Run(text, func(t *testing.T) {
			if !isRateLimitMessage(text) {
				t.Fatal("credit notice escaped stream classifier")
			}
			kind, _, reset := classifyRateLimit(text, time.Now())
			if kind != RateLimitKindUsageWindow || !reset.IsZero() {
				t.Fatalf("kind=%s reset=%v", kind, reset)
			}
			for _, pass := range []string{"pass 1", "formatting pass", "recovery formatting pass"} {
				for _, isError := range []bool{false, true} {
					rm := &claudesdk.ResultMessage{Subtype: claudesdk.ResultSuccess, IsError: isError, Result: &text}
					err := b.renderedFailure(context.Background(), rm, Task{}, pass, credSpawn{})
					var limit *ErrRateLimited
					if !errors.As(err, &limit) || !IsAccountRefusal(err) || renderRetryable(err) {
						t.Fatalf("%s is_error=%v: wanted non-retryable account refusal, got %v", pass, isError, err)
					}
				}
			}
		})
	}
	for _, text := range []string{
		"The UI says Credit balance is too low; recharge it.",
		"Credit balance is too low is the error our test should handle.",
		`{"summary":"Credit balance is too low"}`,
		"Credit balance is healthy",
	} {
		if isRateLimitMessage(text) {
			t.Fatalf("answer classified as credit notice: %q", text)
		}
		rm := &claudesdk.ResultMessage{Result: &text}
		if err := b.renderedFailure(context.Background(), rm, Task{}, "pass 1", credSpawn{}); err != nil {
			t.Fatalf("answer rejected: %v", err)
		}
	}
}

// Exercise the real SDK boundary: a successful error render must not start
// any formatter or return a candidate for schema correction. The fake CLI
// records only its invocation count, never credentials or its environment.
func TestClaudeCreditBalanceStopsBeforeFormatting(t *testing.T) {
	resetClaudeCredEnv(t)
	dir := t.TempDir()
	script := filepath.Join(dir, "claude")
	count := filepath.Join(dir, "count")
	body := `#!/bin/sh
case "$*" in *--input-format*)
 while read -r line; do
  case "$line" in *'"type":"user"'*) break ;; esac
 done ;;
esac
printf 'call\n' >> "$CREDIT_TEST_COUNT"
printf '%s\n' '{"type":"system","subtype":"init","session_id":"credit-test","model":"fake","tools":[],"mcp_servers":[]}'
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"session_id":"credit-test","result":"Credit balance is too low","usage":{"input_tokens":0,"output_tokens":0},"total_cost_usd":0}'
`
	if err := os.WriteFile(script, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDIT_TEST_COUNT", count)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	b := &ClaudeCodeBackend{Logger: iterlog.Nop()}
	result, err := b.Execute(ctx, Task{Command: script, WorkDir: dir, NodeID: "reviewer", UserPrompt: "review", Model: "claude-opus-5-5", OutputSchema: json.RawMessage(`{"type":"object","properties":{"summary":{"type":"string"}},"required":["summary"]}`)})
	if !IsUsageWindow(err) || !IsAccountRefusal(err) {
		t.Fatalf("want account refusal, got %v", err)
	}
	if result.ParseFallback || result.FormattingPassUsed {
		t.Fatalf("refusal was formatted as an answer: fallback=%v formatter=%v", result.ParseFallback, result.FormattingPassUsed)
	}
	calls, readErr := os.ReadFile(count)
	if readErr != nil || strings.Count(string(calls), "call\n") != 1 {
		t.Fatalf("want exactly one invocation, count=%q err=%v", calls, readErr)
	}
}
