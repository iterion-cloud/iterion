package ir

import (
	"strconv"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/permission"
)

func closingRuleWarnings(r *CompileResult) []string {
	var messages []string
	for _, d := range r.Diagnostics {
		if d.Code == DiagClosingRuleScopeBitesNothing {
			messages = append(messages, d.Message)
		}
	}
	return messages
}

// closingVerbs are the words one closing kind speaks where the other speaks
// its own: what the gate does to a call the rule meets.
var closingVerbs = map[string]string{"deny": "refused", "ask": "asked about"}

// closingClaims are the sentence's head, per kind: what the row reads as,
// and what it fails to do.
var closingClaims = map[string]string{
	"deny": "reads as a refusal and refuses nothing but a call that repeats its own misspelling",
	"ask":  "reads as a pause and pauses nothing but a call that repeats its own misspelling",
}

// closingWords spells a case's words for one kind: REFUSED stands for the
// kind's verb, and REFUSE for what the rule should do.
func closingWords(words, kind string) string {
	should := "refuse"
	if kind == "ask" {
		should = "ask about"
	}
	return strings.NewReplacer("REFUSED", closingVerbs[kind], "REFUSE", should).Replace(words)
}

// ruleFixture declares one rule of a kind on a node.
func ruleFixture(kind, rule string) string {
	return climbAllowFixture("  " + kind + ": [" + dq(rule) + "]")
}

// closingCases are the spellings C364 names, with the words of its hint and
// those of another case that must not be spoken for it. Each is read as a
// deny and as an ask; the words differ by the kind's verb alone.
var closingCases = []struct {
	name, rule, named, notNamed string
}{
	{"the reported quoted scope", `Read(\"sub/shared/**\")`, "write the scope without them: `sub/shared/**`", "search's root"},
	{"a quote around the wildcard alone", `Read(sub/shared/'**')`, "write the scope without them: `sub/shared/**`", "search's root"},
	{"a quoted climbing scope: the climb is the fix on this side, and no climb is spoken", `Read(\"sub/../shared/**\")`, "write the scope without them: `sub/../shared/**`", "spells a climb"},
	{"a quoted climbing scope at one end: the same fix", `Read(\"sub/../shared/**)`, "write the scope without them: `sub/../shared/**`", "spells a climb"},
	{"a quoted k=v scope", `mcp__fs__read(\"path=sub/**\")`, "write the scope without them: `path=sub/**`", "name=value"},
	{"a quoted host spelled in part: no spelling offered, the whole forms named", `WebFetch(\"domain:example.com:port*\")`, "spells a host only in part — a wildcard in it —, which this warning does not read further", "write the scope without them"},
	{"a quoted empty scope", `Read(\"\")`, "the scope without them is empty: name the scope the rule should REFUSE", "write the scope without them"},
	{"the reported `path:` scope on a file tool", "Read(path:sub/shared/**)", "`path:` names a search's root (Grep, Glob, workspace_grep); Read reads the path itself: `sub/shared/**`", "spells a climb"},
	{"a climbing `path:` scope: the climb handed back, no climb spoken", "Read(path:../shared/**)", "Read reads the path itself: `../shared/**`", "spells a climb"},
	{"`path:` on the listing tool naming no tree", "LS(path:sub/*.md)", "LS reads the path itself: `sub/*.md`", "all the same"},
	{"`path:` naming a tree on an MCP tool: the walk said", "mcp__fs__read(path:sub/shared/**)", "the gate reads an MCP tool's call as its `name=value` arguments: `path=sub/shared/**` — and a call rooted at or above the tree it names is REFUSED all the same: a path under the tree is not", "reads the path itself"},
	{"`path:` on a fetched URL: no readable call, and the unread said", "WebFetch(path:example.com/**)", "WebFetch reads a URL (`https://example.com/x/**`) or a host (`domain:example.com`), never a path — and a URL the gate cannot read is REFUSED all the same: every scoped rule meets it", "reads the path itself"},
	{"`domain:` off WebFetch", "Read(domain:example.com/**)", "`domain:` names a WebFetch host, and Read offers no such dimension", "search's root"},
	{"a `domain:` naming no host", "WebFetch(domain:)", "`domain:` names no host: name the host (`domain:example.com`) or the URL (`https://example.com/x/**`) — and a URL the gate cannot read is REFUSED all the same", "search's root"},
	{"a host carrying a userinfo: the URL as sent never offers it", "WebFetch(domain:user@example.com)", "neither reading spells it so: write the host as the fetcher reads it: `domain:example.com` — and a URL the gate cannot read is REFUSED all the same", "has no path"},
	{"a quoted host the fetcher refuses: the scope without them is not handed back", `WebFetch(\"domain:example.com:port\")`, "the scope without them names a host the fetcher refuses — its port is no number, or it holds a character no domain may; write the host as a URL names it: `domain:example.com`, `domain:example.com:8443`, `domain:[::1]`", "write the scope without them"},
	{"the reported host spelled with a path", "WebFetch(domain:example.com/**)", "a host has no path; name the host alone: `domain:example.com`, or the URL (`https://example.com/x/**`) — and a URL the gate cannot read is REFUSED all the same", "lower case"},
	{"a bare host spelled with a path", "WebFetch(example.com/x/**)", "a host has no path: name the URL (`https://example.com/x/**`) or the host (`domain:example.com`) — and a URL the gate cannot read is REFUSED all the same", "name the host alone"},
	{"the reported command prefix naming no argument", "mcp__shell__exec(git push:*)", "a scope with no `=` names none: name the argument, as `cmd=git push` names `cmd`", "search's root"},
}

// TestADenyOrAskRuleWhoseScopeBitesNothingWarns is C364's witness (#4687):
// each spelling the gate's closing side offers no candidate of its tool
// yields one warning on a node, for a deny and for an ask alike, naming the
// rule, the kind and the site, and carrying the hint that names the
// dimension. The workflow still compiles — a warning, never a refusal — and
// C362 and C363 stay silent: they read the allow lists alone.
func TestADenyOrAskRuleWhoseScopeBitesNothingWarns(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"deny", "ask"} {
		kind := kind
		for _, tc := range closingCases {
			tc := tc
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				r := compileFile(t, ruleFixture(kind, tc.rule))
				compilesClean(t, r)
				warnings := closingRuleWarnings(r)
				if len(warnings) != 1 {
					t.Fatalf("C364 on %s %q: %d time(s), want 1: %+v", kind, tc.rule, len(warnings), r.Diagnostics)
				}
				// The message quotes the rule as written, backslashes and all.
				m := warnings[0]
				if !strings.HasPrefix(m, `agent "a": `+kind+" rule "+strconv.Quote(tc.rule)+" "+closingClaims[kind]+" — ") {
					t.Errorf("the warning does not name the site, the kind, the rule and the defect: %q", m)
				}
				if named := closingWords(tc.named, kind); !strings.Contains(m, named) {
					t.Errorf("the warning on %q does not carry its hint %q: %q", tc.rule, named, m)
				}
				if tc.notNamed != "" && strings.Contains(m, tc.notNamed) {
					t.Errorf("the warning on %q speaks another case's words %q: %q", tc.rule, tc.notNamed, m)
				}
				if other := closingVerbs[map[string]string{"deny": "ask", "ask": "deny"}[kind]]; strings.Contains(m, other+" ") {
					t.Errorf("the warning on a %s row speaks the other kind's verb %q: %q", kind, other, m)
				}
				for _, d := range r.Diagnostics {
					if d.Code == DiagAllowRuleScopeClimbs || d.Code == DiagAllowRuleScopeOpensNothing {
						t.Errorf("%s fired on a %s row — the two codes read the allow lists alone: %q", d.Code, kind, d.Message)
					}
				}
			})
		}
	}
}

// TestClosingRuleWarningsReachEveryDeclarationSite: a row is warned the same
// at the workflow's list and at a node's — the site's name apart, the
// sentence is one — so the hint reaches an author wherever the row is
// written. One workflow carries each row at both sites, for each kind.
func TestClosingRuleWarningsReachEveryDeclarationSite(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"deny", "ask"} {
		kind := kind
		for _, tc := range closingCases {
			tc := tc
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				r := compileFile(t, `
schema empty:
  ok: bool

agent a:
  model: "m"
  output: empty
  `+kind+`: [`+dq(tc.rule)+`]

workflow w:
  permission: deny
  `+kind+`: [`+dq(tc.rule)+`]
  entry: a
  a -> done
`)
				compilesClean(t, r)
				warnings := closingRuleWarnings(r)
				if len(warnings) != 2 {
					t.Fatalf("C364 on %s %q declared at two sites: %d time(s), want 2: %+v", kind, tc.rule, len(warnings), r.Diagnostics)
				}
				said := map[string]bool{}
				for _, site := range []string{`workflow "w": `, `agent "a": `} {
					m := ""
					for _, warning := range warnings {
						if strings.HasPrefix(warning, site) {
							m = strings.TrimPrefix(warning, site)
						}
					}
					if !strings.HasPrefix(m, kind+" rule "+strconv.Quote(tc.rule)+" "+closingClaims[kind]+" — ") {
						t.Errorf("the warning at %s does not name the rule and the defect: %q", site, m)
					}
					if named := closingWords(tc.named, kind); !strings.Contains(m, named) {
						t.Errorf("the warning at %s does not carry its hint %q: %q", site, named, m)
					}
					said[m] = true
				}
				if len(said) != 1 {
					t.Errorf("the two sites do not say the same of %q: %q", tc.rule, warnings)
				}
			})
		}
	}
}

// TestTheClosingScopeSpelledAsTheGateReadsItDoesNotWarn: the rows the gate
// bites on the closing side warn of nothing — neither C364 nor C362 nor
// C363 — for a deny and an ask alike. Several open nothing as an allow and
// are C363's there: the closing side reads more, and these are its readings.
func TestTheClosingScopeSpelledAsTheGateReadsItDoesNotWarn(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"deny", "ask"} {
		kind := kind
		for _, rule := range []string{
			"Read(sub/shared/**)",
			"Read(../shared/**)", // the climb itself: read as sent by the closing side
			"Read(**.env)",
			"Read(path:notes.md)", // an exact `path:` may name a file
			"Read(say'hi.md)",
			"Read(path:*)",
			"Read(**)",
			"Read",
			// The containment of #3086: a listing or a search rooted at or above the tree is bitten.
			"LS(path:sub/shared/**)",
			"LS(sub/shared/**)",
			"Grep(path:sub/shared/**)",
			"Grep(sub/shared/**)",
			// Text the gate reads as written.
			`Bash(\"echo hi\")`,
			`Grep(\"secret/**\")`,
			// A WebFetch host met as sent, or by every unread URL.
			"WebFetch(domain:Example.com)",
			"WebFetch(domain:É.com)",
			"WebFetch(domain:example.com:port)",
			"WebFetch(https://example.com/**)",
			"WebFetch(HTTPS://example.com/**)",
			// A bare path on an MCP tool, and a scope naming its argument.
			"mcp__fs__read(sub/shared/**)",
			"mcp__fs__read(notes.md)",
			"mcp__fs__read(../shared/**)",
			"mcp__fs__read(path=../shared/**)",
			"mcp__fs__read(path:*)",
			"mcp__fs__read(path*)",
			"mcp__fs__read(my notes/**)", // a bare tree bites every call naming no path
		} {
			rule := rule
			t.Run(kind+"/"+rule, func(t *testing.T) {
				t.Parallel()
				r := compileFile(t, ruleFixture(kind, rule))
				compilesClean(t, r)
				if warnings := closingRuleWarnings(r); len(warnings) != 0 {
					t.Fatalf("C364 on a %s row the gate bites: %q", kind, warnings)
				}
				if warnings := inertAllowWarnings(r); len(warnings) != 0 {
					t.Fatalf("C363 on a %s row: %q", kind, warnings)
				}
				if warnings := climbWarnings(r); len(warnings) != 0 {
					t.Fatalf("C362 on a %s row: %q", kind, warnings)
				}
			})
		}
	}
}

// TestTheOpeningAndClosingKindsKeepTheirOwnWarning pins why the closing side
// has a code of its own: the same spelling is C363's as an allow and C364's
// as a deny, each code reading its lists alone — and a spelling that opens
// nothing as an allow bites as a deny, so C363 names the one row and C364
// the other stays silent.
func TestTheOpeningAndClosingKindsKeepTheirOwnWarning(t *testing.T) {
	t.Parallel()
	r := compileFile(t, `
schema empty:
  ok: bool

workflow w:
  permission: deny
  allow: ["Read(\"sub/shared/**\")", "mcp__fs__read(sub/shared/**)", "Read(sub/shared/**)"]
  deny: ["Read(\"sub/shared/**\")", "mcp__fs__read(sub/shared/**)", "Read(sub/shared/**)"]
  ask: ["Read(path:sub/shared/**)", "LS(path:sub/shared/**)", "Read(../shared/**)"]
  entry: done
`)
	compilesClean(t, r)
	warnings := closingRuleWarnings(r)
	if len(warnings) != 2 {
		t.Fatalf("C364 on two misspelled closing rows beside biting ones: %d time(s), want 2: %+v", len(warnings), r.Diagnostics)
	}
	for _, rule := range []string{`Read(\"sub/shared/**\")`, "Read(path:sub/shared/**)"} {
		found := false
		for _, m := range warnings {
			if strings.Contains(m, strconv.Quote(rule)) && strings.Contains(m, `workflow "w"`) {
				found = true
			}
		}
		if !found {
			t.Errorf("no C364 names the rule %q at the workflow: %q", rule, warnings)
		}
	}
	opened := inertAllowWarnings(r)
	if len(opened) != 2 {
		t.Fatalf("C363 on two misspelled allows beside a clean one: %d time(s), want 2: %q", len(opened), opened)
	}
	for _, m := range opened {
		if strings.Contains(m, strconv.Quote("Read(sub/shared/**)")) || !strings.Contains(m, "allow rule ") {
			t.Errorf("C363 speaks of a row that is not a misspelled allow: %q", m)
		}
	}
}

// TestAClosingRuleWhoseScopeBitesNothingWarnsUnderNoModeToo: the defect is
// the row, so the warning does not wait for a mode that arms the gate — the
// row stays broken the day --permission arms it.
func TestAClosingRuleWhoseScopeBitesNothingWarnsUnderNoModeToo(t *testing.T) {
	t.Parallel()
	r := compileFile(t, `
schema empty:
  ok: bool

agent a:
  model: "m"
  output: empty
  deny: ["mcp__shell__exec(git push:*)"]
  ask: ["WebFetch(domain:example.com/**)"]

workflow w:
  entry: a
  a -> done
`)
	compilesClean(t, r)
	if warnings := closingRuleWarnings(r); len(warnings) != 2 {
		t.Fatalf("C364 beside an unarmed gate: %d time(s), want 2: %+v", len(warnings), r.Diagnostics)
	}
}

// TestEveryScopeThatBitesNothingCaseHasItsWords: the closing predicate names
// four misspellings, in the shapes its words branch on — a fix handed back
// or not, a host in part, a tree walked, a WebFetch row — and the compiler
// has a sentence for each, per kind: a case added to the gate without its
// words here would warn with an empty why. The two host spellings the
// opening side names and the closing side lets through are not its to word.
func TestEveryScopeThatBitesNothingCaseHasItsWords(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"deny", "ask"} {
		kind := kind
		for _, rule := range []string{
			`Read(\"sub/shared/**\")`,
			`Read(\"sub/../shared/**\")`,
			`WebFetch(\"domain:example.com:port*\")`,
			`WebFetch(\"domain:example.com:port\")`,
			`Read(\"\")`,
			"Read(path:sub/shared/**)",
			"Read(domain:example.com/**)",
			"WebFetch(path:example.com/**)",
			"WebFetch(domain:)",
			"WebFetch(domain:user@example.com)",
			"mcp__fs__read(path:sub/shared/**)",
			"mcp__fs__read(path:sub/*.md)",
			"mcp__fs__read(path:cmd_:*)",
			"LS(path:sub/*.md)",
			"WebFetch(domain:example.com/**)",
			"WebFetch(example.com/x/**)",
			"mcp__shell__exec(git push:*)",
		} {
			why, named := scopeBitesNothing(rule, kind)
			if !named || !strings.HasPrefix(why, " — ") || strings.HasSuffix(why, " — ") || strings.Contains(why, "REFUSE") {
				t.Errorf("%s %q: why = %q, named %v — a case of the gate with no words here", kind, rule, why, named)
			}
		}
		for _, rule := range []string{"WebFetch(domain:Example.com)", "WebFetch(domain:example.com:port)"} {
			if _, named := permission.RuleScopeBitesNothing(rule); named {
				t.Errorf("%q is named on the closing side: the URL as sent offers the host, and every unread URL is met", rule)
			}
		}
	}
}

// TestTheClosingHintOffersTheScopeWithoutItsQuotesOnlyAsAFix: "write the
// scope without them" sends the author to a second spelling, and on the
// closing side that spelling is handed back whenever the gate hands one back
// — a climb included, for the closing side reads a path as sent, and no
// climb is spoken. Where the gate hands none back — a host spelled in part,
// a host the fetcher refuses, an empty scope — the hint says so.
func TestTheClosingHintOffersTheScopeWithoutItsQuotesOnlyAsAFix(t *testing.T) {
	t.Parallel()
	for _, rule := range []string{
		`Read(\"sub/shared/**\")`,
		`Read(sub/shared/'**')`,
		`mcp__x__y(a="b")`,
		`Read(\"sub/../shared/**\")`,
		`WebFetch(\"domain:example.com:port*\")`,
		`WebFetch(\"*.example.com\")`,
		`WebFetch(\"domain:example.com:port\")`,
		`Read(\"\")`,
	} {
		inert, _ := permission.RuleScopeBitesNothing(rule)
		if inert.Climbs {
			t.Errorf("%q: the closing side says a climb — it reads a path as sent, and hands the climb back", rule)
		}
		for _, kind := range []string{"deny", "ask"} {
			why, named := scopeBitesNothing(rule, kind)
			if !named {
				t.Errorf("%s %q is not named", kind, rule)
				continue
			}
			if offered := strings.Contains(why, "write the scope without them"); offered != (inert.Fix != "") {
				t.Errorf("%s %q: the hint offers the scope without its quotes %v, where the gate hands back a fix %q: %q", kind, rule, offered, inert.Fix, why)
			}
			switch {
			case inert.HostInPart:
				if !strings.Contains(why, "spells a host only in part") || !strings.Contains(why, "does not read further") || !strings.Contains(why, "(`domain:example.com`)") || !strings.Contains(why, "(`https://example.com/**`)") {
					t.Errorf("%s %q: a host spelled in part is not said as unread, with the whole forms named: %q", kind, rule, why)
				}
			case inert.HostRefused:
				if !strings.Contains(why, "names a host the fetcher refuses") || !strings.Contains(why, "`domain:example.com`, `domain:example.com:8443`, `domain:[::1]`") {
					t.Errorf("%s %q: a refused host's remedy is not named: %q", kind, rule, why)
				}
			case inert.Fix == "":
				if !strings.Contains(why, "the scope without them is empty: name the scope the rule should "+closingWords("REFUSE", kind)) {
					t.Errorf("%s %q: no fix and no host in part, and the empty scope is not said so: %q", kind, rule, why)
				}
			}
		}
	}
}

// TestAClimbBehindAMisspelledClosingRowIsHandedBack: on the opening side a
// climb behind a `path:` withholds the fix and is spoken (C363's words); on
// the closing side the climb is the fix — the gate reads a path as sent —
// and the words hand it back and speak of no climb. C362 reads allow rows
// alone, so the row gets the one warning.
func TestAClimbBehindAMisspelledClosingRowIsHandedBack(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"deny", "ask"} {
		kind := kind
		for _, tc := range []struct{ rule, said string }{
			{"Read(path:../shared/**)", "Read reads the path itself: `../shared/**`"},
			{"LS(path:../x/*.md)", "LS reads the path itself: `../x/*.md`"},
			{"mcp__fs__read(path:../shared/**)", "the gate reads an MCP tool's call as its `name=value` arguments: `path=../shared/**`"},
			{`Read(\"sub/../shared/**\")`, "write the scope without them: `sub/../shared/**`"},
		} {
			tc := tc
			t.Run(kind+"/"+tc.rule, func(t *testing.T) {
				t.Parallel()
				r := compileFile(t, ruleFixture(kind, tc.rule))
				compilesClean(t, r)
				warnings := closingRuleWarnings(r)
				if len(warnings) != 1 || !strings.Contains(warnings[0], tc.said) {
					t.Fatalf("C364 on %s %q does not say %q: %q", kind, tc.rule, tc.said, warnings)
				}
				if strings.Contains(warnings[0], "spells a climb") || strings.Contains(warnings[0], "with no `..`") {
					t.Errorf("C364 on %s %q speaks of a climb: the closing side reads it as sent — %q", kind, tc.rule, warnings[0])
				}
				if climb := climbWarnings(r); len(climb) != 0 {
					t.Errorf("C362 on a %s row: %q", kind, climb)
				}
			})
		}
	}
}
