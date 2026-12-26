package runner

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/cloud/metrics"
	"github.com/iterion-cloud/iterion/pkg/credpool"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
	"github.com/iterion-cloud/iterion/pkg/llmroute"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	runtimex "github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runtime/recovery"
	"github.com/iterion-cloud/iterion/pkg/store"
)

type round4FailBackend struct {
	err   error
	calls int
}

type chainStopErrorExecutor struct{ err error }

func (e chainStopErrorExecutor) Execute(context.Context, ir.Node, map[string]any) (map[string]any, error) {
	return nil, e.err
}

func (b *round4FailBackend) Execute(context.Context, delegate.Task) (delegate.Result, error) {
	b.calls++
	return delegate.Result{BackendName: delegate.BackendClaudeCode, Tokens: 7, CostUSD: .1}, b.err
}

func TestChainStopPriorUsageVerdictOnFallbackBuildRefusal(t *testing.T) {
	now := time.Now().UTC()
	first := &round4FailBackend{err: &delegate.ErrRateLimited{Provider: "anthropic", Kind: delegate.RateLimitKindUsageWindow, ResetAt: now.Add(time.Hour)}}
	last := &round4FailBackend{err: errors.New("last route down")}
	reg := delegate.NewRegistry()
	reg.Register(delegate.BackendClaudeCode, first)
	reg.Register(delegate.BackendClaw, &round4FailBackend{})
	reg.Register(delegate.BackendCodex, last)
	node := &ir.AgentNode{BaseNode: ir.BaseNode{ID: "work"}, LLMFields: ir.LLMFields{Backend: delegate.BackendClaudeCode, Model: "claude-opus-5-5"}, Session: ir.SessionPersist, Tools: []string{}, AutoMemory: "off"}
	wf := &ir.Workflow{Nodes: map[string]ir.Node{"work": node}}
	stages := []ir.PolicyLadderStage{{Harness: delegate.BackendClaw, Credential: "anthropic_key", On: []string{"any"}, CrossHarness: "restart"}, {Harness: delegate.BackendCodex, Credential: "chatgpt_forfait", On: []string{"any"}, CrossHarness: "restart"}}
	if refusals := ir.ApplyPolicyLadder(wf, stages, false, nil, nil, nil, llmroute.ResolveClasses(nil), false); len(refusals) != 0 {
		t.Fatalf("ladder refused: %v", refusals)
	}
	e := model.NewClawExecutor(model.NewRegistry(), wf, model.WithBackendRegistry(reg), model.WithLogger(iterlog.Nop()), model.WithWorkDir(t.TempDir()), model.WithRetryPolicy(model.RetryPolicy{MaxAttempts: 1}))
	_, err := e.Execute(model.WithRunID(context.Background(), "run"), node, map[string]any{delegate.ResumeConversationKey: json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"parent's completed tool round"}]}]`)})
	if err == nil {
		t.Fatal("want refusal")
	}
	condition, _ := classifyPoolCondition(err, now)
	t.Logf("first_calls=%d later_calls=%d refusal=%t code=%s prior_usage_visible=%t chain_routes=%d pool_condition=%s", first.calls, last.calls, model.IsForkReplayRefusal(err), runtimex.ClassifyError(err), errors.As(err, new(*delegate.ErrRateLimited)), len(runtimex.ChainRouteVerdicts(err)), condition)
	if first.calls != 1 || last.calls != 0 || !model.IsForkReplayRefusal(err) || runtimex.ClassifyError(err) != runtimex.ErrCodeResumeInvalid {
		t.Fatal("the probe did not reach the build-refusal stop as expected")
	}
	// The run-wide condition follows the stop's own cause: it lands on every
	// lease, so an earlier route's window may only travel per route.
	if condition != credpool.ConditionOK {
		t.Errorf("coarse pool condition = %q, want ok: the stop is a refusal, the window was another route's", condition)
	}
	verdicts := runtimex.ChainRouteVerdicts(err)
	if len(verdicts) != 2 || verdicts[0]["code"] != string(runtimex.ErrCodeUsageLimitBlocked) || verdicts[1]["code"] != string(runtimex.ErrCodeResumeInvalid) {
		t.Fatalf("chain routes = %+v, want the prior window and stopping refusal", verdicts)
	}
	var rate *delegate.ErrRateLimited
	if errors.As(err, &rate) {
		t.Fatal("the prior usage window reached error matching and could change run classification")
	}
}

func TestChainStopPriorUsageVerdictOrdinaryBuildControl(t *testing.T) {
	now := time.Now().UTC()
	first := &round4FailBackend{err: &delegate.ErrRateLimited{Provider: "anthropic", Kind: delegate.RateLimitKindUsageWindow, ResetAt: now.Add(time.Hour)}}
	last := &round4FailBackend{err: errors.New("last route down")}
	reg := delegate.NewRegistry()
	reg.Register(delegate.BackendClaudeCode, first)
	reg.Register(delegate.BackendCodex, last)
	node := &ir.AgentNode{BaseNode: ir.BaseNode{ID: "work"}, LLMFields: ir.LLMFields{Backend: delegate.BackendClaudeCode, Model: "claude-opus-5-5"}, Session: ir.SessionPersist, Tools: []string{}, AutoMemory: "off"}
	wf := &ir.Workflow{Nodes: map[string]ir.Node{"work": node}}
	stages := []ir.PolicyLadderStage{{Harness: delegate.BackendCodex, Credential: "chatgpt_forfait", On: []string{"any"}, CrossHarness: "restart"}}
	if refusals := ir.ApplyPolicyLadder(wf, stages, false, nil, nil, nil, llmroute.ResolveClasses(nil), false); len(refusals) != 0 {
		t.Fatalf("ladder refused: %v", refusals)
	}
	e := model.NewClawExecutor(model.NewRegistry(), wf, model.WithBackendRegistry(reg), model.WithLogger(iterlog.Nop()), model.WithWorkDir(t.TempDir()), model.WithRetryPolicy(model.RetryPolicy{MaxAttempts: 1}))
	_, err := e.Execute(model.WithRunID(context.Background(), "run"), node, map[string]any{delegate.ResumeConversationKey: json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"parent's completed tool round"}]}]`)})
	if err == nil {
		t.Fatal("want exhausted chain")
	}
	condition, _ := classifyPoolCondition(err, now)
	t.Logf("first_calls=%d later_calls=%d refusal=%t code=%s prior_usage_visible=%t chain_routes=%d pool_condition=%s", first.calls, last.calls, model.IsForkReplayRefusal(err), runtimex.ClassifyError(err), errors.As(err, new(*delegate.ErrRateLimited)), len(runtimex.ChainRouteVerdicts(err)), condition)
	if first.calls != 1 || last.calls != 1 || condition != credpool.ConditionUsageWindow || len(runtimex.ChainRouteVerdicts(err)) != 2 {
		t.Fatal("ordinary-chain positive control did not retain the prior window")
	}
}

func TestChainStopPoolVerdictBelongsToEarlierCredential(t *testing.T) {
	now := time.Now().UTC()
	refusal := &model.ForkReplayRefusal{Kind: model.ForkReplayConversation, Err: errors.New("replay refused")}
	for _, tc := range []struct {
		name  string
		prior error
		want  credpool.Condition
	}{
		{"usage window", &delegate.ErrRateLimited{Provider: "anthropic", Kind: delegate.RateLimitKindUsageWindow, ResetAt: now.Add(time.Hour)}, credpool.ConditionUsageWindow},
		{"auth failure", &delegate.ErrAuthFailed{Provider: "anthropic", Detail: "401 invalid key"}, credpool.ConditionAuthFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := &model.ErrChainStopped{
				Cause: refusal,
				Errs:  []error{tc.prior, refusal},
				Routes: []model.ChainRoute{
					{Backend: delegate.BackendClaw, Model: "anthropic/claude", Provider: "anthropic", Credential: credroute.Spend{Channel: credroute.ChannelRunKey, Slot: "anthropic", Fingerprint: "fp-first"}},
					{Backend: delegate.BackendClaw, Model: "openai/gpt", Provider: "openai", Credential: credroute.Spend{Channel: credroute.ChannelRunKey, Slot: "openai", Fingerprint: "fp-stopping"}},
				},
			}
			if condition, _ := classifyPoolCondition(err, now); condition != credpool.ConditionOK {
				t.Fatalf("coarse pool condition = %s, want ok: the earlier route's %s is booked on its own credential only", condition, tc.want)
			}
			usage := newMetricsEmitter(&recordingEmitter{}, metrics.New(), nil, nil)
			st, storeErr := store.New(t.TempDir())
			if storeErr != nil {
				t.Fatalf("store: %v", storeErr)
			}
			wf := &ir.Workflow{
				Name: "chain_stop_pool", Entry: "work",
				Nodes: map[string]ir.Node{
					"work": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "work"}},
					"done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
				},
				Edges: []*ir.Edge{{From: "work", To: "done"}},
			}
			eng := runtimex.New(wf, st, chainStopErrorExecutor{err: err},
				runtimex.WithEventObserver(usage.observe),
				runtimex.WithRecoveryDispatch(recovery.Dispatch(recovery.DefaultRecipes())),
				runtimex.WithWorkDir(t.TempDir()))
			runErr := eng.Run(context.Background(), "run-1", map[string]any{})
			if got := runtimex.ClassifyError(runErr); got != runtimex.ErrCodeResumeInvalid {
				t.Fatalf("run classification = %s, want RESUME_INVALID", got)
			}
			rows := usage.fineConditions()
			if len(rows) != 1 || rows[0].Fingerprint != "fp-first" || rows[0].Condition != tc.want {
				t.Fatalf("fine pool conditions = %+v, want only the earlier credential's %s", rows, tc.want)
			}
		})
	}
}

// A stop whose failure path writes no node_recovery (a pending model effect
// ends the run AMBIGUOUS_EFFECT) leaves the runner no per-route verdict to
// place. The run-wide condition still follows the stop's own cause, never an
// earlier route's window or auth failure, which the broker would otherwise
// book on every lease of the run.
func TestChainStopCoarseConditionIgnoresEarlierRoutes(t *testing.T) {
	now := time.Now().UTC()
	for _, prior := range []error{
		&delegate.ErrRateLimited{Provider: "anthropic", Kind: delegate.RateLimitKindUsageWindow, ResetAt: now.Add(time.Hour)},
		&delegate.ErrAuthFailed{Provider: "anthropic", Detail: "401 invalid key"},
	} {
		err := &model.ErrChainStopped{Cause: errtrack.ErrAmbiguousEffect, Errs: []error{prior, errtrack.ErrAmbiguousEffect}}
		if condition, _ := classifyPoolCondition(err, now); condition != credpool.ConditionOK {
			t.Errorf("coarse pool condition after an ambiguous stop behind %T = %s, want ok", prior, condition)
		}
	}
}
