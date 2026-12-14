//go:build iterion_exact

package runner

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// TestExactPickupKeepsTheBornInputs: a run born Exact × Incarnation with an
// int and a json.Number past float64's precision, whose delivery carries the
// same inputs decoded from the queue's JSON (every number a float64), starts
// on its born inputs: the pickup hands the engine no vars
// (pickupLaunchVars), so the engine's post-birth comparison finds the birth
// equal, the run runs to its end, and its inputs keep their exact value
// class. Handed the message's vars, the start is refused on Inputs.
func TestExactPickupKeepsTheBornInputs(t *testing.T) {
	storetest.RequireIncarnation(t)
	t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	storetest.GrantExactBirths(t)
	storetest.SetExactBirthsLedger(t, st, store.ExactBirthsApplied)
	ctx := store.WithIdentity(context.Background(), "team-1", "u1")

	inputs := map[string]any{"big": json.Number("9007199254740993"), "count": 3}
	p, err := store.FreezeRunLaunch(ctx, &store.Run{ID: "numeric", WorkflowName: "main", Status: store.RunStatusQueued, Inputs: inputs})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PersistLaunchBirth(ctx, st, p); err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(inputs)
	if err != nil {
		t.Fatal(err)
	}
	var vars map[string]any
	if err := json.Unmarshal(wire, &vars); err != nil {
		t.Fatal(err)
	}
	bound, born, err := store.ObserveRun(ctx, st, "numeric")
	if err != nil {
		t.Fatal(err)
	}
	wf := &ir.Workflow{Name: "main", Entry: "done", Nodes: map[string]ir.Node{"done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}}}}
	engine := runtime.New(wf, st, nopExecutor{}, runtime.WithLogger(iterlog.Nop()), runtime.WithWorkDir(t.TempDir()))
	if err := engine.Run(bound, "numeric", pickupLaunchVars(born, vars)); err != nil {
		t.Fatalf("the start of an exact run picked up with its wire vars %v: %v", vars, err)
	}
	_, run, err := store.ObserveRun(ctx, st, "numeric")
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != store.RunStatusFinished {
		t.Fatalf("the exact run with numeric inputs reads %s (%s), want finished", run.Status, run.Error)
	}
	if got := run.Inputs["big"]; got != json.Number("9007199254740993") {
		t.Fatalf("born input big reads %#v after the pickup, want json.Number(\"9007199254740993\")", got)
	}
	if run.BirthID != born.BirthID {
		t.Fatalf("the run reads birth %q after its start, want its birth %q", run.BirthID, born.BirthID)
	}
}

// TestPickupLaunchVarsByBinding: the pickup's vars are the message's for every
// run but one bound Exact × Incarnation, which starts on its born inputs.
func TestPickupLaunchVarsByBinding(t *testing.T) {
	vars := map[string]any{"count": float64(3)}
	format, protocol := store.ExactBirths.Binding()
	if got := pickupLaunchVars(&store.Run{FormatVersion: int(format), DataProtocol: protocol, BirthID: "b"}, vars); got != nil {
		t.Fatalf("an exact run picks up %v, want no vars", got)
	}
	if got := pickupLaunchVars(&store.Run{FormatVersion: int(store.LegacyValueFormat)}, vars); !reflect.DeepEqual(got, vars) {
		t.Fatalf("a legacy run picks up %v, want the message's %v", got, vars)
	}
	if got := pickupLaunchVars(nil, vars); !reflect.DeepEqual(got, vars) {
		t.Fatalf("a delivery with no run read picks up %v, want the message's %v", got, vars)
	}
}
