package runtime

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// routeGateBot is one claude_code node whose two `fallbacks:` routes split on
// 2^53: `at_most` onto claw while n <= 2^53, `past` onto codex past it.
// 9007199254740993 is 2^53+1: binary64 holds it as 2^53.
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

workflow w:
  worktree: none
  sandbox: none
  entry: pick
  pick -> done
`

// gateReadingExecutor is the production claw executor — the one the engine
// pushes the run's vars and their contract to (pushExecutorVars) — whose
// nodes execute as an empty output. When a node runs it records what the
// run's readers of its routes say: the backends of the chain dispatch walks,
// read through the admission seam (EffectiveFallbackBackends), and the
// routes a walk over the view the executor reports keeps (model.CallSites).
// Nodes may run from branch goroutines, so every write holds mu.
type gateReadingExecutor struct {
	*model.ClawExecutor
	wf       *ir.Workflow
	mu       sync.Mutex
	dispatch map[string][]string
	walk     map[string][]string
}

func newGateReadingExecutor(wf *ir.Workflow) *gateReadingExecutor {
	return &gateReadingExecutor{
		ClawExecutor: model.NewClawExecutor(model.NewRegistry(), wf),
		wf:           wf,
		dispatch:     map[string][]string{},
		walk:         map[string][]string{},
	}
}

func (x *gateReadingExecutor) Execute(_ context.Context, node ir.Node, _ map[string]any) (map[string]any, error) {
	backends := x.EffectiveFallbackBackends(node)
	var walked []string
	for _, s := range model.CallSites(x.CredentialRouteView(x.wf), nil) {
		if s.Kind == model.SiteFallback && s.NodeID == node.NodeID() {
			walked = append(walked, s.Name)
		}
	}
	slices.Sort(walked)
	x.mu.Lock()
	defer x.mu.Unlock()
	x.dispatch[node.NodeID()] = backends
	x.walk[node.NodeID()] = walked
	return map[string]any{}, nil
}

// routesAt is what the run's readers said of nodeID's routes when it ran.
func (x *gateReadingExecutor) routesAt(nodeID string) (dispatch, walk []string, ran bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	dispatch, ran = x.dispatch[nodeID]
	return dispatch, x.walk[nodeID], ran
}

// runRouteGate runs routeGateBot on s with n given as its `--var` text and
// returns the run as stored and what its readers said of pick's routes.
func runRouteGate(t *testing.T, s store.RunStore, runID string) (*store.Run, *gateReadingExecutor) {
	t.Helper()
	wf := enginefixture.CompileBotText(t, routeGateBot)
	exec := newGateReadingExecutor(wf)
	ctx := context.Background()
	if err := New(wf, s, exec, numericContractOptions(t)...).Run(ctx, runID, map[string]any{"n": "9007199254740993"}); err != nil {
		t.Fatalf("the run %s: %v", runID, err)
	}
	_, run, err := store.ObserveRun(ctx, s, runID)
	if err != nil {
		t.Fatalf("read the run %s: %v", runID, err)
	}
	return run, exec
}

// A legacy run's route gate decides as it always has: its vars read n's text
// as binary64 2^53, the engine pushes them under the legacy contract, and its
// dispatch, its admission and the walk over its executor's view all take
// `at_most` and drop `past`.
func TestALegacyRunsRouteGateDecidesInTheLegacyMode(t *testing.T) {
	run, exec := runRouteGate(t, tmpStore(t), "route-gate-legacy")
	if run.FormatVersion > int(store.LegacyValueFormat) {
		t.Fatalf("fixture: run born format %d, want legacy", run.FormatVersion)
	}
	dispatch, walk, ran := exec.routesAt("pick")
	if !ran {
		t.Fatal("fixture: pick never ran")
	}
	if !slices.Equal(dispatch, []string{delegate.BackendClaw}) {
		t.Errorf("the legacy run's dispatch chain leaves claude_code for %v, want [claw]: binary64 reads 9007199254740993 as 2^53, so `at_most` holds", dispatch)
	}
	if !slices.Equal(walk, []string{"at_most"}) {
		t.Errorf("the walk over the legacy run's view keeps %v, want [at_most]", walk)
	}
}

// contractPushSpy records each SetVarsUnder push it receives.
type contractPushSpy struct {
	NodeExecutor
	pushed []delegate.ValueContract
}

func (s *contractPushSpy) SetVarsUnder(values delegate.ValueContract, _ map[string]any) {
	s.pushed = append(s.pushed, values)
}

// pushExecutorVars pushes the vars with the contract of the run's binding,
// read past a cancellation (the binding does not change with it), and never
// pushes them under a contract it could not read: a context bound to another
// run leaves the executor's reading as it was.
func TestPushExecutorVarsCarriesTheRunsContract(t *testing.T) {
	bound := func(runID string, format store.ValueFormat) context.Context {
		ctx, err := store.WithRunValueFormat(context.Background(), store.RunValueFormat{RunID: runID, Format: format})
		if err != nil {
			t.Fatal(err)
		}
		return ctx
	}
	cancelled, cancel := context.WithCancel(bound("r1", store.ExactValueFormat))
	cancel()
	for _, tc := range []struct {
		name  string
		ctx   context.Context
		want  []delegate.ValueContract
		cause string
	}{
		{"exact binding", bound("r1", store.ExactValueFormat), []delegate.ValueContract{delegate.ExactValueContract()}, "the run's binding is format 2"},
		{"legacy binding", bound("r1", store.LegacyValueFormat), []delegate.ValueContract{{}}, "the run's binding is format 1"},
		{"no binding", context.Background(), []delegate.ValueContract{{}}, "a context binding no run is legacy"},
		{"exact binding cancelled", cancelled, []delegate.ValueContract{delegate.ExactValueContract()}, "a cancellation does not change the run's binding"},
		{"binding of another run", bound("r2", store.ExactValueFormat), nil, "the run's contract cannot be read: the executor keeps its reading"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := &contractPushSpy{}
			(&Engine{executor: spy}).pushExecutorVars(tc.ctx, "r1", map[string]any{"n": "1"})
			if !slices.Equal(spy.pushed, tc.want) {
				t.Errorf("pushed %v, want %v: %s", spy.pushed, tc.want, tc.cause)
			}
		})
	}
}

// The credential admission's route view reads the launch's vars under the
// contract the executor's view reports, the mode the view's gates evaluate
// in: an executor holding the exact contract gets 9007199254740993 read from
// n's text, and its walk keeps `past`. A value that contract refuses (a
// repeated key) never enters the view as its raw text.
func TestTheCredentialRouteViewReadsTheLaunchUnderTheExecutorsContract(t *testing.T) {
	wf := enginefixture.CompileBotText(t, routeGateBot)
	walked := func(v model.RouteView) []string {
		var out []string
		for _, s := range model.CallSites(v, nil) {
			if s.Kind == model.SiteFallback && s.NodeID == "pick" {
				out = append(out, s.Name)
			}
		}
		return out
	}
	for _, tc := range []struct {
		name   string
		values delegate.ValueContract
		route  string
	}{
		{"exact contract", delegate.ExactValueContract(), "past"},
		{"legacy contract", delegate.ValueContract{}, "at_most"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec := model.NewClawExecutor(model.NewRegistry(), wf)
			exec.SetVarsUnder(tc.values, nil)
			e := &Engine{workflow: wf, executor: exec}
			view := e.credentialRouteView(map[string]any{"n": "9007199254740993"})
			if view.Values.Exact() != tc.values.Exact() {
				t.Fatalf("the view reports exact=%v, want %v: the executor's contract", view.Values.Exact(), tc.values.Exact())
			}
			if got := walked(view); !slices.Equal(got, []string{tc.route}) {
				t.Errorf("the admission's walk keeps %v, want [%s]: the view's vars are read under the contract its gates evaluate in", got, tc.route)
			}
		})
	}

	exec := model.NewClawExecutor(model.NewRegistry(), wf)
	exec.SetVarsUnder(delegate.ExactValueContract(), nil)
	e := &Engine{workflow: wf, executor: exec}
	view := e.credentialRouteView(map[string]any{"n": `{"a":1,"a":2}`})
	if got, held := view.Vars["n"]; held {
		t.Errorf("the view holds n = %T(%v) for a document the exact contract refuses, want no value: the run refuses it at its start", got, got)
	}
}

// The launch-time walk and the engine's resolveVarsUnder keep the raw value
// on the same failures: ir.ExactReadingRefusal, which launchVarsView reads,
// is the twin of runtime.exactRefusal. Pin the two over a declared-type
// mismatch both contracts share, a fidelity refusal only the exact reading
// makes, and an ended context.
func TestExactReadingRefusalMatchesTheEnginesExactRefusal(t *testing.T) {
	ctx := context.Background()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		raw  any
		vt   ir.VarType
		want bool
	}{
		{"an int var given an empty text", ctx, "", ir.VarInt, false},
		{"a bool var given gibberish", ctx, "maybe", ir.VarBool, false},
		{"a json var holding a repeated key", ctx, `{"a":1,"a":2}`, ir.VarJSON, true},
		{"the context ended", canceled, "1", ir.VarInt, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ir.ResolveVarTextExact(tc.ctx, tc.raw, tc.vt, func(string) string { return "" })
			if err == nil {
				t.Fatal("fixture: ResolveVarTextExact returned no error")
			}
			if got := ir.ExactReadingRefusal(err); got != tc.want {
				t.Errorf("ir.ExactReadingRefusal(%v) = %v, want %v", err, got, tc.want)
			}
			if got := exactRefusal(err); got != tc.want {
				t.Errorf("runtime.exactRefusal(%v) = %v, want %v", err, got, tc.want)
			}
		})
	}
}
