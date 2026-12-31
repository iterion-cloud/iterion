package runtime

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestStrictOutputFailureOmitsRejectedValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		code ErrorCode
	}{
		{"tool", ErrCodeToolFailedPermanent},
		{"agent", ErrCodeSchemaValidation},
		{"agent with model correction", ErrCodeSchemaValidation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := validationWorkflow()
			if tc.name == "tool" {
				wf.Nodes[wf.Entry] = &ir.ToolNode{
					BaseNode:     ir.BaseNode{ID: wf.Entry},
					SchemaFields: ir.SchemaFields{OutputSchema: "MySchema"},
				}
			}
			wf.Schemas["MySchema"].Fields = []*ir.SchemaField{
				{Name: "text", Type: ir.FieldTypeString, EnumValues: []string{"pass"}},
				{Name: "tags", Type: ir.FieldTypeStringArray, EnumValues: []string{"ok"}},
				{Name: "score", Type: ir.FieldTypeInt},
			}
			const scalar, item = "scalar-canary API Error: details", "item-canary"
			output := func() map[string]any {
				return map[string]any{"text": scalar, "tags": []any{"ok", item}, "score": 71823.5}
			}
			stub := newStubExecutor()
			stub.on(wf.Entry, func(map[string]any) (map[string]any, error) { return output(), nil })
			var exec NodeExecutor = stub
			var prompts []string
			if tc.name == "agent with model correction" {
				agent := wf.Nodes[wf.Entry].(*ir.AgentNode)
				agent.Backend = delegate.BackendClaw
				agent.Model = "test/test-model"
				reg := delegate.NewRegistry()
				reg.Register(delegate.BackendClaw, adverseBackendFunc(func(_ context.Context, task delegate.Task) (delegate.Result, error) {
					prompts = append(prompts, task.UserPrompt)
					return delegate.Result{Output: output(), BackendName: delegate.BackendClaw}, nil
				}))
				exec = model.NewClawExecutor(model.NewRegistry(), wf, model.WithBackendRegistry(reg))
			}
			s := tmpStore(t)
			const runID = "strict-output"
			err := New(wf, s, exec, WithOutputValidation(true), WithOutputCorrectionBudget(1)).Run(t.Context(), runID, nil)
			if err == nil || ClassifyError(err) != tc.code {
				t.Fatalf("expected %s from Run, got %T", tc.code, err)
			}
			got := loadEndedRun(t, s, runID)
			if got.code != tc.code || countEvents(got, store.EventRunFailed) != 1 || got.runFailed["code"] != string(tc.code) {
				t.Fatalf("expected %s on the run and its single run_failed event", tc.code)
			}
			event, _ := got.runFailed["error"].(string)
			diagnostics := map[string]string{"Run": err.Error(), "run.error": got.run.Error, "run_failed.error": event}
			if tc.name == "agent with model correction" {
				if len(prompts) != 2 || !strings.Contains(prompts[1], scalar) || !strings.Contains(prompts[1], item) {
					t.Fatal("correction lost the rejected model values")
				}
				diagnostics["correction.last_error"] = got.run.OutputCorrections[wf.Entry].LastError
			}
			for source, msg := range diagnostics {
				for _, want := range []string{`"text"`, `"tags"[1]`, "enum", `"score"`, "expected integer"} {
					if !strings.Contains(msg, want) {
						t.Errorf("%s omits %q", source, want)
					}
				}
				for _, canary := range []string{scalar, item, "71823.5"} {
					if strings.Contains(msg, canary) {
						t.Errorf("%s exposes a rejected value", source)
					}
				}
			}
			payload, err := json.Marshal(got.runFailed)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(payload), scalar) || strings.Contains(string(payload), item) || strings.Contains(string(payload), "71823.5") {
				t.Error("run_failed payload exposes a rejected value")
			}
		})
	}
}
