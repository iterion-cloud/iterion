package catalogcorpus

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/catalogtest"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
)

// A program a recipe hands to `python3 -c` is read by the shell before python
// sees it. Inside the shell's double quotes a `"` ends the program: the rest
// of the line becomes arguments, and python is handed a program that does not
// parse. Measured when this guard was written (#3047): adr-cartograph's
// scan_adrs had answered `SyntaxError: '[' was never closed` on every run
// since 2026-10-06 — an f-string's `"` inside its double-quoted program. The
// recipe compiled, the catalogue's parse/compile gate was green, and no test
// stood the command up: to the guards a node that cannot run reads as a clean
// one — a run fails it.
//
// This guard reads each program the SHELL hands over — shellCommands resolves
// the quoting, the way bash does — and asks python to parse it. What it does
// not read: a program fed from a file or from stdin, a heredoc, an interpreter
// other than python, and what an expansion inside the program becomes (a
// `$VAR` is read as empty, which is what a `NAME=` prefix usually makes of a
// path).

// TestCatalogEmbeddedPythonParsesAsTheShellReadsIt fails on an embedded python
// program that does not parse once the shell has read it.
func TestCatalogEmbeddedPythonParsesAsTheShellReadsIt(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skipf("python3 not on PATH")
	}
	type embedded struct{ path, node, program string }
	var found []embedded
	for _, path := range append(catalogWorkflowFiles(t), productRunFixtureBots(t)...) {
		pr := catalogtest.ParseBotUnit(path)
		if pr.File == nil {
			continue
		}
		cr := ir.Compile(pr.File)
		if cr.Workflow == nil {
			continue
		}
		ids := make([]string, 0, len(cr.Workflow.Nodes))
		for id := range cr.Workflow.Nodes {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			tn, ok := cr.Workflow.Nodes[id].(*ir.ToolNode)
			if !ok {
				continue
			}
			for _, body := range [...]string{tn.Command, tn.Postcondition} {
				for _, cmd := range shellCommands(body) {
					if program, ok := inlinePython(cmd); ok {
						found = append(found, embedded{path, id, program})
					}
				}
			}
		}
	}
	// 148 programs when this guard was written, and one of them broken. A walk
	// that reads a handful read nothing.
	if len(found) < 100 {
		t.Fatalf("only %d embedded python programs read — the walk no longer covers the corpus", len(found))
	}
	// One interpreter parses them all: 148 startups cost 18 s on a loaded
	// machine, and the answer is the same.
	var programs []string
	for _, e := range found {
		programs = append(programs, e.program)
	}
	encoded, err := json.Marshal(programs)
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command("python3", "-I", "-c", pythonParsesAll)
	c.Stdin = bytes.NewReader(encoded)
	// Only stdout answers: a program that carries a SyntaxWarning has python
	// write it to stderr, and that is a smell, not a program that cannot run.
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		t.Fatalf("python could not read the corpus's programs: %v\n%s", err, stderr.Bytes())
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		var at struct {
			Index   int    `json:"i"`
			Line    int    `json:"line"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal([]byte(line), &at); err != nil || at.Index >= len(found) {
			t.Fatalf("python's answer is not the one this guard reads: %q (%v)", line, err)
		}
		e := found[at.Index]
		t.Errorf("%s: node %q hands python a program that does not parse once the shell has read it (line %d: %s).\nInside the shell's double quotes a `\"` ends the program and the rest of the line becomes arguments: write the string without a double quote, or quote the program another way.",
			e.path, e.node, at.Line, at.Message)
	}
}

// pythonParsesAll parses each program of a JSON array and answers, one line
// per program that fails, where and why.
const pythonParsesAll = `import ast, json, sys
for i, program in enumerate(json.load(sys.stdin)):
    try:
        ast.parse(program)
    except SyntaxError as e:
        print(json.dumps({"i": i, "line": e.lineno, "message": e.msg}))
`

// TestAShellQuotedProgramIsReadAsTheInterpreterReceivesIt pins the program
// this reading hands python against the one bash hands it, in each quoting a
// program travels in. A `$'…'` program is the one to get wrong: its `\n` is
// a newline to bash, and read as a backslash and an `n` it is handed to
// python as two statements on one line — a SyntaxError this guard would name
// on a program that runs. Each expected text is bash's answer, measured with
// `printf '%s'` on the same word.
func TestAShellQuotedProgramIsReadAsTheInterpreterReceivesIt(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"a double-quoted program, a real newline inside", "python3 -c \"import json\nprint(json.dumps({'a': 1}))\"", "import json\nprint(json.dumps({'a': 1}))"},
		{"a double-quoted program keeps a backslash the shell does not read", `python3 -c "a\nb"`, `a\nb`},
		{"an ANSI-C quoted program", `python3 -c $'import json\nprint(json.dumps({"a": 1}))'`, "import json\nprint(json.dumps({\"a\": 1}))"},
		{"an ANSI-C quoted quote", `python3 -c $'print("it\'s")'`, "print(\"it's\")"},
		{"ANSI-C escapes to the byte, an escape that names nothing kept whole", `python3 -c $'a\tb\q\x41\101\e'`, "a\tb\\qAA\x1b"},
		{"a locale-quoted program", `python3 -c $"print(1)"`, "print(1)"},
		{"a locale-quoted string reads like a double-quoted one", `python3 -c $"a\nb\"c\\d$e"`, "a\\nb\"c\\d"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			cmds := shellCommands(tc.body)
			if len(cmds) != 1 {
				t.Fatalf("read %d commands, want 1", len(cmds))
			}
			if got, ok := inlinePython(cmds[0]); !ok || got != tc.want {
				t.Fatalf("read the program %q, want the one bash hands: %q", got, tc.want)
			}
		})
	}
}

// inlinePython returns the program a command hands `python3 -c`, if it does.
func inlinePython(cmd shellCommand) (string, bool) {
	if len(cmd.argv) == 0 {
		return "", false
	}
	switch name := filepath.Base(cmd.argv[0].text); name {
	case "python3", "python":
	default:
		return "", false
	}
	for k, w := range cmd.argv[1:] { // w is argv[k+1]; the program is the word after the option
		switch {
		case w.text == "--" || w.text == "-":
			return "", false // a program read from stdin
		case strings.HasPrefix(w.text, "--"):
			continue
		case !strings.HasPrefix(w.text, "-"):
			return "", false // a script file, a module: not an inline program
		case strings.Contains(w.text[1:], "c"):
			if k+2 < len(cmd.argv) {
				return cmd.argv[k+2].text, true
			}
			return "", false
		}
	}
	return "", false
}
