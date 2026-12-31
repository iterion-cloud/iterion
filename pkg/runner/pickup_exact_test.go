//go:build iterion_exact

package runner

import (
	"context"
	"encoding/json"
	"reflect"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// varsRecordingExecutor executes nothing and records the vars the engine
// resolved for the run (SetVars), the vars its nodes execute on.
type varsRecordingExecutor struct {
	mu   sync.Mutex
	vars map[string]any
}

func (*varsRecordingExecutor) Execute(context.Context, ir.Node, map[string]any) (map[string]any, error) {
	return map[string]any{}, nil
}

func (x *varsRecordingExecutor) SetVars(vars map[string]any) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.vars = vars
}

func (x *varsRecordingExecutor) executedVars() map[string]any {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.vars
}

// TestExactPickupKeepsTheBornInputs: a run born Exact × Incarnation with a
// declared var set past its default, an int and a json.Number past float64's
// precision, whose delivery carries the same inputs decoded from the queue's
// JSON (every number a float64), starts and executes on its born inputs: the
// pickup hands the engine the run's own inputs (pickupLaunchVars), so the
// engine's post-birth comparison finds the birth equal, the run executes on
// the launch's value of the declared var, not the workflow's default, and its
// inputs keep their exact value class. Handed the message's vars, the start
// is refused on Inputs; handed none, the run executes on the default.
//
// The run is read with store.ObserveRun, and the engine started directly: the
// test proves pickupLaunchVars and the engine's start. The runner's own path
// to that start, its delivery's binding and executeRun, is
// TestACloudBornExactRunStartsOnTheRunner's.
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

	inputs := map[string]any{"target": "release-branch", "big": json.Number("9007199254740993"), "count": 3}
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
	wf := &ir.Workflow{
		Name:  "main",
		Entry: "done",
		Vars:  map[string]*ir.Var{"target": {Name: "target", Type: ir.VarString, HasDefault: true, Default: "main"}},
		Nodes: map[string]ir.Node{"done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}}},
	}
	executor := &varsRecordingExecutor{}
	engine := runtime.New(wf, st, executor, runtime.WithLogger(iterlog.Nop()), runtime.WithWorkDir(t.TempDir()))
	if err := engine.Run(bound, "numeric", pickupLaunchVars(born, vars)); err != nil {
		t.Fatalf("the start of an exact run picked up with its wire vars %v: %v", vars, err)
	}
	if got := executor.executedVars()["target"]; got != "release-branch" {
		t.Fatalf("the exact run executed on target=%#v, want its born input \"release-branch\", not the workflow's default", got)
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
	born := map[string]any{"count": 3}
	format, protocol := store.ExactBirths.Binding()
	if got := pickupLaunchVars(&store.Run{FormatVersion: int(format), DataProtocol: protocol, BirthID: "b", Inputs: born}, vars); !reflect.DeepEqual(got, born) {
		t.Fatalf("an exact run picks up %v, want its born inputs %v", got, born)
	}
	if got := pickupLaunchVars(&store.Run{FormatVersion: int(store.LegacyValueFormat), Inputs: born}, vars); !reflect.DeepEqual(got, vars) {
		t.Fatalf("a legacy run picks up %v, want the message's %v", got, vars)
	}
	if got := pickupLaunchVars(nil, vars); !reflect.DeepEqual(got, vars) {
		t.Fatalf("a delivery with no run read picks up %v, want the message's %v", got, vars)
	}
}
