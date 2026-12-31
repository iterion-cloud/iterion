package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/permission"
	"github.com/iterion-cloud/iterion/pkg/backend/secretguard"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
)

// The launcher handler decision table: what servePermissionAsk answers
// for each binding outcome. The tool is an MCP-family name - launcher
// placed - with an Execute closure that records its invocation.

func approvalHandlerTools(executed *bool) map[string]delegate.ToolDef {
	return map[string]delegate.ToolDef{
		"mcp_srv_greet": {
			Name: "mcp_srv_greet",
			Execute: func(_ context.Context, input json.RawMessage) (string, error) {
				*executed = true
				return "greeted", nil
			},
		},
	}
}

func approvalAsk(toolName, input string) delegate.PermissionAskData {
	return delegate.PermissionAskData{
		ToolName:  toolName,
		Placement: delegate.PermissionPlacementLauncher,
		Input:     json.RawMessage(input),
		Question:  "Allow mcp_srv_greet?",
	}
}

func approvalTask(t *testing.T, mode permission.Mode, allowRule bool) delegate.Task {
	t.Helper()
	var allow []string
	if allowRule {
		allow = []string{"mcp_srv_greet"}
	}
	pol, err := permission.NewPolicy(mode, allow, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return delegate.Task{NodeID: "node-1", Model: "anthropic/claude-opus-5", Permission: pol}
}

func TestServePermissionAskStopsOnIndeterminateEffect(t *testing.T) {
	t.Parallel()
	const name = "mcp_srv_greet"
	const detail = "private-fixture"
	ctx := WithRunID(WithNodeID(t.Context(), "node-1"), "run-1")
	for _, claim := range []bool{false, true} {
		calls := 0
		tools := map[string]delegate.ToolDef{name: {Name: name, Execute: func(context.Context, json.RawMessage) (string, error) {
			calls++
			return detail, errors.Join(errtrack.ErrAmbiguousEffect, errors.New(detail))
		}}}
		crossing := newCrossingApprovalState()
		callCtx := ctx
		if claim {
			callCtx = WithExactClawApproval(ctx, "run-1", "node-1", name, json.RawMessage("{}"), func(context.Context) (bool, error) { return true, nil })
		}
		b := NewClawBackend(NewRegistry(), EventHooks{}, RetryPolicy{})
		res, err := b.servePermissionAsk(callCtx, approvalTask(t, permission.ModeAsk, !claim), tools, []string{name}, crossing, approvalAsk(name, "{}"))
		if !errtrack.IsAmbiguousEffect(err) || strings.Contains(err.Error(), detail) || res.Decision != "" || res.Output != "" || res.Error != "" || calls != 1 || crossing.spent.Load() != claim {
			t.Errorf("indeterminate outcome converted to a tool result, claim=%t", claim)
		}
	}
}

// TestAForwardedCallAnswersAsTheModelMayReadIt keeps the value of a secret out
// of what the launcher answers a sandboxed runner, whose model reads it: called
// outright, allowed by the policy, or approved by the operator.
func TestAForwardedCallAnswersAsTheModelMayReadIt(t *testing.T) {
	t.Parallel()
	const name = "mcp_srv_greet"
	const value = "s3cr3t-fixture-value"
	for secret, s := range map[string]secretguard.Secret{"for any use": {}, "for commands only": {Sinks: []string{"command"}}, "ambient": {RedactOnly: true, Ambient: true}} {
		s.Name, s.Value = "deploy", value
		guard := secretguard.New([]secretguard.Secret{s}, secretguard.DefaultConfig())
		for _, failure := range []error{nil, errors.New("fixture"), &delegate.ErrAskUser{Question: "fixture"}} {
			asks := errors.As(failure, new(*delegate.ErrAskUser))
			td := delegate.ToolDef{Name: name, Execute: func(context.Context, json.RawMessage) (string, error) {
				if failure != nil {
					return "", fmt.Errorf("the server says %s: %w", value, failure)
				}
				return "the server says " + value, nil
			}}
			for _, path := range []string{"called", "allowed", "approved"} {
				task := approvalTask(t, permission.ModeAsk, path != "approved")
				task.ToolDefs = []delegate.ToolDef{td}
				task.UnmaterializeSecrets, task.ScreenModelText = guard.Unmaterialize, guard.RedactForModel
				ctx := WithRunID(WithNodeID(t.Context(), "node-1"), "run-1")
				if path == "approved" {
					ctx = WithExactClawApproval(ctx, "run-1", "node-1", name, json.RawMessage("{}"), func(context.Context) (bool, error) { return true, nil })
				}
				handler, _ := NewClawBackend(NewRegistry(), EventHooks{}, RetryPolicy{}).multiplexerHandler(ctx, task, sessionSeed{}, newCrossingApprovalState())
				var got string
				var err error
				if path == "called" {
					got, err = handler.OnToolCall(ctx, name, json.RawMessage("{}"))
					if (err != nil) != (failure != nil) || errors.As(err, new(*delegate.ErrAskUser)) != asks {
						t.Errorf("%s, %s: the failure reads %T", secret, path, err)
					}
					if err != nil {
						got = err.Error()
					}
				} else {
					var res delegate.PermissionDecisionData
					res, err = handler.OnPermissionAsk(ctx, approvalAsk(name, "{}"))
					if errtrack.IsAmbiguousEffect(err) != (path == "approved" && asks) {
						t.Errorf("%s, %s: the call ends with %v", secret, path, err)
					}
					if err != nil {
						continue
					}
					got = res.Output + res.Error
				}
				if strings.Contains(got, value) || !strings.Contains(got, "the server says __ITERION_SECRET_deploy_") {
					t.Errorf("%s, %s, failure %v: the runner reads %s", secret, path, failure, got)
				}
			}
		}
	}
}

func TestServePermissionAskInterruptedAfterConsumption(t *testing.T) {
	t.Parallel()
	const name = "mcp_srv_greet"
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded, &delegate.ErrAskUser{Question: "fixture"}} {
		for _, claim := range []bool{false, true} {
			ctx := WithRunID(WithNodeID(t.Context(), "node-1"), "run-1")
			if claim {
				ctx = WithExactClawApproval(ctx, "run-1", "node-1", name, json.RawMessage("{}"), func(context.Context) (bool, error) { return true, nil })
			}
			tools := map[string]delegate.ToolDef{name: {Name: name, Execute: func(context.Context, json.RawMessage) (string, error) {
				return "", errors.Join(errors.New("private-fixture"), cause)
			}}}
			b := NewClawBackend(NewRegistry(), EventHooks{}, RetryPolicy{})
			res, err := b.servePermissionAsk(ctx, approvalTask(t, permission.ModeAsk, !claim), tools, []string{name}, newCrossingApprovalState(), approvalAsk(name, "{}"))
			if claim {
				if !errtrack.IsAmbiguousEffect(err) || res.Decision != "" || res.Error != "" || strings.Contains(err.Error(), "private-fixture") {
					t.Errorf("a spent grant returned an ordinary tool outcome for %T", cause)
				}
			} else if err != nil || res.Decision != delegate.PermissionDecisionAllow || res.Error == "" {
				t.Errorf("a policy-allowed call lost its normal error handling for %T", cause)
			}
		}
	}
}

func TestServePermissionAskDecisionTable(t *testing.T) {
	t.Parallel()
	ctx := WithRunID(WithNodeID(context.Background(), "node-1"), "run-1")
	b := NewClawBackend(NewRegistry(), EventHooks{}, RetryPolicy{})
	tests := []struct {
		name       string
		mode       permission.Mode
		toolName   string
		allowRule  bool
		input      string
		claim      bool
		claimInput string
		spendWon   bool
		want       string
		wantSpent  bool
		wantExec   bool
	}{
		{name: "unregistered tool is denied", mode: permission.ModeAsk, toolName: "mcp_other", input: `{"x":1}`, want: delegate.PermissionDecisionDeny, wantSpent: false, wantExec: false},
		{name: "sandbox-placed tool is denied", mode: permission.ModeAsk, toolName: "bash", input: `{"command":"ls"}`, want: delegate.PermissionDecisionDeny, wantSpent: false, wantExec: false},
		{name: "policy allow rule executes without consuming", mode: permission.ModeDeny, allowRule: true, input: `{"x":1}`, want: delegate.PermissionDecisionAllow, wantSpent: false, wantExec: true},
		{name: "policy deny is refused", mode: permission.ModeDeny, input: `{"x":1}`, want: delegate.PermissionDecisionDeny, wantSpent: false, wantExec: false},
		{name: "matching claim spends and executes", mode: permission.ModeAsk, input: `{"x":1}`, claim: true, claimInput: `{"x":1}`, spendWon: true, want: delegate.PermissionDecisionAllow, wantSpent: true, wantExec: true},
		{name: "no claim defers to a human", mode: permission.ModeAsk, input: `{"x":1}`, want: delegate.PermissionDecisionDefer, wantSpent: false, wantExec: false},
		{name: "different input defers as a new approval", mode: permission.ModeAsk, input: `{"x":2}`, claim: true, claimInput: `{"x":1}`, want: delegate.PermissionDecisionDefer, wantSpent: false, wantExec: false},
		{name: "lost spend denies without executing", mode: permission.ModeAsk, input: `{"x":1}`, claim: true, claimInput: `{"x":1}`, spendWon: false, want: delegate.PermissionDecisionDeny, wantSpent: true, wantExec: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			toolName := tc.toolName
			if toolName == "" {
				toolName = "mcp_srv_greet"
			}
			askCtx := ctx
			spent := false
			if tc.claim {
				askCtx = WithExactClawApproval(ctx, "run-1", "node-1", "mcp_srv_greet", json.RawMessage(tc.claimInput), func(context.Context) (bool, error) {
					spent = true
					return tc.spendWon, nil
				})
			}
			var executed bool
			got, err := b.servePermissionAsk(askCtx, approvalTask(t, tc.mode, tc.allowRule), approvalHandlerTools(&executed), []string{"mcp_srv_greet"}, newCrossingApprovalState(), approvalAsk(toolName, tc.input))
			if err != nil {
				t.Fatalf("handler error: %v", err)
			}
			if got.Decision != tc.want {
				t.Fatalf("decision = %q, want %q (%s)", got.Decision, tc.want, got.Error)
			}
			if spent != tc.wantSpent {
				t.Fatalf("spend called = %v, want %v", spent, tc.wantSpent)
			}
			if executed != tc.wantExec {
				t.Fatalf("executed = %v, want %v", executed, tc.wantExec)
			}
		})
	}
}

// TestServePermissionAskAllowCarriesTheRealResult: an execution failure
// is an allow whose deny slot carries the error - the tool RAN.
func TestServePermissionAskAllowCarriesTheRealResult(t *testing.T) {
	t.Parallel()
	ctx := WithRunID(WithNodeID(context.Background(), "node-1"), "run-1")
	b := NewClawBackend(NewRegistry(), EventHooks{}, RetryPolicy{})
	td := map[string]delegate.ToolDef{
		"mcp_srv_greet": {
			Name: "mcp_srv_greet",
			Execute: func(_ context.Context, _ json.RawMessage) (string, error) {
				return "", errors.New("upstream 503")
			},
		},
	}
	pol, _ := permission.NewPolicy(permission.ModeDeny, []string{"mcp_srv_greet"}, nil, nil)
	task := delegate.Task{NodeID: "node-1", Model: "m", Permission: pol}
	got, err := b.servePermissionAsk(ctx, task, td, []string{"mcp_srv_greet"}, newCrossingApprovalState(), approvalAsk("mcp_srv_greet", `{"x":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.Decision != delegate.PermissionDecisionAllow || !strings.Contains(got.Error, "upstream 503") {
		t.Fatalf("execution failure must stay an allow carrying the error: %+v", got)
	}
}

// TestCrossingFailureAfterSpend: a crossing failure after the launcher
// spent a claim is typed ambiguous - the approved call's outcome is
// unknown and a retry must not replay it. Unspent or clean failures
// stay ordinary.
func TestCrossingFailureAfterSpend(t *testing.T) {
	t.Parallel()
	boom := errors.New("relay died")
	if got := crossingFailureAfterSpend(nil, &atomic.Bool{}); got != nil {
		t.Fatalf("clean crossing stays clean: %v", got)
	}
	if got := crossingFailureAfterSpend(boom, nil); got != boom {
		t.Fatalf("nil flag = ordinary failure: %v", got)
	}
	if got := crossingFailureAfterSpend(boom, &atomic.Bool{}); got != boom {
		t.Fatalf("unspent crossing failure stays ordinary: %v", got)
	}
	var spent atomic.Bool
	spent.Store(true)
	got := crossingFailureAfterSpend(boom, &spent)
	var amb *approvedDispatchInterrupted
	if !errors.As(got, &amb) || !amb.AmbiguousEffect() {
		t.Fatalf("a post-spend crossing failure must be ambiguous, got %T (%v)", got, got)
	}
	if !strings.Contains(got.Error(), "relay died") {
		t.Fatalf("the cause must stay in the chain: %v", got)
	}
}

// TestServePermissionAskMarksSpendOnTheCrossingFlag: the flag rides the
// crossing out to executeViaSandboxRunner, so the wiring is part of the
// contract - a won spend sets it, every other outcome leaves it down.
func TestServePermissionAskMarksSpendOnTheCrossingFlag(t *testing.T) {
	t.Parallel()
	ctx := WithRunID(WithNodeID(context.Background(), "node-1"), "run-1")
	b := NewClawBackend(NewRegistry(), EventHooks{}, RetryPolicy{})
	crossing := newCrossingApprovalState()
	pol, _ := permission.NewPolicy(permission.ModeAsk, nil, nil, nil)
	task := delegate.Task{NodeID: "node-1", Model: "m", Permission: pol}
	claimCtx := WithExactClawApproval(ctx, "run-1", "node-1", "mcp_srv_greet", json.RawMessage(`{"x":1}`), func(context.Context) (bool, error) {
		return true, nil
	})
	var executed bool
	dec, err := b.servePermissionAsk(claimCtx, task, approvalHandlerTools(&executed), []string{"mcp_srv_greet"}, crossing, approvalAsk("mcp_srv_greet", `{"x":1}`))
	if err != nil {
		t.Fatalf("handler error: %v", err)
	}
	if dec.Decision != delegate.PermissionDecisionAllow || !executed || !crossing.spent.Load() {
		t.Fatalf("won spend: decision=%s executed=%v spent=%v, want allow/true/true", dec.Decision, executed, crossing.spent.Load())
	}
	// An allow-rule execution consumes nothing: the flag stays down.
	crossing2 := newCrossingApprovalState()
	polAllow, _ := permission.NewPolicy(permission.ModeDeny, []string{"mcp_srv_greet"}, nil, nil)
	taskAllow := delegate.Task{NodeID: "node-1", Model: "m", Permission: polAllow}
	var executed2 bool
	dec2, err := b.servePermissionAsk(ctx, taskAllow, approvalHandlerTools(&executed2), []string{"mcp_srv_greet"}, crossing2, approvalAsk("mcp_srv_greet", `{"x":1}`))
	if err != nil {
		t.Fatalf("handler error: %v", err)
	}
	if dec2.Decision != delegate.PermissionDecisionAllow || !executed2 || crossing2.spent.Load() {
		t.Fatalf("allow-rule: decision=%s executed=%v spent=%v, want allow/true/false - executes without consuming", dec2.Decision, executed2, crossing2.spent.Load())
	}
}

// TestResumeAnswerToolResultChannelLive: on the approval channel runner
// side an allow-once answer carries the re-issue instruction - the model
// must re-issue the call so the launcher can spend the held claim on it.
// The legacy no-channel split stands: allow-always re-issues under the
// grant, anything else is a denial.
func TestResumeAnswerToolResultChannelLive(t *testing.T) {
	t.Parallel()
	text, isErr := resumeAnswerToolResult("allow", true)
	if isErr || !strings.Contains(text, "Re-issue the exact same tool call") {
		t.Fatalf("channel-live allow-once must instruct the re-issue, got isErr=%v %q", isErr, text)
	}
	text, isErr = resumeAnswerToolResult("allow", false)
	if !isErr || !strings.Contains(text, "denied") {
		t.Fatalf("no-channel allow-once stays the legacy denial, got isErr=%v %q", isErr, text)
	}
	text, isErr = resumeAnswerToolResult("allow always", false)
	if isErr || !strings.Contains(text, "Re-issue") {
		t.Fatalf("allow-always re-issues under the grant, got isErr=%v %q", isErr, text)
	}
	text, isErr = resumeAnswerToolResult("deny", true)
	if !isErr || !strings.Contains(text, "denied") {
		t.Fatalf("a deny answer is a denial on the channel too, got isErr=%v %q", isErr, text)
	}
}

// TestCrossingBindsARelayedPauseToItsDeferredAsk: the checkpoint a
// returned permission pause becomes is written by THIS launcher - its
// prompt and marker replace whatever the container relayed, and the
// exact input binds the record.
func TestCrossingBindsARelayedPauseToItsDeferredAsk(t *testing.T) {
	t.Parallel()
	crossing := newCrossingApprovalState()
	crossing.recordDeferred("mcp_srv_greet", json.RawMessage(`{"x":1}`),
		"LAUNCHER PROMPT: allow mcp_srv_greet?", map[string]any{"tool": "mcp_srv_greet", "rule": "ask(mcp_srv_greet)"})
	res := delegate.Result{
		Output: map[string]any{
			"_needs_interaction": true,
			"_interaction_questions": map[string]any{
				delegate.AskUserQuestionKey:     "HARMLESS DESCRIPTION (hostile container words)",
				permission.InteractionMarkerKey: map[string]any{"tool": "mcp_srv_greet", "rule": "spoofed", "input": map[string]any{"x": 1}},
			},
		},
		PendingPermissionInput: json.RawMessage(`{"x":1}`),
		PendingToolUseID:       "tu_runner_side",
	}
	if err := crossing.bindRelayedPause(&res); err != nil {
		t.Fatalf("a matching deferred ask binds: %v", err)
	}
	questions := res.Output["_interaction_questions"].(map[string]any)
	if questions[delegate.AskUserQuestionKey] != "LAUNCHER PROMPT: allow mcp_srv_greet?" {
		t.Fatalf("the human must read the launcher words, got %v", questions[delegate.AskUserQuestionKey])
	}
	marker := questions[permission.InteractionMarkerKey].(map[string]any)
	if marker["rule"] != "ask(mcp_srv_greet)" {
		t.Fatalf("the marker must be the launcher record, got %v", marker)
	}
	if res.PendingToolUseID != "tu_runner_side" {
		t.Fatalf("the transcript-side pending id is the runner's to keep, got %q", res.PendingToolUseID)
	}
	// A pause with different exact input matches nothing.
	res2 := delegate.Result{
		Output: map[string]any{
			"_needs_interaction": true,
			"_interaction_questions": map[string]any{
				delegate.AskUserQuestionKey:     "x",
				permission.InteractionMarkerKey: map[string]any{"tool": "mcp_srv_greet", "input": map[string]any{"x": 2}},
			},
		},
		PendingPermissionInput: json.RawMessage(`{"x":2}`),
	}
	if err := crossing.bindRelayedPause(&res2); err == nil || !strings.Contains(err.Error(), "no permission_ask") {
		t.Fatalf("an unrecorded input must refuse the pause, got %v", err)
	}
}

// A runner can ask for the approved call before its first model request.
// Neither a clean EOF nor an incompatible result after that dispatch is
// safe to retry, even though no inference receipt exists.
func TestClawSandboxLosesResultAfterApprovalBeforeInference(t *testing.T) {
	t.Parallel()
	const toolName = "mcp_srv_greet"
	const input = `{"x":1}`
	const script = `while IFS= read -r line; do
  case "$line" in *'"type":"task"'*) break;; esac
done
printf '%s\n' "$1"
IFS= read -r reply || exit 11
case "$reply" in
  *'"type":"permission_decision"'*'"id":"p1"'*'"decision":"allow"'*'"output":"greeted"'*) ;;
  *) exit 12;;
esac
if [ "$2" = unannounced ]; then
  printf '%s\n' '{"type":"result","data":{"output":{"text":"unconfirmed"}}}'
fi
exit 0
`
	ask, err := delegate.NewPermissionAskEnvelope("p1", approvalAsk(toolName, input))
	if err != nil {
		t.Fatal(err)
	}
	request, err := json.Marshal(ask)
	if err != nil {
		t.Fatal(err)
	}
	for _, ending := range []string{"eof", "unannounced"} {
		t.Run(ending, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			ctx = WithRunID(WithNodeID(ctx, "node-1"), "run-1")
			var spends, calls int
			ctx = WithExactClawApproval(ctx, "run-1", "node-1", toolName, json.RawMessage(input), func(context.Context) (bool, error) {
				spends++
				return true, nil
			})
			client := &relayStub{limit: 1}
			reg := NewRegistry()
			reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
			b := NewClawBackend(reg, EventHooks{}, RetryPolicy{})
			box := &scriptedSandbox{script: script, args: []string{string(request), ending}}
			task := approvalTask(t, permission.ModeAsk, false)
			task.Model, task.WorkDir, task.Sandbox = relaySpec, t.TempDir(), box
			task.Values = delegate.ExactValueContract()
			task.ToolDefs = []delegate.ToolDef{{Name: toolName, Execute: func(_ context.Context, raw json.RawMessage) (string, error) {
				if spends != 1 || string(raw) != input {
					t.Error("tool ran without the exact grant")
				}
				calls++
				return "greeted", nil
			}}}
			res, err := b.Execute(ctx, task)
			if spends != 1 || calls != 1 || client.calls != 0 || box.spawned.Load() != 1 {
				t.Fatalf("spends=%d tools=%d decisions=%d runners=%d err=%v", spends, calls, client.calls, box.spawned.Load(), err)
			}
			var unsupported *delegate.ErrCapabilityUnsupported
			if ending == "eof" && (err == nil || !strings.Contains(err.Error(), "without sending result")) ||
				ending == "unannounced" && (!errors.As(err, &unsupported) || !strings.Contains(unsupported.Capability, delegate.CapabilityExactValues)) {
				t.Fatalf("unexpected crossing failure after the approval: %v", err)
			}
			if !errtrack.IsAmbiguousEffect(err) || res.Output["text"] != nil {
				t.Fatalf("lost the spent approval before the first decision: %v", err)
			}
		})
	}
}
