package model

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The witnesses of a model route's `when:` gate under the run's numeric
// contract (ADR-181 P9c): dispatch (the chain resolveChain builds, and the
// backend that serves the node), the admission seams that read that chain
// (EffectiveFallbackBackends) and the route walks (CallSites,
// EffectiveProviders, over the view the executor reports and over the
// pre-flight's dispatch view) decide one gate in one mode, the run's.

// twoPowerFiftyThreePlusOne is 2^53+1: binary64 holds it as 2^53.
const twoPowerFiftyThreePlusOne = json.Number("9007199254740993")

// splitOnTwoPowerFiftyThree is a claw node whose two `fallbacks:` routes
// split on 2^53: `at_most` onto codex (openai) while n <= 2^53, `past` onto
// claude_code on a z.ai credential past it.
func splitOnTwoPowerFiftyThree() (*ir.Workflow, *ir.AgentNode) {
	node := chainAgentNode("pick", delegate.BackendClaw, "", []ir.Fallback{
		{Name: "at_most", Backend: delegate.BackendCodex, Model: "openai/gpt-5.5", When: "vars.n <= 9007199254740992"},
		{Name: "past", Backend: delegate.BackendClaudeCode, Provider: "zai", Model: "claude-opus-5", When: "vars.n > 9007199254740992"},
	})
	node.Model = "openai_compatible/gw/m"
	wf := &ir.Workflow{
		Name:  "split",
		Vars:  map[string]*ir.Var{"n": {Name: "n", Type: ir.VarJSON}},
		Nodes: map[string]ir.Node{"pick": node},
	}
	return wf, node
}

// chainRoutes names the `fallbacks:` routes of the chain dispatch walks.
func chainRoutes(e *ClawExecutor, node ir.Node) []string {
	var out []string
	for _, el := range e.resolveChain(node) {
		if el.Label != "" {
			out = append(out, el.Label)
		}
	}
	return out
}

// walkedRoutes names the `fallbacks:` routes of nodeID a route walk over v
// keeps (CallSites).
func walkedRoutes(v RouteView, nodeID string) []string {
	var out []string
	for _, s := range CallSites(v, nil) {
		if s.Kind == SiteFallback && s.NodeID == nodeID {
			out = append(out, s.Name)
		}
	}
	slices.Sort(out)
	return out
}

// For n = 9007199254740993 an Exact run takes `past` and never `at_most`,
// and every reader of its routes says so: the chain dispatch walks, the
// admission seam reading it, the walk over the view the executor reports,
// the pre-flight's walk over the run's born inputs, and the providers that
// walk attributes. A legacy run reads n as 2^53 and takes `at_most`, as on
// main: its gates evaluate in the legacy mode whichever seam pushed its vars.
func TestARouteGateDecidesUnderTheRunsContractAtEveryReader(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		push     func(e *ClawExecutor)
		route    string
		backend  string
		provider string
		other    string
	}{
		{
			name: "exact run",
			push: func(e *ClawExecutor) {
				e.SetVarsUnder(delegate.ExactValueContract(), map[string]any{"n": twoPowerFiftyThreePlusOne})
			},
			route: "past", backend: delegate.BackendClaudeCode, provider: "zai", other: "openai",
		},
		{
			name: "legacy run pushed its contract",
			push: func(e *ClawExecutor) {
				e.SetVarsUnder(delegate.ValueContract{}, map[string]any{"n": float64(9007199254740992)})
			},
			route: "at_most", backend: delegate.BackendCodex, provider: "openai", other: "zai",
		},
		{
			name: "legacy run pushed no contract",
			push: func(e *ClawExecutor) {
				e.SetVars(map[string]any{"n": float64(9007199254740992)})
			},
			route: "at_most", backend: delegate.BackendCodex, provider: "openai", other: "zai",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf, node := splitOnTwoPowerFiftyThree()
			e := NewClawExecutor(NewRegistry(), wf)
			tc.push(e)
			if got := chainRoutes(e, node); !slices.Equal(got, []string{tc.route}) {
				t.Errorf("dispatch's chain carries %v, want [%s]: the gate evaluates in the run's mode", got, tc.route)
			}
			if got := e.EffectiveFallbackBackends(node); !slices.Equal(got, []string{tc.backend}) {
				t.Errorf("EffectiveFallbackBackends = %v, want [%s]: admission reads the chain dispatch walks", got, tc.backend)
			}
			if got := walkedRoutes(e.CredentialRouteView(wf), "pick"); !slices.Equal(got, []string{tc.route}) {
				t.Errorf("the walk over the executor's view keeps %v, want [%s]: the view carries the contract its vars were read under", got, tc.route)
			}
			res := EffectiveProviders(e.CredentialRouteView(wf), knownForTest)
			if !slices.Contains(res.Providers, tc.provider) || slices.Contains(res.Providers, tc.other) {
				t.Errorf("EffectiveProviders over the executor's view = %v, want %s and no %s", res.Providers, tc.provider, tc.other)
			}
		})
	}

	// The pre-flight's view, built from the run's launch values under its
	// contract, keeps what the Exact run's dispatch keeps: from the born
	// json.Number and from the `--var` text alike.
	wf, _ := splitOnTwoPowerFiftyThree()
	for _, launch := range []any{twoPowerFiftyThreePlusOne, "9007199254740993"} {
		view := RouteViewForDispatchUnder(ctx, ir.ExactValueContract(), wf, ModelOverrides{}, nil, map[string]any{"n": launch})
		if !view.Values.Exact() {
			t.Fatalf("RouteViewForDispatchUnder dropped the exact contract: %+v", view.Values)
		}
		if got := walkedRoutes(view, "pick"); !slices.Equal(got, []string{"past"}) {
			t.Errorf("the pre-flight's walk over n = %T(%v) keeps %v, want [past]: an Exact run reads 9007199254740993 > 9007199254740992", launch, launch, got)
		}
		res := EffectiveProviders(view, knownForTest)
		if !slices.Contains(res.Providers, "zai") || slices.Contains(res.Providers, "openai") {
			t.Errorf("EffectiveProviders over the pre-flight's view of n = %T(%v) = %v, want zai and no openai", launch, launch, res.Providers)
		}
	}
	// The legacy view of the same text is the binary64 answer, as on main.
	legacy := RouteViewForDispatch(wf, ModelOverrides{}, nil, map[string]any{"n": "9007199254740993"})
	if got := walkedRoutes(legacy, "pick"); !slices.Equal(got, []string{"at_most"}) {
		t.Errorf("the legacy pre-flight's walk keeps %v, want [at_most]: binary64 reads 9007199254740993 as 2^53", got)
	}
}

// A gate on an Exact run's number is ACTIVE when it holds: the exact mode
// compares the json.Number its vars hold. The legacy mode cannot compare a
// json.Number, and dispatch reads that error as an inactive route — the
// reading an Exact run's gate had before its contract was pushed with its
// vars.
func TestAnExactRunsGateIsActiveWhenItHolds(t *testing.T) {
	t.Parallel()
	node := chainAgentNode("pick", delegate.BackendClaw, "", []ir.Fallback{
		{Name: "exactly", Backend: delegate.BackendClaudeCode, Model: "claude-opus-5", When: "vars.n == 9007199254740993"},
	})
	wf := &ir.Workflow{Name: "eq", Vars: map[string]*ir.Var{"n": {Name: "n", Type: ir.VarJSON}}, Nodes: map[string]ir.Node{"pick": node}}

	exact := NewClawExecutor(NewRegistry(), wf)
	exact.SetVarsUnder(delegate.ExactValueContract(), map[string]any{"n": twoPowerFiftyThreePlusOne})
	if got := chainRoutes(exact, node); !slices.Equal(got, []string{"exactly"}) {
		t.Errorf("an Exact run's chain carries %v, want [exactly]: 9007199254740993 == 9007199254740993", got)
	}
	if got := walkedRoutes(exact.CredentialRouteView(wf), "pick"); !slices.Equal(got, []string{"exactly"}) {
		t.Errorf("the walk over an Exact run's view keeps %v, want [exactly]", got)
	}

	unpushed := NewClawExecutor(NewRegistry(), wf)
	unpushed.SetVars(map[string]any{"n": twoPowerFiftyThreePlusOne})
	if got := chainRoutes(unpushed, node); len(got) != 0 {
		t.Errorf("the legacy mode's chain carries %v over a json.Number, want none: its comparison errors and dispatch deactivates the route", got)
	}
}

// unavailableRoute stands for the node's own route as a dispatch meets it in
// a legacy run: unavailable (delegate.ErrModelUnavailable, a default `on:`
// trigger), so the dispatch walks on to a `fallbacks:` route. An Exact run's
// task on claude_code is refused typed before it reaches it.
func unavailableRoute() delegate.Backend {
	return &refusingBackend{err: &delegate.ErrModelUnavailable{Provider: delegate.BackendClaudeCode, Model: "claude-sonnet-4-6"}}
}

// carryingBackend stands for a backend that carries an Exact run's values
// (claw's two paths): it serves every task and counts them.
type carryingBackend struct{ calls int }

func (b *carryingBackend) Execute(_ context.Context, _ delegate.Task) (delegate.Result, error) {
	b.calls++
	return delegate.Result{Output: map[string]any{"ok": true}}, nil
}

func (*carryingBackend) CarriesExactValues() bool { return true }

// gateDispatchWorkflow is the split of splitOnTwoPowerFiftyThree as a
// dispatch can run it: the node's own route on claude_code — an Exact run's
// task is refused there typed, a legacy run's answers unavailable — and each
// `fallbacks:` route on a backend that carries an Exact run's values, so the
// node is served by the route its `when:` gate keeps.
func gateDispatchWorkflow() (*ir.Workflow, *ir.AgentNode) {
	node := chainAgentNode("pick", delegate.BackendClaudeCode, "", []ir.Fallback{
		{Name: "at_most", Backend: delegate.BackendClaw, Model: "openai/gpt-5.5", When: "vars.n <= 9007199254740992"},
		{Name: "past", Backend: delegate.BackendCodex, Model: "openai/gpt-5.5", When: "vars.n > 9007199254740992"},
	})
	node.Model = "anthropic/claude-sonnet-4-6"
	wf := &ir.Workflow{
		Name:    "dispatch",
		Prompts: map[string]*ir.Prompt{},
		Schemas: map[string]*ir.Schema{},
		Vars:    map[string]*ir.Var{"n": {Name: "n", Type: ir.VarJSON}},
		Nodes:   map[string]ir.Node{"pick": node},
	}
	return wf, node
}

// gateDispatchExecutor is the executor of gateDispatchWorkflow with each
// backend standing for its route: the node's own answers, a fallback route's
// serves and counts.
func gateDispatchExecutor(t *testing.T) (*ClawExecutor, *ir.AgentNode, *carryingBackend, *carryingBackend) {
	t.Helper()
	wf, node := gateDispatchWorkflow()
	exec := newTestClawExecutor(NewRegistry(), wf, WithRetryPolicy(RetryPolicy{MaxAttempts: 1, BackoffBase: time.Millisecond}))
	atMost, past := &carryingBackend{}, &carryingBackend{}
	exec.backendRegistry.Register(delegate.BackendClaudeCode, unavailableRoute())
	exec.backendRegistry.Register(delegate.BackendClaw, atMost)
	exec.backendRegistry.Register(delegate.BackendCodex, past)
	return exec, node, atMost, past
}

// TestTheDispatchServesTheRouteItsGateKeepsUnderTheRunsContract is the gate
// read where it spends: the node's dispatch walks the chain resolveChain
// builds, so the backend that serves the node is the one its kept route
// names. For n = 9007199254740993 an Exact run is served by `past` (codex)
// and a legacy run, reading n as 2^53, by `at_most` (claw).
func TestTheDispatchServesTheRouteItsGateKeepsUnderTheRunsContract(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		format store.ValueFormat
		values delegate.ValueContract
		n      any
		served string
	}{
		{name: "exact run", format: store.ExactValueFormat, values: delegate.ExactValueContract(), n: twoPowerFiftyThreePlusOne, served: "past"},
		{name: "legacy run", format: store.LegacyValueFormat, values: delegate.ValueContract{}, n: float64(9007199254740992), served: "at_most"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec, node, atMost, past := gateDispatchExecutor(t)
			exec.SetVarsUnder(tc.values, map[string]any{"n": tc.n})
			out, err := exec.Execute(exactRunContext(t, "run-gate-dispatch", tc.format), node, map[string]any{})
			if err != nil {
				t.Fatalf("the node is not served: %v", err)
			}
			if got := out["_served_by"]; got != tc.served {
				t.Errorf("the node is served by route %v, want %q: the dispatch walks the chain the gate builds in the run's mode", got, tc.served)
			}
			for route, calls := range map[string]int{"at_most": atMost.calls, "past": past.calls} {
				want := 0
				if route == tc.served {
					want = 1
				}
				if calls != want {
					t.Errorf("route %q's backend was handed %d task(s), want %d", route, calls, want)
				}
			}
		})
	}
}

// An Exact run's vars pushed without their contract are read by the gate in
// the legacy mode, which cannot compare the json.Number they hold: both
// routes deactivate, and the node fails on the refusal its own claude_code
// route answered where `past` would have served it. That is the reading an
// Exact run's gate had before the engine pushed the contract with the vars.
func TestAnExactRunsNodeFailsOnItsOwnRouteWhenItsGateReadsTheLegacyMode(t *testing.T) {
	t.Parallel()
	exec, node, atMost, past := gateDispatchExecutor(t)
	exec.SetVars(map[string]any{"n": twoPowerFiftyThreePlusOne})
	_, err := exec.Execute(exactRunContext(t, "run-gate-dispatch", store.ExactValueFormat), node, map[string]any{})
	var unsupported *delegate.ErrCapabilityUnsupported
	if !errors.As(err, &unsupported) || unsupported.Capability != delegate.CapabilityExactValues || unsupported.Backend != delegate.BackendClaudeCode {
		t.Fatalf("the Exact run's node answered %v, want the typed refusal of its own claude_code route", err)
	}
	if atMost.calls != 0 || past.calls != 0 {
		t.Errorf("the fallback routes' backends were handed %d and %d task(s), want none: the legacy mode reads both gates as inactive", atMost.calls, past.calls)
	}
}
