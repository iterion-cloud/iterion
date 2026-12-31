package ir

import (
	"strconv"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/permission"
)

// dq spells one rule as the DSL's double-quoted list item. The language
// takes no single quotes, and its string keeps a backslash before a double
// quote as written — so a rule that carries quotes is spelled here the way
// the compiler reads it back: `Read(\"shared/**\")`.
func dq(rule string) string { return `"` + rule + `"` }

func inertAllowWarnings(r *CompileResult) []string {
	var messages []string
	for _, d := range r.Diagnostics {
		if d.Code == DiagAllowRuleScopeOpensNothing {
			messages = append(messages, d.Message)
		}
	}
	return messages
}

// inertAllowCases are the spellings C363 names: the four the ticket measured
// and those measured after them. Each carries the words of its hint, and the
// words of another case that must not be spoken for it.
var inertAllowCases = []struct {
	name     string
	rule     string
	named    string // the hint's words
	notNamed string // the other cases' words, which must not be spoken here
}{
	{"the reported quoted scope", `Read(\"sub/shared/**\")`, "no path, host, URL or argument a call is meant to open begins or ends with one; write the scope without them: `sub/shared/**`", "search's root"},
	{"a quote around the wildcard alone", `Read(sub/shared/'**')`, "write the scope without them: `sub/shared/**`", "search's root"},
	{"the reported `path:` scope on a file tool", `Read(path:sub/shared/**)`, "`path:` names a search's root (Grep, Glob, workspace_grep); Read reads the path itself: `sub/shared/**`", "spells a climb"},
	{"`path:` on the listing tool", `LS(path:sub/shared/**)`, "LS reads the path itself: `sub/shared/**`", "spells a climb"},
	{"`path:` on a fetched URL", `WebFetch(path:example.com/**)`, "WebFetch reads a URL (`https://example.com/x/**`) or a host (`domain:example.com`), never a path", "reads the path itself"},
	{"`domain:` off WebFetch", `Read(domain:example.com/**)`, "`domain:` names a WebFetch host, and Read offers no such dimension", "search's root"},
	{"a `domain:` naming no host", "WebFetch(domain:)", "`domain:` names no host: name the host (`domain:example.com`)", "search's root"},
	{"the reported host spelled with a path", `WebFetch(domain:example.com/**)`, "a host has no path; name the host alone: `domain:example.com`", "lower case"},
	{"a bare host spelled with a path", `WebFetch(example.com/x/**)`, "a host has no path: name the URL (`https://example.com/x/**`) or the host (`domain:example.com`)", "name the host alone"},
	{"the host in upper case", `WebFetch(domain:Example.com)`, "the fetcher does not read this spelling: `domain:example.com`", "has no path"},
	{"the host in Unicode, as the fetcher maps it", `WebFetch(domain:É.com)`, "the fetcher does not read this spelling: `domain:xn--9ca.com`", "has no path"},
	{"a port that is no number", `WebFetch(domain:example.com:port)`, "the fetcher refuses this host as written", "does not read this spelling"},
	{"a quoted value at the end of an MCP join", `mcp__x__y(a=\"b\")`, "write the scope without them: `a=b`", "search's root"},
	{"the reported bare scope on an MCP tool", `mcp__fs__read(sub/shared/**)`, "the gate reads this tool's call as its `name=value` arguments, and a scope with no `=` names none", "search's root"},
	{"`path:` on an MCP tool", `mcp__fs__read(path:sub/shared/**)`, "the gate reads an MCP tool's call as its `name=value` arguments: `path=sub/shared/**`", "reads the path itself"},
	{"a command prefix naming no argument", `mcp__shell__exec(git push:*)`, "a scope with no `=` names none", "search's root"},
	{"a quoted k=v scope", `mcp__fs__read(\"path=sub/**\")`, "write the scope without them: `path=sub/**`", "name=value"},
	{"a quoted host spelled in part: no spelling offered, the whole forms named", `WebFetch(\"domain:example.com:port*\")`, "spells a host only in part — a wildcard in it —, which this warning does not read further: if that is not what you meant, name the host whole (`domain:example.com`) or the URL (`https://example.com/**`)", "write the scope without them"},
	{"a quoted partial host the gate reads unquoted: the same words, for it is not read", `WebFetch(\"*.example.com\")`, "which this warning does not read further", "write the scope without them"},
	{"a quoted empty scope", `Read(\"\")`, "the scope without them is empty: name the scope the rule should grant", "write the scope without them"},
}

// TestAnAllowRuleWhoseScopeOpensNothingWarns is C363's witness (#4660): each
// spelling the gate's opening side offers no candidate of its tool yields one
// warning on a node, naming the rule and the site, and carrying the hint that
// names the dimension. The workflow still compiles — a warning, never a
// refusal — and C362 stays silent beside it: the climb is not what withholds
// these rows.
func TestAnAllowRuleWhoseScopeOpensNothingWarns(t *testing.T) {
	t.Parallel()
	for _, tc := range inertAllowCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := compileFile(t, climbAllowFixture(`  allow: [`+dq(tc.rule)+`]`))
			compilesClean(t, r)
			warnings := inertAllowWarnings(r)
			if len(warnings) != 1 {
				t.Fatalf("C363 on %q: %d time(s), want 1: %+v", tc.rule, len(warnings), r.Diagnostics)
			}
			// The message quotes the rule as written, backslashes and all.
			m := warnings[0]
			if !strings.Contains(m, strconv.Quote(tc.rule)) || !strings.Contains(m, `agent "a"`) || !strings.Contains(m, "reads as a grant and opens nothing") {
				t.Errorf("the warning does not name the site, the rule and the defect: %q", m)
			}
			if !strings.Contains(m, tc.named) {
				t.Errorf("the warning on %q does not carry its hint %q: %q", tc.rule, tc.named, m)
			}
			// The climb is spoken of a row that spells one alone.
			if strings.Contains(m, "spells a climb") && !strings.Contains(tc.named, "spells a climb") {
				t.Errorf("the warning on %q speaks of a climb the scope does not spell: %q", tc.rule, m)
			}
			if tc.notNamed != "" && strings.Contains(m, tc.notNamed) {
				t.Errorf("the warning on %q speaks another case's words %q: %q", tc.rule, tc.notNamed, m)
			}
			for _, d := range r.Diagnostics {
				if d.Code == DiagAllowRuleScopeClimbs {
					t.Errorf("C362 fired on a row that carries no climb: %q", d.Message)
				}
			}
		})
	}
}

// TestEveryDeclarationSiteSpeaksTheSameWarning: a row is warned the same at
// the workflow's allow list and at a node's — the site's name apart, the
// sentence is one — so the hint reaches an author wherever the row is
// written. One workflow carries each row at both sites.
func TestEveryDeclarationSiteSpeaksTheSameWarning(t *testing.T) {
	t.Parallel()
	for _, tc := range inertAllowCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := compileFile(t, `
schema empty:
  ok: bool

agent a:
  model: "m"
  output: empty
  allow: [`+dq(tc.rule)+`]

workflow w:
  permission: deny
  allow: [`+dq(tc.rule)+`]
  entry: a
  a -> done
`)
			compilesClean(t, r)
			warnings := inertAllowWarnings(r)
			if len(warnings) != 2 {
				t.Fatalf("C363 on %q declared at two sites: %d time(s), want 2: %+v", tc.rule, len(warnings), r.Diagnostics)
			}
			said := map[string]bool{}
			for _, site := range []string{`workflow "w": `, `agent "a": `} {
				m := ""
				for _, warning := range warnings {
					if strings.HasPrefix(warning, site) {
						m = strings.TrimPrefix(warning, site)
					}
				}
				if m == "" {
					t.Fatalf("no C363 names the site %s for %q: %q", site, tc.rule, warnings)
				}
				if !strings.HasPrefix(m, "allow rule "+strconv.Quote(tc.rule)+" reads as a grant and opens nothing but a call that repeats its own misspelling — ") {
					t.Errorf("the warning at %s does not name the rule and the defect: %q", site, m)
				}
				if !strings.Contains(m, tc.named) {
					t.Errorf("the warning at %s does not carry its hint %q: %q", site, tc.named, m)
				}
				if tc.notNamed != "" && strings.Contains(m, tc.notNamed) {
					t.Errorf("the warning at %s speaks another case's words %q: %q", site, tc.notNamed, m)
				}
				said[m] = true
			}
			if len(said) != 1 {
				t.Errorf("the two sites do not say the same of %q: %q", tc.rule, warnings)
			}
		})
	}
}

// TestTheScopeSpelledAsTheGateReadsItDoesNotWarn: every fix C363 hands
// back is a spelling that warns of nothing — neither C363 nor C362 — and so
// is every form the gate reads as written, with or without a quote or a
// prefix a text scope may carry.
func TestTheScopeSpelledAsTheGateReadsItDoesNotWarn(t *testing.T) {
	t.Parallel()
	for _, rule := range []string{
		"Read(sub/shared/**)",
		"Read(**.env)",
		`Bash(\"echo hi\")`,
		"Bash(path:echo hi:*)",
		`Grep(\"secret/**\")`,
		`Glob(path:\"sub/shared/**\")`,
		"Grep(path:sub/shared/**)",
		"WebFetch(https://example.com/**)",
		"WebFetch(domain:example.com)",
		"WebFetch(domain:example.com*)",
		"WebFetch(example.com:8443)",
		"WebFetch(https://Example.com/**)",
		"mcp__fs__read(path=sub/shared/**)",
		"mcp__fs__read(path*)",
		"mcp__shell__exec(cmd:*)",
		"mcp__fs__read(**/*.md)",
		"Read(path:*)",
		"Read(path:sub/shared/secret.md)",
		"Read",
		"Read(**)",
		// A quote inside a scope belongs to a name the gate opens as sent.
		"Read(say'hi.md)",
		`Read(sub/*/\"x\".md)`,
		`mcp__fs__read(path=it's.md)`,
		// A text the gate meets as sent, or nothing to read.
		"WebFetch(ftp://example.com/file)",
		"WebFetch(//)",
		"mcp__time__now()",
	} {
		rule := rule
		t.Run(rule, func(t *testing.T) {
			t.Parallel()
			r := compileFile(t, climbAllowFixture(`  allow: [`+dq(rule)+`]`))
			compilesClean(t, r)
			if warnings := inertAllowWarnings(r); len(warnings) != 0 {
				t.Fatalf("C363 on a scope the gate reads: %q", warnings)
			}
			if warnings := climbWarnings(r); len(warnings) != 0 {
				t.Fatalf("C362 on a scope that carries no climb: %q", warnings)
			}
		})
	}
}

// TestAScopeClimbAllowWarnsOfTheClimbAlone: C363 stays silent on the rows
// that are C362's — the climb is what withholds them, and C362's remedy is
// their fix. The two codes name two defects.
func TestAScopeClimbAllowWarnsOfTheClimbAlone(t *testing.T) {
	t.Parallel()
	for _, rule := range []string{"Read(../shared/**)", "Read(/srv/docs/../shared/**)", "Grep(path:../shared/**)", "WebFetch(https://example.com/docs/../**)", "mcp__fs__read(path=../shared/**)"} {
		rule := rule
		t.Run(rule, func(t *testing.T) {
			t.Parallel()
			r := compileFile(t, climbAllowFixture(`  allow: ["`+rule+`"]`))
			compilesClean(t, r)
			if warnings := inertAllowWarnings(r); len(warnings) != 0 {
				t.Fatalf("C363 on a climbing scope that is C362's: %q", warnings)
			}
			if warnings := climbWarnings(r); len(warnings) != 1 {
				t.Fatalf("C362 on a climbing allow: %d time(s), want 1: %q", len(warnings), warnings)
			}
		})
	}
}

// TestARowThatClimbsAndIsMisspelledGetsItsWarnings: a scope can carry a
// climb beside its misspelling — behind a `path:`, inside a quoted scope.
// C362 reads a climb in a path or in a joined value, not behind a `path:` it
// does not read as a path: there C363 alone names the row and carries the
// climb's remedy itself, handing back no path — the spelling it would hand
// back would open nothing too. Where C362 does read the climb, the row gets
// both warnings, one defect each. A scope that names no path is not told of
// one.
func TestARowThatClimbsAndIsMisspelledGetsItsWarnings(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		rule, said string
		c362       int  // the warnings C362 owes the row
		note       bool // whether C363 speaks the climb
	}{
		{"Read(path:../shared/**)", "Read reads the path itself — and the path it names spells a climb, which opens nothing either: write the scope from its root, with no `..`", 0, true},
		{"LS(path:../shared/**)", "LS reads the path itself — and the path it names spells a climb, which opens nothing either", 0, true},
		{"mcp__fs__read(path:../shared/**)", "the gate reads an MCP tool's call as its `name=value` arguments — and the path it names spells a climb, which opens nothing either", 0, true},
		{`Read(\"sub/../shared/**\")`, "write the scope without them — and the path it names spells a climb, which opens nothing either", 1, true},
		{`mcp__fs__read(a=../y/** b=\"c\")`, "write the scope without them — and the path it names spells a climb", 1, true},
		{`mcp__fs__read(\"path=x ../../y/**\")`, "write the scope without them — and the path it names spells a climb", 1, true},
		{"mcp__fs__read(path:)", "the gate reads an MCP tool's call as its `name=value` arguments", 0, false},
	} {
		tc := tc
		t.Run(tc.rule, func(t *testing.T) {
			t.Parallel()
			r := compileFile(t, climbAllowFixture(`  allow: ["`+tc.rule+`"]`))
			compilesClean(t, r)
			warnings := inertAllowWarnings(r)
			if len(warnings) != 1 || !strings.Contains(warnings[0], tc.said) {
				t.Fatalf("C363 on %q does not say %q: %q", tc.rule, tc.said, warnings)
			}
			if strings.Contains(warnings[0], "reads the path itself: `") || strings.Contains(warnings[0], "arguments: `") || strings.Contains(warnings[0], "without them: `") {
				t.Errorf("C363's hint on a climbing row hands back a path: %q", warnings[0])
			}
			if said := strings.Contains(warnings[0], "spells a climb"); said != tc.note {
				t.Errorf("C363 on %q speaks of a climb %v, want %v: %q", tc.rule, said, tc.note, warnings[0])
			}
			if climb := climbWarnings(r); len(climb) != tc.c362 {
				t.Fatalf("C362 on %q: %d time(s), want %d: %q", tc.rule, len(climb), tc.c362, climb)
			}
		})
	}
}

// TestScopeOpensNothingWarningsReachEveryDeclarationSite: the workflow's
// allow list is warned like a node's — one warning per misspelled row, each
// naming its rule and the site — and the closing kinds are not read: a deny
// or an ask meets more candidates than an allow, so the same spelling there
// is not this warning's to name.
func TestScopeOpensNothingWarningsReachEveryDeclarationSite(t *testing.T) {
	t.Parallel()
	r := compileFile(t, `
schema empty:
  ok: bool

agent a:
  model: "m"
  output: empty
  deny: ["Read(\"sub/shared/**\")"]
  ask: ["Read(path:sub/shared/**)"]

workflow w:
  permission: deny
  allow: ["Read(\"sub/shared/**\")", "Read(path:sub/shared/**)", "Read(sub/shared/**)"]
  entry: a
  a -> done
`)
	compilesClean(t, r)
	warnings := inertAllowWarnings(r)
	if len(warnings) != 2 {
		t.Fatalf("C363 on two misspelled allows beside a clean one: %d time(s), want 2: %+v", len(warnings), r.Diagnostics)
	}
	for _, rule := range []string{`Read(\"sub/shared/**\")`, "Read(path:sub/shared/**)"} {
		found := false
		for _, m := range warnings {
			if strings.Contains(m, strconv.Quote(rule)) && strings.Contains(m, `workflow "w"`) {
				found = true
			}
		}
		if !found {
			t.Errorf("no C363 names the rule %q at the workflow: %q", rule, warnings)
		}
	}
}

// TestAScopeOpensNothingWarnsUnderNoModeToo: the defect is the row, so the
// warning does not wait for a mode that arms the gate — the row stays broken
// the day --permission arms it.
func TestAScopeOpensNothingWarnsUnderNoModeToo(t *testing.T) {
	t.Parallel()
	r := compileFile(t, `
schema empty:
  ok: bool

agent a:
  model: "m"
  output: empty
  allow: ["mcp__fs__read(sub/shared/**)"]

workflow w:
  entry: a
  a -> done
`)
	compilesClean(t, r)
	if warnings := inertAllowWarnings(r); len(warnings) != 1 {
		t.Fatalf("C363 beside an unarmed gate: %d time(s), want 1: %+v", len(warnings), r.Diagnostics)
	}
}

// TestEveryInertScopeCaseHasItsWords: the gate names six misspellings, and
// the compiler has a sentence for each — a case added to the gate without
// its words here would warn with an empty why, a warning that names the
// rule and cannot say what is wrong with it.
func TestEveryInertScopeCaseHasItsWords(t *testing.T) {
	t.Parallel()
	for _, rule := range []string{
		`Read(\"sub/shared/**\")`,
		"Read(path:sub/shared/**)",
		"WebFetch(domain:example.com/**)",
		"WebFetch(domain:Example.com)",
		"WebFetch(domain:example.com:port)",
		"mcp__fs__read(sub/shared/**)",
	} {
		why, named := scopeOpensNothing(rule)
		if !named || !strings.HasPrefix(why, " — ") || strings.HasSuffix(why, " — ") {
			t.Errorf("%q: why = %q, named %v — a case of the gate with no words here", rule, why, named)
		}
	}
}

// TestTheHintOffersTheScopeWithoutItsQuotesOnlyAsAFixOrAClimb: "write the
// scope without them" sends the author to a second spelling, and that
// spelling must be one the gate honours or names again — a fix, or a climb's
// (named again, with its climb). Where the gate hands neither back — the
// scope without its quotes spells a host in part, honoured or dead and not
// read, or is empty — the hint says so instead (#4660, round 4: the row
// `WebFetch("domain:example.com:port*")` was told to drop its quotes, and landed
// on a rule that opens nothing and is named nowhere).
func TestTheHintOffersTheScopeWithoutItsQuotesOnlyAsAFixOrAClimb(t *testing.T) {
	t.Parallel()
	for _, rule := range []string{
		`Read(\"sub/shared/**\")`,
		`Read(sub/shared/'**')`,
		`mcp__x__y(a="b")`,
		`Read(\"sub/../shared/**\")`,
		`WebFetch(\"domain:example.com:port*\")`,
		`WebFetch(\"*.example.com\")`,
		`Read(\"\")`,
	} {
		why, named := scopeOpensNothing(rule)
		inert, _ := permission.RuleScopeOpensNothing(rule)
		if !named {
			t.Errorf("%q is not named", rule)
			continue
		}
		if offered := strings.Contains(why, "write the scope without them"); offered != (inert.Fix != "" || inert.Climbs) {
			t.Errorf("%q: the hint offers the scope without its quotes %v, where the gate hands back a fix %q and says a climb %v: %q", rule, offered, inert.Fix, inert.Climbs, why)
		}
		switch {
		case inert.HostInPart:
			if !strings.Contains(why, "spells a host only in part") || !strings.Contains(why, "does not read further") || !strings.Contains(why, "(`domain:example.com`)") || !strings.Contains(why, "(`https://example.com/**`)") {
				t.Errorf("%q: a host spelled in part is not said as unread, with the whole forms named: %q", rule, why)
			}
		case inert.Fix == "" && !inert.Climbs:
			if !strings.Contains(why, "the scope without them is empty") {
				t.Errorf("%q: no fix, no climb, no host in part, and the empty scope is not said so: %q", rule, why)
			}
		}
	}
}
