//go:build clilive

package isolated

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acprunnertest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestACPWorker(t *testing.T) {
	image := os.Getenv("ITERION_ACP_TEST_IMAGE")
	if image == "" {
		t.Skip("requires the local ACP worker image")
	}
	t.Setenv("HOME", t.TempDir())
	provision, err := (Docker{Image: image, ControlTimeout: 30 * time.Second}).Provisioner(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	testACPWorker(t, provision)
}

func testACPWorker(t *testing.T, provision acp.Provision) {
	for _, tc := range []struct {
		name, effort string
		slot         secrets.Provider
		tokens       int
	}{{acprunnertest.ClaudeModel, "high", secrets.ProviderAnthropic, 26}, {acprunnertest.CodexModel, "xhigh", secrets.ProviderOpenAI, 28}} {
		for _, toolRunner := range []bool{false, true} {
			label := "direct"
			if toolRunner {
				label = "relay"
			}
			t.Run(tc.name+"/"+label, func(t *testing.T) {
				const witness = "worker-file-witness"
				const key = "acp-synthetic-credential"
				var calls, reads, steps atomic.Int32
				host := acp.Host{Provision: provision, RelayMaxCalls: 2,
					Transport: acprunnertest.Transport(func(r *http.Request) (*http.Response, error) {
						body, err := io.ReadAll(r.Body)
						data := string(body)
						if err != nil || strings.Contains(data, key) || !strings.Contains(data, "read_file") || !strings.Contains(data, `"effort":"`+tc.effort+`"`) ||
							(tc.slot == secrets.ProviderAnthropic && r.Header.Get("X-Api-Key") != key) || (tc.slot == secrets.ProviderOpenAI && r.Header.Get("Authorization") != "Bearer "+key) {
							t.Error("unexpected request or account")
						}
						n := calls.Add(1)
						if n > 2 || strings.Count(data, witness) != int(n-1) {
							t.Error("wrong number of tool results")
						}
						answer := `{"calls":[{"name":"read_file","arguments":{"path":"brief"}}]}`
						if n == 2 {
							answer = `{"text":"verified"}`
						}
						response := acprunnertest.VendorResponse(tc.name, answer)
						if tc.slot == secrets.ProviderAnthropic {
							response = strings.Replace(response, `"output_tokens":3`, `"output_tokens":3,"output_tokens_details":{"thinking_tokens":1}`, 1)
						}
						return acprunnertest.Response(200, response), nil
					})}
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
				defer cancel()
				ctx = store.WithLeaseIdentity(store.WithTenant(ctx, "tenant"), "tenant", "pool")
				ctx, err := store.WithRunValueFormat(ctx, store.RunValueFormat{RunID: "run", Format: store.ExactValueFormat})
				if err != nil {
					t.Fatal(err)
				}
				creds := secrets.Credentials{AmbientRefused: true, PinnedAPIKeys: map[secrets.Provider]string{tc.slot: key}, Fingerprints: map[string]string{string(tc.slot): "actual"}}
				ctx = model.WithACPHost(secrets.WithCredentials(ctx, creds), "tenant", "run", host)
				spend := credroute.KeySpend(creds, tc.slot)
				hooks := model.EventHooks{OnLLMStepFinish: func(_ string, s model.LLMStepInfo) {
					if s.Credential != spend || s.Provider != string(tc.slot) || s.ReasoningTokens != 1 || s.CacheReadTokens != 2 || s.FinishReason == "unknown" {
						t.Error("incomplete step or wrong account")
					}
					steps.Add(1)
				}, OnToolCall: func(_ string, c model.LLMToolCallInfo) {
					if c.Output != witness || c.Error != nil || c.ToolName != "read_file" {
						t.Error("incorrect tool execution")
					}
					reads.Add(1)
				}}
				backend := model.NewClawBackend(model.NewRegistry(), hooks, model.RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1})
				task := delegate.Task{NodeID: "work", Model: "acp/" + tc.name, UserPrompt: "Read the brief.", ReasoningEffort: tc.effort, MaxTokens: 200,
					WorkDir: t.TempDir(), HasTools: true, ToolMaxSteps: 3, Values: delegate.ExactValueContract(), ToolDefs: []delegate.ToolDef{{
						Name: "read_file", Description: "Read one file.", InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
						Execute: func(context.Context, json.RawMessage) (string, error) {
							if toolRunner {
								t.Error("tool ran on launcher")
							}
							return witness, nil
						},
					}}}
				if toolRunner {
					task.Sandbox = acprunnertest.NewIsolatedRunner(t, os.Getenv("ITERION_ACP_RUNNER"), "brief", witness)
				}
				result, err := backend.Execute(ctx, task)
				if err != nil || result.Output["text"] != "verified" || result.Credential != spend || result.Tokens != tc.tokens || result.ThinkingTokens != 2 ||
					calls.Load() != 2 || reads.Load() != 1 || steps.Load() != 2 || result.UnreportedCalls != 0 {
					t.Fatalf("worker error=%T requests=%d reads=%d steps=%d tokens=%d thinking=%d unknown=%d", err, calls.Load(), reads.Load(), steps.Load(), result.Tokens, result.ThinkingTokens, result.UnreportedCalls)
				}
			})
		}
	}
}
