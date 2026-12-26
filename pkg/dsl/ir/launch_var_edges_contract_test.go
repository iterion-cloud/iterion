package ir

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/expr"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// bigPick guards `a` with the 2^53 comparison and falls back to `b`: the
// branch an Exact run takes for big = 9007199254740993, where binary64
// rounds big to 2^53 and takes the fallback.
func bigPick(vt VarType) *Workflow {
	return pickGraph(RouterCondition, map[string]*Var{"big": varDecl("big", vt, nil)},
		whenEdge("pick", "a", "vars.big > 9007199254740992"),
		&Edge{From: "pick", To: "b"},
	)
}

// The launch-time walk reads a run's vars under the run's own contract: an
// Exact run's walk keeps the edge its crossing takes and drops the fallback
// it pre-empts, where a legacy run's walk keeps the binary64 answer — the
// edge dropped, the fallback standing. Each launch shape counts: the text a
// `--var` carries, read as a `json` or an `int` var, and the json.Number an
// Exact run's born inputs hold.
func TestLaunchVarEdgeFilterReadsTheRunsContract(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		vt     VarType
		launch any
	}{
		{"json var from launch text", VarJSON, "9007199254740993"},
		{"int var from launch text", VarInt, "9007199254740993"},
		{"json var from a born input", VarJSON, json.Number("9007199254740993")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wf := bigPick(tc.vt)
			launch := map[string]any{"big": tc.launch}
			if got := droppedEdges(wf, wf.LaunchVarEdgeFilterUnder(ctx, ExactValueContract(), launch)); !sameStrings(got, []string{"b"}) {
				t.Errorf("under the exact contract the walk drops %v, want [b]: the run's crossing takes `a` (9007199254740993 > 9007199254740992), so the fallback is no path of it", got)
			}
			if tc.vt == VarJSON && tc.launch == json.Number("9007199254740993") {
				// A legacy run never reads a born json.Number: its evaluator
				// cannot compare one, so the walk decides nothing there.
				if got := droppedEdges(wf, wf.LaunchVarEdgeFilter(launch)); got != nil {
					t.Errorf("the legacy walk drops %v over a json.Number, want nothing: its evaluator refuses the comparison", got)
				}
				return
			}
			if got := droppedEdges(wf, wf.LaunchVarEdgeFilter(launch)); !sameStrings(got, []string{"a"}) {
				t.Errorf("the legacy walk drops %v, want [a]: binary64 reads 9007199254740993 as 2^53, so a legacy run takes the fallback", got)
			}
		})
	}
}

// What the exact contract cannot decide stays standing: arithmetic it refuses
// (0.1 is no binary64 value, so `n * 0.1` is inexact and the run's crossing
// fails), and a document its reading refuses (a repeated key, which the run
// refuses at its start). The legacy contract decides both, as a legacy run
// does.
func TestLaunchVarEdgeFilterUnderTheExactContractDecidesOnlyWhatTheRunDecides(t *testing.T) {
	ctx := context.Background()
	inexact := pickGraph(RouterCondition, map[string]*Var{"n": varDecl("n", VarJSON, nil)},
		whenEdge("pick", "a", "vars.n * 0.1 > 5"),
		&Edge{From: "pick", To: "b"},
	)
	launch := map[string]any{"n": "7"}
	if got := droppedEdges(inexact, inexact.LaunchVarEdgeFilterUnder(ctx, ExactValueContract(), launch)); got != nil {
		t.Errorf("the exact walk drops %v over arithmetic the run's crossing refuses, want nothing", got)
	}
	if got := droppedEdges(inexact, inexact.LaunchVarEdgeFilter(launch)); !sameStrings(got, []string{"a"}) {
		t.Errorf("the legacy walk drops %v, want [a]: 7 * 0.1 > 5 is false in binary64", got)
	}

	repeated := pickGraph(RouterCondition, map[string]*Var{"cfg": varDecl("cfg", VarJSON, nil)},
		whenEdge("pick", "a", "vars.cfg.mode == 'fast'"),
		&Edge{From: "pick", To: "b"},
	)
	doc := map[string]any{"cfg": `{"mode":"slow","mode":"fast"}`}
	if got := droppedEdges(repeated, repeated.LaunchVarEdgeFilterUnder(ctx, ExactValueContract(), doc)); got != nil {
		t.Errorf("the exact walk drops %v over a document the run refuses, want nothing", got)
	}
	if got := droppedEdges(repeated, repeated.LaunchVarEdgeFilter(doc)); !sameStrings(got, []string{"b"}) {
		t.Errorf("the legacy walk drops %v, want [b]: encoding/json keeps the last repeated key", got)
	}
}

// A declared-type mismatch is no exact refusal: the run keeps the raw expanded
// value (resolveVarsUnder) and its crossing evaluates the gate on that raw
// value. The exact walk reads the same raw value — kept, late — so it drops
// the fallback the guard pre-empts; omitting the var on any exact error left
// every edge standing.
func TestLaunchVarEdgeFilterUnderExactKeepsACoercionFailuresRawValue(t *testing.T) {
	ctx := context.Background()
	wf := pickGraph(RouterCondition, map[string]*Var{"n": varDecl("n", VarInt, nil)},
		whenEdge("pick", "a", "vars.n != 0"),
		&Edge{From: "pick", To: "b"},
	)
	launch := map[string]any{"n": ""}

	view, late := LaunchVarsViewUnder(ctx, ExactValueContract(), wf, launch)
	if got, ok := view["n"]; !ok || got != "" || !late["n"] {
		t.Fatalf("exact view of a failed coercion = %v, late=%v; want the raw value \"\" kept and late", view, late)
	}
	if holds, decided := DecideOnLaunchVars(expr.MustParse("vars.n != 0"), view, ExactValueContract()); !decided || !holds {
		t.Fatalf("exact evaluation of vars.n != 0 on the raw value: holds=%v decided=%v, want a decided true", holds, decided)
	}
	if got := droppedEdges(wf, wf.LaunchVarEdgeFilterUnder(ctx, ExactValueContract(), launch)); !sameStrings(got, []string{"b"}) {
		t.Errorf("under the exact contract the walk drops %v, want [b]: the run keeps the raw value and takes the guarded edge, pre-empting the fallback", got)
	}
	if got := droppedEdges(wf, wf.LaunchVarEdgeFilter(launch)); !sameStrings(got, []string{"b"}) {
		t.Errorf("the legacy walk drops %v, want [b]: both contracts keep a coercion failure's raw value", got)
	}
}

// DecideOnLaunchVars evaluates in the contract's numeric mode, the mode the
// run's crossing takes: a json.Number the legacy evaluator cannot compare is
// decided under the exact contract.
func TestDecideOnLaunchVarsTakesTheContractsMode(t *testing.T) {
	ast := expr.MustParse("vars.big > 9007199254740992")
	view := map[string]any{"big": json.Number("9007199254740993")}
	if holds, decided := DecideOnLaunchVars(ast, view, ExactValueContract()); !decided || !holds {
		t.Errorf("exact: holds=%v decided=%v, want a decided true", holds, decided)
	}
	if _, decided := DecideOnLaunchVars(ast, view, ValueContract{}); decided {
		t.Error("legacy: decided a comparison its evaluator refuses on a json.Number")
	}
}

// RunValueContract reads the format the context binds for the run: exact for
// format 2, legacy for format 1 and for a context binding none, and a
// context bound to another run is refused rather than read as legacy.
func TestRunValueContractReadsTheBoundFormat(t *testing.T) {
	ctx := context.Background()
	if c, err := RunValueContract(ctx, "r1"); err != nil || c.Exact() {
		t.Fatalf("unbound: %v, %v, want legacy", c, err)
	}
	for _, tc := range []struct {
		format store.ValueFormat
		exact  bool
	}{{store.LegacyValueFormat, false}, {store.ExactValueFormat, true}} {
		bound, err := store.WithRunValueFormat(ctx, store.RunValueFormat{RunID: "r1", Format: tc.format})
		if err != nil {
			t.Fatal(err)
		}
		c, err := RunValueContract(bound, "r1")
		if err != nil || c.Exact() != tc.exact {
			t.Errorf("format %d: exact=%v err=%v, want exact=%v", tc.format, c.Exact(), err, tc.exact)
		}
		if _, err := RunValueContract(bound, "r2"); err == nil {
			t.Errorf("format %d: a context bound to r1 read for r2, want store.ErrValueFormatChanged", tc.format)
		}
	}
}
