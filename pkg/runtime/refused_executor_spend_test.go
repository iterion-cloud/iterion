package runtime

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/compatgw"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// delegateCalls counts each node's delegate calls; fan-out branches call
// concurrently.
type delegateCalls struct {
	mu sync.Mutex
	n  map[string]int
}

func (c *delegateCalls) next(nodeID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[string]int{}
	}
	c.n[nodeID]++
	return c.n[nodeID]
}

func (c *delegateCalls) count(nodeID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[nodeID]
}

// runDelegateUsage runs wf under the real ClawExecutor, every agent on a
// claude_code delegate whose result — the usage the execution collector
// observes — reply gives per node and call. A fan-out's "b" computes: one
// mutating branch at most (validateWorkspaceSafety).
func runDelegateUsage(t *testing.T, wf *ir.Workflow, reply func(nodeID string, call int) delegate.Result, opts ...EngineOption) (endedRun, *delegateCalls, error) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	if _, fanOut := wf.Nodes["router"]; fanOut {
		wf.Nodes["b"] = &ir.ComputeNode{BaseNode: ir.BaseNode{ID: "b"}}
	}
	for _, n := range wf.Nodes {
		if agent, ok := n.(*ir.AgentNode); ok {
			agent.Backend = delegate.BackendClaudeCode
		}
	}
	calls := &delegateCalls{}
	reg := delegate.NewRegistry()
	reg.Register(delegate.BackendClaudeCode, adverseBackendFunc(func(_ context.Context, task delegate.Task) (delegate.Result, error) {
		return reply(task.NodeID, calls.next(task.NodeID)), nil
	}))
	s := tmpStore(t)
	err := New(wf, s, model.NewClawExecutor(model.NewRegistry(), wf, model.WithBackendRegistry(reg)), opts...).Run(context.Background(), "run", nil)
	return loadEndedRun(t, s, "run"), calls, err
}

// Under the ClawExecutor a node's spend is what the execution collector
// observed of its calls, settled in the correction ledger before the branch
// sees the node's output. A usage the collector refuses — a negative count,
// in the invocation or in a correction round — and a sum the accounting
// carrier refuses past its counters' range are booked nowhere: the
// best_effort join ends the run on them, as on the stub's refused figure.
func TestBestEffortJoinEndsTheRunOnAnExecutorLedgerRefusal(t *testing.T) {
	const half = 5_000_000_000_000_000_000
	valid := map[string]any{"summary": "fine", "score": 1}
	for _, tc := range []struct {
		name     string
		doneJoin bool
		budget   int
		schema   bool
		reply    func(nodeID string, call int) delegate.Result
	}{
		{"a negative count", false, 1000, false, func(nodeID string, _ int) delegate.Result {
			if nodeID == "a" {
				return delegate.Result{Output: valid, Tokens: -5000}
			}
			return delegate.Result{Output: valid, Tokens: 10}
		}},
		{"a correction round's negative count", false, 1000, true, func(nodeID string, call int) delegate.Result {
			switch {
			case nodeID == "a" && call == 1:
				return delegate.Result{Output: map[string]any{"summary": "fine", "score": "high"}, Tokens: 10}
			case nodeID == "a":
				return delegate.Result{Output: valid, Tokens: -5000}
			}
			return delegate.Result{Output: valid, Tokens: 10}
		}},
		{"a sum past the counters' range", true, 9_000_000_000_000_000_000, false, func(string, int) delegate.Result {
			return delegate.Result{Output: valid, Tokens: half}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := bestEffortJoinWorkflow(&ir.Budget{MaxTokens: tc.budget})
			if tc.doneJoin {
				wf = budgetFanOutWorkflow(&ir.Budget{MaxTokens: tc.budget})
			}
			if tc.schema {
				wf.Schemas = validationWorkflow().Schemas
				wf.Nodes["a"] = &ir.AgentNode{BaseNode: ir.BaseNode{ID: "a"}, SchemaFields: ir.SchemaFields{OutputSchema: "MySchema"}}
			}
			got, calls, err := runDelegateUsage(t, wf, tc.reply, WithOutputCorrectionBudget(2))
			requireBestEffortJoinEndedOnRefusal(t, err, got, calls.count("join"), "router")
		})
	}
}

// A provider's prompt count as large as an int holds wraps the call's input
// plus output count: the collector refuses the wrapped figure, and the
// best_effort join ends the run on it.
func TestBestEffortJoinEndsTheRunOnAWrappedProviderCount(t *testing.T) {
	t.Setenv("OPENAI_COMPATIBLE_MODELS", `{"gw/m":{"context_window":256000,"input_usd_per_mtok":0.672,"output_usd_per_mtok":2.016}}`)
	t.Setenv("OPENAI_COMPATIBLE_CATALOG_PROVIDER", "")
	t.Setenv("OPENAI_COMPATIBLE_BASE_URL", "https://198.51.100.7")
	t.Setenv("OPENAI_COMPATIBLE_API_KEY", "sk-test")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	compatgw.ResetCatalogCaches()
	t.Cleanup(compatgw.ResetCatalogCaches)
	wf := enginefixture.CompileBotText(t, `schema result:
  payload: string

router fan:
  mode: fan_out_all

agent a:
  backend: claw
  model: "openai_compatible/gw/m"
  user: "Return the payload."
  output: result
  tools: []

agent b:
  backend: claw
  model: "openai_compatible/gw/m"
  user: "Return the payload."
  output: result
  tools: []

agent collect:
  backend: claw
  model: "openai_compatible/gw/m"
  user: "Return the payload."
  output: result
  tools: []
  await: best_effort

workflow w:
  worktree: none
  sandbox: none
  entry: fan
  budget:
    max_tokens: 1000
  fan -> a
  fan -> b
  a -> collect
  b -> collect
  collect -> done
`)
	var scripts [][]api.StreamEvent
	for _, prompt := range []int{math.MaxInt, 10, 10} {
		events := askToolUse("result", "structured_output", `{"payload":"x"}`)
		events[0].InputTokens = prompt
		events[4].Usage = api.UsageDelta{OutputTokens: 5, Reported: true}
		scripts = append(scripts, events)
	}
	mock := &askMock{scripts: scripts}
	reg := model.NewRegistry()
	reg.Register("openai_compatible", func(string) (api.APIClient, error) { return mock, nil })
	br := delegate.NewRegistry()
	br.Register(delegate.BackendClaw, model.NewClawBackend(reg, model.EventHooks{}, model.RetryPolicy{MaxAttempts: 1}))
	ws := t.TempDir()
	exec := model.NewClawExecutor(reg, wf, model.WithWorkDir(ws), model.WithBackendRegistry(br), model.WithRetryPolicy(model.RetryPolicy{MaxAttempts: 1}))
	t.Cleanup(func() {
		if err := exec.Close(); err != nil {
			t.Errorf("close executor: %v", err)
		}
	})
	s := tmpStore(t)
	err := New(wf, s, exec, WithWorkDir(ws), WithSandboxOverride("none")).Run(t.Context(), "run", nil)
	// Two branch calls: the collect node never called the provider.
	mock.mu.Lock()
	collectCalls := len(mock.calls) - 2
	mock.mu.Unlock()
	requireBestEffortJoinEndedOnRefusal(t, err, loadEndedRun(t, s, "run"), collectCalls, "fan")
}

// An attempt whose spend the accounting carrier refused has latched the
// refusal before the recovery dispatch decides anything. A recovery retry or
// pause would go on past a figure booked nowhere; the dispatch reads the
// latch first and the run ends on it — no recovery is announced, the node is
// not run again — under the ClawExecutor's collector and the generic
// corrector's receipt alike.
func TestARefusedExecutorSpendIsNeitherRetriedNorParked(t *testing.T) {
	for action, name := range map[RecoveryActionKind]string{RecoveryRetrySameNode: "retried", RecoveryPauseForHuman: "parked"} {
		dispatch := RecoveryDispatch(func(context.Context, error, func(ErrorCode) int) (RecoveryAction, ErrorCode) {
			return RecoveryAction{Kind: action}, ErrCodeExecutionFailed
		})
		t.Run("claw collector, "+name, func(t *testing.T) {
			wf := refusedSpendWorkflow(&ir.AgentNode{BaseNode: ir.BaseNode{ID: "a"}})
			got, calls, err := runDelegateUsage(t, wf, func(_ string, call int) delegate.Result {
				if call == 1 {
					return delegate.Result{Output: map[string]any{"x": 1}, Tokens: -5000}
				}
				return delegate.Result{Output: map[string]any{"x": 1}, Tokens: 10}
			}, WithRecoveryDispatch(dispatch))
			requireEndedOnRefusedSpend(t, err, got)
			if calls.count("a") != 1 || slices.Contains(got.events, string(store.EventNodeRecovery)) {
				t.Fatalf("the node ran %d time(s), events %v; an attempt whose spend is refused is neither recovered nor run again", calls.count("a"), got.events)
			}
		})
		t.Run("generic corrector, "+name, func(t *testing.T) {
			wf := refusedSpendWorkflow(&ir.AgentNode{BaseNode: ir.BaseNode{ID: "a"}, SchemaFields: ir.SchemaFields{OutputSchema: "MySchema"}})
			wf.Schemas = validationWorkflow().Schemas
			attempts := 0
			exec := &correctingExecutor{stubExecutor: newStubExecutor()}
			exec.on("a", func(map[string]any) (map[string]any, error) {
				attempts++
				if attempts == 1 {
					return map[string]any{"summary": "fine", "score": 1, "_tokens": -5000}, nil
				}
				return map[string]any{"summary": "fine", "score": 1, "_tokens": 10}, nil
			})
			s := tmpStore(t)
			err := New(wf, s, exec, WithOutputValidation(true), WithRecoveryDispatch(dispatch)).Run(context.Background(), "run", nil)
			got := loadEndedRun(t, s, "run")
			requireEndedOnRefusedSpend(t, err, got)
			if attempts != 1 || slices.Contains(got.events, string(store.EventNodeRecovery)) {
				t.Fatalf("the node ran %d time(s), events %v; an attempt whose spend is refused is neither recovered nor run again", attempts, got.events)
			}
		})
	}
}

// A question raised by a call whose spend the run refused is not asked: a
// pause, or an answer, would go on past the refusal. The run ends on it, on
// the node's first invocation and on its re-invocation with the operator's
// answers alike.
func TestAQuestionCarryingARefusedSpendEndsTheRun(t *testing.T) {
	question := func() error {
		return &model.ErrNeedsInteraction{
			NodeID:    "worker",
			Questions: map[string]any{delegate.AskUserQuestionKey: "ok?"},
			SessionID: "sess-ask",
			Backend:   "claude_code",
		}
	}
	workflow := func() *ir.Workflow {
		wf := interactionWorkflow(ir.InteractionHuman)
		wf.Budget = &ir.Budget{MaxTokens: 1000}
		wf.Schemas = validationWorkflow().Schemas
		wf.Nodes["worker"].(*ir.AgentNode).OutputSchema = "MySchema"
		return wf
	}
	t.Run("first invocation", func(t *testing.T) {
		exec := &correctingExecutor{stubExecutor: newStubExecutor()}
		exec.on("worker", func(map[string]any) (map[string]any, error) {
			return map[string]any{"_tokens": -5000}, question()
		})
		s := tmpStore(t)
		err := New(workflow(), s, exec, WithOutputValidation(true)).Run(context.Background(), "run", nil)
		requireEndedOnRefusedSpend(t, err, loadEndedRun(t, s, "run"))
	})
	t.Run("re-invocation", func(t *testing.T) {
		calls := 0
		exec := &correctingExecutor{stubExecutor: newStubExecutor()}
		exec.on("worker", func(map[string]any) (map[string]any, error) {
			calls++
			if calls == 1 {
				return nil, question()
			}
			return map[string]any{"_tokens": -5000}, question()
		})
		s := tmpStore(t)
		eng := New(workflow(), s, exec, WithOutputValidation(true))
		if err := eng.Run(context.Background(), "run", nil); !errors.Is(err, ErrRunPaused) {
			t.Fatalf("want the run parked on the first question, got %v", err)
		}
		err := eng.Resume(context.Background(), "run", map[string]any{delegate.AskUserQuestionKey: "yes"})
		got := loadEndedRun(t, s, "run")
		if n := countEvents(got, store.EventRunPaused); n != 1 {
			t.Fatalf("%d run_paused, want the first question's alone: the re-invocation's question is not asked past its refused spend; events %v", n, got.events)
		}
		if calls != 2 || !errors.Is(err, errSpendRefused) || got.status != store.RunStatusFailedResumable || got.code != store.FailureSpendRefused || got.runFailed == nil {
			t.Fatalf("Resume = %v after %d calls, status %s (%s), events %v; want the refusal ending the run failed_resumable (SPEND_REFUSED)", err, calls, got.status, got.code, got.events)
		}
	})
}

// An undecided remote effect keeps its own code when the attempt's spend is
// refused as well: the refusal ends the run, and the failure it records is
// the effect's AMBIGUOUS_EFFECT: only an operator who reconciled the remote
// state may decide what follows, which the refusal's own code does not say.
func TestAnUndecidedEffectKeepsItsCodeOverARefusedSpend(t *testing.T) {
	wf := refusedSpendWorkflow(&ir.AgentNode{BaseNode: ir.BaseNode{ID: "a"}, SchemaFields: ir.SchemaFields{OutputSchema: "MySchema"}})
	wf.Schemas = validationWorkflow().Schemas
	exec := &correctingExecutor{stubExecutor: newStubExecutor()}
	exec.on("a", func(map[string]any) (map[string]any, error) {
		return map[string]any{"_tokens": -5000}, &RuntimeError{Code: ErrCodeAmbiguousEffect, NodeID: "a", Message: "connection reset after the write was sent"}
	})
	s := tmpStore(t)
	err := New(wf, s, exec, WithOutputValidation(true)).Run(context.Background(), "run", nil)
	got := loadEndedRun(t, s, "run")
	if !IsAmbiguousEffect(err) || got.code != store.FailureAmbiguousEffect {
		t.Fatalf("Engine.Run = %v, status %s (%s); want the undecided effect's own code", err, got.status, got.code)
	}
}
