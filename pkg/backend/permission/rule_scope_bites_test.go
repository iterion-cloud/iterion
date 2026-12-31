package permission

import (
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// closingGate runs the REAL gate under one rule of the given kind, the rule
// the only one of its list: a deny on ModeAsk, where Deny means the rule bit
// the call; an ask on ModeDeny, where Ask means the same. Any other verdict,
// the rule let the call through.
func closingGate(t *testing.T, root, tool string, input map[string]any, rule, kind string) Decision {
	t.Helper()
	if tool == "" {
		tool = rule[:strings.IndexByte(rule, '(')]
	}
	var p *Policy
	if kind == "deny" {
		p = mustPolicy(t, ModeAsk, nil, nil, []string{rule})
	} else {
		p = mustPolicy(t, ModeDeny, nil, []string{rule}, nil)
	}
	p.SetPathRoot(root)
	d, _ := p.Evaluate(tool, input)
	return d
}

// bites reports whether the rule bites the call as a deny, and as an ask.
func bites(t *testing.T, root, tool string, input map[string]any, rule string) (deny, ask bool) {
	t.Helper()
	return closingGate(t, root, tool, input, rule, "deny") == Deny, closingGate(t, root, tool, input, rule, "ask") == Ask
}

// closingRoot lays out the agent's directory the rows read: a shared tree, a
// file whose name carries a quote, files under directories a misspelling
// names, and a tree beside the root for a climb that leaves it.
func closingRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"sub/shared", "sub/x", "sub/y", `sub/it's`, `"sub`, `"sub/shared`, "path:", "domain:x"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"sub/shared/secret.md", "sub/x/a.md", "sub/y/x.md", "sub/notes.md", `sub/it's/secret.md`, `say'hi.md`, `"sub/shared/secret.md`, "path:notes.md", "domain:x/notes.md", "notes.md"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("s"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(filepath.Dir(root), "shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(root), "shared", "secret.md"), []byte("s"), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

// TestRuleScopeBitesNothing pins the predicate the compiler's C364 reads,
// spelling by spelling. A scope that opens nothing as an allow is often one
// the gate bites as a deny: the closing side reads every path of the call,
// folded spellings, the tree a listing walks, the URL as sent — and those
// rows are not this predicate's to name. What it names is a misspelling no
// candidate of the tool meets on either side: a quoted scope, `path:` on a
// tool that offers no such dimension, a WebFetch host spelled with a path, a
// command's text naming no argument on an MCP tool. A climb is handed back
// as the fix, for the closing side reads a path as sent.
func TestRuleScopeBitesNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		rule    string
		why     ScopeInertness
		fix     string
		part    bool // the scope without its quotes spells a WebFetch host only in part: no fix, said as HostInPart
		refused bool // the scope without its quotes names a WebFetch host the fetcher refuses: no fix either, said as HostRefused
		listing bool // `path:` names a tree on an MCP tool: a call rooted at or above it is bitten all the same
		notOurs bool // another predicate's, a text scope, or a row the gate bites: the row pins the silence alone
	}{
		{name: "the reported quoted scope", rule: `Read("sub/shared/**")`, why: ScopeQuoted, fix: "sub/shared/**"},
		{name: "a quote around the wildcard alone", rule: `Read(sub/shared/'**')`, why: ScopeQuoted, fix: "sub/shared/**"},
		{name: "a quoted exact scope", rule: `Read("sub/shared/secret.md")`, why: ScopeQuoted, fix: "sub/shared/secret.md"},
		{name: "quoted, single quotes", rule: `Edit('sub/shared/**')`, why: ScopeQuoted, fix: "sub/shared/**"},
		{name: "a quoted URL", rule: `WebFetch("https://e.com/**")`, why: ScopeQuoted, fix: "https://e.com/**"},
		{name: "a quoted k=v scope", rule: `mcp__fs__read("path=sub/**")`, why: ScopeQuoted, fix: "path=sub/**"},
		{name: "a quoted value at the end of an MCP join: a quoting mark at the scope's end", rule: `mcp__x__y(a="b")`, why: ScopeQuoted, fix: "a=b"},
		{name: "a URL ending in a quote: a stray quoting mark at the scope's end", rule: `WebFetch(https://e.com/"x")`, why: ScopeQuoted, fix: `https://e.com/x`},
		{name: "a quoted scope whose path climbs: the climb is the fix, for the closing side reads a path as sent", rule: `Read(\"sub/../shared/**")`, why: ScopeQuoted, fix: "sub/../shared/**"},
		{name: "a quoted scope at one end, whose path climbs: the same fix", rule: `Read(\"sub/../shared/**)`, why: ScopeQuoted, fix: "sub/../shared/**"},
		{name: "a quoted k=v scope whose value climbs hands the climb back", rule: `mcp__fs__read(\"path=../y/**\")`, why: ScopeQuoted, fix: "path=../y/**"},
		{name: "a quoted k=v scope, its climb completed by a continuation token, handed back whole", rule: `mcp__fs__read(\"path=x ../../y/**\")`, why: ScopeQuoted, fix: "path=x ../../y/**"},
		{name: "a quoted k=v scope, a continuation token completing the climb in its second value: unquoted, the join the gate reads", rule: `mcp__fs__read(\"a=b\" \"../../y/**\")`, why: ScopeQuoted, fix: "a=b ../../y/**"},
		{name: "a quoted host spelled in part hands back no spelling: none is vouched for", rule: `WebFetch("domain:e.com:port*")`, why: ScopeQuoted, part: true},
		{name: "a quoted host spelled in part that the gate bites unquoted: no spelling handed back either, for a partial host is not read", rule: `WebFetch("*.e.com")`, why: ScopeQuoted, part: true},
		{name: "a quoted host spelled in part, in upper case: the case of a partial host is not read", rule: `WebFetch("E.com:port*")`, why: ScopeQuoted, part: true},
		{name: "a quoted empty scope", rule: `Read("")`, why: ScopeQuoted},
		{name: "a quoted host the fetcher refuses: the scope without them is not handed back, for it is named again nowhere on this side", rule: `WebFetch("domain:e.com:port")`, why: ScopeQuoted, refused: true},
		{name: "a quoted bare host the fetcher refuses", rule: `WebFetch("exa mple")`, why: ScopeQuoted, refused: true},
		{name: "a quoted pattern over a URL the gate does not read: no readable call meets the fix, which is named again", rule: `WebFetch("ftp://e.com/**")`, why: ScopeQuoted, fix: "ftp://e.com/**"},
		{name: "a quoted scope as the DSL's string keeps it, backslashes and all", rule: `Read(\"sub/shared/**\")`, why: ScopeQuoted, fix: "sub/shared/**"},
		{name: "an opening quote alone, as the DSL's string keeps it", rule: `Read(\"sub/shared/**)`, why: ScopeQuoted, fix: "sub/shared/**"},
		{name: "a quoted bare scope on an MCP glob: unquoted, the gate bites it", rule: `mcp__fs__*("sub/shared/**")`, why: ScopeQuoted, fix: "sub/shared/**"},
		{name: "the reported `path:` scope", rule: "Read(path:sub/shared/**)", why: ScopeAlienDimension, fix: "sub/shared/**"},
		{name: "a `path:` scope naming no tree on the listing tool: no listing is bitten through the containment", rule: "LS(path:sub/*.md)", why: ScopeAlienDimension, fix: "sub/*.md"},
		{name: "a `path:` scope on a listing tool naming a tree outside the root, no tree spelled whole", rule: "LS(path:../x/*.md)", why: ScopeAlienDimension, fix: "../x/*.md"},
		{name: "a climbing `path:` scope hands the climb back: the closing side reads it as sent", rule: "Read(path:../shared/**)", why: ScopeAlienDimension, fix: "../shared/**"},
		{name: "`path:` on a fetched URL names no candidate, and no one spelling is the fix", rule: "WebFetch(path:e.com/**)", why: ScopeAlienDimension},
		{name: "a `path:` scope on a fetched URL, exact too: a URL has no file names", rule: "WebFetch(path:e.com)", why: ScopeAlienDimension},
		{name: "a `path:` scope on a fetched URL in the prefix idiom: no host begins with `path:`", rule: "WebFetch(path:e.com/**:*)", why: ScopeAlienDimension},
		{name: "a `domain:` naming no host: no candidate equals it", rule: "WebFetch(domain:)", why: ScopeAlienDimension},
		{name: "a host carrying a userinfo: net/url never keeps it as a URL's host, so the URL as sent does not offer it", rule: "WebFetch(domain:user@E.com)", why: ScopeHostSpelledOtherwise, fix: "domain:e.com"},
		{name: "a bare host carrying a userinfo", rule: "WebFetch(user@e.com)", why: ScopeHostSpelledOtherwise, fix: "e.com"},
		{name: "a host spelled with a percent-encoding net/url decodes: never a landing", rule: "WebFetch(domain:e%2ecom)", why: ScopeHostSpelledOtherwise, fix: "domain:e.com"},
		{name: "`domain:` off WebFetch", rule: "Read(domain:e.com/**)", why: ScopeAlienDimension},
		{name: "`domain:` on an MCP tool", rule: "mcp__fs__read(domain:e.com/**)", why: ScopeAlienDimension},
		{name: "`path:` on an MCP tool names the argument with a colon; a listing above the tree is bitten all the same", rule: "mcp__fs__read(path:sub/shared/**)", why: ScopeAlienDimension, fix: "path=sub/shared/**", listing: true},
		{name: "a climbing `path:` scope on an MCP tool: the climb handed back, the listing said", rule: "mcp__fs__read(path:../shared/**)", why: ScopeAlienDimension, fix: "path=../shared/**", listing: true},
		{name: "`path:` on an MCP tool naming no tree: no listing to say", rule: "mcp__fs__read(path:sub/*.md)", why: ScopeAlienDimension, fix: "path=sub/*.md"},
		{name: "the prefix idiom over a `path:` value on an MCP tool: the idiom kept, on the argument", rule: "mcp__fs__read(path:cmd_:*)", why: ScopeAlienDimension, fix: "path=cmd_:*"},
		{name: "the idiom's tail over the author's own glob, on an MCP tool", rule: "mcp__fs__read(path:sub/*:*)", why: ScopeAlienDimension, fix: "path=sub/*"},
		{name: "a `path:` scope naming no path", rule: "mcp__fs__read(path:)", why: ScopeAlienDimension},
		{name: "a `path:` pattern on a file tool: a file under a directory named `path:` would meet it — a stated limit", rule: "Read(path:**)", why: ScopeAlienDimension, fix: "**"},
		{name: "the idiom's tail over the author's own glob is no idiom", rule: "Read(path:**:*)", why: ScopeAlienDimension, fix: "**"},
		{name: "the idiom's tail over the author's own glob, a path behind", rule: "Read(path:sub/*:*)", why: ScopeAlienDimension, fix: "sub/*"},
		{name: "the reported host spelled with a path", rule: "WebFetch(domain:e.com/**)", why: ScopeHostWithPath, fix: "domain:e.com"},
		{name: "a host with a path behind it", rule: "WebFetch(domain:e.com/x/**)", why: ScopeHostWithPath, fix: "domain:e.com"},
		{name: "a scheme inside a `domain:` scope", rule: "WebFetch(domain:https://e.com/**)", why: ScopeHostWithPath},
		{name: "a bare host spelled with a path", rule: "WebFetch(e.com/**)", why: ScopeHostWithPath},
		{name: "a path alone on a fetched URL", rule: "WebFetch(/docs/**)", why: ScopeHostWithPath},
		{name: "a host spelled with a query", rule: "WebFetch(domain:e.com?x=*)", why: ScopeHostWithPath, fix: "domain:e.com"},
		{name: "a host in upper case and with a path: one fix for both — the URL as sent offers no host with a path", rule: "WebFetch(domain:E.com/**)", why: ScopeHostWithPath, fix: "domain:e.com"},
		{name: "a bare host with its port and a path names no single fix", rule: "WebFetch(E.com:8443/**)", why: ScopeHostWithPath},
		{name: "an address spelled with a path, as the URL standard serialises it", rule: "WebFetch(domain:[::FFFF:1.2.3.4]/x)", why: ScopeHostWithPath, fix: "domain:[::ffff:102:304]"},
		{name: "a bare host whose port is no number, a path behind: the host's defect is the path", rule: "WebFetch(localhost:80a/**)", why: ScopeHostWithPath},
		{name: "a text with a scheme, a wildcard behind, as a pattern", rule: "WebFetch(data:text/plain,hi*)", why: ScopeHostWithPath},
		{name: "a URL of a scheme the gate does not read, as a pattern: no readable call carries it", rule: "WebFetch(ftp://e.com/**)", why: ScopeHostWithPath},
		{name: "a URL written without its scheme, as a pattern", rule: "WebFetch(//e.com/**)", why: ScopeHostWithPath},
		{name: "the reported command prefix naming no argument", rule: "mcp__fs__read(git push:*)", why: ScopeBareOnJoinedArguments},
		{name: "a command's text on a shell tool, in the prefix idiom", rule: "mcp__shell__exec(git push:*)", why: ScopeBareOnJoinedArguments},
		{name: "a command's text on a shell tool, exact", rule: "mcp__shell__exec(git push)", why: ScopeBareOnJoinedArguments},
		{name: "a command's text that is no tree, whitespace told", rule: "mcp__fs__read(my notes:*)", why: ScopeBareOnJoinedArguments},

		// The gate bites these on the closing side, though each opens nothing as an allow.
		{name: "the reported bare scope on an MCP tool: a path key's spellings meet it", rule: "mcp__fs__read(sub/shared/**)", notOurs: true},
		{name: "a bare scope on an MCP glob", rule: "mcp__fs__*(sub/shared/**)", notOurs: true},
		{name: "an exact bare scope on an MCP tool that spells a file", rule: "mcp__fs__read(notes.md)", notOurs: true},
		{name: "a climbing bare scope is a path before it is a climb: read as sent", rule: "mcp__fs__read(../shared/**)", notOurs: true},
		{name: "a bare tree is bare before its whitespace: every call naming no path is bitten, through the containment", rule: "mcp__fs__read(my notes/**)", notOurs: true},
		{name: "the idiom over an empty `path:` value compiles to `^path`, and meets every `path=…` join", rule: "mcp__fs__read(path:*)", notOurs: true},
		{name: "the idiom over an empty `domain:` value meets a `domain=…` join", rule: "mcp__fs__read(domain:*)", notOurs: true},
		{name: "a glob over the argument's name meets its join", rule: "mcp__fs__read(path*)", notOurs: true},
		{name: "a scope naming its argument is read", rule: "mcp__fs__read(path=../y/**)", notOurs: true},
		{name: "a bare scope whose literal is an identifier names an argument", rule: "mcp__fs__read(a-b)", notOurs: true},
		{name: "a wildcard-led glob needs no name to meet a join", rule: "mcp__fs__read(**/*.md)", notOurs: true},
		{name: "the reported `path:` tree on the listing tool: a listing above the tree is bitten", rule: "LS(path:sub/shared/**)", notOurs: true},
		{name: "a `path:` tree on the listing tool that climbs", rule: "LS(path:../shared/**)", notOurs: true},
		{name: "a bare tree on the listing tool", rule: "LS(sub/shared/**)", notOurs: true},
		{name: "a `path:` tree on a search", rule: "Grep(path:sub/shared/**)", notOurs: true},
		{name: "a bare tree on a search", rule: "Grep(sub/shared/**)", notOurs: true},
		{name: "the host in upper case: the URL as sent offers it so", rule: "WebFetch(domain:E.com)", notOurs: true},
		{name: "a bare host in upper case", rule: "WebFetch(E.com)", notOurs: true},
		{name: "the host in Unicode: the URL as sent offers it so", rule: "WebFetch(domain:É.com)", notOurs: true},
		{name: "the host in upper case, a wildcard inside it", rule: "WebFetch(E*.com)", notOurs: true},
		{name: "an address in a spelling the URL serialises another way: offered as sent all the same", rule: "WebFetch(domain:[::FFFF:1.2.3.4])", notOurs: true},
		{name: "an address in hexadecimal", rule: "WebFetch(domain:0xa9fea9fe)", notOurs: true},
		{name: "a port that is no number: every unread URL is met by it", rule: "WebFetch(domain:e.com:port)", notOurs: true},
		{name: "a character no domain may hold", rule: "WebFetch(exa mple)", notOurs: true},
		{name: "a bare prefix idiom on WebFetch that a readable scheme's meets in another case, as sent", rule: "WebFetch(H:*)", notOurs: true},
		{name: "a partial host carrying a userinfo is judged on its case alone, as on the opening side: named nowhere", rule: "WebFetch(domain:user@e.com*)", notOurs: true},
		{name: "a URL in upper case: met as sent", rule: "WebFetch(HTTPS://e.com/**)", notOurs: true},
		{name: "a quoted pattern a search reads as text: the quotes are the pattern's own", rule: `Grep("secret")`, notOurs: true},
		{name: "a `path:` scope on a search: its candidates carry its root under `path:`", rule: "Grep(path:sub/*.md)", notOurs: true},
		{name: "a quoted shell command: the quotes are the command's own", rule: `Bash("git push:*)`, notOurs: true},
		{name: "an exact `path:` on a file tool may name a file", rule: "Read(path:notes.md)", notOurs: true},
		{name: "an exact `path:` on the listing tool may name a directory", rule: "LS(path:sub/shared)", notOurs: true},
		{name: "an exact empty `path:` on the listing tool", rule: "LS(path:)", notOurs: true},
		{name: "a bare tool row", rule: "Read", notOurs: true},
		{name: "a tool class", rule: "class:shell", notOurs: true},
		{name: "a tool glob that names no single family", rule: "Rea*(path:x/**)", notOurs: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inert, named := RuleScopeBitesNothing(tc.rule)
			if tc.notOurs {
				if named {
					t.Fatalf("%q is named (%d): the gate bites it on the closing side, or it is not this predicate's to judge", tc.rule, inert.Why)
				}
				return
			}
			if !named || inert.Why != tc.why || inert.Fix != tc.fix || inert.HostInPart != tc.part || inert.HostRefused != tc.refused || inert.Listing != tc.listing {
				t.Fatalf("%q = %+v, named %v; want why %d, fix %q, part %v, refused %v, listing %v", tc.rule, inert, named, tc.why, tc.fix, tc.part, tc.refused, tc.listing)
			}
			if inert.Climbs || inert.Scope != tc.rule[strings.IndexByte(tc.rule, '(')+1:len(tc.rule)-1] {
				t.Errorf("%q: a climb is said %v, or the scope is not the author's %q", tc.rule, inert.Climbs, inert.Scope)
			}
			// Every row the closing side names, the opening side names too: it reads less.
			if _, opened := RuleScopeOpensNothing(tc.rule); !opened {
				t.Errorf("%q: the opening predicate stays silent on a row the closing one names", tc.rule)
			}
		})
	}
}

// TestRuleScopeBitesNothingAgreesWithTheGate holds the predicate to what the
// gate does on the same rows, on each closing verdict: a rule the gate
// BITES is never named, a rule it lets through is named — a silent miss is a
// reading the predicate lacks — and a Fix is a spelling the gate bites on the
// same call, or one that is named again. The two verdicts agree on every
// row, which is what lets one predicate serve both kinds. A WebFetch row is
// judged on a readable URL: an unread one is met by every scoped rule, named
// or not (TestAnUnreadURLIsMetByEveryScopedClosingRule); a scope the gate
// reads as text, and an exact one that may name a path, are let through by
// design and not named — their silence is TestRuleScopeBitesNothing's.
func TestRuleScopeBitesNothingAgreesWithTheGate(t *testing.T) {
	t.Parallel()
	root := closingRoot(t)
	file := func(key, value string) map[string]any { return map[string]any{key: value} }
	read := file("file_path", "sub/shared/secret.md")
	fetch := file("url", "https://e.com/x/admin")
	joined := file("path", "sub/shared/secret.md")
	for _, tc := range []struct {
		rule, tool string
		input      map[string]any
	}{
		// The ticket's table (#4687): six inert on both verdicts.
		{`Read("sub/shared/**")`, "Read", read},
		{"Read(path:sub/shared/**)", "Read", read},
		{"WebFetch(domain:e.com/**)", "WebFetch", fetch},
		{"WebFetch(path:e.com/**)", "WebFetch", fetch},
		{"WebFetch(domain:https://e.com/**)", "WebFetch", fetch},
		{"mcp__fs__read(git push:*)", "mcp__fs__read", file("cmd", "git push")},
		// … and the ones that bite, left silent.
		{"mcp__fs__read(sub/shared/**)", "mcp__fs__read", joined},
		{"LS(path:sub/shared/**)", "LS", file("path", "sub/shared")},
		{"Read(sub/shared/**)", "Read", read},
		// Quoted, the climb handed back as the fix.
		{`Read(\"sub/../shared/**")`, "Read", file("file_path", "sub/../shared/secret.md")},
		{`Read(\"sub/../shared/**)`, "Read", file("file_path", "sub/../shared/secret.md")},
		{`mcp__fs__read(\"path=../y/**\")`, "mcp__fs__read", file("path", "../y/z")},
		{`mcp__fs__read(\"path=x ../../y/**\")`, "mcp__fs__read", file("path", "x ../../y/a/b")},
		{`mcp__fs__read(\"a=b\" \"../../y/**\")`, "mcp__fs__read", file("a", "b ../../y/x")},
		{`WebFetch("domain:e.com:port*")`, "WebFetch", fetch},
		{`WebFetch("*.e.com")`, "WebFetch", file("url", "https://sub.e.com/x")},
		{`Read(path:**:*)`, "Read", read},
		{`Read(path:sub/*:*)`, "Read", file("file_path", "sub/notes.md")},
		{"WebFetch(ftp://e.com/**)", "WebFetch", fetch},
		{"WebFetch(//e.com/**)", "WebFetch", fetch},
		{`mcp__fs__*("sub/shared/**")`, "mcp__fs__read", joined},
		// The climb itself, read as sent by the closing side.
		{"Read(../shared/**)", "Read", file("file_path", "../shared/secret.md")},
		{"Read(path:../shared/**)", "Read", file("file_path", "../shared/secret.md")},
		{"mcp__fs__read(path:../shared/**)", "mcp__fs__read", file("path", "../shared/secret.md")},
		{"LS(path:../x/*.md)", "LS", file("path", "../x/a.md")},
		// `path:` naming a tree on an MCP tool: the path under it is let through.
		{"mcp__fs__read(path:sub/shared/**)", "mcp__fs__read", joined},
		{"mcp__fs__read(path:sub/*.md)", "mcp__fs__read", file("path", "sub/notes.md")},
		{"mcp__fs__read(path:cmd_:*)", "mcp__fs__read", file("path", "cmd_/x")},
		{"LS(path:sub/*.md)", "LS", file("path", "sub/notes.md")},
		// A quote inside the scope is the call's to carry.
		{`Read(say'hi.md)`, "Read", file("file_path", `say'hi.md`)},
		{`Read(sub/*/"x".md)`, "Read", file("file_path", `sub/y/"x".md`)},
		{`Edit(sub/it's/**)`, "Edit", file("path", `sub/it's/secret.md`)},
		{`mcp__fs__read(path=it's.md)`, "mcp__fs__read", file("path", `it's.md`)},
		{`WebFetch(https://e.com/"x")`, "WebFetch", file("url", "https://e.com/x")},
		{`mcp__x__y(a="b")`, "mcp__x__y", file("a", "b")},
		// A host net/url never keeps as a URL's host: let through, and named.
		{"WebFetch(domain:user@e.com)", "WebFetch", file("url", "https://user@e.com/x")},
		{"WebFetch(user@E.com)", "WebFetch", file("url", "https://user@E.com/x")},
		{"WebFetch(domain:e%2ecom)", "WebFetch", file("url", "https://e%2ecom/x")},
		{"WebFetch(domain:)", "WebFetch", fetch},
		{`WebFetch("domain:e.com:port")`, "WebFetch", fetch},
		{`WebFetch("exa mple")`, "WebFetch", fetch},
		// Met as sent.
		{"WebFetch(domain:E.com)", "WebFetch", file("url", "https://E.com/x")},
		{"WebFetch(domain:É.com)", "WebFetch", file("url", "https://É.com/x")},
		{"WebFetch(E*.com)", "WebFetch", file("url", "https://E.com/x")},
		{"WebFetch(H:*)", "WebFetch", file("url", "HTTP://e.com/x")},
		{"WebFetch(HTTPS://e.com/**)", "WebFetch", file("url", "HTTPS://e.com/x")},
		{"mcp__fs__read(path:)", "mcp__fs__read", file("path", "")},
		{"mcp__time__now()", "mcp__time__now", map[string]any{}},
	} {
		tc := tc
		t.Run(tc.rule, func(t *testing.T) {
			t.Parallel()
			inert, named := RuleScopeBitesNothing(tc.rule)
			deny, ask := bites(t, root, tc.tool, tc.input, tc.rule)
			if deny != ask {
				t.Errorf("the two closing verdicts disagree on %q: deny %v, ask %v — one predicate serves both kinds", tc.rule, deny, ask)
			}
			switch {
			case deny && named:
				t.Errorf("the gate BITES %q, and the predicate names the row (%d): C364 would name a rule that works", tc.rule, inert.Why)
			case !deny && !named:
				t.Errorf("the gate lets %q through, and the predicate stays silent — a spelling it does not read yet", tc.rule)
			}
			// What C364's words stand on: where no fix is handed back, the scope
			// without its quotes spells a host in part or is empty — never a
			// spelling the words would offer unread.
			if named && inert.Why == ScopeQuoted && inert.Fix == "" && !inert.HostInPart && !inert.HostRefused && unquoteScope(inert.Scope) != "" {
				t.Errorf("%q hands back no fix and no host in part, and yet the scope without its quotes is %q", tc.rule, unquoteScope(inert.Scope))
			}
			if !named || inert.Fix == "" {
				return
			}
			fixed := spelledAgain(tc.rule, inert.Fix)
			if bit, _ := bites(t, root, tc.tool, tc.input, fixed); bit {
				return
			}
			if again, rename := RuleScopeBitesNothing(fixed); !rename {
				t.Errorf("the fix %q of %q neither bites the call nor is named again: C364 would send the author to a second dead spelling (it reads %d, %v)", fixed, tc.rule, again.Why, rename)
			}
		})
	}
}

// TestTheClosingSideStatedLimits executes the predicate's limits: the rows it
// names although a call the gate bites exists. Each is let through on the
// call the author means, and bitten only by an echo of its own text — or, on
// an MCP tool, by a call rooted at or above the tree it names, which Listing
// says.
func TestTheClosingSideStatedLimits(t *testing.T) {
	t.Parallel()
	root := closingRoot(t)
	file := func(key, value string) map[string]any { return map[string]any{key: value} }
	for _, tc := range []struct {
		rule, tool string
		meant      map[string]any   // the call the author means: let through
		echoes     []map[string]any // the calls that repeat the misspelling: each bitten
		walks      []map[string]any // `path:` names a tree: each of these is bitten all the same
	}{
		{`Read("sub/shared/**")`, "Read", file("file_path", "sub/shared/secret.md"), []map[string]any{file("file_path", `"sub/shared/secret.md"`)}, nil},
		{"Read(path:**)", "Read", file("file_path", "notes.md"), []map[string]any{file("file_path", "path:notes.md")}, nil},
		{"Read(domain:x:*)", "Read", file("file_path", "notes.md"), []map[string]any{file("file_path", "domain:x/notes.md")}, nil},
		{`mcp__x__y(a="b")`, "mcp__x__y", file("a", "b"), []map[string]any{file("a", `"b"`)}, nil},
		// A command's text is told by its whitespace: a path spelled as its prefix meets the rule, and so does a join naming an argument as the command.
		{"mcp__shell__exec(git push:*)", "mcp__shell__exec", file("cmd", "git push"), []map[string]any{file("path", "git push/x"), file("git push", "origin main")}, nil},
		{"mcp__shell__exec(git push)", "mcp__shell__exec", file("cmd", "git push"), []map[string]any{file("path", "git push")}, nil},
		{`WebFetch(https://e.com/"x")`, "WebFetch", file("url", "https://e.com/x"), []map[string]any{file("url", `https://e.com/"x"`)}, nil},
		{"mcp__fs__read(my notes:*)", "mcp__fs__read", file("cmd", "my notes"), []map[string]any{file("path", "my notes/x")}, nil},
		// `path:` naming a tree on an MCP tool: a path under the tree is let through.
		{"mcp__fs__read(path:sub/shared/**)", "mcp__fs__read", file("path", "sub/shared/secret.md"), nil,
			[]map[string]any{file("path", "sub"), file("cmd", "x")}}, // a call naming no path is rooted at the agent's directory, above the tree
		{"mcp__fs__read(path:../shared/**)", "mcp__fs__read", file("path", "../shared/secret.md"), nil,
			[]map[string]any{file("path", "../shared"), file("path", "..")}},
	} {
		tc := tc
		t.Run(tc.rule, func(t *testing.T) {
			t.Parallel()
			inert, named := RuleScopeBitesNothing(tc.rule)
			if !named {
				t.Errorf("%q is a stated limit, and the predicate no longer names it", tc.rule)
			}
			if inert.Listing != (len(tc.walks) > 0) {
				t.Errorf("%q says a tree's walk %v, want %v", tc.rule, inert.Listing, len(tc.walks) > 0)
			}
			if deny, ask := bites(t, root, tc.tool, tc.meant, tc.rule); deny || ask {
				t.Errorf("the gate bites %q on the call the author means — not a limit, a false positive: %v", tc.rule, tc.meant)
			}
			for _, echo := range tc.echoes {
				if deny, ask := bites(t, root, tc.tool, echo, tc.rule); !deny || !ask {
					t.Errorf("the gate lets %q through on the call %v that repeats its misspelling — the limit's reason is gone (deny %v, ask %v)", tc.rule, echo, deny, ask)
				}
			}
			for _, walk := range tc.walks {
				if deny, ask := bites(t, root, tc.tool, walk, tc.rule); !deny || !ask {
					t.Errorf("the gate lets %q through on %v, which walks the tree it names — Listing's reason is gone (deny %v, ask %v)", tc.rule, walk, deny, ask)
				}
			}
		})
	}
}

// TestAnUnreadURLIsMetByEveryScopedClosingRule pins what C364's words say of
// every WebFetch row they name: the claim is that the rule bites no READABLE
// call. A URL the gate cannot read is refused and asked about by every
// scoped closing rule, a misspelled one included — the verdict is the gate's,
// and no warning promises the author the URL gets through.
func TestAnUnreadURLIsMetByEveryScopedClosingRule(t *testing.T) {
	t.Parallel()
	root := closingRoot(t)
	for _, rule := range []string{`WebFetch("https://e.com/**")`, "WebFetch(domain:e.com/**)", "WebFetch(path:e.com/**)", "WebFetch(e.com/**)", "WebFetch(/docs/**)"} {
		rule := rule
		t.Run(rule, func(t *testing.T) {
			t.Parallel()
			if _, named := RuleScopeBitesNothing(rule); !named {
				t.Fatalf("%q is not named: the row is not this test's", rule)
			}
			for _, url := range []string{"https://e.com:port/x", "https://exa mple/x", "ftp://e.com/x", "//e.com/x", "//"} {
				if deny, ask := bites(t, root, "WebFetch", map[string]any{"url": url}, rule); !deny || !ask {
					t.Errorf("an unread URL %q is let through by %q (deny %v, ask %v): every scoped closing rule meets it", url, rule, deny, ask)
				}
			}
			if deny, ask := bites(t, root, "WebFetch", map[string]any{"url": "https://e.com/x"}, rule); deny || ask {
				t.Errorf("the readable URL is bitten by %q — the row works, and is named: %v %v", rule, deny, ask)
			}
		})
	}
}

// TestTheClosingSideIsNotTheOpeningSideReadTwice pins what makes this
// predicate its own: rows the opening predicate names, that the gate bites
// on the closing side — so they are not named here — and the climb, withheld
// as a fix on the opening side, handed back on this one.
func TestTheClosingSideIsNotTheOpeningSideReadTwice(t *testing.T) {
	t.Parallel()
	root := closingRoot(t)
	file := func(key, value string) map[string]any { return map[string]any{key: value} }
	for _, tc := range []struct {
		rule, tool string
		call       map[string]any
	}{
		{"mcp__fs__read(sub/shared/**)", "mcp__fs__read", file("path", "sub/shared/secret.md")},
		{"mcp__fs__read(notes.md)", "mcp__fs__read", file("path", "notes.md")},
		{"mcp__fs__read(../shared/**)", "mcp__fs__read", file("path", "../shared/secret.md")},
		{"LS(path:sub/shared/**)", "LS", file("path", "sub/shared")},
		{"WebFetch(domain:E.com)", "WebFetch", file("url", "https://E.com/x")},
		{"WebFetch(domain:É.com)", "WebFetch", file("url", "https://É.com/x")},
		{"WebFetch(domain:e.com:port)", "WebFetch", file("url", "https://e.com:port/x")},
	} {
		tc := tc
		t.Run(tc.rule, func(t *testing.T) {
			t.Parallel()
			if _, named := RuleScopeOpensNothing(tc.rule); !named {
				t.Errorf("%q: the opening predicate no longer names the row", tc.rule)
			}
			if closing, named := RuleScopeBitesNothing(tc.rule); named {
				t.Errorf("%q is named on the closing side (%d), and the gate bites it there", tc.rule, closing.Why)
			}
			if deny, ask := bites(t, root, tc.tool, tc.call, tc.rule); !deny || !ask {
				t.Errorf("the gate lets %q through on the closing side: %v %v — not a row that separates the two sides", tc.rule, deny, ask)
			}
		})
	}
	// The climb: withheld as the opening side's fix, handed back as the closing side's.
	for _, rule := range []string{"Read(path:../shared/**)", "LS(path:../x/*.md)", "mcp__fs__read(path:../shared/**)", `Read(\"sub/../shared/**")`} {
		opened, _ := RuleScopeOpensNothing(rule)
		closing, _ := RuleScopeBitesNothing(rule)
		if !opened.Climbs || opened.Fix != "" {
			t.Errorf("%q: the opening side hands back a fix %q or says no climb %v", rule, opened.Fix, opened.Climbs)
		}
		if closing.Climbs || closing.Fix == "" {
			t.Errorf("%q: the closing side says a climb %v or hands back no fix %q", rule, closing.Climbs, closing.Fix)
		}
	}
}

// TestTheJoinFamilyAgreesWithTheGateOnGeneratedBareClosingRows holds the
// k=v family's reading to the gate on rows no hand picked, on the closing
// side: a scope built from argument names, path pieces and separators, in
// the shapes compileArg gives a scope and the tree the containment reads.
// Each row is judged on the calls its class means, and the contract is the
// parity test's in both directions:
//   - a bare scope whose literal holds no whitespace is a path's text: a row
//     the gate bites under a `cmd=` call or a `path=` call is never named,
//     and one it lets through under both is named;
//   - a bare scope whose literal holds whitespace is a command's text (the
//     reading scopeNamesACommand makes): it is let through under `cmd=` and
//     named — unless it is a tree, which the containment bites under every
//     call naming no path — and the limit is executed row by row: a path
//     spelled as its text meets it;
//   - a `path:` scope is judged on the path it names, under its tree where it
//     names one: let through, and named; a tree it names is walked by the
//     call rooted at it, which Listing says.
func TestTheJoinFamilyAgreesWithTheGateOnGeneratedBareClosingRows(t *testing.T) {
	t.Parallel()
	root := closingRoot(t)
	pieces := []string{"path", "cmd", "a-b", "x_1", "sub", "y", "z.md", "git push", "notes.md"}
	seps := []string{"", "/", " ", ":", "-", "_", "."}
	shapes := []func(string) string{
		func(s string) string { return s },             // exact
		func(s string) string { return s + ":*" },      // the prefix idiom
		func(s string) string { return s + "*" },       // a glob
		func(s string) string { return "*" + s + "*" }, // a wildcard-led glob
		func(s string) string { return s + "/**" },     // a tree
	}
	rng := rand.New(rand.NewSource(4687))
	bitten, named, commands, trees := 0, 0, 0, 0
	for i := 0; i < 5000; i++ {
		var b strings.Builder
		for k := 1 + rng.Intn(3); k > 0; k-- {
			b.WriteString(pieces[rng.Intn(len(pieces))])
			b.WriteString(seps[rng.Intn(len(seps))])
		}
		scope := strings.TrimSpace(shapes[rng.Intn(len(shapes))](b.String()))
		rule := "mcp__fs__read(" + scope + ")"
		// The idiom's prefix is literal (`*a-b:*` names a text beginning
		// `*a-b`); a glob's wildcards stand for nothing; an exact scope is
		// itself. The gate reads a scope trimmed, and so does the text.
		text := strings.ReplaceAll(scope, "*", "")
		if prefix, idiom := strings.CutSuffix(scope, ":*"); idiom {
			text = prefix
		}
		bites := func(key, value string) bool {
			deny, ask := bites(t, root, "mcp__fs__read", map[string]any{key: value}, rule)
			return deny || ask
		}
		inert, isNamed := RuleScopeBitesNothing(rule)
		if isNamed {
			named++
		}
		if rest, alien := strings.CutPrefix(scope, "path:"); alien {
			tree := treeScopeRoot(scope)                               // the gate's own reading of the tree, `path:` trimmed
			bit := bites("path", strings.TrimSuffix(rest, "/**")+"/x") // the path the scope names, under its tree
			if bit == isNamed {
				t.Fatalf("row %d: %q let through %v, named %v under path=%q", i, rule, !bit, isNamed, strings.TrimSuffix(rest, "/**")+"/x")
			}
			if walks := inert.Listing; walks != (tree != "") {
				t.Fatalf("row %d: %q says a tree's walk %v, and names a tree %v", i, rule, walks, tree != "")
			} else if walks && !bites("path", tree) {
				t.Fatalf("row %d: the gate lets %q through on the call rooted at its tree, path=%q — Listing's reason is gone", i, rule, tree)
			}
			// The same text naming its argument is never named bare.
			if other, again := RuleScopeBitesNothing("mcp__fs__read(path=" + scope + ")"); again && other.Why == ScopeBareOnJoinedArguments {
				t.Fatalf("row %d: a scope naming its argument is named bare: %q", i, "mcp__fs__read(path="+scope+")")
			}
			continue
		}
		bit := bites("cmd", text)
		if treeScopeRoot(scope) != "" {
			trees++
		}
		if scopeNamesACommand(scope) {
			commands++
			if isNamed {
				// The stated limit, row by row: a path spelled as the command's text meets the rule.
				if !bites("path", text) {
					t.Fatalf("row %d: the gate lets %q through on path=%q — the whitespace limit's reason is gone", i, rule, text)
				}
			}
			if isNamed && treeScopeRoot(scope) != "" {
				t.Fatalf("row %d: %q names a tree and is named: a bare tree is bitten through the containment", i, rule)
			}
			if bit == isNamed {
				t.Fatalf("row %d: %q let through under cmd=%q %v, named %v", i, rule, text, !bit, isNamed)
			}
		} else {
			if bit || bites("path", text) {
				bit = true
			}
			if bit == isNamed {
				t.Fatalf("row %d: %q let through under cmd=%q and path=%q %v, named %v", i, rule, text, text, !bit, isNamed)
			}
		}
		if bit {
			bitten++
		}
	}
	if bitten == 0 || named == 0 || commands == 0 || trees == 0 {
		t.Fatalf("the rows are lopsided: %d bitten, %d named, %d commands, %d trees of 5000", bitten, named, commands, trees)
	}
	t.Logf("5000 generated k=v rows: %d bitten by the gate, %d named, %d read as a command's text, %d trees", bitten, named, commands, trees)
}

// TestWebFetchScopesAgreeWithTheGateOnGeneratedClosingRows holds the
// WebFetch readings to the gate on the closing side, on rows no hand picked:
// a scope built from a host spelled twelve ways, a path, a wildcard and a
// dimension prefix, judged against every call of a small set of READABLE
// URLs — each spelled as the fetcher reads it and as its host is written.
// The contract is the parity test's, in both directions and whole over these
// rows: a scope some call bites is never named, and a scope no call bites is
// named — a silent miss here is a reading the predicate lacks. An unread
// URL is met by every scoped rule (TestAnUnreadURLIsMetByEveryScopedClosingRule),
// so none stands in the set.
func TestWebFetchScopesAgreeWithTheGateOnGeneratedClosingRows(t *testing.T) {
	t.Parallel()
	root := closingRoot(t)
	hosts := []string{"e.com", "E.com", "e.COM", "sub.e.com", "Sub.E.com", "e.com:8443", "xn--bcher-kva", "Bcher.example", "É.com", "[::1]", "[::FFFF:1.2.3.4]", "path.to"}
	rests := []string{"", "*", "/**", "/*", "/x/**", "?q=*", "#f*", "/**:*"}
	prefixes := []string{"", "domain:", "path:"}
	calls := []map[string]any{
		{"url": "https://e.com/x/admin"}, {"url": "https://E.com/x/admin"}, {"url": "https://e.COM/x"},
		{"url": "https://sub.e.com/"}, {"url": "https://Sub.E.com/"}, {"url": "https://e.com:8443/x"},
		{"url": "https://xn--bcher-kva/y"}, {"url": "https://e.com/"}, {"url": "https://bcher.example/z"},
		{"url": "https://Bcher.example/z"}, {"url": "https://É.com/x"}, {"url": "https://xn--9ca.com/"},
		{"url": "https://[::1]/"}, {"url": "https://[::ffff:1.2.3.4]/x"}, {"url": "https://[::FFFF:1.2.3.4]/x"},
		{"url": "https://path.to/x"},
	}
	bitesSome := func(rule string) bool {
		for _, call := range calls {
			if deny, ask := bites(t, root, "WebFetch", call, rule); deny || ask {
				return true
			}
		}
		return false
	}
	bitten, named := 0, 0
	for _, prefix := range prefixes {
		for _, host := range hosts {
			for _, rest := range rests {
				rule := "WebFetch(" + prefix + host + rest + ")"
				bit := bitesSome(rule)
				inert, isNamed := RuleScopeBitesNothing(rule)
				if bit {
					bitten++
				}
				if isNamed {
					named++
				}
				switch {
				case bit && isNamed:
					t.Errorf("the gate bites a call of %q, and the predicate names it", rule)
				case !bit && !isNamed:
					t.Errorf("no call bites %q, and the predicate stays silent: a spelling it does not read", rule)
				case isNamed && inert.Fix != "" && !bitesSome(spelledAgain(rule, inert.Fix)):
					t.Errorf("the fix %q of %q bites no call of the set", inert.Fix, rule)
				}
			}
		}
	}
	if bitten == 0 || named == 0 {
		t.Fatalf("the rows are lopsided: %d bite a call, %d named of %d", bitten, named, len(prefixes)*len(hosts)*len(rests))
	}
	t.Logf("%d generated WebFetch rows: %d bite a call, %d named", len(prefixes)*len(hosts)*len(rests), bitten, named)
}
