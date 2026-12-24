package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
)

// The engine publishes its own copy of the map an executor hands back. An
// executor that answers two calls with one map and rewrites it in the later
// call — what the ClawExecutor's stamps do to a backend's replayed result —
// leaves the output the run published for the earlier node as that node
// returned it: in the trunk, and from inside a fan-out branch while a sibling
// checkpoints the trunk's outputs.
func TestTheEngineKeepsItsOwnCopyOfAnExecutorsOutput(t *testing.T) {
	errJoin := errors.New("join stops the run")
	for _, tc := range []struct {
		name   string
		wf     *ir.Workflow
		failAt string
	}{
		{"a later trunk node", &ir.Workflow{
			Name:  "executor_output_ownership_trunk",
			Entry: "entry",
			Nodes: map[string]ir.Node{
				"entry": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "entry"}},
				"a":     &ir.AgentNode{BaseNode: ir.BaseNode{ID: "a"}},
				"join":  &ir.AgentNode{BaseNode: ir.BaseNode{ID: "join"}},
				"done":  &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
			},
			Edges: []*ir.Edge{{From: "entry", To: "a"}, {From: "a", To: "join"}, {From: "join", To: "done"}},
		}, "join"},
		{"a later fan-out branch", &ir.Workflow{
			Name:  "executor_output_ownership_fan_out",
			Entry: "entry",
			Nodes: map[string]ir.Node{
				"entry":  &ir.AgentNode{BaseNode: ir.BaseNode{ID: "entry"}},
				"router": &ir.RouterNode{BaseNode: ir.BaseNode{ID: "router"}, RouterMode: ir.RouterFanOutAll},
				"a":      &ir.AgentNode{BaseNode: ir.BaseNode{ID: "a"}},
				"b":      &ir.ComputeNode{BaseNode: ir.BaseNode{ID: "b"}},
				"join":   &ir.AgentNode{BaseNode: ir.BaseNode{ID: "join"}, AwaitMode: ir.AwaitWaitAll},
				"done":   &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
			},
			Edges: []*ir.Edge{
				{From: "entry", To: "router"},
				{From: "router", To: "a"},
				{From: "router", To: "b"},
				{From: "a", To: "join"},
				{From: "b", To: "join"},
				{From: "join", To: "done"},
			},
		}, "join"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.wf.Schemas, tc.wf.Prompts, tc.wf.Vars, tc.wf.Loops = map[string]*ir.Schema{}, map[string]*ir.Prompt{}, map[string]*ir.Var{}, map[string]*ir.Loop{}
			shared := map[string]any{"v": "as entry returned it"}
			exec := newStubExecutor()
			exec.on("entry", func(map[string]any) (map[string]any, error) { return shared, nil })
			exec.on("a", func(map[string]any) (map[string]any, error) {
				shared["v"] = "rewritten by a later call"
				delete(shared, "_duration_ms")
				return shared, nil
			})
			exec.on(tc.failAt, func(map[string]any) (map[string]any, error) { return nil, errJoin })
			s := tmpStore(t)
			err := New(tc.wf, s, exec).Run(context.Background(), "run", nil)
			if !errors.Is(err, errJoin) {
				t.Fatalf("Engine.Run = %v, want the join's failure", err)
			}
			got := loadEndedRun(t, s, "run")
			if got.checkpoint == nil {
				t.Fatalf("no failure checkpoint; status %s, events %v", got.status, got.events)
			}
			if v := got.checkpoint.Outputs["entry"]["v"]; v != "as entry returned it" {
				t.Fatalf("checkpointed outputs.entry.v = %v, want the value entry returned: the run published the executor's own map", v)
			}
			if v := got.checkpoint.Outputs["a"]["v"]; v != "rewritten by a later call" {
				t.Fatalf("checkpointed outputs.a.v = %v, want what a returned", v)
			}
		})
	}
}
