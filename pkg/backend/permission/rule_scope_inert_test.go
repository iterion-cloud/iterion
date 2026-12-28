package permission

import (
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// inertGate runs the REAL gate under one allow rule on ModeDeny: Allow means
// the rule opened the call.
func inertGate(t *testing.T, root, tool string, input map[string]any, rule string) Decision {
	t.Helper()
	if tool == "" {
		tool = rule[:strings.IndexByte(rule, '(')]
	}
	p := mustPolicy(t, ModeDeny, []string{rule}, nil, nil)
	p.SetPathRoot(root)
	d, _ := p.Evaluate(tool, input)
	return d
}

// spelledAgain builds the rule with its scope replaced by fix.
func spelledAgain(rule, fix string) string {
	open := strings.IndexByte(rule, '(')
	return rule[:open+1] + fix + ")"
}

// TestRuleScopeOpensNothing pins the predicate the compiler's C363 reads,
// spelling by spelling, and TestRuleScopeOpensNothingAgreesWithTheGate holds
// it to what the gate does on the same rows. Six spellings read as a grant
// and open nothing: a quoted scope, `path:` on a tool that offers no such
// dimension, a WebFetch host spelled with a path, a host spelled otherwise
// than the fetcher reads it, a host the fetcher refuses, a scope naming no
// `name=value` on a k=v tool. The rows that stay silent are the ones the
// gate honours or meets as sent, and the ones that are not this predicate's
// to judge.
func TestRuleScopeOpensNothing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rule    string
		why     ScopeInertness
		fix     string
		climbs  bool // the path the scope names spells a climb: no fix is handed back, and the compiler says so
		part    bool // the scope without its quotes spells a WebFetch host only in part: no fix either, said as HostInPart
		notOurs bool // another predicate's, or no single family: the row pins the silence alone
	}{
		{name: "the reported quoted scope", rule: `Read("sub/shared/**")`, why: ScopeQuoted, fix: "sub/shared/**"},
		{name: "a quote around the wildcard alone", rule: `Read(sub/shared/'**')`, why: ScopeQuoted, fix: "sub/shared/**"},
		{name: "a quoted exact scope", rule: `Read("sub/shared/secret.md")`, why: ScopeQuoted, fix: "sub/shared/secret.md"},
		{name: "quoted, single quotes", rule: `Edit('sub/shared/**')`, why: ScopeQuoted, fix: "sub/shared/**"},
		{name: "a quoted URL", rule: `WebFetch("https://e.com/**")`, why: ScopeQuoted, fix: "https://e.com/**"},
		{name: "a quoted k=v scope", rule: `mcp__fs__read("path=sub/**")`, why: ScopeQuoted, fix: "path=sub/**"},
		{name: "a quoted value at the end of an MCP join: a quoting mark at the scope's end, not a value's character", rule: `mcp__x__y(a="b")`, why: ScopeQuoted, fix: "a=b"},
		{name: "a URL ending in a quote: a stray quoting mark at the scope's end", rule: `WebFetch(https://e.com/"x")`, why: ScopeQuoted, fix: `https://e.com/x`},
		{name: "a quoted scope whose path climbs hands back no path", rule: `Read(\"sub/../shared/**\")`, why: ScopeQuoted, climbs: true},
		{name: "a quoted scope at one end, whose path climbs", rule: `Read(\"sub/../shared/**)`, why: ScopeQuoted, climbs: true},
		{name: "a quoted k=v scope whose value climbs hands back no path", rule: `mcp__fs__read(\"path=../y/**\")`, why: ScopeQuoted, climbs: true},
		{name: "a quoted k=v scope whose climb comes with its continuation token, as the gate reads the value", rule: `mcp__fs__read(\"path=x ../../y/**\")`, why: ScopeQuoted, climbs: true},
		{name: "a quoted k=v scope, a continuation token completing the climb in its second value", rule: `mcp__fs__read(\"a=b\" \"../../y/**\")`, why: ScopeQuoted, climbs: true},
		{name: "a quoted host spelled in part hands back no spelling: none is vouched for, and the row says so", rule: `WebFetch("domain:e.com:port*")`, why: ScopeQuoted, part: true},
		{name: "a quoted host spelled in part that the gate reads unquoted: no spelling handed back either, for a partial host is not read", rule: `WebFetch("*.e.com")`, why: ScopeQuoted, part: true},
		{name: "a quoted host spelled in part, in upper case: the case of a partial host is not read", rule: `WebFetch("E.com:port*")`, why: ScopeQuoted, part: true},
		{name: "a quoted empty scope: the scope without them is empty, and is handed back as nothing", rule: `Read("")`, why: ScopeQuoted},
		{name: "a quoted pattern over a URL the gate does not read: the fix is named again", rule: `WebFetch("ftp://e.com/**")`, why: ScopeQuoted, fix: "ftp://e.com/**"},
		{name: "a quoted scope as the DSL's string keeps it, backslashes and all", rule: `Read(\"sub/shared/**\")`, why: ScopeQuoted, fix: "sub/shared/**"},
		{name: "an opening quote alone, as the DSL's string keeps it", rule: `Read(\"sub/shared/**)`, why: ScopeQuoted, fix: "sub/shared/**"},
		{name: "a quoted bare scope on an MCP glob: unquoted, it is named again as bare", rule: `mcp__fs__*("sub/shared/**")`, why: ScopeQuoted, fix: "sub/shared/**"},
		{name: "the reported `path:` scope", rule: "Read(path:sub/shared/**)", why: ScopeAlienDimension, fix: "sub/shared/**"},
		{name: "`path:` on the listing tool", rule: "LS(path:sub/shared/**)", why: ScopeAlienDimension, fix: "sub/shared/**"},
		{name: "`path:` on a fetched URL names no candidate, and no one spelling is the fix", rule: "WebFetch(path:e.com/**)", why: ScopeAlienDimension, fix: ""},
		{name: "`domain:` off WebFetch", rule: "Read(domain:e.com/**)", why: ScopeAlienDimension, fix: ""},
		{name: "a `domain:` naming no host: no candidate equals it", rule: "WebFetch(domain:)", why: ScopeAlienDimension, fix: ""},
		{name: "`domain:` on an MCP tool", rule: "mcp__fs__read(domain:e.com/**)", why: ScopeAlienDimension, fix: ""},
		{name: "`path:` on an MCP tool names the argument with a colon", rule: "mcp__fs__read(path:sub/shared/**)", why: ScopeAlienDimension, fix: "path=sub/shared/**"},
		{name: "the reported host spelled with a path", rule: "WebFetch(domain:e.com/**)", why: ScopeHostWithPath, fix: "domain:e.com"},
		{name: "a host with a path behind it", rule: "WebFetch(domain:e.com/x/**)", why: ScopeHostWithPath, fix: "domain:e.com"},
		{name: "a scheme inside a `domain:` scope", rule: "WebFetch(domain:https://e.com/**)", why: ScopeHostWithPath, fix: ""},
		{name: "a bare host spelled with a path", rule: "WebFetch(e.com/**)", why: ScopeHostWithPath, fix: ""},
		{name: "a path alone on a fetched URL", rule: "WebFetch(/docs/**)", why: ScopeHostWithPath, fix: ""},
		{name: "a host spelled with a query", rule: "WebFetch(domain:e.com?x=*)", why: ScopeHostWithPath, fix: "domain:e.com"},
		{name: "a host in upper case and with a path: one fix for both", rule: "WebFetch(domain:E.com/**)", why: ScopeHostWithPath, fix: "domain:e.com"},
		{name: "a bare host with its port and a path names no single fix", rule: "WebFetch(E.com:8443/**)", why: ScopeHostWithPath, fix: ""},
		{name: "an address spelled with a path, as the URL standard serialises it", rule: "WebFetch(domain:[::FFFF:1.2.3.4]/x)", why: ScopeHostWithPath, fix: "domain:[::ffff:102:304]"},
		{name: "the host in upper case, measured after the four", rule: "WebFetch(domain:E.com)", why: ScopeHostSpelledOtherwise, fix: "domain:e.com"},
		{name: "the host in upper case, a wildcard behind", rule: "WebFetch(domain:E.com*)", why: ScopeHostSpelledOtherwise, fix: "domain:e.com*"},
		{name: "a bare host in upper case", rule: "WebFetch(E.com)", why: ScopeHostSpelledOtherwise, fix: "e.com"},
		{name: "a bare host in upper case, with its port — exact, and no text with a scheme", rule: "WebFetch(E.com:8443)", why: ScopeHostSpelledOtherwise, fix: "e.com:8443"},
		{name: "the host in upper case, a wildcard inside it", rule: "WebFetch(E*.com)", why: ScopeHostSpelledOtherwise, fix: "e*.com"},
		{name: "the host in Unicode, as the fetcher maps it", rule: "WebFetch(domain:É.com)", why: ScopeHostSpelledOtherwise, fix: "domain:xn--9ca.com"},
		{name: "the host in Unicode, a wildcard inside it: no spelling of a partial label", rule: "WebFetch(domain:É*.com)", why: ScopeHostSpelledOtherwise, fix: ""},
		{name: "an address in a spelling the URL serialises another way", rule: "WebFetch(domain:[::FFFF:1.2.3.4])", why: ScopeHostSpelledOtherwise, fix: "domain:[::ffff:102:304]"},
		{name: "an address in hexadecimal, read as the IPv4 it is", rule: "WebFetch(domain:0xa9fea9fe)", why: ScopeHostSpelledOtherwise, fix: "domain:169.254.169.254"},
		{name: "a host carrying a userinfo: the fetcher reads the host without it", rule: "WebFetch(domain:user@e.com)", why: ScopeHostSpelledOtherwise, fix: "domain:e.com"},
		{name: "a host spelled with a percent-encoding the fetcher decodes", rule: "WebFetch(domain:e%2ecom)", why: ScopeHostSpelledOtherwise, fix: "domain:e.com"},
		{name: "a port that is no number", rule: "WebFetch(domain:e.com:port)", why: ScopeHostRefused},
		{name: "a character no domain may hold", rule: "WebFetch(exa mple)", why: ScopeHostRefused},
		{name: "a host in upper case, an empty port and a wildcard: the wildcard extends the port", rule: "WebFetch(domain:E.com:*)", why: ScopeHostSpelledOtherwise, fix: "domain:e.com*"},
		{name: "a bare host whose port is no number, a path behind", rule: "WebFetch(localhost:80a/**)", why: ScopeHostWithPath},
		{name: "a text with a scheme, a wildcard behind, as a pattern", rule: "WebFetch(data:text/plain,hi*)", why: ScopeHostWithPath},
		{name: "a URL of a scheme the gate does not read, as a pattern: the exact list alone carries its text", rule: "WebFetch(ftp://e.com/**)", why: ScopeHostWithPath},
		{name: "a URL written without its scheme, as a pattern", rule: "WebFetch(//e.com/**)", why: ScopeHostWithPath},
		{name: "a prefix idiom that is a readable scheme's in another case: met by the URL as sent — a stated limit", rule: "WebFetch(H:*)", why: ScopeHostSpelledOtherwise, fix: "h*"},
		{name: "a `path:` scope on a fetched URL, exact too: a URL has no file names", rule: "WebFetch(path:e.com)", why: ScopeAlienDimension, fix: ""},
		{name: "a `path:` scope on a fetched URL in the prefix idiom: no host begins with `path:`", rule: "WebFetch(path:e.com/**:*)", why: ScopeAlienDimension, fix: ""},
		{name: "a climbing `path:` scope hands back no path", rule: "Read(path:../shared/**)", why: ScopeAlienDimension, climbs: true},
		{name: "a climbing `path:` scope on the listing tool", rule: "LS(path:../shared/**)", why: ScopeAlienDimension, climbs: true},
		{name: "a climbing `path:` scope on an MCP tool", rule: "mcp__fs__read(path:../shared/**)", why: ScopeAlienDimension, climbs: true},
		{name: "a `path:` scope naming no path", rule: "mcp__fs__read(path:)", why: ScopeAlienDimension},
		{name: "a `path:` pattern on a file tool: a file under a directory named `path:` would meet it — a stated limit", rule: "Read(path:**)", why: ScopeAlienDimension, fix: "**"},
		{name: "a `domain:` idiom on a file tool: a file under a directory named `domain:x` would meet it — a stated limit", rule: "Read(domain:x:*)", why: ScopeAlienDimension},
		{name: "the idiom's tail over the author's own glob is no idiom", rule: "Read(path:**:*)", why: ScopeAlienDimension, fix: "**"},
		{name: "the idiom's tail over the author's own glob, a path behind", rule: "Read(path:sub/*:*)", why: ScopeAlienDimension, fix: "sub/*"},
		{name: "the reported bare scope on an MCP tool", rule: "mcp__fs__read(sub/shared/**)", why: ScopeBareOnJoinedArguments},
		{name: "a climbing bare scope is bare before it is a climb", rule: "mcp__fs__read(../shared/**)", why: ScopeBareOnJoinedArguments},
		{name: "a command prefix naming no argument", rule: "mcp__shell__exec(git push:*)", why: ScopeBareOnJoinedArguments},
		{name: "an exact scope with no `=`", rule: "mcp__fs__read(notes.md)", why: ScopeBareOnJoinedArguments},
		{name: "a bare scope on an MCP glob", rule: "mcp__fs__*(sub/shared/**)", why: ScopeBareOnJoinedArguments},

		// A quote inside the scope belongs to a name: the gate opens the call that carries it.
		{name: "a quote inside a file name", rule: "Read(say'hi.md)"},
		{name: "a quote inside a file name, a wildcard in front", rule: `Read(sub/*/"x".md)`},
		{name: "a quote inside a path pattern", rule: `Edit(sub/it's/**)`},
		{name: "a quote inside an MCP value", rule: `mcp__fs__read(path=it's.md)`},
		// A search reads its whole scope as text, `domain:` spelled or not: a pattern can repeat it.
		{name: "`domain:` on a search is its pattern's text", rule: "Grep(domain:e.com/**)"},
		{name: "`domain:` on a search, exact", rule: "Grep(domain:e.com)"},
		// The prefix idiom compiles to `^path`: a prefix of a host (path.to), not a dimension.
		{name: "the prefix idiom on a fetched URL is a host's prefix", rule: "WebFetch(path:*)"},
		// A URL the gate does not read, met as sent by a call that carries it.
		{name: "a URL of a scheme the gate does not read", rule: "WebFetch(ftp://example.com/file)"},
		{name: "a URL written without its scheme", rule: "WebFetch(//)"},
		{name: "a URL whose scheme is followed by one slash, as a fetcher reads it", rule: "WebFetch(http:/e.com/**)"},
		{name: "a URL written without its scheme, exact: met as sent", rule: "WebFetch(//e.com/x)"},
		{name: "a text with a scheme, exact: met as sent", rule: "WebFetch(data:text/plain,hi)"},
		{name: "a host whose port is no number, exact: read as a text with a scheme, met as sent", rule: "WebFetch(localhost:80a)"},
		// The empty scope names the empty join of a call with no argument.
		{name: "an empty scope on a zero-argument tool", rule: "mcp__time__now()"},
		// Unbounded, or any host.
		{name: "any argument of a fetched URL", rule: "WebFetch(*)"},
		{name: "any argument of a fetched URL, two stars", rule: "WebFetch(**)"},
		{name: "the prefix idiom with no prefix on a fetched URL", rule: "WebFetch(:*)"},
		{name: "any host", rule: "WebFetch(domain:*)"},
		// A host with a wildcard in it is judged on its case alone.
		{name: "a port that is no number, a wildcard behind it", rule: "WebFetch(domain:e.com:port*)"},
		{name: "an address in another spelling, a wildcard behind it", rule: "WebFetch(domain:0xa9fea9fe*)"},
		{name: "the scope spelled as the gate reads it", rule: "Read(sub/shared/**)"},
		{name: "an exact scope whose text carries a colon may name a file: not read as a dimension", rule: "Read(path:sub/shared/secret.md)"},
		{name: "the prefix idiom on a path: `^path` opens every path under a directory spelled so", rule: "Read(path:*)"},
		{name: "the prefix idiom on a key of the join", rule: "mcp__fs__read(path:*)"},
		{name: "the prefix idiom on a host", rule: "WebFetch(e.com:*)"},
		{name: "the fragment idiom", rule: "Read(**.env)"},
		{name: "a quoted shell command is command text", rule: `Bash("echo hi")`},
		{name: "`path:` in a shell command is text", rule: "Bash(path:echo hi:*)"},
		{name: "a quoted search pattern is text", rule: `Grep("secret/**")`},
		{name: "a quoted search's `path:` scope can be met as its pattern", rule: `Glob(path:"sub/shared/**")`},
		{name: "a search's `path:` dimension", rule: "Grep(path:sub/shared/**)"},
		{name: "a URL scope", rule: "WebFetch(https://e.com/**)"},
		{name: "a URL scope cut short of its host", rule: "WebFetch(https:/**)"},
		{name: "a host and a wildcard", rule: "WebFetch(domain:e.com*)"},
		{name: "a bare host and a wildcard", rule: "WebFetch(e.com*)"},
		{name: "a host with its port", rule: "WebFetch(e.com:8443)"},
		{name: "a URL whose host is in upper case is met as sent", rule: "WebFetch(https://E.com/**)"},
		{name: "a key's prefix names an argument", rule: "mcp__fs__read(path*)"},
		{name: "the prefix idiom on a key", rule: "mcp__shell__exec(cmd:*)"},
		{name: "a wildcard-led scope needs no name", rule: "mcp__fs__read(**/*.md)"},
		{name: "a scope naming its arguments", rule: "mcp__fs__read(a=x b=y/**)"},
		{name: "a climbing k=v scope is C362's", rule: "mcp__fs__read(path=../shared/**)", notOurs: true},
		{name: "an unbounded scope", rule: "Read(**)", notOurs: true},
		{name: "the single star", rule: "Read(*)", notOurs: true},
		{name: "the prefix idiom with no prefix", rule: "Read(:*)", notOurs: true},
		{name: "a bare tool row", rule: "Read", notOurs: true},
		{name: "a tool glob that is not MCP names no single family", rule: `Rea*("sub/shared/**")`, notOurs: true},
		{name: "the any-tool glob", rule: `*("sub/shared/**")`, notOurs: true},
		{name: "a class row", rule: `class:shell("x/**")`, notOurs: true},
		{name: "an unparseable rule is ValidateRule's refusal", rule: `Read("../**`, notOurs: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, named := RuleScopeOpensNothing(tc.rule)
			if tc.why == ScopeOpens {
				if named {
					t.Errorf("RuleScopeOpensNothing(%q) names the row: %+v", tc.rule, got)
				}
				return
			}
			if !named || got.Why != tc.why || got.Scope != tc.rule[strings.IndexByte(tc.rule, '(')+1:len(tc.rule)-1] || got.Fix != tc.fix || got.Climbs != tc.climbs || got.HostInPart != tc.part {
				t.Errorf("RuleScopeOpensNothing(%q) = %+v, %v; want why %d, scope as spelled, fix %q, climbs %v, host in part %v", tc.rule, got, named, tc.why, tc.fix, tc.climbs, tc.part)
			}
		})
	}
}

// TestRuleScopeOpensNothingAgreesWithTheGate runs the REAL gate under the
// rows above, each on the call its scope means to open, and holds the
// predicate to what the gate did:
//
//   - a row the gate HONOURS is never named: C363 names no rule that works;
//   - a named row is refused: the grant the author wrote opens nothing;
//   - a Fix is a spelling the gate honours — or one that is named again,
//     one misspelling at a time (a quoted bare scope on an MCP tool).
//
// When summarize grows a case, or a dimension moves to another family, a row
// here goes red between the predicate and the gate.
func TestRuleScopeOpensNothingAgreesWithTheGate(t *testing.T) {
	root := t.TempDir() // a real one: a relative spelling is resolved against it
	for _, dir := range []string{"sub/shared", "sub/x", `sub/y`, `sub/it's`} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, dir, "secret.md"), []byte("s"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{`say'hi.md`, `sub/y/"x".md`, `sub/y/x".md`, `sub/notes.md`} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("s"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	file := func(key, value string) map[string]any { return map[string]any{key: value} }
	read := file("file_path", "sub/shared/secret.md")
	fetch := file("url", "https://e.com/x/admin")
	joined := file("path", "sub/shared/secret.md")
	for _, tc := range []struct {
		rule, tool string
		input      map[string]any
	}{
		{`Read("sub/shared/**")`, "Read", read},
		{`Read(sub/shared/'**')`, "Read", read},
		{`Read("sub/shared/secret.md")`, "Read", read},
		{`Edit('sub/shared/**')`, "Edit", file("path", "sub/shared/secret.md")},
		{`WebFetch("https://e.com/**")`, "WebFetch", fetch},
		{`mcp__fs__read("path=sub/**")`, "mcp__fs__read", joined},
		{`Read(\"sub/shared/**)`, "Read", read},
		{"WebFetch(http:/e.com/**)", "WebFetch", file("url", "http:/e.com/admin")},
		{`mcp__fs__*("sub/shared/**")`, "mcp__fs__read", joined},
		{"Read(path:sub/shared/**)", "Read", read},
		{"LS(path:sub/shared/**)", "LS", file("path", "sub/shared")},
		{"Read(path:../shared/**)", "Read", file("file_path", "../shared/secret.md")},
		{"LS(path:../shared/**)", "LS", file("path", "../shared")},
		{"mcp__fs__read(path:../shared/**)", "mcp__fs__read", file("path", "../shared/secret.md")},
		{"WebFetch(path:e.com/**)", "WebFetch", fetch},
		{"WebFetch(path:e.com)", "WebFetch", fetch},
		{"WebFetch(path:e.com/**:*)", "WebFetch", fetch},
		{"Read(domain:e.com/**)", "Read", read},
		{"Grep(domain:e.com/**)", "Grep", map[string]any{"pattern": "domain:e.com/admin", "path": "sub/x/secret.md"}},
		{"Grep(domain:e.com)", "Grep", map[string]any{"pattern": "domain:e.com", "path": "sub/x/secret.md"}},
		{"WebFetch(path:*)", "WebFetch", file("url", "https://path.to/x")},
		{"mcp__fs__read(domain:e.com/**)", "mcp__fs__read", joined},
		{"mcp__fs__read(path:sub/shared/**)", "mcp__fs__read", joined},
		{"WebFetch(domain:e.com/**)", "WebFetch", fetch},
		{"WebFetch(domain:e.com/x/**)", "WebFetch", fetch},
		{"WebFetch(domain:https://e.com/**)", "WebFetch", fetch},
		{"WebFetch(e.com/**)", "WebFetch", fetch},
		{"WebFetch(/docs/**)", "WebFetch", fetch},
		{"WebFetch(domain:e.com?x=*)", "WebFetch", fetch},
		{"WebFetch(domain:E.com/**)", "WebFetch", fetch},
		{"WebFetch(E.com:8443/**)", "WebFetch", file("url", "https://E.com:8443/x")},
		{"WebFetch(domain:[::FFFF:1.2.3.4]/x)", "WebFetch", file("url", "https://[::FFFF:1.2.3.4]/x")},
		{"WebFetch(domain:E.com)", "WebFetch", fetch},
		{"WebFetch(domain:E.com*)", "WebFetch", fetch},
		{"WebFetch(E.com)", "WebFetch", fetch},
		{"WebFetch(E.com:8443)", "WebFetch", file("url", "https://E.com:8443/x")},
		{"WebFetch(E*.com)", "WebFetch", fetch},
		{"WebFetch(domain:É.com)", "WebFetch", file("url", "https://É.com/")},
		{"WebFetch(domain:É*.com)", "WebFetch", file("url", "https://É.com/")},
		{"WebFetch(domain:[::FFFF:1.2.3.4])", "WebFetch", file("url", "https://[::FFFF:1.2.3.4]/x")},
		{"WebFetch(domain:0xa9fea9fe)", "WebFetch", file("url", "https://0xa9fea9fe/")},
		{"WebFetch(domain:e.com:port)", "WebFetch", file("url", "https://e.com:port/x")},
		{"WebFetch(exa mple)", "WebFetch", file("url", "https://exa mple/")},
		{"WebFetch(domain:E.com:*)", "WebFetch", file("url", "https://e.com:8443/x")},
		{"WebFetch(localhost:80a/**)", "WebFetch", file("url", "https://localhost/x")},
		{"WebFetch(data:text/plain,hi*)", "WebFetch", file("url", "data:text/plain,hi")},
		{"mcp__fs__read(sub/shared/**)", "mcp__fs__read", joined},
		{"mcp__fs__read(../shared/**)", "mcp__fs__read", file("path", "../shared/secret.md")},
		{"mcp__shell__exec(git push:*)", "mcp__shell__exec", file("cmd", "git push")},
		{"mcp__fs__read(notes.md)", "mcp__fs__read", file("path", "notes.md")},
		{"mcp__fs__*(sub/shared/**)", "mcp__fs__read", joined},

		{"Read(sub/shared/**)", "Read", read},
		{"Read(**.env)", "Read", file("file_path", "sub/shared/.env")},
		{"Read(path:*)", "Read", file("file_path", "path/x/notes.md")},
		{"mcp__fs__read(path:*)", "mcp__fs__read", joined},
		{"WebFetch(e.com:*)", "WebFetch", fetch},
		{`Bash("echo hi")`, "Bash", file("command", `"echo hi"`)},
		{"Bash(path:echo hi:*)", "Bash", file("command", "path:echo hi")},
		{`Grep("secret/**")`, "Grep", file("pattern", `"secret/**"`)},
		{`Glob(path:"sub/shared/**")`, "Glob", file("pattern", `path:"sub/shared/**"`)},
		{"Grep(path:sub/shared/**)", "Grep", map[string]any{"pattern": "secret", "path": "sub/shared/secret.md"}},
		{"WebFetch(https://e.com/**)", "WebFetch", fetch},
		{"WebFetch(https:/**)", "WebFetch", fetch},
		{"WebFetch(domain:e.com*)", "WebFetch", fetch},
		{"WebFetch(e.com*)", "WebFetch", fetch},
		{"WebFetch(e.com:8443)", "WebFetch", file("url", "https://e.com:8443/x")},
		{"WebFetch(https://E.com/**)", "WebFetch", file("url", "https://E.com/x/admin")},
		{"WebFetch(*)", "WebFetch", fetch},
		{"WebFetch(**)", "WebFetch", fetch},
		{"WebFetch(:*)", "WebFetch", fetch},
		{"WebFetch(domain:*)", "WebFetch", fetch},
		{"mcp__fs__read(path*)", "mcp__fs__read", joined},
		{"mcp__shell__exec(cmd:*)", "mcp__shell__exec", file("cmd", "git push")},
		{"mcp__fs__read(**/*.md)", "mcp__fs__read", joined},
		{"mcp__fs__read(a=x b=y/**)", "mcp__fs__read", map[string]any{"a": "x", "b": "y/z"}},
		// A quote inside the scope is the call's to carry.
		{"Read(say'hi.md)", "Read", file("file_path", `say'hi.md`)},
		{`Read(sub/*/"x".md)`, "Read", file("file_path", `sub/y/"x".md`)},
		{`Edit(sub/it's/**)`, "Edit", file("path", `sub/it's/secret.md`)},
		{`mcp__fs__read(path=it's.md)`, "mcp__fs__read", file("path", `it's.md`)},
		// A quoting mark at an end: the call the author means carries no quote there.
		{`WebFetch(https://e.com/"x")`, "WebFetch", file("url", "https://e.com/x")},
		{`mcp__x__y(a="b")`, "mcp__x__y", file("a", "b")},
		// A climb behind the misspelling: no fix, and the climb said.
		{`Read(\"sub/../shared/**\")`, "Read", file("file_path", "sub/../shared/secret.md")},
		{`Read(\"sub/../shared/**)`, "Read", file("file_path", "sub/../shared/secret.md")},
		{`mcp__fs__read(\"path=../y/**\")`, "mcp__fs__read", file("path", "../y/z")},
		{"mcp__fs__read(path:)", "mcp__fs__read", file("path", "")},
		{`mcp__fs__read("path=x ../../y/**")`, "mcp__fs__read", file("path", "x ../../y/a/b")},
		{`mcp__fs__read("a=b" "../../y/**")`, "mcp__fs__read", file("a", "b ../../y/x")},
		{`WebFetch("domain:e.com:port*")`, "WebFetch", fetch},
		{`WebFetch("*.e.com")`, "WebFetch", file("url", "https://sub.e.com/x")},
		{"Read(path:**:*)", "Read", read},
		{"Read(path:sub/*:*)", "Read", file("file_path", "sub/notes.md")},
		{"WebFetch(ftp://e.com/**)", "WebFetch", file("url", "ftp://e.com/x/y")},
		{"WebFetch(//e.com/**)", "WebFetch", file("url", "//e.com/x/y")},
		// Met as sent.
		{"WebFetch(//e.com/x)", "WebFetch", file("url", "//e.com/x")},
		{"WebFetch(ftp://example.com/file)", "WebFetch", file("url", "ftp://example.com/file")},
		{"WebFetch(//)", "WebFetch", file("url", "//")},
		{"mcp__time__now()", "mcp__time__now", map[string]any{}},
	} {
		tc := tc
		t.Run(tc.rule, func(t *testing.T) {
			inert, named := RuleScopeOpensNothing(tc.rule)
			opened := inertGate(t, root, tc.tool, tc.input, tc.rule) == Allow
			switch {
			case opened && named:
				t.Errorf("the gate HONOURS %q, and the predicate names the row (%d): C363 would name a rule that works", tc.rule, inert.Why)
			case !opened && !named:
				t.Errorf("the gate refuses %q, and the predicate stays silent — a spelling it does not read yet", tc.rule)
			}
			// What C363's words stand on: where no fix is handed back and no climb
			// is said, the scope without its quotes spells a host in part or is
			// empty — never a spelling the words would offer unread.
			if named && inert.Why == ScopeQuoted && inert.Fix == "" && !inert.Climbs && !inert.HostInPart && unquoteScope(inert.Scope) != "" {
				t.Errorf("%q hands back no fix, says no climb and no host in part, and yet the scope without its quotes is %q", tc.rule, unquoteScope(inert.Scope))
			}
			if !named || inert.Fix == "" {
				return
			}
			fixed := spelledAgain(tc.rule, inert.Fix)
			if inertGate(t, root, tc.tool, tc.input, fixed) == Allow {
				return
			}
			if again, rename := RuleScopeOpensNothing(fixed); !rename {
				t.Errorf("the fix %q of %q neither opens the call nor is named again: C363 would send the author to a second dead spelling (it reads %d, %v)", fixed, tc.rule, again.Why, rename)
			}
		})
	}
}

// TestTheStatedLimits executes the predicate's limits: the rows it names
// although a call that repeats the scope's own misspelling meets them. Each
// is refused on the call the author means, and honoured only by that echo —
// which is why it is named, and why the warning says what it says.
func TestTheStatedLimits(t *testing.T) {
	root := t.TempDir()
	file := func(key, value string) map[string]any { return map[string]any{key: value} }
	for _, dir := range []string{`"sub`, `"sub/shared`, `sub/shared`} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// `"sub/shared/secret.md"` — a path opening and closing on a quote: the
	// only spelling a scope quoted at both ends can meet.
	for _, name := range []string{`sub/shared/secret.md`, `"sub/shared/secret.md"`, "path:notes.md", "domain:x/notes.md", "notes.md"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), []byte("s"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		rule, tool string
		meant      map[string]any // the call the author means: refused
		echo       map[string]any // the call that repeats the misspelling: honoured
	}{
		{`Read("sub/shared/**")`, "Read", file("file_path", "sub/shared/secret.md"), file("file_path", `"sub/shared/secret.md"`)},
		{"Read(path:**)", "Read", file("file_path", "notes.md"), file("file_path", "path:notes.md")},
		{"Read(domain:x:*)", "Read", file("file_path", "notes.md"), file("file_path", "domain:x/notes.md")},
		{`mcp__x__y(a="b")`, "mcp__x__y", file("a", "b"), file("a", `"b"`)},
		{"mcp__shell__exec(git push:*)", "mcp__shell__exec", file("cmd", "git push"), file("git push", "origin main")},
		{`WebFetch(https://e.com/"x")`, "WebFetch", file("url", "https://e.com/x"), file("url", `https://e.com/"x"`)},
		{"WebFetch(H:*)", "WebFetch", file("url", "https://e.com/x"), file("url", "HTTP://example.com/x")},
	} {
		if _, named := RuleScopeOpensNothing(tc.rule); !named {
			t.Errorf("%q is a stated limit, and the predicate no longer names it", tc.rule)
		}
		if inertGate(t, root, tc.tool, tc.meant, tc.rule) != Deny {
			t.Errorf("the gate honours %q on the call the author means — not a limit, a false positive: %v", tc.rule, tc.meant)
		}
		if inertGate(t, root, tc.tool, tc.echo, tc.rule) != Allow {
			t.Errorf("the gate refuses %q on the call that repeats its misspelling — the limit's reason is gone: %v", tc.rule, tc.echo)
		}
	}
}

// TestAPartialHostIsNotRead pins the limit C363's words are written against:
// a WebFetch host with a wildcard in it is judged on its case alone, never
// read whole. `WebFetch(domain:e.com:port*)` opens nothing — no call's host
// reads as its pattern — and is named nowhere: offered as the remedy of the
// quoted row, it would trade a warned rule for a silent one. `WebFetch(*.e.com)`
// opens what its pattern meets. Quoted, both are named for the quote alone,
// and neither is handed back as the fix — said as HostInPart.
func TestAPartialHostIsNotRead(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		rule   string
		urls   []string // under the rule, none of them opens — or each does
		opened bool
	}{
		{"WebFetch(domain:e.com:port*)", []string{"https://e.com/x", "https://e.com:8443/x", "https://e.com:port/x"}, false},
		{"WebFetch(*.e.com)", []string{"https://sub.e.com/x"}, true},
	} {
		if _, named := RuleScopeOpensNothing(tc.rule); named {
			t.Errorf("%q is named: a partial host is judged on its case alone", tc.rule)
		}
		for _, url := range tc.urls {
			if opened := inertGate(t, root, "WebFetch", map[string]any{"url": url}, tc.rule) == Allow; opened != tc.opened {
				t.Errorf("the gate honours %q on %s: %v, want %v", tc.rule, url, opened, tc.opened)
			}
		}
		open := strings.IndexByte(tc.rule, '(')
		quoted := tc.rule[:open+1] + `"` + tc.rule[open+1:len(tc.rule)-1] + `")`
		inert, named := RuleScopeOpensNothing(quoted)
		if !named || inert.Why != ScopeQuoted || inert.Fix != "" || inert.Climbs || !inert.HostInPart {
			t.Errorf("%q = named %v, %+v; want named for its quote alone, no fix, no climb, HostInPart", quoted, named, inert)
		}
	}
}

// TestTheJoinFamilyAgreesWithTheGateOnGeneratedBareRows holds the k=v
// family's bare reading to the gate on rows no hand picked: a scope built
// from argument names, path pieces and separators, in the three shapes
// compileArg gives a scope, beside the `name=` spelling of the same text.
// The contract is the parity test's — a rule the gate honours is never
// named — in both directions where a row can be judged: every named row is
// refused.
func TestTheJoinFamilyAgreesWithTheGateOnGeneratedBareRows(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub/y"), 0o755); err != nil {
		t.Fatal(err)
	}
	pieces := []string{"path", "cmd", "a-b", "x_1", "sub", "y", "z.md", "git push", "notes.md"}
	seps := []string{"", "/", " ", ":", "-", "_", "."}
	shapes := []func(string) string{
		func(s string) string { return s },             // exact
		func(s string) string { return s + ":*" },      // the prefix idiom
		func(s string) string { return s + "*" },       // a glob
		func(s string) string { return "*" + s + "*" }, // a wildcard-led glob
	}
	rng := rand.New(rand.NewSource(4660))
	honoured, named := 0, 0
	for i := 0; i < 4000; i++ {
		var b strings.Builder
		for k := 1 + rng.Intn(3); k > 0; k-- {
			b.WriteString(pieces[rng.Intn(len(pieces))])
			b.WriteString(seps[rng.Intn(len(seps))])
		}
		scope := shapes[rng.Intn(len(shapes))](b.String())
		rule := "mcp__fs__read(" + scope + ")"
		// The call carries the scope's text as the value of `path`, the key
		// the family spells first: a scope naming that key can meet it.
		input := map[string]any{"path": strings.NewReplacer("*", "", ":*", "").Replace(scope)}
		opened := inertGate(t, root, "mcp__fs__read", input, rule) == Allow
		_, isNamed := RuleScopeOpensNothing(rule)
		if opened {
			honoured++
		}
		if isNamed {
			named++
		}
		if opened && isNamed {
			t.Fatalf("row %d: the gate HONOURS %q for path=%q, and the predicate names it", i, rule, input["path"])
		}
		// The same text naming its argument is never named.
		if inert, again := RuleScopeOpensNothing("mcp__fs__read(path=" + scope + ")"); again && inert.Why == ScopeBareOnJoinedArguments {
			t.Fatalf("row %d: a scope naming its argument is named bare: %q", i, "mcp__fs__read(path="+scope+")")
		}
	}
	// Both arms were exercised, or the rows proved nothing.
	if honoured == 0 || honoured == 4000 || named == 0 || named == 4000 {
		t.Fatalf("the rows are lopsided: %d honoured, %d named of 4000", honoured, named)
	}
	t.Logf("4000 generated bare k=v rows: %d honoured by the gate, %d named", honoured, named)
}

// TestWebFetchScopesAgreeWithTheGateOnGeneratedRows holds the WebFetch
// readings — a host with a path behind it, a host spelled otherwise than
// the fetcher reads it, a `path:` prefix, a quote — to the gate on rows no
// hand picked: a scope built from a host spelled eleven ways, a path, a
// wildcard and a dimension prefix, judged against every call of a small set.
// The contract is the parity test's in both directions, and whole over these
// rows: a scope some call opens is never named, and a scope no call opens is
// named — a silent miss here is a reading the predicate lacks. The limits
// (a host with a wildcard in it is judged on its case alone; a refused port)
// are pinned by the hand-picked rows instead.
func TestWebFetchScopesAgreeWithTheGateOnGeneratedRows(t *testing.T) {
	root := t.TempDir()
	hosts := []string{"e.com", "E.com", "e.COM", "sub.e.com", "Sub.E.com", "e.com:8443", "xn--bcher-kva", "Bcher.example", "É.com", "[::1]", "[::FFFF:1.2.3.4]", "path.to"}
	rests := []string{"", "*", "/**", "/*", "/x/**", "?q=*", "#f*", "/**:*"}
	prefixes := []string{"", "domain:", "path:"}
	calls := []map[string]any{
		{"url": "https://e.com/x/admin"}, {"url": "https://E.com/x/admin"}, {"url": "https://sub.e.com/"},
		{"url": "https://e.com:8443/x"}, {"url": "https://xn--bcher-kva/y"}, {"url": "https://e.com/"},
		{"url": "https://bcher.example/z"}, {"url": "https://xn--9ca.com/"}, {"url": "https://[::1]/"},
		{"url": "https://[::ffff:1.2.3.4]/x"}, {"url": "https://path.to/x"},
	}
	opensSome := func(rule string) bool {
		for _, call := range calls {
			if inertGate(t, root, "WebFetch", call, rule) == Allow {
				return true
			}
		}
		return false
	}
	honoured, named := 0, 0
	for _, prefix := range prefixes {
		for _, host := range hosts {
			for _, rest := range rests {
				rule := "WebFetch(" + prefix + host + rest + ")"
				opens := opensSome(rule)
				inert, isNamed := RuleScopeOpensNothing(rule)
				if opens {
					honoured++
				}
				if isNamed {
					named++
				}
				switch {
				case opens && isNamed:
					t.Errorf("the gate opens a call of %q, and the predicate names it", rule)
				case !opens && !isNamed:
					t.Errorf("no call opens %q, and the predicate stays silent: a spelling it does not read", rule)
				case isNamed && inert.Fix != "" && !opensSome(spelledAgain(rule, inert.Fix)):
					t.Errorf("the fix %q of %q opens no call of the set", inert.Fix, rule)
				}
			}
		}
	}
	// Both arms were exercised, or the rows proved nothing.
	if honoured == 0 || named == 0 {
		t.Fatalf("the rows are lopsided: %d open a call, %d named of %d", honoured, named, len(prefixes)*len(hosts)*len(rests))
	}
	t.Logf("%d generated WebFetch rows: %d open a call, %d named", len(prefixes)*len(hosts)*len(rests), honoured, named)
}
