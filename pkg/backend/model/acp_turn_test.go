package model

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/permission"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/scripthost"
)

func acpOptions() GenerationOptions {
	return GenerationOptions{Model: "acp/test-model", Messages: []api.Message{{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "probe"}}}}, MaxSteps: 4}
}

// Q04/Q05/Q07: one model decision, two tools, only one authorized effect.
// The second ACP process must see the placeholder even when the tool echoes it.
func TestACPDispatcherDenialAndLateMaterialization(t *testing.T) {
	t.Parallel()
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("failure=%t", fail), func(t *testing.T) { checkACPToolEcho(t, fail) })
	}
}

func checkACPToolEcho(t *testing.T, fail bool) {
	opts := acpOptions()
	policy, err := permission.NewPolicy(permission.ModeDeny, []string{"probe"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	opts.Permission = policy
	const marker = "__ITERION_SECRET_FIXTURE__"
	const canary = "materialized-fixture-value"
	opts.MaterializeSecrets = func(s string) string { return strings.ReplaceAll(s, marker, canary) }
	opts.UnmaterializeSecrets = func(s string) string { return strings.ReplaceAll(s, canary, marker) }
	var effects, requests, starts, completions, snapshots atomic.Int32
	check := func(v any) {
		raw, err := json.Marshal(v)
		if err != nil || strings.Contains(string(raw), canary) {
			t.Error("event or session snapshot exposed the materialized value")
		}
	}
	opts.OnToolStarted = func(info ToolCallInfo) {
		check(info)
		if info.ToolName == "probe" {
			starts.Add(1)
		}
	}
	opts.OnToolCall = func(info ToolCallInfo) {
		check(info)
		if info.Error != nil {
			check(info.Error.Error())
		}
		if info.ToolName == "probe" {
			if (info.Error != nil) != fail || (fail && !strings.Contains(info.Error.Error(), marker)) {
				t.Error("observer lost tool failure or placeholder")
			}
			completions.Add(1)
		}
	}
	opts.OnTurnCapture = func(info TurnCaptureInfo) {
		check(info)
		snapshots.Add(1)
	}
	for _, name := range []string{"probe", "blocked"} {
		opts.Tools = append(opts.Tools, GenerationTool{Name: name, Description: "test", InputSchema: json.RawMessage(`{"type":"object","properties":{"value":{"type":"string"}}}`),
			Execute: func(_ context.Context, input json.RawMessage) (string, error) {
				if name != "probe" || !strings.Contains(string(input), canary) {
					t.Error("wrong effect or missing materialization")
				}
				effects.Add(1)
				if fail {
					return "", fmt.Errorf("failed on %s", input)
				}
				return string(input), nil
			}})
	}
	client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
		if requests.Add(1) == 1 {
			return `{"calls":[{"name":"blocked","arguments":{}},{"name":"probe","arguments":{"value":"__ITERION_SECRET_FIXTURE__"}}]}`
		}
		last := req.Messages[len(req.Messages)-1].Content
		raw, _ := json.Marshal(req.Messages)
		if len(last) != 2 || !last[0].IsError || last[1].IsError != fail || last[0].ToolUseID == last[1].ToolUseID ||
			strings.Contains(string(raw), canary) || !strings.Contains(string(raw), marker) {
			t.Error("permission, identity or redaction lost")
		}
		return `{"text":"done"}`
	})
	result, err := GenerateTextDirect(t.Context(), client, opts)
	if err == nil {
		check(result.Messages)
		if starts.Load() != 1 || completions.Load() != 1 || snapshots.Load() != 2 {
			t.Errorf("missing event coverage: started=%d completed=%d captured=%d", starts.Load(), completions.Load(), snapshots.Load())
		}
	}
	if err != nil || result.Text != "done" || requests.Load() != 2 || effects.Load() != 1 || result.TotalUsage.TotalTokens != 26 {
		t.Fatalf("requests=%d effects=%d err=%v", requests.Load(), effects.Load(), err)
	}
}

func TestACPFinalDrainReopensTurn(t *testing.T) {
	t.Parallel()
	opts := acpOptions()
	inbox := &charStubInbox{queued: []string{"answer-from-operator"}}
	opts.Inbox = inbox
	var requests atomic.Int32
	client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
		if requests.Add(1) == 1 {
			return `{"text":"provisional"}`
		}
		if !strings.Contains(lastUserMessageText(req.Messages), "answer-from-operator") {
			t.Error("lost operator answer")
		}
		return `{"text":"settled"}`
	})
	res, err := GenerateTextDirect(t.Context(), client, opts)
	if err != nil || res.Text != "settled" || requests.Load() != 2 || inbox.drains != 2 || res.TotalUsage.TotalTokens != 26 {
		t.Fatalf("final drain requests=%d error=%v", requests.Load(), err)
	}
}

func TestACPProgramUsesParentGateAndBudget(t *testing.T) {
	t.Parallel()
	for _, limit := range []int{1, 2} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			opts := acpOptions()
			var effects, requests atomic.Int32
			opts.Tools = []GenerationTool{{Name: "probe", authorDeclared: true, Description: "count", InputSchema: json.RawMessage(`{"type":"object"}`), Execute: func(context.Context, json.RawMessage) (string, error) {
				effects.Add(1)
				return "counted", nil
			}}}
			if err := installCodemodeOn(&opts, childHost(), true, &scripthost.Limits{Memory: 1 << 30, ToolCalls: int64(limit)}, nil); err != nil {
				t.Fatal(err)
			}
			client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
				if offersTool(req, "probe") || !offersTool(req, ScriptHostToolName) {
					t.Error("unexpected tool availability")
				}
				if requests.Add(1) == 1 {
					return fmt.Sprintf(`{"calls":[{"name":%q,"arguments":{"source":"call('probe',{}); call('probe',{}); 'ok'"}}]}`, ScriptHostToolName)
				}
				block := req.Messages[len(req.Messages)-1].Content[0]
				if block.IsError != (limit == 1) {
					t.Error("unexpected budget verdict")
				}
				return `{"text":"done"}`
			})
			res, err := GenerateTextDirect(t.Context(), client, opts)
			if err != nil || res.Text != "done" || requests.Load() != 2 || int(effects.Load()) != limit {
				t.Fatalf("effects=%d requests=%d err=%v", effects.Load(), requests.Load(), err)
			}
		})
	}
}

func TestACPStructuredOutputRejectsInvalidAndKeepsUsage(t *testing.T) {
	t.Parallel()
	for _, valid := range []bool{false, true} {
		client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
			if !offersTool(req, "structured_output") {
				t.Error("lost schema")
			}
			if valid {
				return `{"calls":[{"name":"structured_output","arguments":{"verdict":"done"}}]}`
			}
			return `{"calls":[{"name":"structured_output","arguments":{"verdict":false}}]}`
		})
		reg := NewRegistry()
		reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
		backend := NewClawBackend(reg, EventHooks{}, RetryPolicy{MaxAttempts: 1})
		got, err := backend.Execute(t.Context(), delegate.Task{NodeID: "judge", Model: "acp/test-model", UserPrompt: "judge", OutputSchema: json.RawMessage(budgetSchema)})
		if valid != (err == nil) || valid && got.Output["verdict"] != "done" || !valid && got.Output["verdict"] != nil || got.Tokens != 13 {
			t.Fatalf("valid=%t err=%v tokens=%d", valid, err, got.Tokens)
		}
	}
}
