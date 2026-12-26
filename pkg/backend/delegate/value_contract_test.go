package delegate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// The backend value contract (ADR-181 P9b) at the delegate seam: its
// derivation from the bound format, the exact task frame that is the
// sandbox's capability marker, and the reading of a runner's result.

const exactFixtureObject = `{"big":9007199254740993,"dec":1.10,"tool":{"input":{"n":9007199254740993,"d":1.10}}}`

func requireLexeme(t *testing.T, got any, want string, where string) {
	t.Helper()
	if n, ok := got.(json.Number); !ok || string(n) != want {
		t.Fatalf("%s = %T(%v), want the lexeme %s", where, got, got, want)
	}
}

func TestRunValueContractReadsTheBoundFormat(t *testing.T) {
	ctx := context.Background()
	if c, err := RunValueContract(ctx, "r"); err != nil || c.Exact() {
		t.Fatalf("an unbound context reads %v (%v), want legacy", c, err)
	}
	for _, tc := range []struct {
		format store.ValueFormat
		exact  bool
	}{{store.LegacyValueFormat, false}, {store.ExactValueFormat, true}} {
		bound, err := store.WithRunValueFormat(ctx, store.RunValueFormat{RunID: "r", Format: tc.format})
		if err != nil {
			t.Fatal(err)
		}
		c, err := RunValueContract(bound, "r")
		if err != nil || c.Exact() != tc.exact {
			t.Fatalf("format %d reads %v (%v), want exact=%t", tc.format, c, err, tc.exact)
		}
		if _, err := RunValueContract(bound, "another"); !errors.Is(err, store.ErrValueFormatChanged) {
			t.Fatalf("a context bound to run r read for another run: %v, want store.ErrValueFormatChanged", err)
		}
	}
}

func TestDecodeObjectKeepsTheLegacyReadingAndTheExactLexemes(t *testing.T) {
	ctx := context.Background()
	legacy, ok, err := ValueContract{}.DecodeObject(ctx, []byte(exactFixtureObject))
	if err != nil || !ok {
		t.Fatalf("legacy: %v %v", ok, err)
	}
	if got := legacy["big"]; got != float64(9007199254740992) {
		t.Fatalf("the legacy reading is binary64, got %T(%v)", got, got)
	}
	exact, ok, err := ExactValueContract().DecodeObject(ctx, []byte(exactFixtureObject))
	if err != nil || !ok {
		t.Fatalf("exact: %v %v", ok, err)
	}
	requireLexeme(t, exact["big"], "9007199254740993", "big")
	requireLexeme(t, exact["dec"], "1.10", "dec")
	nested := exact["tool"].(map[string]any)["input"].(map[string]any)
	requireLexeme(t, nested["n"], "9007199254740993", "tool.input.n")

	// JSON of another kind is no object under either contract, even one the
	// exact reading could not hold: the caller keeps its own answer for it.
	for _, text := range []string{"not json", "[1,2]", `"s"`, "42", `[{"a":1,"a":2}]`, "\"a\xffb\"", `["\ud800"]`, " true"} {
		for _, c := range []ValueContract{{}, ExactValueContract()} {
			if _, ok, err := c.DecodeObject(ctx, []byte(text)); ok || err != nil {
				t.Errorf("%s reads %q as an object (ok=%t, err=%v), want no object and no refusal", c, text, ok, err)
			}
		}
	}
	if m, ok, err := ExactValueContract().DecodeObject(ctx, []byte("null")); m != nil || !ok || err != nil {
		t.Errorf("exact null = %v %t %v, want the legacy (nil, true)", m, ok, err)
	}
	// JSON the legacy reading accepts and the exact one cannot hold.
	for _, text := range []string{`{"a":1,"a":2}`, "{\"a\":\"\xff\"}", `{"a":"\ud800"}`} {
		if _, ok, err := (ValueContract{}).DecodeObject(ctx, []byte(text)); !ok || err != nil {
			t.Errorf("legacy refuses %q (%t, %v): the legacy reading must not move", text, ok, err)
		}
		if _, _, err := ExactValueContract().DecodeObject(ctx, []byte(text)); !errors.Is(err, ErrExactValueRefused) {
			t.Errorf("exact reads %q with %v, want ErrExactValueRefused", text, err)
		}
	}
}

// An exact task crosses as the exact task frame; a legacy task as the plain
// object it always was, byte for byte.
func TestIOTaskCrossesInTheExactTaskFrame(t *testing.T) {
	task := IOTask{NodeID: "n", UserPrompt: "go", Model: "test/m"}
	type object IOTask
	plain, err := json.Marshal(object(task))
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(legacy, plain) {
		t.Fatalf("a legacy task crosses as %s, want the plain object %s", legacy, plain)
	}

	task.Values = ExactValueContract()
	framed, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(framed, []byte(`["`+ExactTaskFrame+`",`)) {
		t.Fatalf("an exact task crosses as %s, want the exact task frame", framed)
	}
	var back IOTask
	if err := json.Unmarshal(framed, &back); err != nil {
		t.Fatalf("a runner that knows the frame cannot read it: %v", err)
	}
	if !back.Values.Exact() || back.NodeID != "n" || back.UserPrompt != "go" {
		t.Fatalf("the frame read back as %+v", back)
	}
	if got := FromIOTask(back).Values; !got.Exact() {
		t.Fatalf("FromIOTask dropped the contract: %v", got)
	}

	// A runner that predates the frame decodes the task into an IOTask with
	// no frame reader: it refuses the array, so it never runs the task.
	type predatingIOTask IOTask
	var old predatingIOTask
	if err := json.Unmarshal(framed, &old); err == nil {
		t.Fatalf("a runner that predates the frame decoded it as %+v: the marker does not fail closed", old)
	}

	var plainBack IOTask
	plainBack.Values = ExactValueContract()
	if err := json.Unmarshal(legacy, &plainBack); err != nil || plainBack.Values.Exact() {
		t.Fatalf("a plain task object read back as %v (%v), want legacy", plainBack.Values, err)
	}
	for _, bad := range []string{`["iterion.exact-task/2",{}]`, `["` + ExactTaskFrame + `"]`, `[1,{}]`} {
		if err := json.Unmarshal([]byte(bad), &plainBack); err == nil {
			t.Errorf("the frame %s was read", bad)
		}
	}
}

// A task frame's version tag names the contract before the frame's shape or
// body decodes: a malformed frame of the exact version carries the exact
// contract so the runner's refusal announces it, and any other frame carries
// none.
func TestIOTaskReadsTheContractOffTheFrameVersionTag(t *testing.T) {
	for _, tc := range []struct {
		name  string
		raw   string
		exact bool
	}{
		{"exact frame whose body does not decode", `["` + ExactTaskFrame + `",{"node_id":123}]`, true},
		{"exact frame without its body", `["` + ExactTaskFrame + `"]`, true},
		{"exact frame with extra elements", `["` + ExactTaskFrame + `",{},1]`, true},
		{"frame of another version", `["iterion.exact-task/2",{}]`, false},
		{"frame whose version is not a string", `[1,{}]`, false},
		{"empty frame", `[]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got IOTask
			if err := json.Unmarshal([]byte(tc.raw), &got); err == nil {
				t.Fatalf("the frame %s was read", tc.raw)
			}
			if got.Values.Exact() != tc.exact {
				t.Fatalf("the refused frame %s read %v, want exact=%t", tc.raw, got.Values, tc.exact)
			}
		})
	}
}

func TestDecodeIOResultReadsAnExactOutputAndAnnouncement(t *testing.T) {
	ctx := context.Background()
	res := ToIOResult(Result{Output: map[string]any{
		"big": json.Number("9007199254740993"), "dec": json.Number("1.10"),
	}, Values: ExactValueContract(), Tokens: 7})
	data, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"big":9007199254740993`) || !strings.Contains(string(data), `"value_format":2`) {
		t.Fatalf("the runner's result crosses as %s", data)
	}
	exact, err := DecodeIOResult(ctx, data, ExactValueContract())
	if err != nil {
		t.Fatal(err)
	}
	requireLexeme(t, exact.Output["big"], "9007199254740993", "big")
	requireLexeme(t, exact.Output["dec"], "1.10", "dec")
	if !exact.AnnouncesExactValues() || exact.Tokens != 7 || !FromIOResult(exact).Values.Exact() {
		t.Fatalf("the exact result read back as %+v", exact)
	}

	legacy, err := DecodeIOResult(ctx, data, ValueContract{})
	if err != nil {
		t.Fatal(err)
	}
	var want IOResult
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	if legacy.Output["big"] != want.Output["big"] || legacy.Output["big"] != float64(9007199254740992) {
		t.Fatalf("the legacy reading moved: %T(%v)", legacy.Output["big"], legacy.Output["big"])
	}

	if _, err := DecodeIOResult(ctx, []byte(`{"output":{"a":1,"a":2}}`), ExactValueContract()); !errors.Is(err, ErrExactValueRefused) {
		t.Fatalf("an output the exact reading cannot hold read with %v, want ErrExactValueRefused", err)
	}
}

func TestDecodeEventDataKeepsAnExactPayload(t *testing.T) {
	ctx := context.Background()
	data := []byte(`{"type":"tool_started","payload":{"input":{"q":{"n":9007199254740993,"d":1.10}}}}`)
	ev, err := decodeEventData(ctx, data, ExactValueContract())
	if err != nil {
		t.Fatal(err)
	}
	q := ev.Payload["input"].(map[string]any)["q"].(map[string]any)
	requireLexeme(t, q["n"], "9007199254740993", "input.q.n")
	requireLexeme(t, q["d"], "1.10", "input.q.d")
	legacy, err := decodeEventData(ctx, data, ValueContract{})
	if err != nil {
		t.Fatal(err)
	}
	if got := legacy.Payload["input"].(map[string]any)["q"].(map[string]any)["n"]; got != float64(9007199254740992) {
		t.Fatalf("the legacy event reading moved: %T(%v)", got, got)
	}
}

func TestOnlyAnExactValuesBackendCarriesAnExactTask(t *testing.T) {
	for name, b := range DefaultRegistry(nil).backends {
		if CarriesExactValues(b) {
			t.Errorf("backend %q claims to carry an Exact run's values: its SDK decodes the answer into binary64", name)
		}
	}
}
