package model

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/modelroute"
	"github.com/iterion-cloud/iterion/pkg/backend/permission"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A retry of an ACP invocation that carries its own history (a resumed
// pause) must replay the completed tool round it already ran. Starting
// again from the task's carried conversation would execute the probe a
// second time and bill the turn again.
//
// Mutant: drop the invocation's progress and the retry asks probe anew:
// effects=2, ToolTurns=2 for tool_max_steps=1, 39 tokens.
func TestACPResumeRetryKeepsCompletedToolRound(t *testing.T) {
	t.Parallel()
	for _, spec := range []string{"acp/gpt-5.4", relaySpec} {
		for _, kind := range []string{"plain", "question", "approval", "always"} {
			t.Run(spec+"/"+kind, func(t *testing.T) {
				t.Parallel()
				probe, effects := budgetProbe()
				var prompts, opens, spent, dispatched atomic.Int32
				task := budgetTask(probe, 1)
				task.Model = spec
				ctx := WithNodeID(WithRunID(budgetCtx(), "run-budget"), "judge")
				switch kind {
				case "always":
					task.ResumePendingToolUseID = "q"
					task.ResumeAnswer = "allow always"
					task.ResumeConversation = json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"read the label"}]},{"role":"assistant","content":[{"type":"tool_use","id":"q","name":"probe","input":{}}]}]`)
					task.Permission, _ = permission.NewPolicy(permission.ModeAsk, nil, nil, nil)
					task.Permission.AddGrantRule(permission.GrantRuleFor("probe", map[string]any{}, true))
				case "question", "approval":
					name := "ask_user"
					task.ResumePendingToolUseID = "q"
					task.ResumeAnswer = "yes"
					task.ResumeConversation = json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"read the label"}]},{"role":"assistant","content":[{"type":"tool_use","id":"q","name":"ask_user","input":{"question":"is selected okay?"}}]}]`)
					if kind == "approval" {
						name = "choose_label"
						task.ResumeAnswer = "allow once"
						task.ResumeConversation = json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"read the label"}]},{"role":"assistant","content":[{"type":"tool_use","id":"q","name":"choose_label","input":{}}]}]`)
						ctx = WithExactClawApproval(ctx, "run-budget", "judge", name, json.RawMessage("{}"), func(context.Context) (bool, error) { return spent.Add(1) == 1, nil })
						task.Permission, _ = permission.NewPolicy(permission.ModeAsk, []string{"probe"}, nil, nil)
					}
					task.ToolDefs = append(task.ToolDefs, delegate.ToolDef{Name: name, InputSchema: json.RawMessage("{}"), Execute: func(context.Context, json.RawMessage) (string, error) {
						dispatched.Add(1)
						return "approved", nil
					}})
				}
				p := acptest.Provider(t, func(r api.CreateMessageRequest) string {
					prompts.Add(1)
					var seen int
					for _, m := range r.Messages {
						for _, b := range m.Content {
							if b.Type == "tool_result" && len(b.Content) > 0 && b.Content[0].Text == "observed" {
								seen++
							}
						}
					}
					if !offersTool(r, "probe") {
						return `{"calls":[{"name":"structured_output","arguments":{"verdict":"done"}}]}`
					}
					if seen == 1 {
						return `{"text":"finished"}`
					}
					return `{"calls":[{"name":"probe","arguments":{}}]}`
				})
				p.Model = modelroute.Parse(task.Model).Wire
				open := p.Open
				p.Open = func(ctx context.Context, l acp.Limits) (acp.TurnLaunch, error) {
					if opens.Add(1) == 2 {
						return acp.TurnLaunch{}, &api.APIError{Provider: "test", StatusCode: 502, Message: "bad gateway", Retryable: true}
					}
					return open(ctx, l)
				}
				reg := NewRegistry()
				reg.Register("acp", func(string) (api.APIClient, error) { return p, nil })
				b := NewClawBackend(reg, EventHooks{}, RetryPolicy{MaxAttempts: 2, MaxAttemptsTransient: 2, BackoffBase: time.Millisecond})
				result, err := b.Execute(ctx, task)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if effects.Load() != 1 || result.ToolTurns != 1 || result.Output["verdict"] != "done" {
					t.Fatalf("effects=%d turns=%d output=%v", effects.Load(), result.ToolTurns, result.Output)
				}
				if prompts.Load() != 2 || opens.Load() != 3 || result.Tokens != 26 {
					t.Errorf("prompts=%d opens=%d tokens=%d, want the completed round replayed and one recovery call", prompts.Load(), opens.Load(), result.Tokens)
				}
				if kind == "approval" && (spent.Load() != 1 || dispatched.Load() != 1) {
					t.Errorf("spent=%d dispatched=%d, want the approved call dispatched once", spent.Load(), dispatched.Load())
				}
			})
		}
	}
}

// The same retry at the executor level re-enters Execute for the element.
// The progress is shared across the attempts, so the second attempt charges
// the completed round against the bound instead of executing it again.
func TestACPExecutorRetryKeepsCompletedToolRound(t *testing.T) {
	t.Parallel()
	for _, spec := range []string{"acp/gpt-5.4", relaySpec} {
		for _, kind := range []string{"plain", "question", "approval", "always"} {
			t.Run(spec+"/"+kind, func(t *testing.T) {
				t.Parallel()
				probe, effects := budgetProbe()
				var prompts, opens, spent, dispatched atomic.Int32
				task := budgetTask(probe, 1)
				task.Model = spec
				ctx := WithNodeID(WithRunID(budgetCtx(), "run-budget"), "judge")
				switch kind {
				case "always":
					task.ResumePendingToolUseID = "q"
					task.ResumeAnswer = "allow always"
					task.ResumeConversation = json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"read the label"}]},{"role":"assistant","content":[{"type":"tool_use","id":"q","name":"probe","input":{}}]}]`)
					task.Permission, _ = permission.NewPolicy(permission.ModeAsk, nil, nil, nil)
					task.Permission.AddGrantRule(permission.GrantRuleFor("probe", map[string]any{}, true))
				case "question", "approval":
					name := "ask_user"
					task.ResumePendingToolUseID = "q"
					task.ResumeAnswer = "yes"
					task.ResumeConversation = json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"read the label"}]},{"role":"assistant","content":[{"type":"tool_use","id":"q","name":"ask_user","input":{"question":"is selected okay?"}}]}]`)
					if kind == "approval" {
						name = "choose_label"
						task.ResumeAnswer = "allow once"
						task.ResumeConversation = json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"read the label"}]},{"role":"assistant","content":[{"type":"tool_use","id":"q","name":"choose_label","input":{}}]}]`)
						ctx = WithExactClawApproval(ctx, "run-budget", "judge", name, json.RawMessage("{}"), func(context.Context) (bool, error) { return spent.Add(1) == 1, nil })
						task.Permission, _ = permission.NewPolicy(permission.ModeAsk, []string{"probe"}, nil, nil)
					}
					task.ToolDefs = append(task.ToolDefs, delegate.ToolDef{Name: name, InputSchema: json.RawMessage("{}"), Execute: func(context.Context, json.RawMessage) (string, error) {
						dispatched.Add(1)
						return "approved", nil
					}})
				}
				p := acptest.Provider(t, func(r api.CreateMessageRequest) string {
					prompts.Add(1)
					var seen int
					for _, m := range r.Messages {
						for _, b := range m.Content {
							if b.Type == "tool_result" && len(b.Content) > 0 && b.Content[0].Text == "observed" {
								seen++
							}
						}
					}
					if !offersTool(r, "probe") {
						return `{"calls":[{"name":"structured_output","arguments":{"verdict":"done"}}]}`
					}
					if seen == 1 {
						return `{"text":"finished"}`
					}
					return `{"calls":[{"name":"probe","arguments":{}}]}`
				})
				p.Model = modelroute.Parse(task.Model).Wire
				open := p.Open
				p.Open = func(ctx context.Context, l acp.Limits) (acp.TurnLaunch, error) {
					if opens.Add(1) == 2 {
						return acp.TurnLaunch{}, errors.New("connection reset by peer")
					}
					return open(ctx, l)
				}
				reg := NewRegistry()
				reg.Register("acp", func(string) (api.APIClient, error) { return p, nil })
				b := NewClawBackend(reg, EventHooks{}, RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1, BackoffBase: time.Millisecond})
				registry := delegate.NewRegistry()
				registry.Register(delegate.BackendClaw, b)
				e := newFallbackExecutor(registry, EventHooks{})
				build := e.newElementBuilder("judge", delegate.BackendClaw, nil, func(context.Context, string) (*delegate.Task, error) { return &task, nil })
				got, err := e.dispatchChain(ctx, "judge", []chainElement{{Label: "primary"}}, spec, build)
				result := got.Result
				if kind == "approval" {
					var interrupted *approvedDispatchInterrupted
					if !errors.As(err, &interrupted) || !errtrack.IsAmbiguousEffect(err) {
						t.Fatalf("error=%T %v, want the interrupted approval stopping the replay", err, err)
					}
				} else if err != nil || result.Output["verdict"] != "done" {
					t.Fatalf("failure=%T %v output=%v", err, err, result.Output)
				}
				if effects.Load() != 1 || result.ToolTurns != 1 {
					t.Errorf("effects=%d turns=%d, want the completed round executed once", effects.Load(), result.ToolTurns)
				}
				if kind == "approval" {
					if spent.Load() != 1 || dispatched.Load() != 1 || prompts.Load() != 1 || opens.Load() != 2 {
						t.Errorf("spent=%d dispatched=%d prompts=%d opens=%d", spent.Load(), dispatched.Load(), prompts.Load(), opens.Load())
					}
				} else if prompts.Load() != 2 || opens.Load() != 3 || result.Tokens != 26 {
					t.Errorf("prompts=%d opens=%d tokens=%d, want the completed round replayed and one recovery call", prompts.Load(), opens.Load(), result.Tokens)
				}
			})
		}
	}
}

// A failure after an executed tool round reaches the caller with its own
// classification: the invocation's progress stops retries without turning
// the provider error into an ambiguous effect.
func TestACPPostToolErrorKeepsClassification(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		err   *api.APIError
		check func(error) bool
	}{
		{"usage window", &api.APIError{Provider: "zai", StatusCode: 429, Retryable: true,
			Message: "[1308][Usage limit reached for 5 hour. Your limit will reset at 2026-12-21 00:00:00]"}, delegate.IsUsageWindow},
		{"throttle 429", &api.APIError{Provider: "openai", StatusCode: 429, Retryable: true, Message: "rate limit exceeded"},
			func(err error) bool {
				var e *api.APIError
				return errors.As(err, &e) && e.StatusCode == 429 && e.Retryable
			}},
		{"auth 401", &api.APIError{Provider: "openai", StatusCode: 401, Retryable: false, Message: "invalid api key"},
			func(err error) bool {
				var e *api.APIError
				return errors.As(err, &e) && e.StatusCode == 401
			}},
		{"bad gateway 502", &api.APIError{Provider: "openai", StatusCode: 502, Retryable: true, Message: "bad gateway"},
			func(err error) bool {
				var e *api.APIError
				return errors.As(err, &e) && e.StatusCode == 502
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			probe, effects := budgetProbe()
			var opens atomic.Int32
			task := budgetTask(probe, 2)
			task.Model = "acp/gpt-5.4"
			p := acptest.Provider(t, func(api.CreateMessageRequest) string {
				return `{"calls":[{"name":"probe","arguments":{}}]}`
			})
			p.Model = modelroute.Parse(task.Model).Wire
			open := p.Open
			p.Open = func(ctx context.Context, l acp.Limits) (acp.TurnLaunch, error) {
				if opens.Add(1) == 2 {
					return acp.TurnLaunch{}, tc.err
				}
				return open(ctx, l)
			}
			reg := NewRegistry()
			reg.Register("acp", func(string) (api.APIClient, error) { return p, nil })
			b := NewClawBackend(reg, EventHooks{}, RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1, BackoffBase: time.Millisecond})
			res, err := b.Execute(budgetCtx(), task)
			if err == nil || errtrack.IsAmbiguousEffect(err) || !tc.check(err) {
				t.Fatalf("error=%T %v ambiguous=%v", err, err, errtrack.IsAmbiguousEffect(err))
			}
			if effects.Load() != 1 || res.ToolTurns != 1 || res.ToolExecuted == nil || !*res.ToolExecuted {
				t.Errorf("effects=%d turns=%d executed=%v", effects.Load(), res.ToolTurns, res.ToolExecuted)
			}
		})
	}
}

// A refused tool call never reaches the tool body: the round is no effect,
// and a later usage-window failure keeps its own classification and the
// dispatch stops without claiming an effect ran.
func TestACPDeniedToolRoundIsNoEffect(t *testing.T) {
	t.Parallel()
	probe, effects := budgetProbe()
	task := budgetTask(probe, 2)
	task.Model = "acp/gpt-5.4"
	policy, err := permission.NewPolicy(permission.ModeDeny, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	task.Permission = policy
	var opens atomic.Int32
	p := acptest.Provider(t, func(api.CreateMessageRequest) string {
		return `{"calls":[{"name":"probe","arguments":{}}]}`
	})
	p.Model = modelroute.Parse(task.Model).Wire
	open := p.Open
	p.Open = func(ctx context.Context, l acp.Limits) (acp.TurnLaunch, error) {
		if opens.Add(1) == 2 {
			return acp.TurnLaunch{}, &api.APIError{Provider: "zai", StatusCode: 429, Retryable: true,
				Message: "[1308][Usage limit reached for 5 hour. Your limit will reset at 2026-12-21 00:00:00]"}
		}
		return open(ctx, l)
	}
	reg := NewRegistry()
	reg.Register("acp", func(string) (api.APIClient, error) { return p, nil })
	b := NewClawBackend(reg, EventHooks{}, RetryPolicy{MaxAttempts: 2, MaxAttemptsTransient: 2})
	res, err := b.Execute(budgetCtx(), task)
	if effects.Load() != 0 {
		t.Fatalf("denied tool executed")
	}
	if !delegate.IsUsageWindow(err) || errtrack.IsAmbiguousEffect(err) {
		t.Fatalf("error=%T %v, want the usage window preserved", err, err)
	}
	if res.ToolExecuted == nil || *res.ToolExecuted {
		t.Errorf("ToolExecuted=%v, want a reported false (no tool body ran)", res.ToolExecuted)
	}
}

// A sandboxed crossing that ends on a transient failure after a completed
// tool round keeps its retry when the host holds a mirror capture the next
// crossing can replay.
func TestACPSandboxRetryReplaysMirroredCapture(t *testing.T) {
	t.Parallel()
	const bound = 4
	const runID = "run-crossing"
	dir := t.TempDir()
	first := []delegate.Envelope{captureOf(t, 1), resultOf(t, delegate.IOResult{Error: "read tcp: connection reset by peer", ToolTurns: 1})}
	writeEnvelopes(t, filepath.Join(dir, "first.ndjson"), first...)
	writeEnvelopes(t, filepath.Join(dir, "head.ndjson"),
		delegate.Envelope{Type: delegate.EnvelopeModelRequest, ID: delegate.ModelRequestID(1), Data: json.RawMessage(`{"messages":[]}`)})
	writeEnvelopes(t, filepath.Join(dir, "tail.ndjson"), resultOf(t, delegate.IOResult{Output: map[string]any{"verdict": "done"}}))
	script := `n=$(cat "$1/count" 2>/dev/null || echo 0); n=$((n+1)); echo $n > "$1/count"
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$1/in.$n"
  case "$line" in *'"type":"task"'*) break;; esac
done
if [ $n -eq 1 ]; then
  cat "$1/first.ndjson"
  exit 1
fi
cat "$1/head.ndjson"
IFS= read -r reply
printf '%s\n' "$reply" > "$1/reply.$n"
cat "$1/tail.ndjson"
exit 0
`
	box := &scriptedSandbox{script: script, args: []string{dir}}
	base := store.WithLeaseIdentity(store.WithTenant(context.Background(), "team"), "team", "pool")
	var err error
	base, err = store.WithRunValueFormat(base, store.RunValueFormat{RunID: runID, Format: store.ExactValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	creds := secrets.Credentials{AmbientRefused: true, APIKeys: map[secrets.Provider]string{secrets.ProviderOpenAI: "test-key"}}
	base = WithACPHost(secrets.WithCredentials(base, creds), "team", runID, acpTestHost{client: &relayStub{limit: 4}})
	sess := newNodeSessionStore()
	ctx := withRuntimeContext(base, runID, sess)
	reg := delegate.NewRegistry()
	reg.Register(delegate.BackendClaw, newTestClawBackend())
	e := newFallbackExecutor(reg, EventHooks{})
	spec := "acp/gpt-5.4"
	build := e.newElementBuilder("judge", delegate.BackendClaw, nil, func(context.Context, string) (*delegate.Task, error) {
		return &delegate.Task{
			NodeID: "judge", Model: spec, UserPrompt: "Judge the diff.",
			HasTools: true, ToolMaxSteps: bound, OutputSchema: json.RawMessage(budgetSchema),
			WorkDir: dir, Sandbox: box,
		}, nil
	})
	out, err := e.dispatchChain(ctx, "judge", []chainElement{{Label: "primary"}}, spec, build)
	if err != nil {
		t.Fatalf("sandbox crossing retry was refused: %v", err)
	}
	if box.spawned.Load() != 2 {
		t.Errorf("spawned %d crossings, want 2 (replayable capture then success)", box.spawned.Load())
	}
	if out.Result.Output["verdict"] != "done" {
		t.Errorf("output=%v", out.Result.Output)
	}
	_, replay := crossingInput(t, filepath.Join(dir, "in.2"))
	if len(replay) == 0 {
		t.Error("crossing 2 was not seeded with the host's capture")
	}
}

type acpTestHost struct{ client api.APIClient }

func (h acpTestHost) Bind(string, func(context.Context) (string, error)) (api.APIClient, error) {
	return h.client, nil
}

// A sandboxed crossing that carries its own resumed history has no host
// seed to replay into the next process: a failure after a completed tool
// round stops the retry instead of spawning a crossing that would repeat it.
func TestACPSandboxStopsRetryWhenCaptureCannotBeReplayed(t *testing.T) {
	t.Parallel()
	const runID = "run-crossing"
	dir := t.TempDir()
	writeEnvelopes(t, filepath.Join(dir, "first.ndjson"),
		captureOf(t, 1),
		resultOf(t, delegate.IOResult{Error: "read tcp: connection reset by peer", ToolTurns: 1}))
	writeEnvelopes(t, filepath.Join(dir, "second.ndjson"),
		resultOf(t, delegate.IOResult{Output: map[string]any{"verdict": "done"}}))
	box := &scriptedSandbox{script: crossingScript, args: []string{dir, "error-envelope"}}
	base := store.WithLeaseIdentity(store.WithTenant(context.Background(), "team"), "team", "pool")
	var err error
	base, err = store.WithRunValueFormat(base, store.RunValueFormat{RunID: runID, Format: store.ExactValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	creds := secrets.Credentials{AmbientRefused: true, APIKeys: map[secrets.Provider]string{secrets.ProviderOpenAI: "test-key"}}
	base = WithACPHost(secrets.WithCredentials(base, creds), "team", runID, acpTestHost{client: &relayStub{limit: 4}})
	ctx := withRuntimeContext(base, runID, newNodeSessionStore())
	reg := delegate.NewRegistry()
	reg.Register(delegate.BackendClaw, newTestClawBackend())
	e := newFallbackExecutor(reg, EventHooks{})
	spec := "acp/gpt-5.4"
	build := e.newElementBuilder("judge", delegate.BackendClaw, nil, func(context.Context, string) (*delegate.Task, error) {
		return &delegate.Task{
			NodeID: "judge", Model: spec, HasTools: true, ToolMaxSteps: 2,
			ResumeConversation:     json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"go"}]},{"role":"assistant","content":[{"type":"tool_use","id":"q","name":"ask_user","input":{"question":"ok?"}}]}]`),
			ResumePendingToolUseID: "q", ResumeAnswer: "yes",
			WorkDir: dir, Sandbox: box,
		}, nil
	})
	_, err = e.dispatchChain(ctx, "judge", []chainElement{{Label: "primary"}}, spec, build)
	if err == nil || errtrack.IsAmbiguousEffect(err) || !strings.Contains(err.Error(), "connection reset") {
		t.Fatalf("err=%T %v, want the crossing's own transient error", err, err)
	}
	if box.spawned.Load() != 1 {
		t.Errorf("spawned %d crossings, want 1 (no replayable seed for carried history)", box.spawned.Load())
	}
}

// An effect stops the executor's chain from falling back to another route:
// the rescue route would start again from the task's prompt and repeat the
// tool, so the window stays the primary's own failure.
func TestACPChainStopsFallbackAfterToolEffect(t *testing.T) {
	t.Parallel()
	probe, effects := budgetProbe()
	spec := "acp/gpt-5.4"
	var opens atomic.Int32
	p := acptest.Provider(t, func(api.CreateMessageRequest) string {
		return `{"calls":[{"name":"probe","arguments":{}}]}`
	})
	p.Model = modelroute.Parse(spec).Wire
	open := p.Open
	p.Open = func(ctx context.Context, l acp.Limits) (acp.TurnLaunch, error) {
		if opens.Add(1) >= 2 {
			return acp.TurnLaunch{}, &api.APIError{Provider: "zai", StatusCode: 429, Retryable: true,
				Message: "[1308][Usage limit reached for 5 hour. Your limit will reset at 2026-12-21 00:00:00]"}
		}
		return open(ctx, l)
	}
	rescue := budgetModel(nil, nil)
	reg := NewRegistry()
	reg.Register("acp", func(string) (api.APIClient, error) { return p, nil })
	reg.Register("test", func(string) (api.APIClient, error) { return rescue, nil })
	b := NewClawBackend(reg, EventHooks{}, RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1})
	backendReg := delegate.NewRegistry()
	backendReg.Register(delegate.BackendClaw, b)
	e := newFallbackExecutor(backendReg, EventHooks{})
	e.retry.MaxAttempts = 1
	build := e.newElementBuilder("judge", delegate.BackendClaw, nil, func(context.Context, string) (*delegate.Task, error) {
		task := budgetTask(probe, 2)
		task.Model = spec
		return &task, nil
	})
	out, err := e.dispatchChain(budgetCtx(), "judge",
		[]chainElement{{Label: "primary"}, {Label: "rescue", Model: "test/rescue-model"}}, spec, build)
	if err == nil || errtrack.IsAmbiguousEffect(err) || !delegate.IsUsageWindow(err) {
		t.Fatalf("err=%T %v ambiguous=%v usageWindow=%v", err, err, errtrack.IsAmbiguousEffect(err), delegate.IsUsageWindow(err))
	}
	if effects.Load() != 1 || out.Result.ToolTurns != 1 || rescue.count() != 0 {
		t.Errorf("effects=%d turns=%d rescue calls=%d, want the probe once and no fallback", effects.Load(), out.Result.ToolTurns, rescue.count())
	}
}

// The executor's chain stops after a tool effect without relabelling the
// error: the usage window stays a usage window.
func TestACPDispatchChainKeepsUsageWindowAfterTool(t *testing.T) {
	t.Parallel()
	probe, effects := budgetProbe()
	spec := "acp/gpt-5.4"
	var opens atomic.Int32
	p := acptest.Provider(t, func(api.CreateMessageRequest) string {
		return `{"calls":[{"name":"probe","arguments":{}}]}`
	})
	p.Model = modelroute.Parse(spec).Wire
	open := p.Open
	p.Open = func(ctx context.Context, l acp.Limits) (acp.TurnLaunch, error) {
		if opens.Add(1) >= 2 {
			return acp.TurnLaunch{}, &api.APIError{Provider: "zai", StatusCode: 429, Retryable: true,
				Message: "[1308][Usage limit reached for 5 hour. Your limit will reset at 2026-12-21 00:00:00]"}
		}
		return open(ctx, l)
	}
	reg := NewRegistry()
	reg.Register("acp", func(string) (api.APIClient, error) { return p, nil })
	b := NewClawBackend(reg, EventHooks{}, RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1})
	backendReg := delegate.NewRegistry()
	backendReg.Register(delegate.BackendClaw, b)
	e := newFallbackExecutor(backendReg, EventHooks{})
	build := e.newElementBuilder("judge", delegate.BackendClaw, nil, func(context.Context, string) (*delegate.Task, error) {
		return &delegate.Task{NodeID: "judge", Model: spec, UserPrompt: "Judge the diff.", HasTools: true, ToolMaxSteps: 2,
			ToolDefs: []delegate.ToolDef{probe}}, nil
	})
	ctx := WithNodeID(WithRunID(budgetCtx(), "run-budget"), "judge")
	out, err := e.dispatchChain(ctx, "judge", []chainElement{{Label: "primary"}}, spec, build)
	if err == nil || errtrack.IsAmbiguousEffect(err) || !delegate.IsUsageWindow(err) {
		t.Fatalf("err=%T %v ambiguous=%v usageWindow=%v", err, err, errtrack.IsAmbiguousEffect(err), delegate.IsUsageWindow(err))
	}
	if effects.Load() != 1 || out.Result.ToolTurns != 1 {
		t.Errorf("effects=%d turns=%d, want the probe once", effects.Load(), out.Result.ToolTurns)
	}
}

// An approval the launcher answers with allow executed the call there: the
// runner invocation records the effect even though its own tool body never
// runs, and reports ToolExecuted.
func TestACPSandboxApprovalAllowIsAnEffect(t *testing.T) {
	t.Parallel()
	probe, ran := budgetProbe()
	task := budgetTask(probe, 2)
	task.Model = "acp/gpt-5.4"
	task.OutputSchema = nil
	policy, err := permission.NewPolicy(permission.ModeAsk, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	task.Permission = policy
	var prompts atomic.Int32
	p := acptest.Provider(t, func(r api.CreateMessageRequest) string {
		if prompts.Add(1) == 1 {
			return `{"calls":[{"name":"probe","arguments":{}}]}`
		}
		return `{"text":"finished"}`
	})
	p.Model = modelroute.Parse(task.Model).Wire
	forwarder := func(context.Context, delegate.PermissionAskData) (delegate.PermissionDecisionData, error) {
		return delegate.PermissionDecisionData{Decision: delegate.PermissionDecisionAllow, Output: "approved-result"}, nil
	}
	ctx := WithNodeID(WithRunID(WithSandboxApprovalForwarder(budgetCtx(), forwarder), "run-budget"), "judge")
	reg := NewRegistry()
	reg.Register("acp", func(string) (api.APIClient, error) { return p, nil })
	b := NewClawBackend(reg, EventHooks{}, RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1})
	res, err := b.Execute(ctx, task)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ran.Load() != 0 {
		t.Fatalf("the runner executed the approved tool body")
	}
	if res.Output["text"] != "finished" || res.ToolExecuted == nil || !*res.ToolExecuted {
		t.Fatalf("output=%v ToolExecuted=%v, want the approved effect recorded", res.Output, res.ToolExecuted)
	}
}

// The launcher marks the effect when it runs a launcher-placed tool for a
// sandboxed crossing, whether the child's report arrives or not.
func TestACPHostApprovalAllowMarksEffect(t *testing.T) {
	t.Parallel()
	p := &acpToolProgress{}
	ctx := context.WithValue(WithRunID(WithNodeID(context.Background(), "node-1"), "run-1"), acpEffectKey{}, p)
	executed := 0
	tools := map[string]delegate.ToolDef{"mcp_srv_greet": {Name: "mcp_srv_greet", Execute: func(context.Context, json.RawMessage) (string, error) {
		executed++
		return "greeted", nil
	}}}
	b := NewClawBackend(NewRegistry(), EventHooks{}, RetryPolicy{})
	res, err := b.servePermissionAsk(ctx, approvalTask(t, permission.ModeAsk, true), tools, []string{"mcp_srv_greet"},
		newCrossingApprovalState(), approvalAsk("mcp_srv_greet", "{}"))
	if err != nil || res.Decision != delegate.PermissionDecisionAllow || executed != 1 || !p.effect.Load() {
		t.Fatalf("err=%v decision=%q executed=%d effect=%v", err, res.Decision, executed, p.effect.Load())
	}
}

// A forwarded launcher-placed tool call executes on the launcher too.
func TestACPHostForwardedToolMarksEffect(t *testing.T) {
	t.Parallel()
	p := &acpToolProgress{}
	ctx := context.WithValue(context.Background(), acpEffectKey{}, p)
	executed := 0
	task := delegate.Task{NodeID: "node-1", ToolDefs: []delegate.ToolDef{{Name: "mcp_srv_greet",
		Execute: func(context.Context, json.RawMessage) (string, error) { executed++; return "greeted", nil }}}}
	b := NewClawBackend(NewRegistry(), EventHooks{}, RetryPolicy{})
	handler, _ := b.multiplexerHandler(ctx, task, sessionSeed{}, newCrossingApprovalState())
	out, err := handler.OnToolCall(ctx, "mcp_srv_greet", json.RawMessage(`{}`))
	if err != nil || out != "greeted" || executed != 1 || !p.effect.Load() {
		t.Fatalf("err=%v out=%q executed=%d effect=%v", err, out, executed, p.effect.Load())
	}
}

// The backend retry loop does not re-issue a turn after an effect whose
// conversation cannot be replayed, while the error keeps its class.
func TestACPBackendRetryLoopStopsAfterUnreplayableEffect(t *testing.T) {
	t.Parallel()
	complete := []api.Message{
		{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "go"}}},
		{Role: "assistant", Content: []api.ContentBlock{{Type: "tool_use", ID: "t1", Name: "probe", Input: map[string]any{}}}},
		{Role: "user", Content: []api.ContentBlock{api.ToolResult{ToolUseID: "t1", Content: "observed"}.ToContentBlock()}},
	}
	p := &acpToolProgress{}
	p.effect.Store(true)
	p.remember(&TextResult{Messages: complete[:2]})
	if !p.stopped.Load() {
		t.Fatal("an effect with an unusable conversation did not stop")
	}
	ctx := withToolStepBudget(context.Background(), &toolStepBudget{progress: p})
	calls := 0
	_, err := budgetBackend(nil, 3).retryLoop(ctx, "judge", func() (delegate.Result, error) {
		calls++
		return delegate.Result{ToolTurns: 1}, &api.APIError{Provider: "test", StatusCode: 502, Retryable: true}
	})
	var apiErr *api.APIError
	if err == nil || !errors.As(err, &apiErr) || apiErr.StatusCode != 502 || calls != 1 {
		t.Fatalf("calls=%d err=%v, want one attempt and the provider error", calls, err)
	}
}

func TestACPToolProgressEffectAndRemember(t *testing.T) {
	t.Parallel()
	complete := []api.Message{
		{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "go"}}},
		{Role: "assistant", Content: []api.ContentBlock{{Type: "tool_use", ID: "t1", Name: "probe", Input: map[string]any{}}}},
		{Role: "user", Content: []api.ContentBlock{api.ToolResult{ToolUseID: "t1", Content: "observed"}.ToContentBlock()}},
	}
	p := &acpToolProgress{}
	p.remember(&TextResult{Messages: complete})
	if len(p.messages) != len(complete) || p.stopped.Load() {
		t.Fatalf("complete history stored=%d stopped=%v", len(p.messages), p.stopped.Load())
	}
	// An effect beside a conversation that cannot be replayed stops retries.
	q := &acpToolProgress{}
	q.effect.Store(true)
	q.remember(&TextResult{Messages: complete[:2]})
	if !q.stopped.Load() || len(q.messages) != 0 {
		t.Fatalf("incomplete history stopped=%v stored=%d", q.stopped.Load(), len(q.messages))
	}
	// A refused round (no effect) never stops a retry.
	r := &acpToolProgress{}
	r.remember(&TextResult{Messages: complete[:2]})
	if r.stopped.Load() {
		t.Fatal("a round without an effect stopped retries")
	}
	// markToolEffect marks the progress of the budget pinned on ctx.
	b := &toolStepBudget{progress: p}
	markToolEffect(withToolStepBudget(context.Background(), b))
	if !p.effect.Load() {
		t.Fatal("tool effect was not recorded on the execution budget's progress")
	}
}
