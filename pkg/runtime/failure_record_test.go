package runtime

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/secretguard"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The scenario is the one shape that reaches the engine's failure text
// unredacted: a value a node READ (the live output map keeps real values on
// purpose — it feeds {{outputs.X}} and the resume checkpoint) rendered into a
// `fail:` node's message, which the ENGINE builds and writes on the run
// document. A node's own execution error does NOT arrive raw: the executor
// redacts every node error's text on the way out of Execute
// (ClawExecutor.scrubNodeError), which is why a witness built on a failing
// tool's stdout would be green today whatever the engine does — tautological,
// and silent the day that pass moves.
const failNodeSecretBot = `tool readcfg:
  command: "cat creds.txt"

fail stopped:
  code: STOPPED
  message: "cannot deploy: {{outputs.readcfg.result}}"

workflow w:
  worktree: none
  sandbox: none
  entry: readcfg
  readcfg -> stopped
`

// Same workflow, resumable: the run parks failed_resumable on the guard's
// predecessor, so the acceptance's "and on a resume" has a path.
const failNodeSecretResumableBot = `tool readcfg:
  command: "cat creds.txt"

fail stopped:
  code: STOPPED
  resumable: true
  message: "cannot deploy: {{outputs.readcfg.result}}"

workflow w:
  worktree: none
  sandbox: none
  entry: readcfg
  readcfg -> stopped
`

// secretRunHarness builds a run whose workspace holds the sentinel, with the
// REAL executor (so the scrubber under test is the production one, shared by
// claw and claude_code) and the REAL per-run log tee, and returns the pieces
// the assertions read.
type secretRunHarness struct {
	store    store.RunStore
	storeDir string
	ws       string
	engine   *Engine
}

func newSecretRunHarness(t *testing.T, bot, secret, runID string) secretRunHarness {
	t.Helper()
	wf := enginefixture.CompileBotText(t, bot)
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "creds.txt"), []byte("db_password: "+secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	guard := secretguard.New([]secretguard.Secret{{Name: "DB", Value: secret}}, secretguard.DefaultConfig())
	exec := model.NewClawExecutor(nil, wf, model.WithWorkDir(ws), model.WithSecretGuard(guard))
	t.Cleanup(func() { _ = exec.Close() })
	storeDir := t.TempDir()
	s, serr := store.New(storeDir)
	if serr != nil {
		t.Fatal(serr)
	}
	logger, closer := store.TeeRunLog(iterlog.Nop(), iterlog.LevelInfo, storeDir, runID)
	if closer == nil {
		t.Fatalf("scenario broken: no run.log tee for %s", runID)
	}
	t.Cleanup(func() { _ = closer.Close() })
	return secretRunHarness{
		store:    s,
		storeDir: storeDir,
		ws:       ws,
		engine:   New(wf, s, exec, WithWorkDir(ws), WithSandboxOverride("none"), WithLogger(logger)),
	}
}

// runLogOf reads the per-run log the tee wrote.
func runLogOf(t *testing.T, storeDir, runID string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(storeDir, "runs", runID, "run.log"))
	if err != nil {
		t.Fatalf("read run.log: %v", err)
	}
	if len(b) == 0 {
		t.Fatal("scenario broken: the run.log tee wrote nothing")
	}
	return string(b)
}

// assertRecordedFailure is the whole acceptance of iterion#2037 on one run:
// the placeholder is THERE (a scrub that empties the message is not one), the
// value is not, in the run document AND in run.log. The positive half matters
// as much as the negative: an absence assertion alone passes when the failure
// text never reached the sink at all.
func assertRecordedFailure(t *testing.T, h secretRunHarness, runID, secret string) {
	t.Helper()
	r, err := h.store.LoadRun(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	ph := secretguard.PlaceholderForName("DB")
	if r.Error == "" {
		t.Fatal("scenario broken: the run recorded no failure text")
	}
	if strings.Contains(r.Error, secret) {
		t.Errorf("the run document's error carries the value: %q", r.Error)
	}
	if !strings.Contains(r.Error, ph) {
		t.Errorf("the run document's error = %q, want %s where the value was", r.Error, ph)
	}
	if !strings.Contains(r.Error, "cannot deploy") {
		t.Errorf("the run document's error lost the diagnosis an operator greps: %q", r.Error)
	}
	log := runLogOf(t, h.storeDir, runID)
	if strings.Contains(log, secret) {
		t.Errorf("run.log carries the value:\n%s", log)
	}
	failed := ""
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, "Run failed:") {
			failed = line
		}
	}
	if failed == "" {
		t.Fatalf("scenario broken: run.log holds no failure line:\n%s", log)
	}
	if !strings.Contains(failed, "cannot deploy") || !strings.Contains(failed, ph) {
		t.Errorf("run.log's failure line = %q, want the diagnosis and %s (its absence of the value alone proves nothing)", failed, ph)
	}
}

// A terminal `fail:` node: the record is written through the terminal wrapper.
func TestADeliberateFailuresRecordedMessageCarriesThePlaceholder(t *testing.T) {
	const secret = "hunter2-9f8e7d6c5b4a"
	const runID = "rec-fail-terminal"
	h := newSecretRunHarness(t, failNodeSecretBot, secret, runID)
	if err := h.engine.Run(t.Context(), runID, nil); err == nil {
		t.Fatal("scenario broken: the graph routes to a fail node")
	}
	assertRecordedFailure(t, h, runID, secret)

	r, err := h.store.LoadRun(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != store.RunStatusFailed {
		t.Errorf("status = %q, want the terminal failure this bot declares", r.Status)
	}
}

// A `resumable: true` fail node: the record is written through the resumable
// wrapper, and the acceptance's resume half re-executes the guard's
// predecessor, reaches the same refusal and rewrites the record.
func TestAResumedDeliberateFailureRecordsThePlaceholderToo(t *testing.T) {
	const secret = "hunter2-9f8e7d6c5b4a"
	const runID = "rec-fail-resumable"
	h := newSecretRunHarness(t, failNodeSecretResumableBot, secret, runID)
	if err := h.engine.Run(t.Context(), runID, nil); err == nil {
		t.Fatal("scenario broken: the graph routes to a fail node")
	}
	assertRecordedFailure(t, h, runID, secret)

	r, err := h.store.LoadRun(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != store.RunStatusFailedResumable {
		t.Fatalf("scenario broken: status %q is not resumable", r.Status)
	}
	if r.Checkpoint == nil {
		t.Fatal("scenario broken: a resumable failure wrote no checkpoint")
	}
	// The checkpoint is load-bearing for the resume: the scrub stops at the
	// record, so the node that read the file keeps its real output.
	got, ok := r.Checkpoint.Outputs["readcfg"]["result"].(string)
	if !ok {
		t.Fatalf("scenario broken: no readcfg output on the checkpoint: %#v", r.Checkpoint.Outputs)
	}
	if !strings.Contains(got, secret) {
		t.Errorf("the checkpoint lost the real value (a resume would replay a placeholder): %q", got)
	}

	if err := h.engine.Resume(t.Context(), runID, nil); err == nil {
		t.Fatal("scenario broken: the resumed run reaches the same refusal")
	}
	assertRecordedFailure(t, h, runID, secret)
}

// keyDroppingScrubber is an executor whose scrubber does not return the key it
// was given — the one shape recordedFailureText cannot trust.
type keyDroppingScrubber struct{ *stubExecutor }

func (keyDroppingScrubber) ScrubOutput(map[string]any) map[string]any { return map[string]any{} }

// Fail closed, not open: a scrubber that drops the text gets a marker on the
// record, never the raw message.
func TestAScrubberThatDropsTheTextRecordsTheMarker(t *testing.T) {
	e := New(minimalReviewWorkflow(), tmpStore(t), keyDroppingScrubber{newStubExecutor()})
	const raw = "cannot deploy: token=hunter2-9f8e7d6c5b4a"
	if got := e.recordedFailureText(raw); got != unscrubbableFailureText {
		t.Errorf("recordedFailureText = %q, want the withheld marker", got)
	}
	// An executor with no scrubber at all is a run with no secrets: the
	// message passes through whole.
	plain := New(minimalReviewWorkflow(), tmpStore(t), newStubExecutor())
	if got := plain.recordedFailureText(raw); got != raw {
		t.Errorf("without a scrubber recordedFailureText = %q, want it unchanged", got)
	}
}

// unscrubbedFailureWriters are the functions that write a failure text on
// the run document without the engine's scrubber, each with why. An entry
// whose function no longer writes one is an error.
var unscrubbedFailureWriters = map[string]string{
	"stopPreparedSnapshot": "retires a prepared birth for AbortPreparedRun, a package function that holds no engine and so no SecretScrubber",
}

// failureTextWriters are the run store's writes that carry a failure text,
// each with the position of that text among its arguments. A writer is read
// whatever holds the store.
var failureTextWriters = map[string]int{
	"FailRunResumable":       3,
	"FailRunTerminal":        3,
	"UpdateRunStatusCoded":   3,
	"UpdateRunStatusIfCoded": 3,
	"UpdateRunStatusIf":      3,
	"UpdateRunStatus":        3,
	"UpdateRunOutcome":       3,
	"UpdateRunOutcomeIf":     4,
	"FailOwnedToolApproval":  4,
	"ParkResumePauseHandoff": 3,
}

// sweepScope is what a function knows of its texts: the names bound to a
// string literal (constants) and the variables assigned the scrubber's
// output (recordedFailureText).
type sweepScope struct {
	static, scrubbed map[string]bool
}

// bindings adds the constants and scrubbed variables n declares to scope.
func (scope sweepScope) bindings(n ast.Node) {
	ast.Inspect(n, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.GenDecl:
			if x.Tok != token.CONST {
				return true
			}
			for _, spec := range x.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range vs.Names {
					if i < len(vs.Values) {
						if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							scope.static[name.Name] = true
						}
					}
				}
			}
		case *ast.AssignStmt:
			for i, rhs := range x.Rhs {
				if i < len(x.Lhs) && isScrubberCall(rhs) {
					if id, ok := x.Lhs[i].(*ast.Ident); ok {
						scope.scrubbed[id.Name] = true
					}
				}
			}
		}
		return true
	})
}

func isScrubberCall(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "recordedFailureText"
}

// writesNoUnscrubbedText reports whether a writer's text argument carries no
// text the scrubber did not pass: a string literal (the empty one or a
// static reason), a constant bound to one, the scrubber applied at the call
// site, or a variable the function assigned from it.
func (scope sweepScope) writesNoUnscrubbedText(arg ast.Expr) bool {
	switch a := arg.(type) {
	case *ast.BasicLit:
		return a.Kind == token.STRING
	case *ast.Ident:
		return scope.static[a.Name] || scope.scrubbed[a.Name]
	}
	return isScrubberCall(arg)
}

// scrubSweep parses the non-test Go files of dir. seen is the number of
// failure-text writes failure_record.go holds; excused, the excused
// functions that still make one; violations, every write of a failure text
// the scrubber did not pass — failure_record.go's own included — outside an
// excused function, and every writer taken as a value (a method value, a
// writer handed to a helper), whose texts the sweep cannot read.
func scrubSweep(t *testing.T, dir string, excuses map[string]string) (seen int, excused map[string]bool, violations []string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	excused = map[string]bool{}
	fset := token.NewFileSet()
	var files []*ast.File
	pkg := sweepScope{static: map[string]bool{}, scrubbed: map[string]bool{}}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		files = append(files, file)
		for _, decl := range file.Decls {
			if gen, ok := decl.(*ast.GenDecl); ok {
				pkg.bindings(gen)
			}
		}
	}
	for _, file := range files {
		name := filepath.Base(fset.Position(file.Pos()).Filename)
		ast.Inspect(file, func(n ast.Node) bool {
			fn, ok := n.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				return true
			}
			scope := sweepScope{static: maps.Clone(pkg.static), scrubbed: map[string]bool{}}
			scope.bindings(fn.Body)
			called := map[*ast.SelectorExpr]bool{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				at, ok := failureTextWriters[sel.Sel.Name]
				if !ok {
					return true
				}
				called[sel] = true
				if name == "failure_record.go" {
					seen++
				}
				switch {
				case len(call.Args) > at && scope.writesNoUnscrubbedText(call.Args[at]):
				case excuses[fn.Name.Name] != "":
					excused[fn.Name.Name] = true
				default:
					violations = append(violations, fmt.Sprintf("%s: %s writes an unscrubbed text through %s", fset.Position(call.Pos()), fn.Name.Name, sel.Sel.Name))
				}
				return true
			})
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok && !called[sel] {
					if _, writer := failureTextWriters[sel.Sel.Name]; writer {
						violations = append(violations, fmt.Sprintf("%s: %s takes %s as a value", fset.Position(sel.Pos()), fn.Name.Name, sel.Sel.Name))
					}
				}
				return true
			})
			return false
		})
	}
	return seen, excused, violations
}

// The chokepoint is only one while every path goes through it. The four
// wrappers and the epoch-fenced outcome write in failure_record.go are the
// engine's only writers of a failure text on the run document; a call site
// added straight on e.store, or on the outcome compare-and-set, would publish
// the value again, silently, which is the defect iterion#2037 names.
func TestEngineSweep_EveryRecordedFailureTextIsScrubbed(t *testing.T) {
	seen, excused, violations := scrubSweep(t, ".", unscrubbedFailureWriters)
	for _, v := range violations {
		t.Errorf("%s — a failure text reaches the run document through recordFailureResumable/Terminal/Status/StatusIf or recordOwnedOutcome, or through recordedFailureText at the call site (iterion#2037)", v)
	}
	if seen != 5 {
		t.Errorf("failure_record.go holds %d store failure writes, want the 4 wrappers and recordOwnedOutcome's outcome compare-and-set — a wrapper that stopped calling the store scrubs nothing", seen)
	}
	for name := range unscrubbedFailureWriters {
		if !excused[name] {
			t.Errorf("unscrubbedFailureWriters excuses %s, which writes no failure text — drop the entry", name)
		}
	}
}

// The sweep sees every failure-text writer: on a planted package, one write
// per writer outside failure_record.go with a dynamic text is a violation
// whatever holds the store; a literal, a constant, a text scrubbed at the
// call site or a variable assigned the scrubber's output is none; every write
// inside failure_record.go counts among the chokepoint's. The writers are
// listed here on their own, with the position of their text, so a writer the
// sweep stops reading is a plant it misses.
func TestEngineSweep_SeesEveryFailureTextWriter(t *testing.T) {
	writers := []struct {
		verb string
		at   int
	}{
		{"FailRunResumable", 3}, {"FailRunTerminal", 3}, {"UpdateRunStatusCoded", 3},
		{"UpdateRunStatusIfCoded", 3}, {"UpdateRunStatusIf", 3}, {"UpdateRunStatus", 3},
		{"UpdateRunOutcome", 3}, {"UpdateRunOutcomeIf", 4}, {"FailOwnedToolApproval", 4},
		{"ParkResumePauseHandoff", 3},
	}
	dir := t.TempDir()
	var inside []string
	for _, w := range writers {
		inside = append(inside, sweepCall("s", w.verb, w.at, "e.recordedFailureText(msg)"))
		sweepPlant(t, dir, strings.ToLower(w.verb)+".go", "func f"+w.verb+"() { _ = "+sweepCall("e.store", w.verb, w.at, "err.Error()")+" }")
		sweepPlant(t, dir, strings.ToLower(w.verb)+"_static.go", "const reason"+w.verb+" = \"static\"\n"+
			"func g"+w.verb+"() { _ = "+sweepCall("e.store", w.verb, w.at, `""`)+"; _ = "+sweepCall("e.store", w.verb, w.at, `"a static reason"`)+"; _ = "+sweepCall("e.store", w.verb, w.at, "reason"+w.verb)+" }")
		sweepPlant(t, dir, strings.ToLower(w.verb)+"_scrubbed.go", "func h"+w.verb+"() { text := e.recordedFailureText(msg); _ = "+sweepCall("x", w.verb, w.at, "e.recordedFailureText(msg)")+"; _ = "+sweepCall("x", w.verb, w.at, "text")+" }")
	}
	sweepPlant(t, dir, "failure_record.go", "func f() { "+strings.Join(inside, "; ")+" }")
	seen, _, violations := scrubSweep(t, dir, nil)
	got := map[string]bool{}
	for _, v := range violations {
		got[v[strings.LastIndex(v, " ")+1:]] = true
	}
	for _, w := range writers {
		if !got[w.verb] {
			t.Errorf("SWEEP_BLIND: a dynamic failure text written through %s outside failure_record.go is not flagged", w.verb)
		}
	}
	if seen != len(writers) || len(violations) != len(writers) {
		t.Fatalf("sweep saw %d chokepoint write(s) and violations %v, want %d and one dynamic write per writer", seen, violations, len(writers))
	}
}

// The sweep's blind spots, each planted alone: a writer taken as a method
// value, a writer handed to a helper, an unscrubbed text inside
// failure_record.go itself, and a second dynamic write in the file of an
// excused function — the excuse is the function's, not its file's.
func TestEngineSweep_SeesAWriterItCannotRead(t *testing.T) {
	chokepoint := "func f() { s.FailRunResumable(a0, a1, a2, e.recordedFailureText(msg), a4) }"
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"method-value", map[string]string{"x.go": "func g() { w := e.store.UpdateRunStatus; _ = w(ctx, id, st, err.Error()) }"}, "g takes UpdateRunStatus as a value"},
		{"writer-passed-to-a-helper", map[string]string{"x.go": "func g() { writeVia(e.store.FailRunTerminal, ctx, id, cp, err.Error()) }"}, "g takes FailRunTerminal as a value"},
		{"unscrubbed-inside-failure_record", map[string]string{"failure_record.go": "func f() { s.FailRunResumable(a0, a1, a2, e.recordedFailureText(msg), a4); s.FailRunTerminal(a0, a1, a2, msg, a4) }"}, "f writes an unscrubbed text through FailRunTerminal"},
		{"second-write-beside-the-excused-function", map[string]string{"prepared_entry.go": "func stopPreparedSnapshot() { cap.UpdateRunOutcomeIf(c, id, x, st, msg, m, from) }\nfunc other() { _ = e.store.UpdateRunStatusCoded(ctx, id, st, err.Error(), code) }"}, "other writes an unscrubbed text through UpdateRunStatusCoded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if _, ok := tc.files["failure_record.go"]; !ok {
				sweepPlant(t, dir, "failure_record.go", chokepoint)
			}
			for name, body := range tc.files {
				sweepPlant(t, dir, name, body)
			}
			_, excused, violations := scrubSweep(t, dir, unscrubbedFailureWriters)
			if len(violations) != 1 || !strings.HasSuffix(violations[0], tc.want) {
				t.Fatalf("SWEEP_BLIND: violations %v, want one ending %q", violations, tc.want)
			}
			if _, planted := tc.files["prepared_entry.go"]; planted && !excused["stopPreparedSnapshot"] {
				t.Fatalf("the excused function's own write was not read as excused: %v", excused)
			}
		})
	}
}

func sweepPlant(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("package runtime\n\n"+body+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func sweepCall(recv, verb string, at int, text string) string {
	a := make([]string, at+2)
	for i := range a {
		a[i] = fmt.Sprintf("a%d", i)
	}
	a[at] = text
	return recv + "." + verb + "(" + strings.Join(a, ", ") + ")"
}
