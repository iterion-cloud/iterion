package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/modelroute"
	"github.com/iterion-cloud/iterion/pkg/backend/permission"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
)

func TestACPFormattingAfterTool(t *testing.T) {
	t.Parallel()
	for _, spec := range []string{relaySpec, "acp/gpt-5.4"} {
		for _, mode := range []string{"direct", "relay", "changed", "exhausted", "repeat", "direct-meter", "relay-meter", "direct-cap", "relay-cap", "direct-setup", "relay-setup"} {
			t.Run(spec+"/"+mode, func(t *testing.T) {
				placement, fault, _ := strings.Cut(mode, "-")
				var calls, effects, opens atomic.Int32
				var capOutput int
				client := acptest.Provider(t, func(api.CreateMessageRequest) string {
					switch calls.Add(1) {
					case 1:
						return `{"calls":[{"name":"probe","arguments":{}}]}`
					case 2:
						return `{"text":"ordinary prose"}`
					case 3:
						return `{"bad":"missing schema call"}`
					}
					if mode == "repeat" {
						return `{"bad":"still malformed"}`
					}
					return `{"calls":[{"name":"structured_output","arguments":{"verdict":true,"reason":"ok"}}]}`
				})
				client.Model = modelroute.Parse(spec).Wire
				client.RelayMaxCalls = 6
				if mode == "exhausted" {
					client.RelayMaxCalls = 3
				}
				open := client.Open
				client.Open = func(ctx context.Context, limits acp.Limits) (acp.TurnLaunch, error) {
					if limits.Model != client.Model || (calls.Load() == 3) != (limits.ReasoningEffort == "low") {
						t.Error("unexpected model or effort")
					}
					if opens.Add(1) != 3 {
						return open(ctx, limits)
					}
					if fault == "setup" {
						return acp.TurnLaunch{}, &delegate.ErrCapabilityUnsupported{Capability: "test"}
					}
					launch, err := open(ctx, limits)
					if fault == "meter" || fault == "cap" {
						report := launch.Report
						launch.Report = func() (acp.Receipt, error) {
							r, e := report()
							if fault == "meter" {
								r.Input++
							} else {
								r.Output = limits.MaxTokens + 1
								capOutput = r.Output
							}
							return r, e
						}
					}
					return launch, err
				}
				wire, err := SchemaToJSON(verdictWorkflow().Schemas["verdict_schema"])
				if err != nil {
					t.Fatal(err)
				}
				task := delegate.Task{NodeID: "judge", Model: spec, ReasoningEffort: "high", UserPrompt: "test", OutputSchema: wire, HasTools: true, ToolMaxSteps: 3,
					ToolDefs: []delegate.ToolDef{{Name: "probe", Description: "check", InputSchema: json.RawMessage(`{"type":"object","properties":{}}`), Execute: func(context.Context, json.RawMessage) (string, error) { effects.Add(1); return "observed", nil }}}}
				reg := NewRegistry()
				reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
				relay := newModelRelay(task, client)
				if placement != "direct" {
					reg = NewSandboxRunnerRegistry(nil)
					peer := acp.NewRelayClient(client.Model, func(ctx context.Context, data json.RawMessage) (json.RawMessage, error) {
						if mode == "changed" && relay.formatRetry != nil {
							data = bytes.Replace(data, []byte("observed"), []byte("different"), 1)
						}
						raw, err := relay.request(ctx, data)
						if errors.Is(err, delegate.ErrModelRelayTerminal) && len(raw) > 0 {
							return raw, nil
						}
						return raw, err
					})
					if err := reg.BindModelRelay(spec, peer); err != nil {
						t.Fatal(err)
					}
				}
				backend := NewClawBackend(reg, EventHooks{}, RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1})
				result, err := backend.Execute(t.Context(), task)
				if placement != "direct" {
					relay.completed = true
					relay.settle(t.Context(), &result, &err)
				}
				authorized := mode == "direct" || mode == "relay"
				want := int32(4)
				if mode == "changed" || mode == "exhausted" {
					want = 3
				}
				if fault != "" {
					want = 3
					wantTokens := 40 // third receipt includes one extra input token
					switch fault {
					case "cap":
						wantTokens = 26 + 10 + capOutput
					case "setup":
						want = 2
						wantTokens = 26
					}
					if opens.Load() != 3 || result.Tokens != wantTokens {
						t.Fatalf("terminal refusal reopened or lost bill, opens=%d tokens=%d", opens.Load(), result.Tokens)
					}
				}
				if (err == nil) != authorized || (result.Output["reason"] == "ok") != authorized || effects.Load() != 1 || calls.Load() != want || (fault == "" && result.Tokens != int(want)*13) || result.UnreportedCalls != 0 {
					t.Fatalf("failure=%T calls=%d effects=%d tokens=%d", err, calls.Load(), effects.Load(), result.Tokens)
				}
			})
		}
	}
}

func TestACPCancelDuringSetup(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"provision", "configure", "guard"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = delegate.WithModelEffectGuard(ctx, func(context.Context) error {
				if stage != "guard" {
					t.Error("early admission")
				}
				cancel()
				return ctx.Err()
			}, nil)
			var prompts, steps atomic.Int32
			client := acptest.Provider(t, func(api.CreateMessageRequest) string { prompts.Add(1); return `{"text":"unused"}` })
			client.Model = modelroute.ACPClaudeModel
			open := client.Open
			client.Open = func(ctx context.Context, l acp.Limits) (acp.TurnLaunch, error) {
				if stage == "provision" {
					cancel()
					return acp.TurnLaunch{}, ctx.Err()
				}
				launch, err := open(ctx, l)
				if stage == "configure" {
					launch.Configure = func(ctx context.Context, _ *acp.Client, _ string) error { cancel(); return ctx.Err() }
				}
				return launch, err
			}
			reg := NewRegistry()
			reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
			b := NewClawBackend(reg, EventHooks{OnLLMStepFinish: func(string, LLMStepInfo) { steps.Add(1) }}, RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1})
			r, err := b.Execute(ctx, delegate.Task{NodeID: "work", Model: relaySpec, UserPrompt: "test"})
			if !errors.Is(err, context.Canceled) || prompts.Load() != 0 || steps.Load() != 0 || r.UnreportedCalls != 0 || r.Tokens != 0 {
				t.Errorf("error=%T prompts=%d unknown=%d steps=%d", err, prompts.Load(), r.UnreportedCalls, steps.Load())
			}
		})
	}
}

// A fresh step budget after a human answer does not imply a second
// mandatory tool. The answer can already complete the task.
func TestACPAnswerCanFinishWithoutAnotherTool(t *testing.T) {
	t.Parallel()
	for _, spec := range []string{relaySpec, "acp/gpt-5.4"} {
		for _, placement := range []string{"direct", "relay"} {
			t.Run(spec+"/"+placement, func(t *testing.T) {
				var prompts atomic.Int32
				client := acptest.Provider(t, func(r api.CreateMessageRequest) string {
					prompts.Add(1)
					last := r.Messages[len(r.Messages)-1].Content
					if len(last) != 1 || last[0].ToolUseID != "choice" || len(last[0].Content) != 1 || last[0].Content[0].Text != "yes" || r.ToolChoice != nil && r.ToolChoice.Type == "any" {
						t.Error("wrong answer or extra required tool")
					}
					return `{"text":"selected"}`
				})
				client.Model = modelroute.Parse(spec).Wire
				client.RelayMaxCalls = 1
				task := delegate.Task{NodeID: "work", Model: spec, HasTools: true, ToolMaxSteps: 1, ResumeAnswer: "yes", ResumePendingToolUseID: "choice",
					ResumeConversation: json.RawMessage(`[
 {"role":"user","content":[{"type":"text","text":"read the label and confirm it with me"}]},
 {"role":"assistant","content":[{"type":"tool_use","id":"read","name":"read_file","input":{"path":"label"}}]},
 {"role":"user","content":[{"type":"tool_result","tool_use_id":"read","content":[{"type":"text","text":"selected"}]}]},
 {"role":"assistant","content":[{"type":"tool_use","id":"choice","name":"ask_user","input":{"question":"is selected okay?"}}]}]`)}
				for _, name := range []string{"read_file", "ask_user"} {
					task.ToolDefs = append(task.ToolDefs, delegate.ToolDef{Name: name, InputSchema: json.RawMessage("{}"), Execute: func(context.Context, json.RawMessage) (string, error) {
						t.Error("unexpected second action")
						return "", nil
					}})
				}
				reg := NewRegistry()
				reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
				relay := newModelRelay(task, client)
				if placement == "relay" {
					reg = NewSandboxRunnerRegistry(nil)
					if err := reg.BindModelRelay(spec, acp.NewRelayClient(client.Model, relay.request)); err != nil {
						t.Fatal(err)
					}
				}
				b := NewClawBackend(reg, EventHooks{}, RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1})
				result, err := b.Execute(t.Context(), task)
				if placement == "relay" {
					relay.completed = true
					relay.settle(t.Context(), &result, &err)
				}
				if err != nil || result.Output["text"] != "selected" || prompts.Load() != 1 || result.Tokens != 13 {
					t.Fatalf("failure=%T prompts=%d tokens=%d", err, prompts.Load(), result.Tokens)
				}
			})
		}
	}
}

// A real result returned at resume already satisfies the initial tool choice.
// Go directly to validation and keep the exact bill on a terminal refusal.
func TestACPResumeThenCorrection(t *testing.T) {
	t.Parallel()
	for _, spec := range []string{"acp/gpt-5.4", relaySpec} {
		for _, placement := range []string{"direct", "relay"} {
			for _, kind := range []string{"approval", "question"} {
				for _, fault := range []string{"none", "meter", "cap", "unknown", "prepare"} {
					t.Run(spec+"/"+placement+"/"+kind+"/"+fault, func(t *testing.T) {
						var requests, opens atomic.Int32
						provider := acptest.Provider(t, func(r api.CreateMessageRequest) string {
							n := requests.Add(1)
							if n == 1 {
								last := r.Messages[len(r.Messages)-1].Content
								if len(last) != 1 || last[0].Type != "tool_result" || last[0].ToolUseID != "choice" {
									t.Error("wrong resume result")
								}
								if r.ToolChoice != nil && r.ToolChoice.Type == "any" {
									t.Error("repeat action required")
								}
							}
							if r.ToolChoice != nil && r.ToolChoice.Name == "structured_output" {
								return `{"calls":[{"name":"structured_output","arguments":{"verdict":true,"reason":"ready"}}]}`
							}
							return `{"text":"label selected"}`
						})
						provider.Model = modelroute.Parse(spec).Wire
						provider.RelayMaxCalls = 8
						open := provider.Open
						provider.Open = func(ctx context.Context, l acp.Limits) (acp.TurnLaunch, error) {
							if opens.Add(1) != 2 {
								return open(ctx, l)
							}
							if fault == "prepare" {
								return acp.TurnLaunch{}, &delegate.ErrCapabilityUnsupported{Capability: "test"}
							}
							launch, err := open(ctx, l)
							report := launch.Report
							launch.Report = func() (acp.Receipt, error) {
								r, e := report()
								switch fault {
								case "meter":
									r.Input++
								case "cap":
									r.Output = l.MaxTokens + 1
								case "unknown":
									return acp.Receipt{}, errors.New("missing")
								}
								return r, e
							}
							return launch, err
						}
						reg := NewRegistry()
						reg.Register("acp", func(string) (api.APIClient, error) { return provider, nil })
						ctx := WithNodeID(WithRunID(t.Context(), "run"), "agent")
						const input = `{"label":"cyan"}`
						spent, calls := false, 0
						output, err := SchemaToJSON(verdictWorkflow().Schemas["verdict_schema"])
						if err != nil {
							t.Fatal(err)
						}
						task := delegate.Task{NodeID: "agent", Model: spec, HasTools: true, ToolMaxSteps: 4, MaxTokens: 200, ReasoningEffort: "high", OutputSchema: output, ResumePendingToolUseID: "choice"}
						if kind == "approval" {
							ctx = WithExactClawApproval(ctx, "run", "agent", "choose_label", json.RawMessage(input), func(context.Context) (bool, error) {
								if spent {
									return false, nil
								}
								spent = true
								return true, nil
							})
							task.Permission, err = permission.NewPolicy(permission.ModeAsk, nil, nil, nil)
							if err != nil {
								t.Fatal(err)
							}
							task.ResumeConversation = json.RawMessage(`[{"role":"assistant","content":[{"type":"tool_use","id":"choice","name":"choose_label","input":` + input + `}]}]`)
							task.ResumeAnswer = "allow once"
							task.ToolDefs = []delegate.ToolDef{{Name: "choose_label", InputSchema: json.RawMessage("{}"), Execute: func(context.Context, json.RawMessage) (string, error) { calls++; return "label selected", nil }}}
						} else {
							task.ResumeConversation = json.RawMessage(`[{"role":"assistant","content":[{"type":"tool_use","id":"choice","name":"ask_user","input":{"question":"is selected okay?"}}]}]`)
							task.ResumeAnswer = "yes"
							task.ToolDefs = []delegate.ToolDef{{Name: "ask_user", InputSchema: json.RawMessage("{}"), Execute: func(context.Context, json.RawMessage) (string, error) { calls++; return "wrong", nil }}}
						}
						wire := newModelRelay(task, provider)
						if placement == "relay" {
							reg = NewSandboxRunnerRegistry(nil)
							if err := reg.BindModelRelay(spec, acp.NewRelayClient(provider.Model, func(ctx context.Context, b json.RawMessage) (json.RawMessage, error) {
								v, e := wire.request(ctx, b)
								if errors.Is(e, delegate.ErrModelRelayTerminal) && len(v) > 0 {
									return v, nil
								}
								return v, e
							})); err != nil {
								t.Fatal(err)
							}
						}
						b := NewClawBackend(reg, EventHooks{}, RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1})
						result, err := b.Execute(ctx, task)
						if placement == "relay" {
							wire.completed = true
							wire.settle(ctx, &result, &err)
						}
						wantTokens, wantUnknown := 26, 0
						switch fault {
						case "meter":
							wantTokens++
						case "cap":
							wantTokens = 13 + 10 + task.MaxTokens + 1
						case "unknown":
							wantTokens, wantUnknown = 13, 1
						case "prepare":
							wantTokens = 13
						}
						if result.Tokens != wantTokens || result.UnreportedCalls != wantUnknown {
							t.Errorf("charge=%d unknown=%d want %d/%d", result.Tokens, result.UnreportedCalls, wantTokens, wantUnknown)
						}
						if (kind == "approval" && calls != 1) || (kind == "question" && calls != 0) {
							t.Error("resumed tool count")
						}
						if fault == "none" {
							if requests.Load() != 2 || err != nil || result.Output["reason"] != "ready" || result.Tokens != int(requests.Load())*13 {
								t.Error("control")
							}
						} else if err == nil || opens.Load() > 2 || result.Output["reason"] == "ready" {
							t.Error("terminal refusal swallowed")
						}
					})
				}
			}
		}
	}
}
