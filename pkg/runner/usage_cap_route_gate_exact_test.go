//go:build iterion_exact

package runner

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// routeGateBot is one claude_code node whose two `fallbacks:` routes split
// on 2^53: `at_most` onto claw while n <= 2^53, `past` onto codex past it.
const routeGateBot = `vars:
  n: json

agent pick:
  backend: "claude_code"
  model: "claude-opus-5"
  tools: []
  fallbacks:
    at_most:
      backend: "claw"
      model: "openai/gpt-5.5"
      when: "vars.n <= 9007199254740992"
    past:
      backend: "codex"
      model: "openai/gpt-5.5"
      when: "vars.n > 9007199254740992"

workflow gate:
  worktree: none
  sandbox: none
  entry: pick
  pick -> done
`

// routeRecordingExecutor is the production claw executor — the one the
// engine pushes the run's vars and their contract to — whose nodes execute
// as an empty output, recording the backends of the chain each node's
// dispatch walks (EffectiveFallbackBackends) when it runs.
type routeRecordingExecutor struct {
	*model.ClawExecutor
	mu     sync.Mutex
	routes map[string][]string
}

func (x *routeRecordingExecutor) Execute(_ context.Context, node ir.Node, _ map[string]any) (map[string]any, error) {
	backends := x.EffectiveFallbackBackends(node)
	x.mu.Lock()
	defer x.mu.Unlock()
	x.routes[node.NodeID()] = backends
	return map[string]any{}, nil
}

func (x *routeRecordingExecutor) routesAt(nodeID string) ([]string, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	r, ok := x.routes[nodeID]
	return r, ok
}

// preflightRoutes is the backends the usage-cap pre-flight's view walks
// nodeID's `fallbacks:` routes onto (model.CallSites over usageCapRouteView),
// read as the pre-flight reads the run: under the contract ctx binds, from
// its launch reading.
func preflightRoutes(t *testing.T, ctx context.Context, r *Runner, wf *ir.Workflow, msg *queue.RunMessage, nodeID string) []string {
	t.Helper()
	values, err := ir.RunValueContract(ctx, msg.RunID)
	if err != nil {
		t.Fatal(err)
	}
	launch, have, err := r.launchReading(ctx, msg, values, iterlog.Nop())
	if err != nil || !have {
		t.Fatalf("fixture: the pre-flight's launch reading: have=%v err=%v", have, err)
	}
	var out []string
	for _, s := range model.CallSites(usageCapRouteView(ctx, wf, msg, values, launch, have), nil) {
		if s.Kind == model.SiteFallback && s.NodeID == nodeID {
			out = append(out, s.Backend)
		}
	}
	return out
}

// TestTheUsageCapViewOfAnExactRunGatesItsRoutesAsItsExecution: a run born
// Exact × Incarnation with n = 9007199254740993, whose delivery carries n
// decoded from the queue's JSON (binary64, 2^53). Its execution's chain
// takes `past` (codex): the engine pushes its vars with the exact contract,
// and 9007199254740993 > 9007199254740992. The usage-cap pre-flight's view,
// under the run's binding, reads the run's born inputs under the same
// contract and keeps the same route. A legacy run on the same wire vars
// reads n as 2^53, and both its pre-flight and its execution take `at_most`
// (claw).
func TestTheUsageCapViewOfAnExactRunGatesItsRoutesAsItsExecution(t *testing.T) {
	storetest.RequireIncarnation(t)
	blankAnthropicWireEnv(t)
	t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	storetest.GrantExactBirths(t)
	storetest.SetExactBirthsLedger(t, st, store.ExactBirthsApplied)
	identity := store.WithIdentity(context.Background(), "team-1", "u1")
	wf := enginefixture.CompileBotText(t, routeGateBot)

	const runID = "exact-route-gate"
	inputs := map[string]any{"n": json.Number("9007199254740993")}
	p, err := store.FreezeRunLaunch(identity, &store.Run{ID: runID, WorkflowName: wf.Name, Status: store.RunStatusQueued, Inputs: inputs})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PersistLaunchBirth(identity, st, p); err != nil {
		t.Fatal(err)
	}
	bound, born, err := store.ObserveRun(identity, st, runID)
	if err != nil {
		t.Fatal(err)
	}
	if format, protocol := store.ExactBirths.Binding(); store.ValueFormat(born.FormatVersion) != format || born.DataProtocol != protocol {
		t.Fatalf("fixture: run born format %d × protocol %d, want Exact × Incarnation", born.FormatVersion, born.DataProtocol)
	}
	wire, err := json.Marshal(inputs)
	if err != nil {
		t.Fatal(err)
	}
	var wireVars map[string]any
	if err := json.Unmarshal(wire, &wireVars); err != nil {
		t.Fatal(err)
	}

	// The execution: the engine on the run's born inputs, under its binding.
	executor := &routeRecordingExecutor{ClawExecutor: model.NewClawExecutor(model.NewRegistry(), wf), routes: map[string][]string{}}
	engine := runtime.New(wf, st, executor, runtime.WithLogger(iterlog.Nop()), runtime.WithWorkDir(t.TempDir()))
	if err := engine.Run(bound, runID, born.Inputs); err != nil {
		t.Fatalf("the exact run: %v", err)
	}
	executed, ran := executor.routesAt("pick")
	if !ran || !slices.Equal(executed, []string{delegate.BackendCodex}) {
		t.Fatalf("fixture: the exact run's chain at pick = %v (ran=%v), want [codex] (9007199254740993 > 9007199254740992)", executed, ran)
	}

	// The pre-flight: the runner's own view, under the binding the delivery
	// carries, over the message a release build decoded.
	r := capRunner(capTestPolicy(), softCappedForfait(t), st)
	preflightCtx, err := store.BindRunValueFormat(identity, born)
	if err != nil {
		t.Fatal(err)
	}
	msg := &queue.RunMessage{RunID: runID, TenantID: "team-1", OwnerID: "u1", Vars: wireVars}
	if got := preflightRoutes(t, preflightCtx, r, wf, msg, "pick"); !slices.Equal(got, executed) {
		t.Errorf("the usage-cap pre-flight's view routes pick onto %v where the run's execution takes %v: the view reads the run's gate in another mode than its dispatch", got, executed)
	}

	// The legacy twin: a run under no binding reads the message's vars, and
	// its pre-flight and its execution both take the binary64 answer.
	legacyStore := enginefixture.TmpStore(t)
	legacyExec := &routeRecordingExecutor{ClawExecutor: model.NewClawExecutor(model.NewRegistry(), wf), routes: map[string][]string{}}
	legacy := runtime.New(wf, legacyStore, legacyExec, runtime.WithLogger(iterlog.Nop()), runtime.WithWorkDir(t.TempDir()))
	if err := legacy.Run(context.Background(), "legacy-route-gate", wireVars); err != nil {
		t.Fatalf("the legacy run: %v", err)
	}
	legacyExecuted, ran := legacyExec.routesAt("pick")
	if !ran || !slices.Equal(legacyExecuted, []string{delegate.BackendClaw}) {
		t.Fatalf("fixture: the legacy run's chain at pick = %v (ran=%v), want [claw] (binary64 reads 2^53+1 as 2^53)", legacyExecuted, ran)
	}
	legacyMsg := &queue.RunMessage{RunID: "legacy-route-gate", Vars: wireVars}
	if got := preflightRoutes(t, context.Background(), r, wf, legacyMsg, "pick"); !slices.Equal(got, legacyExecuted) {
		t.Errorf("a legacy run's pre-flight view routes pick onto %v where its execution takes %v", got, legacyExecuted)
	}
}
