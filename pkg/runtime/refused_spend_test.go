package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A node output's spend reaches the budget through extractUsage whichever
// executor ran the node. A figure no booking can hold is refused there, with
// the key and the value it holds named: a negative count or cost, a count
// past the int range (a conversion would wrap it), a lexeme past the float64
// range (a conversion would read it as zero), a cost that is not finite.
func TestExtractUsageRefusesASpendNoBookingCanHold(t *testing.T) {
	for _, tc := range []struct {
		name  string
		key   string
		value any
		shown string
	}{
		{"a negative int count", "_tokens", -5000, "-5000"},
		{"a negative int64 count", "_tokens", int64(-5000), "-5000"},
		{"a negative float64 count", "_tokens", float64(-5000), "-5000"},
		{"a negative fraction of a token", "_tokens", -0.5, "-0.5"},
		{"a negative count lexeme", "_tokens", json.Number("-5000"), "-5000"},
		{"a float64 count past the int range", "_tokens", float64(1e19), "1e+19"},
		{"a float64 count far past the int range", "_tokens", 1e300, "1e+300"},
		{"a count lexeme one past the int range", "_tokens", json.Number("9223372036854775808"), "9223372036854775808"},
		{"a count lexeme past the int range", "_tokens", json.Number("1e300"), "1e300"},
		{"a count lexeme past the float64 range", "_tokens", json.Number("1e400"), "1e400"},
		{"a negative count lexeme past the float64 range", "_tokens", json.Number("-1e400"), "-1e400"},
		{"a count that is not a number", "_tokens", math.NaN(), "NaN"},
		{"an infinite count", "_tokens", math.Inf(1), "+Inf"},
		{"a negative cost", "_cost_usd", -0.5, "-0.5"},
		{"a negative int cost", "_cost_usd", -2, "-2"},
		{"a negative int64 cost", "_cost_usd", int64(-2), "-2"},
		{"a negative cost lexeme", "_cost_usd", json.Number("-0.5"), "-0.5"},
		{"a cost lexeme past the float64 range", "_cost_usd", json.Number("1e400"), "1e400"},
		{"a cost that is not a number", "_cost_usd", math.NaN(), "NaN"},
		{"an infinite cost", "_cost_usd", math.Inf(1), "+Inf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := map[string]any{tc.key: tc.value}
			tokens, costUSD, err := extractUsage(output)
			if !errors.Is(err, errSpendRefused) {
				t.Fatalf("extractUsage(%s: %T(%v)) = (%d, %v, %v), want a spend refusal", tc.key, tc.value, tc.value, tokens, costUSD, err)
			}
			if !strings.Contains(err.Error(), tc.key+" "+tc.shown+" ") {
				t.Fatalf("refusal %q does not name %s and its value %s", err, tc.key, tc.shown)
			}
			if tokens != 0 || costUSD != 0 {
				t.Fatalf("a refusal returned a figure: (%d, %v)", tokens, costUSD)
			}
			if _, err := extractSpend(output); !errors.Is(err, errSpendRefused) {
				t.Fatalf("extractSpend accepted what extractUsage refuses: %v", err)
			}
		})
	}
}

// The edges of the refusal: the largest count the int range holds, as an
// integer lexeme and as the largest float64 below 2^63, a zero, a negative
// zero and a fraction are spend; a cost of zero stays "unknown".
func TestExtractUsageKeepsEveryBookableSpend(t *testing.T) {
	below := math.Nextafter(tokensCeiling, 0)
	for _, tc := range []struct {
		name       string
		output     map[string]any
		wantTokens int
		wantCost   float64
	}{
		{"the largest int lexeme", map[string]any{"_tokens": json.Number("9223372036854775807")}, math.MaxInt, 0},
		{"the largest float64 below 2^63", map[string]any{"_tokens": below}, int(below), 0},
		{"a zero count and cost", map[string]any{"_tokens": 0, "_cost_usd": 0.0}, 0, 0},
		{"a negative zero", map[string]any{"_tokens": math.Copysign(0, -1), "_cost_usd": math.Copysign(0, -1)}, 0, 0},
		{"a fractional count", map[string]any{"_tokens": 12.9, "_cost_usd": json.Number("0.42")}, 12, 0.42},
		{"a value of another type is no reading", map[string]any{"_tokens": "5000", "_cost_usd": "1"}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tokens, costUSD, err := extractUsage(tc.output)
			if err != nil || tokens != tc.wantTokens || costUSD != tc.wantCost {
				t.Fatalf("extractUsage = (%d, %v, %v), want (%d, %v, nil)", tokens, costUSD, err, tc.wantTokens, tc.wantCost)
			}
		})
	}
}

// A correction's usage is summed onto the original's: an original total no
// booking can hold is refused, never summed into one that looks bookable.
func TestPreserveCorrectionMetadataRefusesAnUnbookableOriginal(t *testing.T) {
	_, err := preserveCorrectionMetadata(map[string]any{"_tokens": -5000}, map[string]any{"summary": "ok"}, OutputCorrectionUsage{Tokens: 6000})
	if !errors.Is(err, errSpendRefused) {
		t.Fatalf("a -5000 original plus a 6000 correction = %v, want a spend refusal", err)
	}
	got, err := preserveCorrectionMetadata(map[string]any{"_tokens": 9}, map[string]any{"summary": "ok"}, OutputCorrectionUsage{Tokens: 5})
	if err != nil || got["_tokens"] != 14 {
		t.Fatalf("a 9 original plus a 5 correction = (%v, %v), want 14", got["_tokens"], err)
	}
}

// refusedSpendWorkflow is entry → a → done under a 1000-token cap.
func refusedSpendWorkflow(a ir.Node) *ir.Workflow {
	return &ir.Workflow{
		Name:  "refused_spend",
		Entry: "a",
		Nodes: map[string]ir.Node{
			"a":    a,
			"done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
			"fail": &ir.FailNode{BaseNode: ir.BaseNode{ID: "fail"}},
		},
		Edges:   []*ir.Edge{{From: "a", To: "done"}},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops:   map[string]*ir.Loop{},
		Budget:  &ir.Budget{MaxTokens: 1000},
	}
}

// endedRun is what the store holds of a run once Engine.Run has returned.
type endedRun struct {
	status     store.RunStatus
	code       store.FailureCode
	events     []string
	runFailed  map[string]any
	checkpoint *store.Checkpoint
	run        *store.Run
}

func loadEndedRun(t *testing.T, s store.RunStore, runID string) endedRun {
	t.Helper()
	ctx, r, err := store.ObserveRun(context.Background(), s, runID)
	if err != nil {
		t.Fatalf("load run: %v", err)
	}
	evs, err := s.LoadEvents(ctx, runID)
	if err != nil {
		t.Fatalf("load events: %v", err)
	}
	out := endedRun{status: r.Status, code: r.FailureCode, checkpoint: r.Checkpoint, run: r}
	for _, ev := range evs {
		out.events = append(out.events, string(ev.Type))
		if ev.Type == store.EventRunFailed {
			out.runFailed = ev.Data
		}
	}
	return out
}

// requireEndedOnRefusedSpend pins how a refused booking ends a run: the error
// Engine.Run returns names the refusal, and the store holds what any failing
// node leaves — failed_resumable, EXECUTION_FAILED, a resumable run_failed —
// with no node_finished for the node and no spend booked.
func requireEndedOnRefusedSpend(t *testing.T, runErr error, got endedRun) {
	t.Helper()
	if !errors.Is(runErr, errSpendRefused) {
		t.Fatalf("Engine.Run returned %v, want the spend refusal", runErr)
	}
	if got.status != store.RunStatusFailedResumable || got.code != store.FailureExecutionFailed {
		t.Fatalf("persisted status %s (%s), want failed_resumable (EXECUTION_FAILED); events %v", got.status, got.code, got.events)
	}
	if got.runFailed == nil || got.runFailed["resumable"] != true {
		t.Fatalf("run_failed = %v, want a resumable run_failed; events %v", got.runFailed, got.events)
	}
	if slices.Contains(got.events, string(store.EventNodeFinished)) {
		t.Fatalf("a refused node published node_finished: %v", got.events)
	}
	if got.checkpoint == nil || got.checkpoint.BudgetTokensUsed != 0 || got.checkpoint.BudgetCostUSD != 0 {
		t.Fatalf("checkpoint budget = %+v, want nothing booked", got.checkpoint)
	}
}

// The stub executor reaches the budget through SharedBudget.RecordUsage, no
// accounting carrier in between: the refusal is the extraction's, and the
// run ends on it as the real executor's does.
func TestStubExecutorRunEndsOnARefusedSpend(t *testing.T) {
	for _, tc := range []struct {
		name   string
		output map[string]any
	}{
		{"negative tokens", map[string]any{"_tokens": -5000, "_cost_usd": 0.5}},
		{"tokens past the int range", map[string]any{"_tokens": json.Number("1e300")}},
		{"a negative cost", map[string]any{"_tokens": 10, "_cost_usd": -0.5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec := newStubExecutor()
			exec.on("a", func(map[string]any) (map[string]any, error) { return tc.output, nil })
			s := tmpStore(t)
			err := New(refusedSpendWorkflow(&ir.AgentNode{BaseNode: ir.BaseNode{ID: "a"}}), s, exec).Run(context.Background(), "run", nil)
			requireEndedOnRefusedSpend(t, err, loadEndedRun(t, s, "run"))
		})
	}
}

// With the real ClawExecutor a tool node's stdout is the node output, and its
// booking goes through the accounting carrier. A shell node printing a
// negative or past-range `_tokens` ends the run exactly as the same node
// failing its command does: same persisted status and code, same events, a
// resumable run_failed — never a run left `running` with no ending.
func TestRealExecutorRunEndsOnARefusedSpendAsAFailingNodeDoes(t *testing.T) {
	failing, _ := runRealToolNode(t, tmpStore(t), "exit 3")
	if failing.status != store.RunStatusFailedResumable {
		t.Fatalf("fixture: a failing tool node left the run %s, want failed_resumable", failing.status)
	}
	for _, stdout := range []string{`{"_tokens": -5000}`, `{"_tokens": 1e300}`} {
		t.Run(stdout, func(t *testing.T) {
			got, err := runRealToolNode(t, tmpStore(t), "printf '%s' '"+stdout+"'")
			requireEndedOnRefusedSpend(t, err, got)
			if got.status != failing.status || got.code != failing.code || !slices.Equal(got.events, failing.events) {
				t.Fatalf("refused run ended %s (%s) with %v; a failing node ends %s (%s) with %v", got.status, got.code, got.events, failing.status, failing.code, failing.events)
			}
		})
	}
}

// runRealToolNode runs refusedSpendWorkflow on s under the real ClawExecutor,
// its node a a shell tool node running command.
func runRealToolNode(t *testing.T, s store.RunStore, command string) (endedRun, error) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	work := t.TempDir()
	wf := refusedSpendWorkflow(&ir.ToolNode{BaseNode: ir.BaseNode{ID: "a"}, Command: command})
	ex := model.NewClawExecutor(model.NewRegistry(), wf, model.WithWorkDir(work))
	t.Cleanup(func() {
		if err := ex.Close(); err != nil {
			t.Errorf("close executor: %v", err)
		}
	})
	err := New(wf, s, ex, WithWorkDir(work)).Run(context.Background(), "run", nil)
	return loadEndedRun(t, s, "run"), err
}

// An llm_or_human node books its llm half's output on both of its exits — the
// pause it asks for and the answer it gives — and each ends the run on a
// refused spend instead of returning it unsettled.
func TestLLMOrHumanNodeEndsTheRunOnARefusedSpend(t *testing.T) {
	for _, needsHuman := range []bool{false, true} {
		t.Run(map[bool]string{false: "answered", true: "pausing"}[needsHuman], func(t *testing.T) {
			wf := humanModeWorkflow(ir.InteractionLLMOrHuman)
			wf.Budget = &ir.Budget{MaxTokens: 1000}
			exec := newStubExecutor()
			exec.on("analyze", func(map[string]any) (map[string]any, error) {
				return map[string]any{"summary": "change"}, nil
			})
			exec.on("review", func(map[string]any) (map[string]any, error) {
				return map[string]any{"approved": true, "reason": "fine", "needs_human_input": needsHuman, "_tokens": -5000}, nil
			})
			s := tmpStore(t)
			err := New(wf, s, exec).Run(context.Background(), "run", nil)
			got := loadEndedRun(t, s, "run")
			if !errors.Is(err, errSpendRefused) || got.status != store.RunStatusFailedResumable || got.runFailed == nil {
				t.Fatalf("Engine.Run = %v, status %s, events %v; want the refusal ending the run failed_resumable", err, got.status, got.events)
			}
		})
	}
}

// A node that asked a question books its re-invocation's output when the
// answer resumes it. A refused spend there ends the resumed run too.
func TestReInvocationEndsTheRunOnARefusedSpend(t *testing.T) {
	wf := interactionWorkflow(ir.InteractionHuman)
	wf.Budget = &ir.Budget{MaxTokens: 1000}
	calls := 0
	exec := newStubExecutor()
	exec.on("worker", func(map[string]any) (map[string]any, error) {
		calls++
		if calls == 1 {
			return nil, &model.ErrNeedsInteraction{
				NodeID:    "worker",
				Questions: map[string]any{delegate.AskUserQuestionKey: "ok?"},
				SessionID: "sess-ask",
				Backend:   "claude_code",
			}
		}
		return map[string]any{"_tokens": -5000}, nil
	})
	s := tmpStore(t)
	eng := New(wf, s, exec)
	if err := eng.Run(context.Background(), "run", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("want the run parked on the question, got %v", err)
	}
	err := eng.Resume(context.Background(), "run", map[string]any{delegate.AskUserQuestionKey: "yes"})
	got := loadEndedRun(t, s, "run")
	if calls != 2 || !errors.Is(err, errSpendRefused) || got.status != store.RunStatusFailedResumable || got.runFailed == nil {
		t.Fatalf("Resume = %v after %d calls, status %s, events %v; want the refusal ending the run failed_resumable", err, calls, got.status, got.events)
	}
}

// A fan-out branch books its node's spend under its own ledger key; a refused
// spend fails the branch, and a wait_all join fails the run with it.
func TestFanOutBranchFailsOnARefusedSpend(t *testing.T) {
	wf := budgetFanOutWorkflow(&ir.Budget{MaxTokens: 1000})
	wf.Nodes["done"] = &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}, AwaitMode: ir.AwaitWaitAll}
	exec := newStubExecutor()
	exec.on("a", func(map[string]any) (map[string]any, error) { return map[string]any{"_tokens": -5000}, nil })
	exec.on("b", func(map[string]any) (map[string]any, error) { return map[string]any{"_tokens": 10}, nil })
	s := tmpStore(t)
	err := New(wf, s, exec).Run(context.Background(), "run", nil)
	got := loadEndedRun(t, s, "run")
	// The join quotes the branch's error; it does not carry its chain.
	if err == nil || !strings.Contains(err.Error(), `node "a": spend refused: _tokens -5000 is negative`) || got.status != store.RunStatusFailedResumable {
		t.Fatalf("Engine.Run = %v, status %s; want the branch's refusal failing the run", err, got.status)
	}
	if got.checkpoint == nil || got.checkpoint.BudgetTokensUsed < 0 {
		t.Fatalf("checkpoint budget = %+v, want no negative booking", got.checkpoint)
	}
}
