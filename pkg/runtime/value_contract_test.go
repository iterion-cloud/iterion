package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/expr"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/valuecodec"
)

// boundFormat is a context that binds runID to format, as the read door and
// a birth's invocation do.
func boundFormat(t *testing.T, runID string, format store.ValueFormat) context.Context {
	t.Helper()
	ctx, err := store.WithRunValueFormat(context.Background(), store.RunValueFormat{RunID: runID, Format: format})
	if err != nil {
		t.Fatal(err)
	}
	return ctx
}

// numericVarsWorkflow declares one var of each numeric reading: a `json`
// document, an `int`, a `float`.
func numericVarsWorkflow() *ir.Workflow {
	return &ir.Workflow{
		Name:    "numeric_vars",
		Entry:   "done",
		Nodes:   map[string]ir.Node{"done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}}},
		Schemas: map[string]*ir.Schema{},
		Prompts: map[string]*ir.Prompt{},
		Loops:   map[string]*ir.Loop{},
		Vars: map[string]*ir.Var{
			"doc":   {Name: "doc", Type: ir.VarJSON, HasDefault: true, Default: `{"n": 9007199254740993, "f": 1.10}`},
			"count": {Name: "count", Type: ir.VarInt},
			"ratio": {Name: "ratio", Type: ir.VarFloat},
		},
	}
}

// TestRunValueContractFollowsTheBoundFormat: the contract is the bound
// format's, a context that binds no run reads legacy, and a context bound to
// another run is refused.
func TestRunValueContractFollowsTheBoundFormat(t *testing.T) {
	for _, tc := range []struct {
		ctx   context.Context
		exact bool
	}{
		{boundFormat(t, "r", store.ExactValueFormat), true},
		{boundFormat(t, "r", store.LegacyValueFormat), false},
		{context.Background(), false},
	} {
		got, err := runValueContract(tc.ctx, "r")
		if err != nil || got.exact != tc.exact || got.numericMode() != map[bool]expr.NumericMode{true: expr.ExactNumeric, false: expr.LegacyNumeric}[tc.exact] {
			t.Fatalf("runValueContract = %+v, %v; want exact=%v", got, err, tc.exact)
		}
	}
	if _, err := runValueContract(boundFormat(t, "other", store.ExactValueFormat), "r"); !errors.Is(err, store.ErrValueFormatChanged) {
		t.Fatalf("a context bound to another run = %v, want ErrValueFormatChanged", err)
	}
}

// TestStartRunStateReadsVarsUnderTheRunsContract: an execution's state
// carries the contract of its run's bound format, and its vars read under
// it — a `json` var's 2^53+1 stays a lexeme under the exact contract and
// widens to binary64 under the legacy one. A context binding another format
// than the run records is refused, so an Exact run never reads legacy.
func TestStartRunStateReadsVarsUnderTheRunsContract(t *testing.T) {
	e := New(numericVarsWorkflow(), nil, nil, WithLogger(iterlog.Nop()))
	inputs := map[string]any{"count": "9007199254740993", "ratio": "0.1"}
	for _, tc := range []struct {
		format store.ValueFormat
		n      any
		f      any
	}{
		{store.ExactValueFormat, json.Number("9007199254740993"), json.Number("1.10")},
		{store.LegacyValueFormat, float64(9007199254740992), float64(1.1)},
	} {
		rs, err := e.startRunState(boundFormat(t, "r", tc.format), &store.Run{ID: "r", FormatVersion: int(tc.format)}, inputs)
		if err != nil {
			t.Fatalf("format %d: %v", tc.format, err)
		}
		if rs.values.exact != (tc.format == store.ExactValueFormat) {
			t.Fatalf("format %d: contract exact=%v", tc.format, rs.values.exact)
		}
		doc, _ := rs.vars["doc"].(map[string]any)
		if doc["n"] != tc.n || doc["f"] != tc.f {
			t.Fatalf("format %d: doc = %#v, want n=%#v f=%#v", tc.format, rs.vars["doc"], tc.n, tc.f)
		}
		// The declared `int` keeps its integer and the declared `float` is
		// binary64 under both contracts.
		if rs.vars["count"] != int64(9007199254740993) || rs.vars["ratio"] != float64(0.1) {
			t.Fatalf("format %d: count=%#v ratio=%#v", tc.format, rs.vars["count"], rs.vars["ratio"])
		}
	}
	if _, err := e.startRunState(context.Background(), &store.Run{ID: "r", FormatVersion: int(store.ExactValueFormat)}, inputs); !errors.Is(err, store.ErrValueFormatChanged) {
		t.Fatalf("an Exact run on an unbound context = %v, want ErrValueFormatChanged", err)
	}
}

// TestExactVarReadingRefusesWhatItCannotHold: under the exact contract a var
// whose text the exact reading refuses (a repeated key) refuses the run,
// typed, instead of starting it on the raw text; a declared-type mismatch
// keeps the raw value under both contracts, and the legacy reading keeps its
// last-key-wins decode.
func TestExactVarReadingRefusesWhatItCannotHold(t *testing.T) {
	e := New(numericVarsWorkflow(), nil, nil, WithLogger(iterlog.Nop()))
	dup := map[string]any{"doc": `{"n": 1, "n": 2}`}
	if _, err := e.resolveVarsUnder(context.Background(), valueContract{exact: true}, dup, iterlog.Nop()); !errors.Is(err, ErrExactValueRefused) || !errors.Is(err, valuecodec.ErrInvalidJSON) {
		t.Fatalf("exact reading of a repeated key = %v, want ErrExactValueRefused wrapping valuecodec.ErrInvalidJSON", err)
	}
	legacy, err := e.resolveVarsUnder(context.Background(), valueContract{}, dup, iterlog.Nop())
	if err != nil || !reflect.DeepEqual(legacy["doc"], map[string]any{"n": float64(2)}) {
		t.Fatalf("legacy reading of a repeated key = %#v, %v; want the last key", legacy["doc"], err)
	}
	for _, values := range []valueContract{{exact: true}, {}} {
		got, err := e.resolveVarsUnder(context.Background(), values, map[string]any{"count": "abc"}, iterlog.Nop())
		if err != nil || got["count"] != "abc" {
			t.Fatalf("exact=%v: a type mismatch = %#v, %v; want the raw value", values.exact, got["count"], err)
		}
	}
}

// TestExactRefusalOfAReplacedDefaultDoesNotCount: a default the exact
// reading refuses refuses the run only when the run reads it; a launch value
// that replaces it is the var's only reading.
func TestExactRefusalOfAReplacedDefaultDoesNotCount(t *testing.T) {
	wf := numericVarsWorkflow()
	wf.Vars["doc"].Default = `{"n": 1, "n": 2}`
	e := New(wf, nil, nil, WithLogger(iterlog.Nop()))
	exact := valueContract{exact: true}
	if _, err := e.resolveVarsUnder(context.Background(), exact, nil, iterlog.Nop()); !errors.Is(err, ErrExactValueRefused) {
		t.Fatalf("exact reading of a refused default = %v, want ErrExactValueRefused", err)
	}
	got, err := e.resolveVarsUnder(context.Background(), exact, map[string]any{"doc": `{"n": 3}`}, iterlog.Nop())
	if err != nil || !reflect.DeepEqual(got["doc"], map[string]any{"n": json.Number("3")}) {
		t.Fatalf("exact reading of a replaced default = %#v, %v; want the launch value", got["doc"], err)
	}
	if _, err := e.resolveVarsUnder(context.Background(), exact, map[string]any{"doc": `{"m": 1, "m": 2}`}, iterlog.Nop()); !errors.Is(err, ErrExactValueRefused) || !strings.Contains(err.Error(), "launch value") {
		t.Fatalf("exact reading of a refused launch value = %v, want its own refusal", err)
	}
}

// TestExactRunRefusesAVarItCannotHoldAndFailsIt: the refusal of a var
// reaches the run's start, which fails the run with the typed cause before
// any node runs.
func TestExactRunRefusesAVarItCannotHoldAndFailsIt(t *testing.T) {
	s := tmpStore(t)
	e := New(numericVarsWorkflow(), s, newStubExecutor(), WithLogger(iterlog.Nop()))
	if _, err := store.CreateRunWithValueFormat(t.Context(), s, store.RunCreateSpec{ID: "dup", WorkflowName: "numeric_vars", Format: store.ExactValueFormat}); err != nil {
		t.Fatalf("fixture: a format-2 run: %v", err)
	}
	bound, run, err := store.LoadRunWithValueFormat(t.Context(), s, "dup")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.runInitState(bound, run, map[string]any{"doc": `{"n": 1, "n": 2}`}); !errors.Is(err, ErrExactValueRefused) {
		t.Fatalf("runInitState = %v, want ErrExactValueRefused", err)
	}
	_, stored, err := store.LoadRunWithValueFormat(bound, s, "dup")
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != store.RunStatusFailed {
		t.Fatalf("the refused run reads %s, want failed", stored.Status)
	}
}

// TestValueContractReadsCollectionsAnswersAndCapsExactly holds each site the
// contract serves besides the expressions and the vars: a fan-out or foreach
// collection given as JSON text, a `json` human answer, a loop cap.
func TestValueContractReadsCollectionsAnswersAndCapsExactly(t *testing.T) {
	ctx := context.Background()
	exact, legacy := valueContract{exact: true}, valueContract{}

	arr, err := exact.array(ctx, `[9007199254740993, 1.10]`, "foreach", "r", "o")
	if err != nil || !reflect.DeepEqual(arr, []any{json.Number("9007199254740993"), json.Number("1.10")}) {
		t.Fatalf("exact collection = %#v, %v", arr, err)
	}
	if arr, err = legacy.array(ctx, `[9007199254740993, 1.10]`, "foreach", "r", "o"); err != nil || !reflect.DeepEqual(arr, []any{float64(9007199254740992), 1.1}) {
		t.Fatalf("legacy collection = %#v, %v", arr, err)
	}
	// The exact reading refuses, typed, only the JSON text it cannot hold;
	// a shape the legacy reading refuses too is refused as it is there.
	for _, text := range []string{`[{"a":1,"a":2}]`, `["\ud800"]`} {
		if _, err := exact.array(ctx, text, "foreach", "r", "o"); !errors.Is(err, ErrExactValueRefused) {
			t.Fatalf("exact collection %s = %v, want ErrExactValueRefused", text, err)
		}
	}
	for _, text := range []string{`{"a":1}`, `not json`} {
		_, err := exact.array(ctx, text, "foreach", "r", "o")
		_, legacyErr := legacy.array(ctx, text, "foreach", "r", "o")
		if err == nil || legacyErr == nil || errors.Is(err, ErrExactValueRefused) {
			t.Fatalf("collection %s: exact %v, legacy %v; want both refused, neither as ErrExactValueRefused", text, err, legacyErr)
		}
	}
	// JSON null is the empty collection under both contracts.
	for _, c := range []valueContract{exact, legacy} {
		if arr, err := c.array(ctx, ` null `, "foreach", "r", "o"); err != nil || len(arr) != 0 {
			t.Fatalf("exact=%v collection null = %#v, %v; want empty", c.exact, arr, err)
		}
	}

	v, ok, err := exact.answerValue(ctx, "m", "9007199254740993", ir.FieldTypeJSON)
	if err != nil || !ok || v != json.Number("9007199254740993") {
		t.Fatalf("exact answer = %#v %v %v", v, ok, err)
	}
	if v, ok, err = legacy.answerValue(ctx, "m", "9007199254740993", ir.FieldTypeJSON); err != nil || !ok || v != float64(9007199254740992) {
		t.Fatalf("legacy answer = %#v %v %v", v, ok, err)
	}
	if _, _, err := exact.answerValue(ctx, "m", `{"k":1,"k":2}`, ir.FieldTypeJSON); !errors.Is(err, ErrExactValueRefused) {
		t.Fatalf("exact answer with a repeated key = %v, want ErrExactValueRefused", err)
	}
	if v, ok, err := exact.answerValue(ctx, "m", "not json", ir.FieldTypeJSON); err != nil || ok || v != nil {
		t.Fatalf("exact answer that is no JSON = %#v %v %v, want the raw text kept", v, ok, err)
	}

	for _, cap := range []json.Number{"9007199254740993.5", "1.5", "9223372036854775808"} {
		if _, err := exact.loopCap(ctx, cap); !errors.Is(err, ErrExactValueRefused) {
			t.Fatalf("exact cap %s = %v, want ErrExactValueRefused", cap, err)
		}
	}
	if n, err := exact.loopCap(ctx, json.Number("3.0")); err != nil || n != 3 {
		t.Fatalf("exact cap 3.0 = %d, %v", n, err)
	}
	if n, err := legacy.loopCap(ctx, json.Number("9007199254740993.5")); err != nil || n != 9007199254740994 {
		t.Fatalf("legacy cap 9007199254740993.5 = %d, %v; want the binary64 reading it always had", n, err)
	}
}

// TestFanOutBranchInheritsTheValueContract: a branch evaluates its
// expressions under its run's contract, not the zero (legacy) one.
func TestFanOutBranchInheritsTheValueContract(t *testing.T) {
	parent := New(numericVarsWorkflow(), nil, nil).newRunState("r", nil)
	parent.values = valueContract{exact: true}
	branch := newBranchRunState(parent, nil, &branchResult{})
	if !branch.values.exact {
		t.Fatal("a fan-out branch of an Exact run reads under the legacy contract")
	}
	if got := New(numericVarsWorkflow(), nil, nil).exprContext(branch, nil).NumericMode; got != expr.ExactNumeric {
		t.Fatalf("the branch's expressions evaluate in mode %d, want ExactNumeric", got)
	}
}
