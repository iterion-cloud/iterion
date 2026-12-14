package cli

import (
	"encoding/json"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
)

// TestBuildRunInputs_RefusesAnUnknownVar pins the CLI half of #1757: a
// --var that names no var of the workflow is refused, naming the key and
// the declared set — the same refusal the cloud chokepoint makes, from
// the same helper. The run would otherwise execute on defaults while the
// operator believes it was parameterised.
func TestBuildRunInputs_RefusesAnUnknownVar(t *testing.T) {
	wf := &ir.Workflow{Vars: map[string]*ir.Var{
		"engine": {Name: "engine", Type: ir.VarString},
	}}

	inputs, err := buildRunInputs(wf, "", map[string]string{"engin": "pg"}, false)
	if err == nil {
		t.Fatal("buildRunInputs accepted an unknown var, want refusal")
	}
	if !strings.Contains(err.Error(), "engin") || !strings.Contains(err.Error(), "engine") {
		t.Fatalf("error = %v, want it to name the unknown key AND the declared var", err)
	}
	if inputs != nil {
		t.Fatalf("inputs = %v on a refusal, want nil", inputs)
	}

	// A workflow with no vars at all refuses any input and says so.
	_, err = buildRunInputs(&ir.Workflow{}, "", map[string]string{"engine": "pg"}, false)
	if err == nil || !strings.Contains(err.Error(), "none") {
		t.Fatalf("error = %v, want the declared set to read as none", err)
	}

	// A declared var passes.
	if _, err := buildRunInputs(wf, "", map[string]string{"engine": "pg"}, false); err != nil {
		t.Fatalf("declared var refused: %v", err)
	}

	// The opt-out rides the unknown key instead of refusing: the
	// forwarding channel an undeclared payload key rides to a subbot
	// ({{input.extra}} in a node's `with:`, C149) is its legitimate user.
	inputs, err = buildRunInputs(wf, "", map[string]string{"engin": "pg"}, true)
	if err != nil {
		t.Fatalf("opted-out unknown var refused: %v", err)
	}
	if inputs["engin"] != "pg" {
		t.Fatalf("inputs = %v, want the unknown key riding", inputs)
	}
}

// TestBuildRunInputs_RidesAnEngineInjectedVar pins the CLI half of #2416:
// an env-shaped bot-var dial (a provision's ITERION_VIBE_*) names no DSL
// var and rides a strict launch anyway — it is the engine's expansion that
// answers it. The CLI is also the detached runner's subprocess, so refusing
// here would kill a launch the server already admitted. An infra name keeps
// the refusal: nothing answers it at run time.
func TestBuildRunInputs_RidesAnEngineInjectedVar(t *testing.T) {
	wf := &ir.Workflow{Vars: map[string]*ir.Var{
		"engine": {Name: "engine", Type: ir.VarString},
	}}

	inputs, err := buildRunInputs(wf, "", map[string]string{"ITERION_VIBE_BACKEND_EMIT": "claw"}, false)
	if err != nil {
		t.Fatalf("engine-injected var refused: %v", err)
	}
	if inputs["ITERION_VIBE_BACKEND_EMIT"] != "claw" {
		t.Fatalf("inputs = %v, want the dial riding", inputs)
	}

	if _, err := buildRunInputs(wf, "", map[string]string{"ITERION_MONGO_URL": "mongodb://elsewhere"}, false); err == nil {
		t.Fatal("buildRunInputs accepted an infra-shaped input, want the #1757 refusal")
	}
}

// TestBuildRunInputs_ReadsAVarAsItsJSONRecord: a --var whose name or value
// holds bytes that start no UTF-8 sequence is read as the run's JSON record
// reads it back, one U+FFFD per such byte, and of two names that read the
// same the one that sorts last keeps its value, as the record's object
// reads a repeated name.
func TestBuildRunInputs_ReadsAVarAsItsJSONRecord(t *testing.T) {
	wf := &ir.Workflow{Vars: map[string]*ir.Var{
		"target": {Name: "target", Type: ir.VarString},
	}}
	inputs, err := buildRunInputs(wf, "", map[string]string{"target": "caf\xe9\xe9", "k\xea": "last", "k\xe9": "first"}, true)
	if err != nil {
		t.Fatalf("buildRunInputs: %v", err)
	}
	want := map[string]any{"target": "caf\uFFFD\uFFFD", "k\uFFFD": "last"}
	if !reflect.DeepEqual(inputs, want) {
		t.Fatalf("inputs = %q, want %q", inputs, want)
	}
}

// TestJSONTextIsTheJSONReading holds jsonText to encoding/json: a string
// marshaled and unmarshaled reads what jsonText returns, for named
// sequences (a lone continuation byte, a truncated and an overlong
// sequence, an encoded surrogate, a valid U+FFFD) and for random bytes.
func TestJSONTextIsTheJSONReading(t *testing.T) {
	cases := []string{"", "plain", "caf\xe9", "caf\xe9\xe9", "\x80", "\xe2\x82", "\xc0\xaf", "\xed\xa0\x80", "\uFFFD", "a\xffb\xfe"}
	rng := rand.New(rand.NewPCG(1, 2))
	alphabet := []byte{'a', 0x80, 0xbf, 0xc2, 0xe2, 0x82, 0xac, 0xed, 0xa0, 0xf0, 0x9f, 0xff}
	for range 2000 {
		b := make([]byte, rng.IntN(12))
		for i := range b {
			b[i] = alphabet[rng.IntN(len(alphabet))]
		}
		cases = append(cases, string(b))
	}
	for _, s := range cases {
		raw, err := json.Marshal(s)
		if err != nil {
			t.Fatalf("marshal %q: %v", s, err)
		}
		var read string
		if err := json.Unmarshal(raw, &read); err != nil {
			t.Fatalf("unmarshal %s: %v", raw, err)
		}
		if got := jsonText(s); got != read {
			t.Fatalf("jsonText(%q) = %q, and encoding/json reads %q", s, got, read)
		}
	}
}
