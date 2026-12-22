package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/clock"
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
// Engine.Run returns names the refusal, and the store holds what a failing
// node leaves — failed_resumable, one resumable run_failed — under
// SPEND_REFUSED, with no node_finished for the node, no pause written before
// the failure and no spend booked.
func requireEndedOnRefusedSpend(t *testing.T, runErr error, got endedRun) {
	t.Helper()
	if !errors.Is(runErr, errSpendRefused) {
		t.Fatalf("Engine.Run returned %v, want the spend refusal", runErr)
	}
	if got.status != store.RunStatusFailedResumable || got.code != store.FailureSpendRefused {
		t.Fatalf("persisted status %s (%s), want failed_resumable (SPEND_REFUSED); events %v", got.status, got.code, got.events)
	}
	if got.runFailed == nil || got.runFailed["resumable"] != true || countEvents(got, store.EventRunFailed) != 1 {
		t.Fatalf("run_failed = %v, want one resumable run_failed; events %v", got.runFailed, got.events)
	}
	if slices.Contains(got.events, string(store.EventRunPaused)) {
		t.Fatalf("the run was paused past the refusal before it failed: %v", got.events)
	}
	if slices.Contains(got.events, string(store.EventNodeFinished)) {
		t.Fatalf("a refused node published node_finished: %v", got.events)
	}
	if got.checkpoint == nil || got.checkpoint.BudgetTokensUsed != 0 || got.checkpoint.BudgetCostUSD != 0 {
		t.Fatalf("checkpoint budget = %+v, want nothing booked", got.checkpoint)
	}
}

// countEvents counts the events of type typ the run holds.
func countEvents(got endedRun, typ store.EventType) int {
	n := 0
	for _, ev := range got.events {
		if ev == string(typ) {
			n++
		}
	}
	return n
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
// negative or past-range `_tokens` ends the run as the same node failing its
// command does — same persisted status, same events, a resumable run_failed —
// under its own code: SPEND_REFUSED, never a run left `running`.
func TestRealExecutorRunEndsOnARefusedSpendAsAFailingNodeDoes(t *testing.T) {
	failing, _ := runRealToolNode(t, tmpStore(t), "exit 3")
	if failing.status != store.RunStatusFailedResumable {
		t.Fatalf("fixture: a failing tool node left the run %s, want failed_resumable", failing.status)
	}
	for _, stdout := range []string{`{"_tokens": -5000}`, `{"_tokens": 1e300}`} {
		t.Run(stdout, func(t *testing.T) {
			got, err := runRealToolNode(t, tmpStore(t), "printf '%s' '"+stdout+"'")
			requireEndedOnRefusedSpend(t, err, got)
			if got.status != failing.status || !slices.Equal(got.events, failing.events) {
				t.Fatalf("refused run ended %s with %v; a failing node ends %s with %v", got.status, got.events, failing.status, failing.events)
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

// An llm_or_human node books its llm half's output on each of its exits — the
// pause it asks for, the answer it gives, the human pause it falls back to
// when the llm half fails — and each ends the run on a refused spend instead
// of returning it unsettled or parking the run past it.
func TestLLMOrHumanNodeEndsTheRunOnARefusedSpend(t *testing.T) {
	for _, tc := range []struct {
		name       string
		needsHuman bool
		failure    error
	}{
		{"answered", false, nil},
		{"pausing", true, nil},
		{"falling back to a human", false, errors.New("stream closed mid-answer")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := humanModeWorkflow(ir.InteractionLLMOrHuman)
			wf.Budget = &ir.Budget{MaxTokens: 1000}
			exec := newStubExecutor()
			exec.on("analyze", func(map[string]any) (map[string]any, error) {
				return map[string]any{"summary": "change"}, nil
			})
			exec.on("review", func(map[string]any) (map[string]any, error) {
				return map[string]any{"approved": true, "reason": "fine", "needs_human_input": tc.needsHuman, "_tokens": -5000}, tc.failure
			})
			s := tmpStore(t)
			err := New(wf, s, exec).Run(context.Background(), "run", nil)
			got := loadEndedRun(t, s, "run")
			if !errors.Is(err, errSpendRefused) || got.status != store.RunStatusFailedResumable || got.code != store.FailureSpendRefused || got.runFailed == nil {
				t.Fatalf("Engine.Run = %v, status %s (%s), events %v; want the refusal ending the run failed_resumable (SPEND_REFUSED)", err, got.status, got.code, got.events)
			}
			if slices.Contains(got.events, string(store.EventRunPaused)) || countEvents(got, store.EventRunFailed) != 1 {
				t.Fatalf("want one run_failed and no pause before it, got %v", got.events)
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
	if calls != 2 || !errors.Is(err, errSpendRefused) || got.status != store.RunStatusFailedResumable || got.code != store.FailureSpendRefused || got.runFailed == nil {
		t.Fatalf("Resume = %v after %d calls, status %s (%s), events %v; want the refusal ending the run failed_resumable (SPEND_REFUSED)", err, calls, got.status, got.code, got.events)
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

// The refusal ends the branch at the refused node, whatever follows it: no
// node_finished for the node, no successor run — an agent that would book on
// top, a human pause that would park the branch and let a resume finish the
// run with the refusal gone.
func TestFanOutBranchStopsAtARefusedSpend(t *testing.T) {
	for _, tc := range []struct {
		name      string
		successor ir.Node
	}{
		{"before an agent", &ir.AgentNode{BaseNode: ir.BaseNode{ID: "next"}}},
		{"before a human pause", &ir.HumanNode{BaseNode: ir.BaseNode{ID: "next"}, InteractionFields: ir.InteractionFields{Interaction: ir.InteractionHuman}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := budgetFanOutWorkflow(&ir.Budget{MaxTokens: 1000})
			wf.Nodes["done"] = &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}, AwaitMode: ir.AwaitWaitAll}
			wf.Nodes["next"] = tc.successor
			for i, edge := range wf.Edges {
				if edge.From == "a" {
					wf.Edges[i] = &ir.Edge{From: "a", To: "next"}
				}
			}
			wf.Edges = append(wf.Edges, &ir.Edge{From: "next", To: "done"})
			nextCalls := 0
			exec := newStubExecutor()
			exec.on("a", func(map[string]any) (map[string]any, error) { return map[string]any{"_tokens": -5000}, nil })
			exec.on("next", func(map[string]any) (map[string]any, error) {
				nextCalls++
				return map[string]any{"_tokens": 700}, nil
			})
			exec.on("b", func(map[string]any) (map[string]any, error) { return map[string]any{"_tokens": 10}, nil })
			s := tmpStore(t)
			err := New(wf, s, exec).Run(context.Background(), "run", nil)
			got := loadEndedRun(t, s, "run")
			if err == nil || !strings.Contains(err.Error(), `node "a": spend refused: _tokens -5000 is negative`) || got.status != store.RunStatusFailedResumable {
				t.Fatalf("Engine.Run = %v, status %s; want the branch's refusal failing the run", err, got.status)
			}
			evs, err := s.LoadEvents(context.Background(), "run")
			if err != nil {
				t.Fatalf("load events: %v", err)
			}
			for _, ev := range evs {
				if ev.NodeID == "next" || ev.NodeID == "a" && ev.Type == store.EventNodeFinished {
					t.Fatalf("the branch went on past its refused node: %s for %q", ev.Type, ev.NodeID)
				}
			}
			if nextCalls != 0 {
				t.Fatalf("the refused node's successor ran %d time(s)", nextCalls)
			}
		})
	}
}

// bestEffortJoinWorkflow is budgetFanOutWorkflow with an agent join, awaiting
// best_effort, between the branches and done.
func bestEffortJoinWorkflow(budget *ir.Budget) *ir.Workflow {
	wf := budgetFanOutWorkflow(budget)
	wf.Nodes["join"] = &ir.AgentNode{BaseNode: ir.BaseNode{ID: "join"}, AwaitMode: ir.AwaitBestEffort}
	wf.Nodes["done"] = &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}}
	wf.Edges = []*ir.Edge{
		{From: "entry", To: "router"},
		{From: "router", To: "a"},
		{From: "router", To: "b"},
		{From: "a", To: "join"},
		{From: "b", To: "join"},
		{From: "join", To: "done"},
	}
	return wf
}

// requireBestEffortJoinEndedOnRefusal pins how a best_effort join ends the run
// on a branch's refused spend: Engine.Run returns the refusal, the store holds
// a resumable failure anchored on the fan-out router — a resume runs the
// branches again, the refused node included — and the join neither executed
// nor finished the run.
func requireBestEffortJoinEndedOnRefusal(t *testing.T, runErr error, got endedRun, joinCalls int, router string) {
	t.Helper()
	if got.checkpoint == nil || got.checkpoint.NodeID != router {
		t.Fatalf("failure checkpoint = %+v, want it anchored on the router %q", got.checkpoint, router)
	}
	if !errors.Is(runErr, errSpendRefused) || got.status != store.RunStatusFailedResumable || got.code != store.FailureSpendRefused {
		t.Fatalf("Engine.Run = %v, status %s (%s), events %v; want the branch's refusal ending the run failed_resumable (SPEND_REFUSED)", runErr, got.status, got.code, got.events)
	}
	if got.runFailed == nil || got.runFailed["resumable"] != true {
		t.Fatalf("run_failed = %v, want a resumable run_failed; events %v", got.runFailed, got.events)
	}
	if joinCalls != 0 || slices.Contains(got.events, string(store.EventRunFinished)) {
		t.Fatalf("the run went on past the refusal: join executed %d time(s), events %v", joinCalls, got.events)
	}
	if got.checkpoint == nil || got.checkpoint.BudgetTokensUsed < 0 {
		t.Fatalf("checkpoint budget = %+v, want no negative or wrapped counter", got.checkpoint)
	}
}

// A best_effort join goes on past a failed branch, never past a spend a
// branch's node declared and the run refused to book: booked nowhere, no
// budget check would see it. The join ends the run on it, whether the refusal
// ended the branch or the node failed on its own cause, and whatever the join
// node is.
func TestBestEffortJoinEndsTheRunOnABranchsRefusedSpend(t *testing.T) {
	const half = "5000000000000000000"
	for _, tc := range []struct {
		name     string
		doneJoin bool
		budget   *ir.Budget
		entry    any
		tokens   any
		failure  error
	}{
		{"the refusal ends the branch", false, &ir.Budget{MaxTokens: 1000}, 10, -5000, nil},
		{"a count past the int range", false, &ir.Budget{MaxTokens: 1000}, 10, json.Number("1e300"), nil},
		{"a done join", true, &ir.Budget{MaxTokens: 1000}, 10, -5000, nil},
		{"a failed node's unbookable figure", false, &ir.Budget{MaxTokens: 1000}, 10, -5000, errors.New("stream closed mid-answer")},
		{"a failed node's sum no counter holds", false, &ir.Budget{MaxTokens: 9_000_000_000_000_000_000}, json.Number(half), json.Number(half), errors.New("stream closed mid-answer")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := bestEffortJoinWorkflow(tc.budget)
			if tc.doneJoin {
				wf = budgetFanOutWorkflow(tc.budget)
			}
			joinCalls := 0
			exec := newStubExecutor()
			exec.on("entry", func(map[string]any) (map[string]any, error) { return map[string]any{"_tokens": tc.entry}, nil })
			exec.on("a", func(map[string]any) (map[string]any, error) { return map[string]any{"_tokens": tc.tokens}, tc.failure })
			exec.on("b", func(map[string]any) (map[string]any, error) { return map[string]any{"_tokens": 10}, nil })
			exec.on("join", func(map[string]any) (map[string]any, error) {
				joinCalls++
				return map[string]any{"_tokens": 10}, nil
			})
			s := tmpStore(t)
			err := New(wf, s, exec).Run(context.Background(), "run", nil)
			requireBestEffortJoinEndedOnRefusal(t, err, loadEndedRun(t, s, "run"), joinCalls, "router")
		})
	}
}

// A fan_out_each collector awaiting best_effort converges through the same
// join: one item's refused spend ends the run there too.
func TestBestEffortFanOutEachJoinEndsTheRunOnAnItemsRefusedSpend(t *testing.T) {
	wf := fanOutEachWorkflow(false, ir.AwaitBestEffort, 0)
	wf.Budget = &ir.Budget{MaxTokens: 1000}
	collectCalls := 0
	exec := newStubExecutor()
	exec.on("entry", func(map[string]any) (map[string]any, error) {
		return map[string]any{"items": []any{item("A"), item("B")}, "_tokens": 10}, nil
	})
	exec.on("handle", func(input map[string]any) (map[string]any, error) {
		if input["id"] == "A" {
			return map[string]any{"_tokens": -5000}, nil
		}
		return map[string]any{"_tokens": 10}, nil
	})
	exec.on("collect", func(map[string]any) (map[string]any, error) {
		collectCalls++
		return map[string]any{"_tokens": 10}, nil
	})
	s := tmpStore(t)
	err := New(wf, s, exec).Run(context.Background(), "run", nil)
	requireBestEffortJoinEndedOnRefusal(t, err, loadEndedRun(t, s, "run"), collectCalls, "dispatch")
}

// An LLM router fanning out to the routes it selected settles its branches as
// a fan_out_all router does: a branch's refused spend ends the run on the
// router, before the best_effort join merges what the branches left and
// before a failure checkpoint on the join could resume past the refused node.
func TestBestEffortJoinAfterAnLLMMultiRouterEndsTheRunOnABranchsRefusedSpend(t *testing.T) {
	wf := bestEffortJoinWorkflow(&ir.Budget{MaxTokens: 1000})
	r := wf.Nodes["router"].(*ir.RouterNode)
	r.RouterMode, r.RouterMulti, r.Model = ir.RouterLLM, true, "test-model"
	joinCalls := 0
	exec := newStubExecutor()
	exec.on("entry", func(map[string]any) (map[string]any, error) { return map[string]any{"_tokens": 10}, nil })
	exec.on("router", func(map[string]any) (map[string]any, error) {
		return map[string]any{"selected_routes": []any{"a", "b"}, "reasoning": "both"}, nil
	})
	exec.on("a", func(map[string]any) (map[string]any, error) { return map[string]any{"_tokens": -5000}, nil })
	exec.on("b", func(map[string]any) (map[string]any, error) { return map[string]any{"_tokens": 10}, nil })
	exec.on("join", func(map[string]any) (map[string]any, error) {
		joinCalls++
		return map[string]any{"_tokens": 10}, nil
	})
	s := tmpStore(t)
	err := New(wf, s, exec).Run(context.Background(), "run", nil)
	requireBestEffortJoinEndedOnRefusal(t, err, loadEndedRun(t, s, "run"), joinCalls, "router")
}

// Under an output-correcting executor, a node declaring an output schema
// settles its spend in the correction ledger before the branch sees its
// output; the refusal is latched there, and the best_effort join ends the
// run on it too.
func TestBestEffortJoinEndsTheRunOnACorrectionLedgerRefusal(t *testing.T) {
	wf := bestEffortJoinWorkflow(&ir.Budget{MaxTokens: 1000})
	wf.Nodes["a"] = &ir.AgentNode{BaseNode: ir.BaseNode{ID: "a"}, SchemaFields: ir.SchemaFields{OutputSchema: "MySchema"}}
	wf.Schemas = validationWorkflow().Schemas
	joinCalls := 0
	exec := &correctingExecutor{stubExecutor: newStubExecutor()}
	exec.on("entry", func(map[string]any) (map[string]any, error) { return map[string]any{"_tokens": 10}, nil })
	exec.on("a", func(map[string]any) (map[string]any, error) {
		return map[string]any{"summary": "fine", "score": 1, "_tokens": -5000}, nil
	})
	exec.on("b", func(map[string]any) (map[string]any, error) { return map[string]any{"_tokens": 10}, nil })
	exec.on("join", func(map[string]any) (map[string]any, error) {
		joinCalls++
		return map[string]any{"_tokens": 10}, nil
	})
	s := tmpStore(t)
	err := New(wf, s, exec, WithOutputValidation(true)).Run(context.Background(), "run", nil)
	if err == nil || !strings.Contains(err.Error(), `node "a": spend refused: _tokens -5000 is negative`) {
		t.Fatalf("Engine.Run = %v; want the correction ledger's refusal", err)
	}
	requireBestEffortJoinEndedOnRefusal(t, err, loadEndedRun(t, s, "run"), joinCalls, "router")
}

// Under the real ClawExecutor a tool node's stdout is the node output: the
// branch refuses its spend, and the best_effort join ends the run on it as it
// does under the stub.
func TestBestEffortJoinEndsTheRunOnARealBranchsRefusedSpend(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	work := t.TempDir()
	wf := budgetFanOutWorkflow(&ir.Budget{MaxTokens: 1000})
	wf.Nodes["entry"] = &ir.ToolNode{BaseNode: ir.BaseNode{ID: "entry"}, Command: "printf '%s' '{}'"}
	wf.Nodes["a"] = &ir.ToolNode{BaseNode: ir.BaseNode{ID: "a"}, Command: `printf '%s' '{"_tokens": -5000}'`}
	// One mutating branch at most (validateWorkspaceSafety): b computes.
	wf.Nodes["b"] = &ir.ComputeNode{BaseNode: ir.BaseNode{ID: "b"}}
	ex := model.NewClawExecutor(model.NewRegistry(), wf, model.WithWorkDir(work))
	t.Cleanup(func() {
		if err := ex.Close(); err != nil {
			t.Errorf("close executor: %v", err)
		}
	})
	s := tmpStore(t)
	err := New(wf, s, ex, WithWorkDir(work)).Run(context.Background(), "run", nil)
	requireBestEffortJoinEndedOnRefusal(t, err, loadEndedRun(t, s, "run"), 0, "router")
}

// A failed attempt the engine retries in place, or parks for recovery, books
// its spend before the run goes on. A figure no booking can hold ends the run
// there, as it does when the node succeeds — never a retry or a pause past a
// cap a smaller, bookable figure trips.
func TestFailedAttemptTheRunGoesOnFromEndsItOnARefusedSpend(t *testing.T) {
	for _, tc := range []struct {
		name   string
		action RecoveryActionKind
		tokens any
	}{
		{"retried, negative tokens", RecoveryRetrySameNode, -5000},
		{"retried, tokens past the int range", RecoveryRetrySameNode, json.Number("1e300")},
		{"parked for recovery", RecoveryPauseForHuman, -5000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			exec := newStubExecutor()
			exec.on("a", func(map[string]any) (map[string]any, error) {
				attempts++
				if attempts == 1 {
					return map[string]any{"_tokens": tc.tokens}, errors.New("rate limited")
				}
				return map[string]any{"_tokens": 10}, nil
			})
			dispatch := RecoveryDispatch(func(context.Context, error, func(ErrorCode) int) (RecoveryAction, ErrorCode) {
				return RecoveryAction{Kind: tc.action}, ErrCodeRateLimited
			})
			s := tmpStore(t)
			err := New(refusedSpendWorkflow(&ir.AgentNode{BaseNode: ir.BaseNode{ID: "a"}}), s, exec, WithRecoveryDispatch(dispatch)).Run(context.Background(), "run", nil)
			requireEndedOnRefusedSpend(t, err, loadEndedRun(t, s, "run"))
			if attempts != 1 {
				t.Fatalf("the node ran %d time(s); an attempt whose spend is refused is not run again", attempts)
			}
		})
	}
}

// The interaction model's own generation is booked outside the node's
// receipt. A usage no booking can hold ends the run where the generation
// itself succeeded — before the delegate is re-invoked with its answers, or
// the run parks on its escalation.
func TestInteractionLLMRefusedSpendEndsTheRun(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mode     ir.InteractionMode
		escalate bool
	}{
		{"llm", ir.InteractionLLM, false},
		{"llm_or_human answers", ir.InteractionLLMOrHuman, false},
		{"llm_or_human escalates", ir.InteractionLLMOrHuman, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := interactionWorkflow(tc.mode)
			wf.Budget = &ir.Budget{MaxTokens: 1000}
			node := wf.Nodes["worker"].(*ir.AgentNode)
			node.Backend = "metered_stub"
			node.InteractionModel = "anthropic/claude-opus-5"
			reg := model.NewRegistry()
			reg.Register("anthropic", func(string) (api.APIClient, error) {
				return &meteredAnswerClient{escalate: tc.escalate, inputTokens: -5000}, nil
			})
			backend := &trustedMeteringBackend{asks: true, result: delegate.Result{Output: map[string]any{"answer": "done"}}}
			delegates := delegate.NewRegistry()
			delegates.Register("metered_stub", backend)
			exec := model.NewClawExecutor(reg, wf, model.WithBackendRegistry(delegates), model.WithRetryPolicy(model.RetryPolicy{MaxAttempts: 1}))
			s := tmpStore(t)
			err := New(wf, s, exec, WithWorkDir(t.TempDir())).Run(context.Background(), "run", map[string]any{"task": "pick one"})
			got := loadEndedRun(t, s, "run")
			if !errors.Is(err, errSpendRefused) || got.status != store.RunStatusFailedResumable || got.code != store.FailureSpendRefused || got.runFailed == nil {
				t.Fatalf("Engine.Run = %v, status %s (%s), events %v; want the refusal ending the run failed_resumable (SPEND_REFUSED)", err, got.status, got.code, got.events)
			}
			if len(backend.tasks) != 1 {
				t.Fatalf("delegate calls = %d; the refused generation's answers reached the delegate", len(backend.tasks))
			}
			if slices.Contains(got.events, string(store.EventRunPaused)) {
				t.Fatalf("the run was paused on the escalation past the refusal: %v", got.events)
			}
		})
	}
}

// Two counts the extraction accepts, 5e18 each, sum past the int range. The
// run budget refuses the sum as the accounting carrier does, before the daily
// ledger moves, so the second node ends the run with the first one's spend
// booked alone — never a wrapped, negative counter that reads as room under
// every cap.
func TestRunBudgetRefusesASumNoCounterHolds(t *testing.T) {
	const half = 5_000_000_000_000_000_000
	for _, tc := range []struct {
		name         string
		budget       *ir.Budget
		output       map[string]any
		wantUnpriced int
		wantCostUSD  float64
	}{
		{"unpriced counts", &ir.Budget{MaxTokens: 9_000_000_000_000_000_000}, map[string]any{"_tokens": json.Number("5000000000000000000")}, half, 0},
		{"priced counts", &ir.Budget{MaxCostUSD: 100}, map[string]any{"_tokens": json.Number("5000000000000000000"), "_cost_usd": 0.5}, 0, 0.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := refusedSpendWorkflow(&ir.AgentNode{BaseNode: ir.BaseNode{ID: "a"}})
			wf.Budget = tc.budget
			wf.Nodes["b"] = &ir.AgentNode{BaseNode: ir.BaseNode{ID: "b"}}
			wf.Edges = []*ir.Edge{{From: "a", To: "b"}, {From: "b", To: "done"}}
			exec := newStubExecutor()
			for _, id := range []string{"a", "b"} {
				exec.on(id, func(map[string]any) (map[string]any, error) { return maps.Clone(tc.output), nil })
			}
			ledger := newMemSpendStore()
			s := tmpStore(t)
			err := New(wf, s, exec, WithDailyCap(NewDailyCapGuard(ledger, clock.Default, DailyCapConfig{MaxCostPerDayUSD: 1_000}))).Run(context.Background(), "run", nil)
			got := loadEndedRun(t, s, "run")
			if !errors.Is(err, errSpendRefused) || !strings.Contains(err.Error(), `node "b"`) || got.status != store.RunStatusFailedResumable {
				t.Fatalf("Engine.Run = %v, status %s; want node b's refused sum ending the run", err, got.status)
			}
			cp := got.checkpoint
			if cp == nil || cp.BudgetTokensUsed != half || cp.BudgetUnpricedTokens != tc.wantUnpriced || cp.BudgetCostUSD != tc.wantCostUSD {
				t.Fatalf("checkpoint budget = %+v, want node a's spend alone", cp)
			}
			if booked := ledger.get(clock.DayKey(clock.Default.Now())).RunsContributed["run"]; booked != tc.wantCostUSD {
				t.Fatalf("daily ledger holds %v for the run, want node a's %v alone", booked, tc.wantCostUSD)
			}
		})
	}
}

// A fan-out branch books on the same run budget: a count that takes the sum
// past the int range is refused, and the run ends on the refusal — whether it
// ended the branch or the branch node failed on its own cause first.
func TestFanOutBranchRefusesASumNoCounterHolds(t *testing.T) {
	const half = "5000000000000000000"
	for _, tc := range []struct {
		name    string
		failure error
		want    string
	}{
		{"a succeeding node", nil, `node "a": spend refused: output correction: accounting overflow`},
		{"a failing node", errors.New("backend exploded"), `node "a": spend refused: output correction: accounting overflow`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := budgetFanOutWorkflow(&ir.Budget{MaxTokens: 9_000_000_000_000_000_000})
			wf.Nodes["done"] = &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}, AwaitMode: ir.AwaitWaitAll}
			exec := newStubExecutor()
			exec.on("entry", func(map[string]any) (map[string]any, error) { return map[string]any{"_tokens": json.Number(half)}, nil })
			exec.on("a", func(map[string]any) (map[string]any, error) {
				return map[string]any{"_tokens": json.Number(half)}, tc.failure
			})
			exec.on("b", func(map[string]any) (map[string]any, error) { return map[string]any{"_tokens": 10}, nil })
			s := tmpStore(t)
			err := New(wf, s, exec).Run(context.Background(), "run", nil)
			got := loadEndedRun(t, s, "run")
			if err == nil || !strings.Contains(err.Error(), tc.want) || got.status != store.RunStatusFailedResumable || got.code != store.FailureSpendRefused {
				t.Fatalf("Engine.Run = %v, status %s (%s); want the run ending SPEND_REFUSED on %q", err, got.status, got.code, tc.want)
			}
			if got.checkpoint == nil || got.checkpoint.BudgetTokensUsed < 0 {
				t.Fatalf("checkpoint budget = %+v, want no wrapped counter", got.checkpoint)
			}
		})
	}
}

// An LLM router books its spend before its output is committed, as the
// standard node path does: a refused booking leaves no output of the refused
// attempt in the checkpoint the failure writes.
func TestLLMRouterRefusedSpendLeavesNoOutputInTheCheckpoint(t *testing.T) {
	wf := &ir.Workflow{
		Name:  "refused_router",
		Entry: "route",
		Nodes: map[string]ir.Node{
			"route": &ir.RouterNode{BaseNode: ir.BaseNode{ID: "route"}, RouterMode: ir.RouterLLM},
			"a":     &ir.DoneNode{BaseNode: ir.BaseNode{ID: "a"}},
			"b":     &ir.DoneNode{BaseNode: ir.BaseNode{ID: "b"}},
		},
		Edges:   []*ir.Edge{{From: "route", To: "a"}, {From: "route", To: "b"}},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Vars:    map[string]*ir.Var{},
		Loops:   map[string]*ir.Loop{},
		Budget:  &ir.Budget{MaxTokens: 1000},
	}
	exec := newStubExecutor()
	exec.on("route", func(map[string]any) (map[string]any, error) {
		return map[string]any{"selected_route": "a", "reasoning": "x", "_tokens": -5000}, nil
	})
	s := tmpStore(t)
	err := New(wf, s, exec).Run(context.Background(), "run", nil)
	got := loadEndedRun(t, s, "run")
	if !errors.Is(err, errSpendRefused) || got.status != store.RunStatusFailedResumable {
		t.Fatalf("Engine.Run = %v, status %s; want the router's refusal ending the run", err, got.status)
	}
	if got.checkpoint == nil {
		t.Fatal("no failure checkpoint")
	}
	if out, ok := got.checkpoint.Outputs["route"]; ok {
		t.Fatalf("the checkpoint keeps the refused router output %v", out)
	}
}

// legacyReadingStore parks every pause with one node's `_cost_usd` replaced:
// the reading a checkpoint written before the refusal can hold.
type legacyReadingStore struct {
	*store.FilesystemRunStore
	nodeID  string
	costUSD any
}

func (s *legacyReadingStore) PauseRun(ctx context.Context, id string, cp *store.Checkpoint) error {
	parked := *cp
	parked.Outputs = maps.Clone(cp.Outputs)
	out := maps.Clone(parked.Outputs[s.nodeID])
	out["_cost_usd"] = s.costUSD
	parked.Outputs[s.nodeID] = out
	return s.FilesystemRunStore.PauseRun(ctx, id, &parked)
}

// A forked session's cost is booked as a delta over its parent session's
// booked reading, read from the committed outputs a resume restores. A parent
// reading no booking can hold is refused, naming the node that booked it,
// rather than taken as a baseline.
func TestForkedSessionRefusesAnUnbookableParentReading(t *testing.T) {
	session := func(id, forkedFrom string, costUSD float64) map[string]any {
		out := map[string]any{"_cost_is_session_total": true, "_backend": "claw", "_session_id": id, "_cost_usd": costUSD}
		if forkedFrom != "" {
			out["_session_forked_from"] = forkedFrom
		}
		return out
	}
	wf := humanModeWorkflow(ir.InteractionHuman)
	wf.Budget = &ir.Budget{MaxCostUSD: 100}
	exec := newStubExecutor()
	exec.on("analyze", func(map[string]any) (map[string]any, error) { return session("S1", "", 0.5), nil })
	exec.on("integrate", func(map[string]any) (map[string]any, error) { return session("S2", "S1", 1.0), nil })
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	s := &legacyReadingStore{FilesystemRunStore: fs, nodeID: "analyze", costUSD: -0.5}
	if err := New(wf, s, exec).Run(context.Background(), "run", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("want the run parked at the human node, got %v", err)
	}
	err = New(wf, s, exec).Resume(context.Background(), "run", map[string]any{"approved": true, "reason": "ok"})
	got := loadEndedRun(t, s, "run")
	if !errors.Is(err, errSpendRefused) || !strings.Contains(err.Error(), `session "S1"'s reading booked by node "analyze"`) || got.status != store.RunStatusFailedResumable || got.code != store.FailureSpendRefused {
		t.Fatalf("Resume = %v, status %s (%s); want the parent reading's refusal ending the run SPEND_REFUSED", err, got.status, got.code)
	}
}
