package runtime

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestExecutorCorrectionStopsOnUnchangedAnswer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	wf := validationWorkflow()
	wf.Nodes["my_agent"].(*ir.AgentNode).Backend = delegate.BackendClaudeCode
	wf.Schemas["MySchema"].Fields[0].EnumValues = []string{"pass"}
	calls := 0
	reg := delegate.NewRegistry()
	reg.Register(delegate.BackendClaudeCode, adverseBackendFunc(func(context.Context, delegate.Task) (delegate.Result, error) {
		calls++
		return delegate.Result{Output: map[string]any{"summary": "wrong", "score": 1}, Tokens: calls, CostUSD: 0.01}, nil
	}))
	st := tmpStore(t)
	exec := model.NewClawExecutor(model.NewRegistry(), wf, model.WithBackendRegistry(reg))
	eng := New(wf, st, exec, WithOutputCorrectionBudget(2))
	executionErr := eng.Run(context.Background(), "unchanged", nil)
	var schemaErr *model.OutputSchemaError
	if !errors.As(executionErr, &schemaErr) || !schemaErr.Unchanged {
		t.Fatalf("unchanged terminal reason lost: %v", executionErr)
	}
	// The engine wraps the executor's schema error in the node failure.
	// The typed cause retains the violation for correction. The public
	// diagnostic names the field and the rule without quoting the answer.
	var failure, validation *RuntimeError
	if !errors.As(executionErr, &failure) || failure.Code != ErrCodeSchemaValidation ||
		!errors.As(failure.Cause, &validation) || validation.Code != ErrCodeSchemaValidation ||
		validation.NodeID != "my_agent" || validation.Message == "" || strings.Contains(validation.Message, "wrong") ||
		!errors.Is(validation.Cause, schemaErr) || strings.Contains(executionErr.Error(), "wrong") ||
		!strings.Contains(executionErr.Error(), `"summary"`) || !strings.Contains(executionErr.Error(), "enum") {
		t.Fatalf("expected a schema diagnostic without the rejected answer: %v", executionErr)
	}
	var detail *model.OutputValidationError
	if !errors.As(schemaErr, &detail) || len(detail.Violations) != 1 || !strings.Contains(detail.Violations[0].InternalDetail, "wrong") {
		t.Error("typed cause lost the internal correction detail")
	}
	run, err := st.LoadRun(context.Background(), "unchanged")
	if err != nil {
		t.Fatal(err)
	}
	ep := run.OutputCorrections["my_agent"]
	if calls != 2 || ep.Attempts != 1 || ep.Status != correctionStatusUnchanged {
		t.Fatalf("unchanged answer spent again: calls=%d ledger=%+v", calls, ep)
	}
}

// A router goes straight to the failure recorder, which persists Message.
// The diagnosis must survive there without copying the rejected route.
func TestRouterSchemaFailureReason(t *testing.T) {
	for _, tc := range []struct {
		budget int
		reason string
	}{
		{0, "budget exhausted"},
		{2, "unchanged"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			wf := validationWorkflow()
			wf.Nodes["my_agent"] = &ir.RouterNode{
				BaseNode: ir.BaseNode{ID: "my_agent"}, RouterMode: ir.RouterLLM,
				LLMFields: ir.LLMFields{Backend: delegate.BackendClaw, Model: "anthropic/claude-test"},
			}
			reg := delegate.NewRegistry()
			reg.Register(delegate.BackendClaw, adverseBackendFunc(func(context.Context, delegate.Task) (delegate.Result, error) {
				return delegate.Result{Output: map[string]any{"selected_route": "bad-choice", "reasoning": "other"}}, nil
			}))
			st := tmpStore(t)
			ctx := context.Background()
			exec := model.NewClawExecutor(model.NewRegistry(), wf, model.WithBackendRegistry(reg))
			err := New(wf, st, exec, WithOutputCorrectionBudget(tc.budget)).Run(ctx, "router", nil)
			var schema *model.OutputSchemaError
			if !errors.As(err, &schema) || ClassifyError(err) != ErrCodeSchemaValidation ||
				strings.Contains(err.Error(), "bad-choice") || !strings.Contains(err.Error(), `"selected_route"`) || !strings.Contains(err.Error(), "enum") {
				t.Fatalf("router schema failure: %v", err)
			}
			run, err := st.LoadRun(ctx, "router")
			if err != nil {
				t.Fatal(err)
			}
			events, err := st.LoadEvents(ctx, "router")
			if err != nil {
				t.Fatal(err)
			}
			var reason string
			for _, event := range events {
				if event.Type == store.EventRunFailed {
					reason, _ = event.Data["error"].(string)
				}
			}
			for _, msg := range []string{run.Error, reason} {
				if !strings.Contains(msg, tc.reason) || strings.Contains(msg, "bad-choice") {
					t.Errorf("want %q without rejected route in %q", tc.reason, msg)
				}
			}
		})
	}
}

func TestRouterSchemaMessageUsesLastRoute(t *testing.T) {
	first := &model.OutputSchemaError{Unchanged: true}
	for _, tc := range []struct {
		last   *model.OutputSchemaError
		reason string
	}{
		{&model.OutputSchemaError{}, "budget exhausted"},
		{&model.OutputSchemaError{Stopped: true}, "stopped"},
	} {
		chain := &model.ErrChainExhausted{Errs: []error{first, tc.last}}
		if got := routerSchemaMessage(chain); !strings.Contains(got, tc.reason) {
			t.Errorf("last route: got %q, want %q", got, tc.reason)
		}
	}
}

// The adapter validates inside the chain. Expose the real Claw executor's
// validation hook without opting into runtime-owned usage observations.
func TestExecutorCorrectionAfterUnchangedRoute(t *testing.T) {
	const primary, rescue = "anthropic/claude-primary", "anthropic/claude-rescue"
	for _, tc := range []struct {
		name    string
		inChain bool
		resume  bool
		budget  int
	}{
		{"in-chain", true, false, 3},
		{"after dispatch", false, false, 2},
		{"spent", false, false, 1},
		{"resume", false, true, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := validationWorkflow()
			n := wf.Nodes["my_agent"].(*ir.AgentNode)
			n.Backend, n.Model = delegate.BackendClaw, primary
			n.Fallbacks = []ir.Fallback{{Name: "rescue", Model: rescue}}
			wf.Schemas["MySchema"].Fields[0].EnumValues = []string{"pass"}
			ctx := context.Background()
			st := tmpStore(t)
			var calls []string
			stage := "initial"
			reg := delegate.NewRegistry()
			reg.Register(delegate.BackendClaw, adverseBackendFunc(func(_ context.Context, task delegate.Task) (delegate.Result, error) {
				calls = append(calls, task.Model)
				summary := stage + "-" + task.Model
				// JSON text enters in-chain validation. Repeating the adopted
				// object on the re-ask ends just the primary's loop.
				if len(calls) == 1 || (tc.inChain && len(calls) == 3) {
					return delegate.Result{ParseFallback: true, Output: map[string]any{"text": `{"summary":"` + summary + `","score":1}`}}, nil
				}
				if (!tc.resume && len(calls) == 4) || (stage == "raised" && len(calls) == 2) {
					summary = "pass"
				}
				return delegate.Result{Output: map[string]any{"summary": summary, "score": 1}}, nil
			}))
			exec := model.NewClawExecutor(model.NewRegistry(), wf, model.WithBackendRegistry(reg))
			adapter := struct {
				NodeExecutor
				outputValidator
			}{exec, exec}
			check := func(name string, budget, attempts int, status string, want ...string) {
				t.Helper()
				stage, calls = name, nil
				e := New(wf, st, adapter, WithOutputCorrectionBudget(budget))
				var err error
				if name == "initial" {
					err = e.Run(ctx, "chain", nil)
				} else {
					err = e.Resume(ctx, "chain", nil)
				}
				run, loadErr := st.LoadRun(ctx, "chain")
				if loadErr != nil {
					t.Fatal(loadErr)
				}
				ep := run.OutputCorrections["my_agent"]
				if (err == nil) != (status == correctionStatusSucceeded) || !slices.Equal(calls, want) ||
					ep.Status != status || ep.Attempts != attempts || ep.Budget != budget {
					t.Fatalf("%s: calls=%v attempts=%d/%d status=%s err=%v", stage, calls, ep.Attempts, ep.Budget, ep.Status, err)
				}
				if err != nil {
					var schema *model.OutputSchemaError
					if !errors.As(err, &schema) || schema.Unchanged != (status == correctionStatusUnchanged) {
						t.Fatalf("%s: wrong schema failure: %v", stage, err)
					}
				}
			}
			switch {
			case tc.resume:
				// Both routes repeated their own invalid answer. Even with
				// changed answers, only a raise reopens a persisted stop.
				check("initial", 3, 2, correctionStatusUnchanged, primary, primary, rescue, rescue)
				check("same", 3, 2, correctionStatusUnchanged, primary, rescue)
				check("raised", 4, 3, correctionStatusSucceeded, primary, primary)
			case tc.budget == 1:
				check("initial", 1, 1, correctionStatusExhausted, primary, primary, rescue)
			default:
				check("initial", tc.budget, 2, correctionStatusSucceeded, primary, primary, rescue, rescue)
			}
		})
	}
}
