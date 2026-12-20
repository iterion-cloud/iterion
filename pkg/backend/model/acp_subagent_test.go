package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/permission"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
	"github.com/iterion-cloud/iterion/pkg/scripthost"
)

// The agent tool creates a Claw child with its own ACP conversation. Its
// identity, policy and spend must survive the round trip through the tool.
func TestACPSubagentInheritsPolicyAndReportsToParent(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"complete", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var requests, effects atomic.Int32
			var mu sync.Mutex
			steps := make(map[string]int)
			hooks := EventHooks{OnLLMStepFinish: func(node string, step LLMStepInfo) {
				if step.UsageUnreported || step.InputTokens != 10 || step.OutputTokens != 3 {
					t.Errorf("missing ACP usage for %q", node)
				}
				mu.Lock()
				defer mu.Unlock()
				steps[node] += step.InputTokens + step.OutputTokens
			}}
			client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
				switch requests.Add(1) {
				case 1:
					return `{"calls":[{"name":"agent","arguments":{"description":"check","prompt":"child-only"}}]}`
				case 2:
					if len(req.Messages) != 1 || lastUserMessageText(req.Messages) != "child-only" ||
						offersTool(req, "agent") || !offersTool(req, "blocked") || !offersTool(req, "probe") {
						t.Error("child did not receive a separate conversation and bounded tools")
					}
					return `{"calls":[{"name":"blocked","arguments":{}},{"name":"probe","arguments":{}}]}`
				case 3:
					results := req.Messages[len(req.Messages)-1].Content
					if len(results) != 2 || !results[0].IsError || results[1].IsError ||
						len(results[1].Content) != 1 || results[1].Content[0].Text != "observed" {
						t.Error("child lost the parent's permission decision")
					}
					return `{"text":"child done"}`
				case 4:
					results := req.Messages[len(req.Messages)-1].Content
					var report struct {
						ID     string `json:"agent_id"`
						Model  string `json:"model"`
						Text   string `json:"text"`
						Input  int    `json:"input_tokens"`
						Output int    `json:"output_tokens"`
					}
					if len(results) != 1 || results[0].IsError || len(results[0].Content) != 1 ||
						json.Unmarshal([]byte(results[0].Content[0].Text), &report) != nil ||
						report.ID == "" || report.Text != "child done" || report.Model != "acp/test-model" ||
						report.Input != 20 || report.Output != 6 {
						t.Error("incomplete agent report")
					}
					mu.Lock()
					defer mu.Unlock()
					if steps["subagent:"+report.ID] != 26 {
						t.Error("child steps cannot be attributed to the agent report")
					}
					return `{"text":"parent done"}`
				default:
					t.Error("unexpected ACP turn")
					return `{"text":"unexpected"}`
				}
			})
			reg := NewRegistry()
			reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
			runner := NewSubagentRunner(reg, tool.NewRegistry(), hooks, nil, "")
			defs := []delegate.ToolDef{agentToolDefFor(t, runner)}
			for _, name := range []string{"blocked", "probe"} {
				defs = append(defs, delegate.ToolDef{Name: name, InputSchema: json.RawMessage(`{"type":"object"}`),
					Execute: func(toolCtx context.Context, _ json.RawMessage) (string, error) {
						effects.Add(1)
						if name != "probe" {
							t.Error("denied child tool ran")
						}
						if mode == "cancel" {
							cancel()
							if !errors.Is(toolCtx.Err(), context.Canceled) {
								t.Error("parent cancellation did not reach the child")
							}
							return "", toolCtx.Err()
						}
						return "observed", nil
					}})
			}
			policy, err := permission.NewPolicy(permission.ModeDeny, []string{"agent", "probe"}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			backend := NewClawBackend(reg, hooks, RetryPolicy{MaxAttempts: 1})
			result, err := backend.Execute(ctx, delegate.Task{
				NodeID: "parent", Model: "acp/test-model", UserPrompt: "Delegate.",
				Permission: policy, HasTools: true, ToolDefs: defs, ToolMaxSteps: 3,
			})
			mu.Lock()
			defer mu.Unlock()
			want := 26
			if mode == "cancel" {
				want = 13
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("parent did not stop with the child: %v", err)
				}
			} else if err != nil || result.Output["text"] != "parent done" || result.Output["_tokens"] != 52 {
				t.Fatalf("missing final parent answer or aggregate tokens: %v", err)
			}
			if len(steps) != 2 || steps["parent"] != want || result.Tokens != 2*want ||
				int(requests.Load())*13 != result.Tokens || effects.Load() != 1 {
				t.Fatalf("step tokens %v, aggregate %d, prompts %d, effects %d", steps, result.Tokens, requests.Load(), effects.Load())
			}
			for id, tokens := range steps {
				if id != "parent" && (!strings.HasPrefix(id, "subagent:") || tokens != want) {
					t.Fatalf("child attribution %q, tokens %d", id, tokens)
				}
			}
		})
	}
}

// Both configurations launch the same program and one child at a time.
// The second child may start only when the first one's settled token usage
// leaves enough room. A refused spawn must never open another ACP turn.
func TestACPScriptedSubagentReserve(t *testing.T) {
	t.Parallel()
	for _, children := range []int{1, 2} {
		t.Run(fmt.Sprint(children), func(t *testing.T) {
			var parent, child atomic.Int32
			client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
				if !offersTool(req, ScriptHostToolName) {
					if offersTool(req, "agent") || lastUserMessageText(req.Messages) != "child" {
						t.Error("scripted agent received the wrong prompt or recursive tools")
					}
					child.Add(1)
					return `{"text":"child done"}`
				}
				if parent.Add(1) == 1 {
					return fmt.Sprintf(`{"calls":[{"name":%q,"arguments":{"source":"call('agent',{description:'first', prompt:'child'}); call('agent',{description:'second', prompt:'child'}); 'ok'"}}]}`, ScriptHostToolName)
				}
				last := req.Messages[len(req.Messages)-1].Content
				if len(last) != 1 || last[0].IsError != (children == 1) ||
					(children == 1 && (len(last[0].Content) != 1 || !strings.Contains(last[0].Content[0].Text, "subagent reserve spent"))) {
					t.Error("script did not see the token reserve verdict")
				}
				return `{"text":"parent done"}`
			})
			reg := NewRegistry()
			reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
			runner := NewSubagentRunner(reg, tool.NewRegistry(), EventHooks{}, nil, "")
			opts := acpOptions()
			opts.Tools = toolDefsToGeneration([]delegate.ToolDef{agentToolDefFor(t, runner)})
			ctx := WithParentLoop(t.Context(), ParentLoop{Model: opts.Model, Tools: opts.Tools, MaxSteps: opts.MaxSteps})
			spend := &SubagentSpend{}
			reserve := spend.ArmReserve(&scripthost.SubagentReserve{Tokens: int64(children * 13), TokensPerAgent: 13, Concurrent: 1})
			ctx = WithSubagentSpend(ctx, spend)
			if err := installCodemodeOn(&opts, childHost(), false, &scripthost.Limits{Memory: 1 << 30}, &reserve); err != nil {
				t.Fatal(err)
			}
			result, err := GenerateTextDirect(ctx, client, opts)
			usage, _ := spend.Total()
			if err != nil || result.Text != "parent done" || result.TotalUsage.TotalTokens != 26 || parent.Load() != 2 ||
				int(child.Load()) != children || usage.InputTokens != 10*children || usage.OutputTokens != 3*children {
				t.Fatalf("parent turns %d, children %d, child tokens %d, err=%v", parent.Load(), child.Load(), usage.TotalTokens, err)
			}
			if held, active, lost := spend.SubagentReserveState(); held != 0 || active != 0 || lost != 0 {
				t.Fatalf("unsettled reserve: held=%d active=%d lost=%d", held, active, lost)
			}
		})
	}
}

// Claw can hand a persisted slot to another run without a native ACP fork.
// Both branches replay the shared prefix once and then diverge. Every new
// receipt bills one turn, regardless of how much history it carried.
func TestACPForkedClawSlotIsolatesReplies(t *testing.T) {
	t.Parallel()
	for _, structured := range []bool{false, true} {
		t.Run(fmt.Sprintf("structured=%t", structured), func(t *testing.T) { checkACPClawSlot(t, structured) })
	}
}

func checkACPClawSlot(t *testing.T, structured bool) {
	reply := func(prev string) string {
		if structured {
			return fmt.Sprintf(`{"answer":"%s-reply"}`, prev)
		}
		return prev + "-reply"
	}
	field := "text"
	var schema json.RawMessage
	if structured {
		field = "answer"
		schema = json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`)
	}
	const session, slot = "conversation-id", "review"
	exec := &ClawExecutor{sessions: newNodeSessionStore()}
	run := func(id, prompt string, prior ...string) {
		t.Helper()
		var requests atomic.Int32
		client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
			requests.Add(1)
			if len(req.Messages) != len(prior)*2+1 || lastUserMessageText(req.Messages) != prompt {
				t.Errorf("run %q received the wrong prompt or history length", id)
			} else {
				for i, prev := range prior {
					user, assistant := req.Messages[2*i], req.Messages[2*i+1]
					if user.Role != "user" || len(user.Content) != 1 || user.Content[0].Text != prev ||
						assistant.Role != "assistant" || len(assistant.Content) != 1 || assistant.Content[0].Text != reply(prev) {
						t.Errorf("run %q lost history at turn %d", id, i+1)
					}
				}
			}
			if !structured {
				return fmt.Sprintf(`{"text":"%s-reply"}`, prompt)
			}
			return fmt.Sprintf(`{"calls":[{"name":"structured_output","arguments":{"answer":"%s-reply"}}]}`, prompt)
		})
		reg := NewRegistry()
		reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
		b := NewClawBackend(reg, EventHooks{}, RetryPolicy{MaxAttempts: 1})
		ctx := withRuntimeContext(t.Context(), id, exec.sessions)
		got, err := b.Execute(ctx, delegate.Task{
			NodeID: "judge", Model: "acp/test-model", UserPrompt: prompt, SessionID: session, SessionSlot: slot,
			OutputSchema: schema,
		})
		if err != nil || got.Output[field] != prompt+"-reply" || got.SessionID != session || got.SessionFingerprint != "claw:acp" ||
			got.Tokens != 13 || requests.Load() != 1 {
			t.Fatalf("run %q lost its answer or identity, requests=%d tokens=%d err=%v", id, requests.Load(), got.Tokens, err)
		}
	}
	run("parent", "first")
	blob := exec.packClawSession("parent", slot, session, "claw:acp")
	if err := exec.UnpackSession(WithRunID(t.Context(), "child"), delegate.BackendClaw, session, blob); err != nil {
		t.Fatal(err)
	}
	run("child", "branch", "first")
	run("parent", "trunk", "first")
	run("child", "follow-up", "first", "branch")
}

// A missing child receipt must stop the parent and any remaining siblings.
// The first parent call is billed and the lost child is counted once.
func TestACPLostSubagentReceiptStopsParent(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"direct", "script"} {
		t.Run(path, func(t *testing.T) {
			var opens, calls atomic.Int32
			client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
				switch calls.Add(1) {
				case 1:
					if path == "script" {
						return fmt.Sprintf(`{"calls":[{"name":%q,"arguments":{"source":"call('agent',{description:'first', prompt:'child'}); call('agent',{description:'second', prompt:'again'})"}}]}`, ScriptHostToolName)
					}
					return `{"calls":[{"name":"agent","arguments":{"description":"first","prompt":"child"}},{"name":"agent","arguments":{"description":"second","prompt":"again"}}]}`
				case 2:
					if lastUserMessageText(req.Messages) != "child" {
						t.Error("wrong child")
					}
					return `{"text":"child decision"}`
				default:
					t.Error("another inference after an unreported child call")
					return `{"text":"unexpected"}`
				}
			})
			start := client.Open
			client.Open = func(ctx context.Context, limits acp.Limits) (acp.TurnLaunch, error) {
				launch, err := start(ctx, limits)
				if opens.Add(1) == 2 {
					launch.Report = func() (acp.Receipt, error) { return acp.Receipt{}, acp.ErrIndeterminate }
				}
				return launch, err
			}
			reg := NewRegistry()
			reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
			child := NewSubagentRunner(reg, tool.NewRegistry(), EventHooks{}, nil, "")
			defs := []delegate.ToolDef{agentToolDefFor(t, child)}
			var tokens, unknown int
			var err error
			if path == "direct" {
				backend := NewClawBackend(reg, EventHooks{}, RetryPolicy{MaxAttempts: 2})
				var result delegate.Result
				result, err = backend.Execute(t.Context(), delegate.Task{NodeID: "parent", Model: "acp/test-model", UserPrompt: "Delegate.", HasTools: true, ToolDefs: defs, ToolMaxSteps: 3})
				tokens, unknown = result.Tokens, result.UnreportedCalls
			} else {
				opts := acpOptions()
				opts.Tools = toolDefsToGeneration(defs)
				ctx := WithParentLoop(t.Context(), ParentLoop{Model: opts.Model, Tools: opts.Tools, MaxSteps: opts.MaxSteps})
				spend := &SubagentSpend{}
				reserve := spend.ArmReserve(&scripthost.SubagentReserve{Tokens: 26, TokensPerAgent: 13, Concurrent: 1})
				if err := installCodemodeOn(&opts, childHost(), false, &scripthost.Limits{Memory: 1 << 30}, &reserve); err != nil {
					t.Fatal(err)
				}
				var result *TextResult
				result, err = GenerateTextDirect(WithSubagentSpend(ctx, spend), client, opts)
				usage, _ := spend.Total()
				tokens, unknown = partialUsage(result).TotalTokens+usage.TotalTokens, partialUsage(result).UnreportedCalls+usage.UnreportedCalls
			}
			if !errtrack.IsAmbiguousEffect(err) || calls.Load() != 2 || opens.Load() != 2 || tokens != 13 || unknown != 1 {
				t.Fatalf("opens=%d requests=%d tokens=%d unknown=%d err=%v", opens.Load(), calls.Load(), tokens, unknown, err)
			}
		})
	}
}

func TestACPSessionRecordsVerdictAfterTools(t *testing.T) {
	t.Parallel()
	for _, recovery := range []bool{false, true} {
		t.Run(fmt.Sprintf("recovery=%t", recovery), func(t *testing.T) {
			store := newNodeSessionStore()
			ctx := withRuntimeContext(t.Context(), "run", store)
			var requests atomic.Int32
			client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
				switch requests.Add(1) {
				case 1:
					return `{"calls":[{"name":"probe","arguments":{}}]}`
				case 2:
					if recovery {
						return `{"text":"ready to report"}`
					}
					return `{"text":"{\"answer\":\"done\"}"}`
				default:
					return `{"calls":[{"name":"structured_output","arguments":{"answer":"done"}}]}`
				}
			})
			reg := NewRegistry()
			reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
			b := NewClawBackend(reg, EventHooks{}, RetryPolicy{MaxAttempts: 1})
			result, err := b.Execute(ctx, delegate.Task{
				NodeID: "judge", Model: "acp/test-model", SessionID: "thread", SessionSlot: "review", UserPrompt: "check",
				OutputSchema: json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`),
				HasTools:     true, ToolMaxSteps: 3, ToolDefs: []delegate.ToolDef{{
					Name: "probe", Description: "check", InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
					Execute: func(context.Context, json.RawMessage) (string, error) { return "ok", nil },
				}},
			})
			history := store.load("run", "review")
			if err != nil || result.Output["answer"] != "done" || result.FormattingPassUsed != recovery || result.Tokens != int(requests.Load())*13 {
				t.Fatalf("unexpected verdict or accounting: requests=%d error=%v", requests.Load(), err)
			}
			if len(history) < 4 || history[len(history)-1].Role != "assistant" || lastAssistantText(history) != `{"answer":"done"}` {
				t.Fatalf("session missing final verdict after %d requests", requests.Load())
			}
		})
	}
}

func TestACPSubagentReserveIncludesSeparateCache(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		model       string
		read, write int
		consumed    int64
	}{
		{"acp/gpt-5.4", 10, 0, 23},
		{"acp/claude-sonnet-4-6", 7, 3, 23},
		{"openai/gpt-5.4", 10, 0, 13},
	} {
		for _, delta := range []int64{-1, 0} {
			var s SubagentSpend
			s.ArmReserve(&scripthost.SubagentReserve{Tokens: tc.consumed + 13 + delta, TokensPerAgent: 13, Concurrent: 1})
			first, err := s.ReserveSubagent()
			if err != nil {
				t.Fatal(err)
			}
			s.Record(t.Context(), tc.model, Usage{InputTokens: 10, OutputTokens: 3, CacheReadTokens: tc.read, CacheWriteTokens: tc.write})
			first.Release()
			next, err := s.ReserveSubagent()
			if (err == nil) != (delta == 0) {
				t.Fatalf("%s delta=%d admitted=%t", tc.model, delta, err == nil)
			}
			next.Release()
			usage, _ := s.Total()
			if usage.TotalTokens != 13 || usage.CacheReadTokens != tc.read || usage.CacheWriteTokens != tc.write {
				t.Error("receipt counters changed")
			}
		}
	}
}

func TestACPRelayChildInheritsGenerationLimits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		spec, effort string
		cap          int
	}{
		{relaySpec, "high", 200},
		{"acp/gpt-5.4", "xhigh", 160},
		{"acp/gpt-5.4", "none", 0},
		{relaySpec, "", 212},
	} {
		t.Run(tc.spec+"/"+tc.effort, func(t *testing.T) {
			var turns, children atomic.Int32
			provider := acptest.Provider(t, func(r api.CreateMessageRequest) string {
				if turns.Add(1) == 1 {
					return `{"calls":[{"name":"agent","arguments":{"description":"check","prompt":"child-only"}}]}`
				}
				if lastUserMessageText(r.Messages) == "child-only" {
					children.Add(1)
					return `{"text":"child done"}`
				}
				return `{"text":"parent done"}`
			})
			provider.Model = strings.TrimPrefix(tc.spec, "acp/")
			provider.RelayMaxCalls = 3
			task := delegate.Task{NodeID: "work", Model: tc.spec, UserPrompt: "test", ReasoningEffort: tc.effort, MaxTokens: tc.cap, HasTools: true, ToolMaxSteps: 3}
			wire := newModelRelay(task, provider)
			client := acp.NewRelayClient(provider.Model, func(ctx context.Context, b json.RawMessage) (json.RawMessage, error) {
				var r api.CreateMessageRequest
				if json.Unmarshal(b, &r) != nil || r.MaxTokens != wire.maxTokens || r.ReasoningEffort != tc.effort {
					t.Error("lost generation limits")
				}
				return wire.request(ctx, b)
			})
			reg := NewSandboxRunnerRegistry(nil)
			if err := reg.BindModelRelay(tc.spec, client); err != nil {
				t.Fatal(err)
			}
			runner := NewSubagentRunner(reg, tool.NewRegistry(), EventHooks{}, nil, "")
			task.ToolDefs = []delegate.ToolDef{agentToolDefFor(t, runner)}
			backend := NewClawBackend(reg, EventHooks{}, RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1})
			r, err := backend.Execute(t.Context(), task)
			if err != nil || r.Tokens != 39 || turns.Load() != 3 || children.Load() != 1 || r.Output["text"] != "parent done" {
				t.Errorf("error=%T turns=%d children=%d tokens=%d", err, turns.Load(), children.Load(), r.Tokens)
			}
		})
	}
}
