package ir

import (
	"strings"
	"testing"
)

// A fan_out_each with an over source, one template edge and a collector
// raises none of the fan_out_each diagnostics.
func TestValidateFanOutEach_Valid(t *testing.T) {
	src := `schema s:
  ok: bool

tool gen:
  command: ` + "`echo`" + `
  output: s

tool h:
  command: ` + "`echo`" + `
  input: s
  output: s

tool collect:
  await: wait_all
  command: ` + "`echo`" + `
  output: s

router dispatch:
  mode: fan_out_each
  over: "{{outputs.gen.items}}"
  as: task

workflow w:
  entry: gen
  gen -> dispatch
  dispatch -> h
  h -> collect
  collect -> done
`
	r := compileFile(t, src)
	expectNoDiag(t, r, DiagFanOutEachMissingOver)
	expectNoDiag(t, r, DiagFanOutEachOnlyProperty)
	expectNoDiag(t, r, DiagFanOutEachEdges)
	expectNoDiag(t, r, DiagFanOutEachNoConvergence)
}

// C113 — fan_out_each without an `over:` source.
func TestValidateFanOutEach_MissingOver(t *testing.T) {
	src := `tool gen:
  command: ` + "`echo`" + `

tool h:
  command: ` + "`echo`" + `

router dispatch:
  mode: fan_out_each

workflow w:
  entry: gen
  gen -> dispatch
  dispatch -> h
  h -> done
`
	r := compileFile(t, src)
	expectDiag(t, r, DiagFanOutEachMissingOver)
	expectNoDiag(t, r, DiagFanOutEachNoConvergence)
}

// C113 — depends_on without key is ambiguous (no id to resolve deps against).
func TestValidateFanOutEach_DependsOnWithoutKey(t *testing.T) {
	src := `tool gen:
  command: ` + "`echo`" + `

tool h:
  command: ` + "`echo`" + `

router dispatch:
  mode: fan_out_each
  over: "{{outputs.gen.items}}"
  depends_on: deps

workflow w:
  entry: gen
  gen -> dispatch
  dispatch -> h
  h -> done
`
	r := compileFile(t, src)
	expectDiag(t, r, DiagFanOutEachMissingOver)
}

// C114 — `over:` on a non-fan_out_each router.
func TestValidateFanOutEach_OverOnNonFanOutEach(t *testing.T) {
	src := `schema s:
  ok: bool

tool gen:
  command: ` + "`echo`" + `
  output: s

tool h:
  command: ` + "`echo`" + `

tool other:
  command: ` + "`echo`" + `

router dispatch:
  mode: condition
  over: "{{outputs.gen.items}}"

workflow w:
  entry: gen
  gen -> dispatch
  dispatch -> h when ok
  dispatch -> other
  h -> done
  other -> done
`
	r := compileFile(t, src)
	expectDiag(t, r, DiagFanOutEachOnlyProperty)
}

// C115 — fan_out_each must have exactly one outgoing template edge.
func TestValidateFanOutEach_TooManyEdges(t *testing.T) {
	src := `tool gen:
  command: ` + "`echo`" + `

tool h1:
  command: ` + "`echo`" + `

tool h2:
  command: ` + "`echo`" + `

router dispatch:
  mode: fan_out_each
  over: "{{outputs.gen.items}}"

workflow w:
  entry: gen
  gen -> dispatch
  dispatch -> h1
  dispatch -> h2
  h1 -> done
  h2 -> done
`
	r := compileFile(t, src)
	expectDiag(t, r, DiagFanOutEachEdges)
	expectNoDiag(t, r, DiagFanOutEachNoConvergence)
}

func TestFanOutEachMissingConvergenceWarnsAtMode(t *testing.T) {
	const prefix = `vars:
  items: json = "[]"
router split:
  over: "{{vars.items}}"
  mode: fan_out_each
`
	const choose = `compute choose:
  expr:
    flag: "true"
`
	const body = `compute body:
  expr:
    flag: "true"
`
	const collect = `compute collect:
  expr:
    value: "1"
`
	const fromSplit = "workflow main:\n  entry: split\n"
	const fromChoice = "workflow main:\n  entry: choose\n  choose -> split when flag\n"
	for _, tc := range []struct {
		name, graph string
		want        int
	}{
		{"terminal", body + fromSplit + "  split -> body\n  body -> done", 1},
		{"direct terminal", fromSplit + "  split -> done", 1},
		{"explicit collector", body + collect + "  await: wait_all\n" + fromSplit +
			"  split -> body\n  body -> collect\n  collect -> done", 0},
		{"await on template head", collect + "  await: best_effort\n" + fromSplit +
			"  split -> collect\n  collect -> done", 0},
		{"bypass to collector", choose + body + collect + fromChoice +
			"  choose -> collect else\n  split -> body\n  body -> collect\n  collect -> done", 0},
		{"bypass to template head", choose + body + fromChoice +
			"  choose -> body else\n  split -> body\n  body -> done", 1},
		{"same predecessor twice", body + collect + fromSplit +
			"  split -> body\n  body -> collect when flag\n  body -> collect else\n  collect -> done", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := compileFile(t, prefix+tc.graph+"\n")
			if result.HasErrors() {
				t.Fatalf("compile: %v", result.Diagnostics)
			}
			count := 0
			for _, d := range result.Diagnostics {
				if d.Code != DiagFanOutEachNoConvergence {
					continue
				}
				count++
				if d.Severity != SeverityWarning || d.NodeID != "split" || d.Property != "mode" ||
					d.File != "test.bot" || d.Line != 5 || d.Column != 3 ||
					!strings.Contains(d.Message, "empty array") || !strings.Contains(d.Message, "once without an item binding") ||
					!strings.Contains(d.Hint, "await") {
					t.Errorf("missing positioned guidance: %+v", d)
				}
			}
			if count != tc.want {
				t.Errorf("got %d warnings, want %d: %v", count, tc.want, result.Diagnostics)
			}
		})
	}
}
