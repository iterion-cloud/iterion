package runtime

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
)

// The compiler warns about this legacy path. The engine must continue to
// run the template exactly once with count zero and no item bindings.
func TestFanOutEach_EmptyArrayWithoutJoin(t *testing.T) {
	result := compileBot(t, `vars:
  items: json = "[]"
router split:
  mode: fan_out_each
  over: "{{vars.items}}"
  as: task
agent body:
  model: "probe/mock"
  system: "Record input"
workflow main:
  entry: split
  split -> body with { router: "{{outputs.split}}" }
  body -> done
`)
	if result.HasErrors() {
		t.Fatal(result.Diagnostics)
	}
	warnings := 0
	for _, d := range result.Diagnostics {
		if d.Code == ir.DiagFanOutEachNoConvergence {
			warnings++
		}
	}
	if warnings != 1 {
		t.Errorf("got %d missing convergence warnings, want one", warnings)
	}
	calls := 0
	exec := newStubExecutor()
	exec.on("body", func(input map[string]any) (map[string]any, error) {
		calls++
		router, ok := input["router"].(map[string]any)
		if !ok || router["count"] != 0 {
			t.Errorf("expected router output with count zero, got %v", input["router"])
		}
		for _, k := range []string{"item", "index", "task"} {
			if _, present := router[k]; present {
				t.Errorf("empty expansion acquired %s binding: %v", k, router)
			}
		}
		return map[string]any{}, nil
	})
	if err := New(result.Workflow, tmpStore(t), exec).Run(t.Context(), "empty-no-join", nil); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("body ran %d times, want one", calls)
	}
}
