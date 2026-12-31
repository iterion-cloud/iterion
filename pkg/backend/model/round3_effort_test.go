package model

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"

	"github.com/iterion-cloud/iterion/pkg/backend/compatgw"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

const r3Table = `{"deepseek":["low","high","xhigh","max"]}`

func r3GatewayEnv(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv(compatgw.ResolvedEnvName, "")
	t.Setenv("OPENAI_COMPATIBLE_BASE_URL", "http://127.0.0.1:8081/v1")
	t.Setenv("ITERION_LLM_ENDPOINT_ALLOW_PRIVATE", "1")
	t.Setenv("OPENAI_COMPATIBLE_API_KEY", "test-key")
	compatgw.ResetCatalogCaches()
	t.Cleanup(compatgw.ResetCatalogCaches)
}

// B. A direct generation that sends a reasoning effort: the human/interaction stand-in.
func TestR3_G8HumanStandInUsesTheRouteMatrix(t *testing.T) {
	r3GatewayEnv(t)
	t.Setenv("OPENAI_COMPATIBLE_REASONING_EFFORTS", r3Table)
	mock := newMockClient(toolUseEvents("ok", "structured_output", `{"answer":"yes"}`, 10, 10))
	reg := NewRegistry()
	reg.Register("openai_compatible", func(string) (api.APIClient, error) { return mock, nil })
	wf := &ir.Workflow{Schemas: map[string]*ir.Schema{"ans": {Name: "ans", Fields: []*ir.SchemaField{{Name: "answer", Type: ir.FieldTypeString}}}}, Prompts: map[string]*ir.Prompt{}}
	e := newTestClawExecutor(reg, wf, WithLogger(iterlog.Nop()))
	node := &ir.HumanNode{BaseNode: ir.BaseNode{ID: "approve"}}
	node.Interaction = ir.InteractionLLM
	node.Model = "openai_compatible/deepseek"
	node.OutputSchema = "ans"
	_, err := e.executeHumanLLM(context.Background(), node, map[string]any{"_reasoning_effort": "medium"}, nil)
	calls := mock.getCalls()
	sent := ""
	if len(calls) > 0 {
		sent = calls[0].ReasoningEffort
	}
	if err != nil || len(calls) != 1 || sent != "high" {
		t.Errorf("human effort=%s calls=%d err=%v", sent, len(calls), err)
	}
	// Same route through the delegate seam, for contrast:
	seam, _ := e.routeReasoningEffort(context.Background(), "approve", "openai_compatible/deepseek", "medium")
	t.Logf("executeDelegate seam would send %q", seam)
}

// The cut-turn rung lowers to an effort the route accepts.
func TestR3_G8EffortAfterCutUsesTheRouteMatrix(t *testing.T) {
	r3GatewayEnv(t)
	t.Setenv("OPENAI_COMPATIBLE_REASONING_EFFORTS", `{"strict":["high","max"]}`)
	opts := GenerationOptions{Model: "openai_compatible/strict", ProviderOptions: map[string]any{"reasoning_effort": "max"}}
	lowered, to, ok := effortAfterCut(context.Background(), opts)
	if !ok || to != "high" || lowered.ProviderOptions["reasoning_effort"] != "high" {
		t.Errorf("cut: ok=%v to=%s opts=%v", ok, to, lowered)
	}
}

// A direct backend call has no executor-side lookup. Its first read of
// the table is the lowered re-ask, which must use the run's logger.
func TestEffortAfterCutWarnsThroughRunLogger(t *testing.T) {
	r3GatewayEnv(t)
	t.Setenv(compatgw.FeedTableEnv, "")
	t.Setenv(compatgw.ReasoningEffortsEnv, `{"strict":["high","max"],"bad":["typo"]}`)
	const model = "openai_compatible/strict"
	for _, logger := range []*iterlog.Logger{iterlog.Nop(), iterlog.New(iterlog.LevelInfo, nil)} {
		quiet := newTestClawExecutor(NewRegistry(), verdictWorkflow(), WithLogger(logger))
		quiet.routeReasoningEffort(context.Background(), "quiet", model, "max")
	}

	logs := runEffortCut(t, context.Background(), model, "high")
	if strings.Count(logs, "REASONING_EFFORTS_INVALID") != 1 {
		t.Fatalf("want one invalid entry warning in the run log: %s", logs)
	}
}

func TestEffortAfterCutFollowsHookChanges(t *testing.T) {
	r3GatewayEnv(t)
	t.Setenv(compatgw.FeedTableEnv, "")
	t.Setenv(compatgw.ReasoningEffortsEnv, `{"strict":["high","max"],"bad":["typo"]}`)
	logger := iterlog.New(iterlog.LevelWarn, nil)
	var logs bytes.Buffer
	hook := func(_ iterlog.Level, msg string, _ map[string]any) { logs.WriteString(msg) }
	logger.SetHook(hook)
	// Removing the sole sink during resolution must leave the warning
	// pending for the next call, whose hook is installed during resolution.
	for _, next := range []iterlog.Hook{nil, hook} {
		runEffortCutWithLogger(t, context.Background(), "openai_compatible/strict", "high",
			logger.WithField("node", "judge"), func() { logger.SetHook(next) })
	}
	if strings.Count(logs.String(), "REASONING_EFFORTS_INVALID") != 1 {
		t.Fatalf("want one warning on the newly installed hook: %s", logs.String())
	}
}

func runEffortCut(t *testing.T, ctx context.Context, model, want string) string {
	t.Helper()
	var logs bytes.Buffer
	runEffortCutWithLogger(t, ctx, model, want, iterlog.New(iterlog.LevelWarn, &logs), nil)
	return logs.String()
}

func runEffortCutWithLogger(t *testing.T, ctx context.Context, model, want string, logger *iterlog.Logger, onResolve func()) {
	t.Helper()
	mock := newMockClient(
		thinkingEvents("thinking", "max_tokens", 100, 8192),
		textEvents(`{"batch_id":"b1","notes":"ok"}`, 100, 20),
	)
	reg := NewRegistry()
	reg.Register("openai_compatible", func(string) (api.APIClient, error) {
		if onResolve != nil {
			onResolve()
		}
		return mock, nil
	})
	b := NewClawBackend(reg, EventHooks{}, RetryPolicy{}, WithClawLogger(logger))
	_, err := b.Execute(ctx, delegate.Task{
		NodeID: "judge", Model: model, UserPrompt: "judge", ReasoningEffort: "max",
		OutputSchema: json.RawMessage(recoverySchema),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := wireEfforts(mock); len(got) != 2 || got[0] != "max" || got[1] != want {
		t.Fatalf("wire efforts = %v, want [max %s]", got, want)
	}
}

func TestEffortAfterCutInSandboxDoesNotDiagnoseTheMergedTable(t *testing.T) {
	r3GatewayEnv(t)
	unsetGatewayTables(t)
	const model = "openai_compatible/unlisted"
	host := feedEffortCtx(t)
	env, _, err := forwardableProviderEnv(host, model, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{compatgw.ReasoningEffortsEnv, compatgw.FeedTableEnv} {
		if env[key] == "" {
			t.Fatalf("missing crossed %s", key)
		}
		t.Setenv(key, env[key])
	}
	compatgw.ResetCatalogCaches()
	runner := WithSandboxRunnerSession(context.Background(), "runner", NewNodeSessionStore(), nil)
	if logs := runEffortCut(t, runner, model, "low"); strings.Contains(logs, "REASONING_EFFORTS_MISSING") {
		t.Fatalf("a feed-only host synthesized an env warning in the runner: %s", logs)
	}
	// Identical bytes can be a real fallback table outside the runner.
	if logs := runEffortCut(t, context.Background(), model, "low"); !strings.Contains(logs, "REASONING_EFFORTS_MISSING") {
		t.Fatalf("the real fallback table missed silently: %s", logs)
	}
}

func TestEffortMissWarnsOnlyForAGatewaySendingEffort(t *testing.T) {
	r3GatewayEnv(t)
	t.Setenv(compatgw.FeedTableEnv, "")
	t.Setenv(compatgw.ReasoningEffortsEnv, `{" Vendor/Model":["low","high"]}`)
	var logs bytes.Buffer
	e := newTestClawExecutor(NewRegistry(), verdictWorkflow(), WithLogger(iterlog.New(iterlog.LevelWarn, &logs)))
	const spec = "openai_compatible/vendor/model"
	e.routeReasoningEffort(context.Background(), "quiet", spec, "")
	e.routeReasoningEffort(context.Background(), "direct", "openai/gpt-4o", "medium")
	if logs.Len() != 0 {
		t.Fatalf("a request without gateway effort warned: %s", logs.String())
	}
	for range 10 {
		if got, source := e.routeReasoningEffort(context.Background(), "n", spec, "medium"); got != "medium" || source != "" {
			t.Fatalf("unlisted model mapped to %q from %q", got, source)
		}
	}
	if strings.Count(logs.String(), "REASONING_EFFORTS_MISSING") != 1 || !strings.Contains(logs.String(), "vendor/model") {
		t.Fatalf("want one warning naming the exact wire id: %s", logs.String())
	}
}

// The route mapping reads the invocation's carried environment.
func TestR3_G8CarriedEnvSeam(t *testing.T) {
	r3GatewayEnv(t)
	ctx := withCarriedEnv(context.Background(), carriedEnv{"OPENAI_COMPATIBLE_REASONING_EFFORTS": r3Table})
	e := newTestClawExecutor(NewRegistry(), verdictWorkflow(), WithLogger(iterlog.Nop()))
	b := &r3EffortBackend{}
	_, err := e.executeDelegate(ctx, "test", b, delegate.Task{NodeID: "n", Model: "openai_compatible/deepseek", ReasoningEffort: "medium"})
	if err != nil || b.effort != "high" {
		t.Fatalf("carried mapping: effort=%s err=%v", b.effort, err)
	}
}

type r3EffortBackend struct{ effort string }

func (b *r3EffortBackend) Execute(_ context.Context, task delegate.Task) (delegate.Result, error) {
	b.effort = task.ReasoningEffort
	return delegate.Result{}, nil
}
func TestR3_G8Tolerance(t *testing.T) {
	r3GatewayEnv(t)
	for _, tc := range []struct {
		raw, want string
		warning   bool
	}{
		{`{"deepseek":[" Low ","HIGH"," Xhigh ","Max"]}`, "high", false},
		{`{"broken":["hihg"],"deepseek":["low","high"]}`, "high", true},
		{`{"deepseek":["low","hihg","max"]}`, "medium", true},
		{`{"deepseek":[50]}`, "50", false},
		{`{"deepseek":["50"]}`, "50", false},
		{`{"deepseek":[101]}`, "medium", true},
		{`{"deepseek":[]}`, "medium", false},
		{`{`, "medium", true},
	} {
		t.Setenv("OPENAI_COMPATIBLE_REASONING_EFFORTS", tc.raw)
		var log bytes.Buffer
		e := newTestClawExecutor(NewRegistry(), verdictWorkflow(), WithLogger(iterlog.New(iterlog.LevelWarn, &log)))
		got, _ := e.routeReasoningEffort(context.Background(), "n", "openai_compatible/deepseek", "medium")
		if got != tc.want {
			t.Errorf("%s: got=%s want=%s", tc.raw, got, tc.want)
		}
		if warned := strings.Contains(log.String(), "REASONING_EFFORTS_INVALID"); warned != tc.warning {
			t.Errorf("%s: warning=%v log=%s", tc.raw, warned, log.String())
		}
	}
}
