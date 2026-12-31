//go:build iterion_exact

package runner

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"github.com/iterion-cloud/iterion/pkg/usagecap"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// nodeRecordingExecutor executes every node as an empty output and records
// which nodes ran.
type nodeRecordingExecutor struct {
	mu  sync.Mutex
	ran []string
}

func (x *nodeRecordingExecutor) Execute(_ context.Context, node ir.Node, _ map[string]any) (map[string]any, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.ran = append(x.ran, node.NodeID())
	return map[string]any{}, nil
}

func (x *nodeRecordingExecutor) executed(id string) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return slices.Contains(x.ran, id)
}

// bigTopology sends the run to the capped claude reviewer when big is past
// 2^53, and to the gpt reviewer otherwise (the bare fallback).
func bigTopology() *ir.Workflow {
	return topologyWorkflow(map[string]*ir.Var{"big": {Name: "big", Type: ir.VarJSON}},
		whenEdge("topology", "reviewer_claude", "vars.big > 9007199254740992"),
		&ir.Edge{From: "topology", To: "reviewer_gpt"},
	)
}

// TestTheUsageCapWalkOfAnExactRunDecidesAsItsExecution: a run born Exact ×
// Incarnation with big = 9007199254740993, whose delivery carries big decoded
// from the queue's JSON (a float64, 2^53). Its execution takes the capped
// claude branch: 9007199254740993 > 9007199254740992 under the exact
// contract. The usage-cap pre-flight walks the same topology on the same
// values under the same contract, so it reaches the soft-capped forfait and
// parks the run. Read on the message's binary64 vars in the legacy mode, the
// walk dropped the claude branch, kept the gpt fallback, and let the run
// start onto the capped route.
func TestTheUsageCapWalkOfAnExactRunDecidesAsItsExecution(t *testing.T) {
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

	const runID = "exact-cap-walk"
	inputs := map[string]any{"big": json.Number("9007199254740993")}
	p, err := store.FreezeRunLaunch(identity, &store.Run{ID: runID, WorkflowName: "review_pr", Status: store.RunStatusQueued, Inputs: inputs})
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
	executor := &nodeRecordingExecutor{}
	engine := runtime.New(bigTopology(), st, executor, runtime.WithLogger(iterlog.Nop()), runtime.WithWorkDir(t.TempDir()))
	if err := engine.Run(bound, runID, born.Inputs); err != nil {
		t.Fatalf("the exact run: %v", err)
	}
	if !executor.executed("reviewer_claude") || executor.executed("reviewer_gpt") {
		t.Fatalf("fixture: the exact run executed %v, want reviewer_claude alone (9007199254740993 > 9007199254740992)", executor.ran)
	}

	// The pre-flight: the runner's own walk, under the binding the delivery
	// carries, over the message a release build decoded.
	creds := forfaitBesidePinnedKeys(t)
	preflightCtx, err := store.BindRunValueFormat(store.WithIdentity(creds, "team-1", "u1"), born)
	if err != nil {
		t.Fatal(err)
	}
	r := capRunner(capTestPolicy(), softCappedForfait(t), st)
	msg := &queue.RunMessage{RunID: runID, TenantID: "team-1", OwnerID: "u1", Vars: wireVars}
	if err := r.usageCapPreflight(preflightCtx, bigTopology(), msg, iterlog.Nop()); err == nil {
		t.Fatal("the pre-flight let an Exact run start onto the soft-capped claude route its execution takes: it read big as 2^53 and dropped the branch")
	}

	// The legacy twin: a run under no binding reads the message's vars, and
	// the binary64 answer stands — the fallback, off the capped wire.
	if err := r.usageCapPreflight(creds, bigTopology(), &queue.RunMessage{RunID: "legacy-cap-walk", Vars: wireVars}, iterlog.Nop()); err != nil {
		t.Errorf("a legacy run parked: %v — binary64 reads big as 2^53 and takes the gpt fallback", err)
	}
}

// The edge filter the park and the supervisor walks share, read under the
// run's contract on the run's born inputs, keeps exactly the branch the run
// executes.
func TestTheExactLaunchEdgesKeepTheBranchTheRunTakes(t *testing.T) {
	wf := bigTopology()
	born := map[string]any{"big": json.Number("9007199254740993")}
	open := launchVarEdges(context.Background(), wf, ir.ExactValueContract(), born, true)
	reaches := func(id string) bool {
		return wf.CanReachVia(open, func(n ir.Node) bool { return n != nil && n.NodeID() == id })
	}
	if !reaches("reviewer_claude") || reaches("reviewer_gpt") {
		t.Errorf("under the exact contract the walk reaches claude=%v gpt=%v, want the claude branch alone", reaches("reviewer_claude"), reaches("reviewer_gpt"))
	}
}

// An int var a launch overrides with a text its coercion refuses ("") stays
// RAW in the engine's resolveVarsUnder in both contracts, and the crossing
// evaluates `vars.n != 0` on that raw "" (true). The usage-cap pre-flight
// reads the same raw value under the run's contract: the Exact run's
// execution takes the guarded claude branch, so under a hard cap on the
// Claude forfait its pre-flight parks the run — as the legacy walk does —
// rather than letting it start onto the capped route.
func TestAnExactRunsCoercionFailureVarStillParksOnTheCappedBranch(t *testing.T) {
	storetest.RequireIncarnation(t)
	blankAnthropicWireEnv(t)
	t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
	wf := topologyWorkflow(
		map[string]*ir.Var{"n": {Name: "n", Type: ir.VarInt, HasDefault: true, Default: int64(1)}},
		whenEdge("topology", "reviewer_claude", "vars.n != 0"),
		&ir.Edge{From: "topology", To: "reviewer_gpt"},
	)
	inputs := map[string]any{"n": ""}

	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	storetest.GrantExactBirths(t)
	storetest.SetExactBirthsLedger(t, st, store.ExactBirthsApplied)
	identity := store.WithIdentity(context.Background(), "team-1", "u1")

	const runID = "exact-coercion-cap"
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
	executor := &nodeRecordingExecutor{}
	engine := runtime.New(wf, st, executor, runtime.WithLogger(iterlog.Nop()), runtime.WithWorkDir(t.TempDir()), runtime.WithSandboxOverride("none"))
	if err := engine.Run(bound, runID, born.Inputs); err != nil {
		t.Fatalf("the exact run: %v", err)
	}
	if !executor.executed("reviewer_claude") || executor.executed("reviewer_gpt") {
		t.Fatalf("fixture: the exact run executed %v, want reviewer_claude alone (\"\" != 0 holds on the raw value)", executor.ran)
	}

	const preflightRun = "exact-coercion-preflight"
	p2, err := store.FreezeRunLaunch(identity, &store.Run{ID: preflightRun, WorkflowName: wf.Name, Status: store.RunStatusQueued, Inputs: inputs})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PersistLaunchBirth(identity, st, p2); err != nil {
		t.Fatal(err)
	}
	_, born2, err := store.ObserveRun(identity, st, preflightRun)
	if err != nil {
		t.Fatal(err)
	}
	caps := usagecap.NewMemStore()
	weekCapped(t, caps, platformKey("fp-forfait"), time.Now().UTC().Add(30*time.Hour).Truncate(time.Second))
	creds := forfaitBesidePinnedKeys(t)
	preflightCtx, err := store.BindRunValueFormat(store.WithIdentity(creds, "team-1", "u1"), born2)
	if err != nil {
		t.Fatal(err)
	}
	r := capRunner(capTestPolicy(), caps, st)
	err = r.usageCapPreflight(preflightCtx, wf, &queue.RunMessage{RunID: preflightRun, TenantID: "team-1", OwnerID: "u1", Vars: inputs}, iterlog.Nop())
	if err == nil || !strings.Contains(err.Error(), "usage cap") {
		t.Fatalf("the exact pre-flight under a hard cap returned %v, want a usage-cap park: the walk must read the raw value its execution reads and see the claude branch as the run's path", err)
	}
}
