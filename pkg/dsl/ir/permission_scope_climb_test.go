package ir

import (
	"strings"
	"testing"
)

// C362 (#3087): an allow rule whose scope is a PATTERN spelling a climb —
// `Read(../shared/**)` — can open no tree. #2918 fails the gate closed on a
// climbing spelling: the opening side never rewrites a rule's text and
// offers a pattern no path spelling that carries a `..` segment, so the row
// reads as a grant over a tree it cannot open, silently, under whatever arms
// the gate — the defect is the row, not the mode (the same reach C351
// takes). The warning names the rule; the forms the gate still reads stay
// silent.
func climbAllowFixture(rules string) string {
	return `
schema empty:
  ok: bool

agent a:
  model: "m"
  output: empty
` + rules + `
workflow w:
  permission: deny
  entry: a
  a -> done
`
}

func climbWarnings(r *CompileResult) []string {
	var messages []string
	for _, d := range r.Diagnostics {
		if d.Code == DiagAllowRuleScopeClimbs {
			messages = append(messages, d.Message)
		}
	}
	return messages
}

// TestAnAllowRuleWhoseScopeClimbsWarns is the witness: a `..` allow on a
// node yields C362, and the message names the rule the author wrote. The
// workflow still compiles — a warning, never a refusal.
func TestAnAllowRuleWhoseScopeClimbsWarns(t *testing.T) {
	t.Parallel()
	r := compileFile(t, climbAllowFixture(`  allow: ["Read(../shared/**)"]`))
	compilesClean(t, r)
	warnings := climbWarnings(r)
	if len(warnings) != 1 {
		t.Fatalf("C362 on a climbing allow: %d time(s), want 1: %+v", len(warnings), r.Diagnostics)
	}
	if !strings.Contains(warnings[0], `Read(../shared/**)`) || !strings.Contains(warnings[0], `agent "a"`) {
		t.Fatalf("the warning does not name the site and the rule: %q", warnings[0])
	}
}

// TestTheAbsoluteFormOfTheSameTreeDoesNotWarn is the witness's other arm
// (the ticket's): the absolute form of the same tree is not the defect, and
// no C362 arrives.
func TestTheAbsoluteFormOfTheSameTreeDoesNotWarn(t *testing.T) {
	t.Parallel()
	r := compileFile(t, climbAllowFixture(`  allow: ["Read(/srv/shared/**)"]`))
	compilesClean(t, r)
	if warnings := climbWarnings(r); len(warnings) != 0 {
		t.Fatalf("C362 on an absolute allow: %d time(s), want 0: %+v", len(warnings), warnings)
	}
}

// TestScopeClimbWarningsReachEveryDeclarationSite: the workflow's allow list
// is warned like a node's — one warning per row written as a climb, each
// naming its rule and the site.
func TestScopeClimbWarningsReachEveryDeclarationSite(t *testing.T) {
	t.Parallel()
	src := `
schema empty:
  ok: bool

agent a:
  model: "m"
  output: empty

workflow w:
  permission: deny
  allow: ["Read(../shared/**)", "Write(docs/../out/**)", "Read(/srv/shared/**)"]
  entry: a
  a -> done
`
	r := compileFile(t, src)
	compilesClean(t, r)
	warnings := climbWarnings(r)
	if len(warnings) != 2 {
		t.Fatalf("C362 on two climbing allows beside a clean one: %d time(s), want 2: %+v", len(warnings), warnings)
	}
	for _, rule := range []string{"Read(../shared/**)", "Write(docs/../out/**)"} {
		found := false
		for _, m := range warnings {
			if strings.Contains(m, rule) && strings.Contains(m, `workflow "w"`) {
				found = true
			}
		}
		if !found {
			t.Errorf("no C362 names the rule %q at the workflow: %q", rule, warnings)
		}
	}
}

// TestAScopeClimbAllowWarnsUnderNoModeToo: the defect is the row, so the
// warning does not wait for a mode that arms the gate — an inert list is
// C111's verdict, and the row stays broken the day --permission arms it.
func TestAScopeClimbAllowWarnsUnderNoModeToo(t *testing.T) {
	t.Parallel()
	r := compileFile(t, `
schema empty:
  ok: bool

agent a:
  model: "m"
  output: empty
  allow: ["Read(../shared/**)"]

workflow w:
  entry: a
  a -> done
`)
	compilesClean(t, r)
	if warnings := climbWarnings(r); len(warnings) != 1 {
		t.Fatalf("C362 beside an unarmed gate: %d time(s), want 1: %+v", len(warnings), warnings)
	}
}

// TestEveryScopeThatClimbsOnAPathDimensionWarns: one row per family whose
// opening side reads a path — the verdict the parity test in
// pkg/backend/permission holds to the real gate. A false negative here is a
// row that reads as a grant over a tree it cannot open. The message claims
// no more than the gate does: on a search tool a call whose PATTERN spells
// the scope as text still meets the row, so "opens nothing" would be false
// there — the rule cannot open the tree it names is true everywhere.
func TestEveryScopeThatClimbsOnAPathDimensionWarns(t *testing.T) {
	t.Parallel()
	for _, rule := range []string{
		"Read(../shared/**)",                     // the reported shape
		"Write(docs/../out/**)",                  // a climb that lands back inside
		"Read(../**)",                            // a bare climb
		"Read(../shared/*)",                      // a single-star climb
		"Read(/srv/docs/../shared/**)",           // a climb under an absolute root is withheld the same
		"Read(./sub/../shared/**)",               // a `./`-prefixed scope is read as sent
		"LS(../shared/**)",                       // the listing tool
		"Glob(../shared/**)",                     // the glob tool's pattern is a path
		"Glob(path:../shared/**)",                // its path dimension
		"Grep(path:../shared/**)",                // a search's path dimension
		"workspace_grep(path:../shared/**)",      // claw's search, the same dimension
		"WebFetch(https://e.com/docs/../**)",     // a fetched URL, offered to patterns only when its decoded path does not climb
		"WebFetch(https://e.com/docs/%2e%2e/**)", // decoded by the gate: the same climb
		"WebFetch(https://e.com/docs/..%2f**)",   // an encoded slash is a slash
		"Grep(../shared/**)",                     // a search's bare scope is read as its pattern AND its root: never a climbing root
		"workspace_grep(../shared/**)",
		"mcp__fs__read(path=../shared/**)", // an MCP row's k=v
		"mcp__fs__read(path=/srv/../secrets/**)",
		"mcp__fs__read(a=x b=../y/**)",  // a climb beyond the first k=v token
		"mcp__fs__*(path=../shared/**)", // an MCP tool glob, read through the join
	} {
		rule := rule
		t.Run(rule, func(t *testing.T) {
			t.Parallel()
			r := compileFile(t, climbAllowFixture(`  allow: ["`+rule+`"]`))
			compilesClean(t, r)
			warnings := climbWarnings(r)
			if len(warnings) != 1 || !strings.Contains(warnings[0], rule) {
				t.Fatalf("C362 on %q: %d time(s), want 1 naming the rule: %q (all: %+v)", rule, len(warnings), warnings, r.Diagnostics)
			}
			if !strings.Contains(warnings[0], "cannot open the tree it names") || strings.Contains(warnings[0], "opens nothing") {
				t.Errorf("C362 on %q claims more than the gate does: %q", rule, warnings[0])
			}
		})
	}
}

// TestTheScopeShapesTheGateStillReadsDoNotWarn: every allow row the gate
// still reads as written stays silent — an exact scope names one spelling
// whole and reads it as sent, a scope under the workspace never climbs, an
// unbounded scope leaves no call out, a shell command and a search query are
// one text candidate whatever they hold. So does a row that can meet no
// candidate with or without the climb (a quoted scope, a dimension prefix
// the tool does not offer, a bare scope on an MCP tool): the hint would not
// be its fix — their own warning is C363 (#4660). And the closing kinds
// read every spelling, so a row written against the climb itself keeps
// biting.
func TestTheScopeShapesTheGateStillReadsDoNotWarn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		rules string
	}{
		{"an exact scope reads the spelling as sent", `  allow: ["Read(../shared/notes.md)"]`},
		{"a scope under the workspace", `  allow: ["Read(shared/**)"]`},
		{"the absolute form of the tree", `  allow: ["Read(/srv/shared/**)"]`},
		{"an unbounded scope leaves no call out", `  allow: ["Read(**)"]`},
		{"a shell command is one candidate", `  allow: ["Bash(../x:*)"]`},
		{"a shell command spelling k=v is still one candidate", `  allow: ["Bash(command=../x/*)"]`},
		{"a search query is one candidate", `  allow: ["WebSearch(../x/**)"]`},
		{"a search's bare scope that spells no climb", `  allow: ["Grep(../shared/re)"]`},
		{"a quoted scope", `  allow: ["Read(\"../shared/**\")"]`},
		{"a `path:` prefix on a file tool", `  allow: ["Read(path:../shared/**)"]`},
		{"a `path:` prefix on a file tool, a climb of its own behind it", `  allow: ["Read(path:sub/../shared/**)"]`},
		{"a `domain:` host spelled with a path", `  allow: ["WebFetch(domain:e.com/../**)"]`},
		{"a bare host spelled with a path", `  allow: ["WebFetch(e.com/../**)"]`},
		{"a decoded slash is no climb", `  allow: ["WebFetch(https://e.com/a%2fb/**)"]`},
		{"a bare scope on an MCP tool", `  allow: ["mcp__fs__read(../shared/**)"]`},
		{"a non-MCP tool glob spelling k=v", `  allow: ["Rea*(k=../x/**)"]`},
		{"a deny written against the climb itself", `  deny: ["Read(**/../**)"]`},
		{"an ask written against the climb itself", `  ask: ["Read(../shared/**)"]`},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := compileFile(t, climbAllowFixture(tc.rules))
			compilesClean(t, r)
			if warnings := climbWarnings(r); len(warnings) != 0 {
				t.Fatalf("C362 fired where the climb is not what withholds the row: %q", warnings)
			}
		})
	}
}
