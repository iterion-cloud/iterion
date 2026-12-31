package catalogcorpus

import (
	"sort"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/catalogtest"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
)

// A tool node's stdout is judged against the schema it declares. The engine
// checks every declared field of a non-LLM node's output
// (runtime.validateNodeOutput → model.ValidateOutput): missing or mistyped,
// it warns by default (`node_output_schema_mismatch`) and, in strict mode,
// fails the node — TOOL_FAILED_PERMANENT for a tool. Every declared field is
// required and the DSL has no optional field; an extra key is ignored. So a
// recipe that prints its answer from several places owes the same keys on
// every one of them — the early refusal as much as the verdict.
//
// Measured when this guard was written (#3047). The refusal paths of
// test-coverage and e2e-coverage's verify_run omitted fields a later change
// had added to their schema; sec-audit-source's three shell scanners shared a
// schema with a field only the deep scanner fills; and adr-cartograph's
// scan_adrs could not run at all — an f-string's `"` inside a shell
// double-quoted program, so bash ended the program there and python answered
// `SyntaxError: '[' was never closed` on every run since 2026-10-06. No guard
// read the program the SHELL hands over; this one does,
// TestCatalogEmbeddedPythonParsesAsTheShellReadsIt reads the program python
// receives, and bots/tool_output_declared_fields_test.go stands the real
// commands up beside them.
//
// What it reads: every tool recipe of the corpus that declares `output:` — a
// command or a script, not a node judged by a postcondition — for the objects
// it hands to its stdout (tool_output_read_test.go), and it names the declared
// fields a read object lacks.
//
// What it does NOT read: an object built before it is printed
// (`print(json.dumps(report))`), a spread or a comprehension, a program read
// from a file or from stdin, a heredoc, any other emitter, what an
// interpolated value does to the object, and what the program itself does
// with its stdout (a contextlib.redirect_stdout). A Python key that is not
// a string literal (a computed key, an f-string), a JavaScript one that is
// computed or a method. Nor a print that reaches stdout through plumbing the
// reading does not follow: a stage piped on (`printf … | cat`, `| tee log`), a
// descriptor saved from stdout (`exec 3>&1`, then `printf … >&3`), a process
// substitution (`cat <(printf …)`, `printf … > >(cat)`), a here-string (`cat
// <<< '{…}'`), a trap, `xargs`, `eval`, `declare`. A shell function's body is
// read where a run calls it, under that call's own stdout: one no run calls
// is not read; one defined on a conditional path is read at the calls that
// follow it, as one a run may find missing. 95 of the 286 recipes had nothing
// to read when this was written: the guard counts what it read, so the reading
// cannot quietly go blind.

// toolOutputFieldExceptions are the recipes whose read print sites lack
// declared fields and a person has read, keyed by `<file>::<node>`: how many
// sites, the keys each of them names (sorted, one per line — a union would
// let the sites trade keys under the pin), and why they still ship. A count
// or a site that no longer matches reddens, so an exception cannot outlive
// its sites or cover a new one.
//
// Empty since #4658. The last recipe listed, golden-master's oracle program,
// prints the report its schema declares from every path that reaches a
// stdout: its refusal before the gate runs, the extension ledger's listing,
// verdict and refusals are built on the one function that seeds the verdict
// (`empty_report`) — a report built before it is printed is what this reading
// cannot read, so bots/golden_master_oracle_output_fields_test.go stands each
// path up and judges the bytes with the engine's check. An entry is a debt
// with a ticket in its `why`; it is not where a recipe stays.
var toolOutputFieldExceptions = map[string]struct {
	sites   int
	perSite string
	why     string
}{}

// TestCatalogToolRecipesPrintTheirDeclaredFields reads every shipped tool
// recipe that declares `output:` and fails on a print site whose object lacks
// a declared field. Green means no READ site lacks one — not that every
// recipe prints a conforming object.
func TestCatalogToolRecipesPrintTheirDeclaredFields(t *testing.T) {
	recipes, read, opaque := 0, 0, 0
	var unread []string
	used := map[string]bool{}
	for _, path := range append(catalogWorkflowFiles(t), productRunFixtureBots(t)...) {
		pr := catalogtest.ParseBotUnit(path)
		if pr.File == nil {
			t.Logf("%s: not inspected (unparseable — the parse/compile test owns that)", path)
			continue
		}
		cr := ir.Compile(pr.File)
		if cr.Workflow == nil {
			t.Logf("%s: not inspected (does not compile to a workflow)", path)
			continue
		}
		ids := make([]string, 0, len(cr.Workflow.Nodes))
		for id := range cr.Workflow.Nodes {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			tn, ok := cr.Workflow.Nodes[id].(*ir.ToolNode)
			// The engine's own scope: a command or a script that declares
			// `output:` and is not judged by a postcondition oracle.
			if !ok || tn.OutputSchema == "" || tn.Postcondition != "" {
				continue
			}
			kind := ir.ToolRecipeKindOf(tn)
			if kind != ir.ToolRecipeShell && kind != ir.ToolRecipeScript {
				continue
			}
			schema := cr.Workflow.Schemas[tn.OutputSchema]
			if schema == nil {
				continue
			}
			body := tn.Command
			if kind == ir.ToolRecipeScript {
				body = tn.Script
			}
			recipes++
			key := strings.TrimPrefix(path, "../") + "::" + id
			sites := 0
			var offenders []printedObject
			for _, o := range printedObjects(body, kind, tn.Language) {
				if !o.read() {
					opaque++
					continue
				}
				read++
				sites++
				if len(o.missing(schema.Fields)) > 0 {
					offenders = append(offenders, o)
				}
			}
			if sites == 0 {
				unread = append(unread, key)
			}
			if allowed, listed := toolOutputFieldExceptions[key]; listed {
				used[key] = true
				if names := offendingSites(offenders); len(offenders) != allowed.sites || names != allowed.perSite {
					t.Errorf("%s: %d site(s) lacking a field, each naming %q — toolOutputFieldExceptions allows %d naming %q (%s). Fix the recipe, or re-read it and correct its entry",
						key, len(offenders), names, allowed.sites, allowed.perSite, allowed.why)
				}
				continue
			}
			for _, o := range offenders {
				t.Errorf("%s: node %q declares `output: %s`, and this print site lacks %s — the engine warns on it by default and fails the node (TOOL_FAILED_PERMANENT) in strict mode:\n  %s\nEmit every declared field on this exit too, or split the schema so the exit names what it produces.",
					path, id, tn.OutputSchema, strings.Join(o.missing(schema.Fields), ", "), o.site)
			}
		}
	}
	for key := range toolOutputFieldExceptions {
		if !used[key] {
			t.Errorf("toolOutputFieldExceptions lists %s, which the corpus no longer flags — drop it", key)
		}
	}
	// 286 recipes when this guard was written, 330 print sites read and 115
	// left opaque, 95 recipes with nothing to read. A walk that reads a
	// handful read nothing: the floors are under what was measured, never at
	// it, so a bot may be retired.
	if recipes < 200 {
		t.Fatalf("only %d tool recipes inspected — the walk no longer covers the corpus", recipes)
	}
	if read < 250 {
		t.Fatalf("only %d print sites read (%d opaque) in %d recipes — the reading no longer sees the corpus", read, opaque, recipes)
	}
	t.Logf("%d recipes, %d print sites read, %d opaque, %d recipes with nothing to read:\n  %s",
		recipes, read, opaque, len(unread), strings.Join(unread, "\n  "))
}

// offendingSites names the keys of each offending site, sorted, one per
// line: the pin reads site by site, not as a union.
func offendingSites(offenders []printedObject) string {
	sites := make([]string, len(offenders))
	for k, o := range offenders {
		sites[k] = strings.Join(o.keys, ",")
	}
	sort.Strings(sites)
	return strings.Join(sites, "\n")
}

// TestTheExceptionPinReadsSiteBySite: two print sites that trade a key
// between them keep the union of their keys and change what each prints. The
// exception pin reads site by site, so the trade is a change it names.
func TestTheExceptionPinReadsSiteBySite(t *testing.T) {
	union := func(offenders []printedObject) string {
		seen := map[string]bool{}
		for _, o := range offenders {
			for _, k := range o.keys {
				seen[k] = true
			}
		}
		return strings.Join(sortedKeys(seen), ",")
	}
	before := []printedObject{readObject([]string{"error", "log_tail", "mode"}, "a"), readObject([]string{"pending"}, "b")}
	traded := []printedObject{readObject([]string{"error", "log_tail"}, "a"), readObject([]string{"mode", "pending"}, "b")}
	if union(before) != union(traded) {
		t.Fatalf("the fixture does not trade keys: the unions differ (%q, %q)", union(before), union(traded))
	}
	if offendingSites(before) == offendingSites(traded) {
		t.Fatalf("the pin reads a union: both read %q", offendingSites(before))
	}
	if offendingSites(before) != "error,log_tail,mode\npending" || offendingSites(traded) != "error,log_tail\nmode,pending" {
		t.Fatalf("the pin does not read one site per line, sorted: %q / %q", offendingSites(before), offendingSites(traded))
	}
}
