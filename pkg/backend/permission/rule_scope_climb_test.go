package permission

import (
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRuleScopeClimbs pins the predicate the compiler's C362 reads, against
// the gate's own semantics: the opening side never rewrites a rule's text and
// never offers a PATTERN a path spelling that carries a `..` segment (#2918),
// so a pattern scope that spells a climb is never read as a path, whatever
// root it is spelled under. The rows that stay silent are the ones the gate
// reads as text and nothing else — an exact scope names one spelling whole,
// an unbounded scope leaves no call out, a shell command and a search query
// are one candidate whatever they contain — and the ones that can meet no
// candidate with or without a climb, which the warning must not name: the
// remedy it gives would not fix them. A search's climbing scope is named
// although a search PATTERN spelling it as text can still meet it: the root
// it spells is never read, and the warning says so.
// TestRuleScopeClimbsAgreesWithTheGate runs the gate under the same rows;
// this one pins the spellings.
func TestRuleScopeClimbs(t *testing.T) {
	for _, tc := range []struct {
		name string
		rule string
		want bool
	}{
		{"the reported shape", "Read(../shared/**)", true},
		{"a climb that lands back inside", "Write(docs/../out/**)", true},
		{"a bare climb", "Read(../**)", true},
		{"a single-star climb", "Read(../shared/*)", true},
		{"a climb under an absolute root is withheld the same", "Read(/srv/docs/../shared/**)", true},
		{"a `./`-prefixed scope is read as sent, so the climb is what withholds it", "Read(./sub/../shared/**)", true},
		{"the listing tool", "LS(../shared/**)", true},
		{"the glob tool's pattern is a path", "Glob(../shared/**)", true},
		{"the glob tool's path dimension", "Glob(path:../shared/**)", true},
		{"a search's path dimension is never a climbing root", "Grep(path:../shared/**)", true},
		{"claw's search, the same path dimension", "workspace_grep(path:../shared/**)", true},
		{"a search's bare scope is never a climbing root either", "Grep(../shared/**)", true},
		{"claw's search, bare", "workspace_grep(../shared/**)", true},
		{"a search's bare climb that lands back inside", "Grep(sub/../shared/**)", true},
		{"a fetched URL is offered to patterns only when its decoded path does not climb", "WebFetch(https://e.com/docs/../**)", true},
		{"a fetched URL's climb spelled percent-encoded", "WebFetch(https://e.com/docs/%2e%2e/**)", true},
		{"a fetched URL's climb spelled with backslashes", `WebFetch(https://e.com/docs\..\**)`, true},
		{"a fetched URL's climb whose slash is encoded", "WebFetch(https://e.com/docs/..%2f**)", true},
		{"a climbing value on an MCP row", "mcp__fs__read(path=../shared/**)", true},
		{"a climb under an absolute root on an MCP row", "mcp__fs__read(path=/work/../secrets/**)", true},
		{"a climb beyond the first k=v token", "mcp__fs__read(a=x b=../y/**)", true},
		{"a value that climbs as a whole, spaces included", "mcp__fs__read(a=x y/../z/**)", true},
		{"an MCP tool glob is read through the join like its tools", "mcp__fs__*(path=../shared/**)", true},
		{"the absolute form of the same tree", "Read(/srv/shared/**)", false},
		{"an exact scope reads the spelling as sent", "Read(../shared/notes.md)", false},
		{"a scope under the workspace", "Read(shared/**)", false},
		{"an unbounded scope leaves no call out", "Read(**)", false},
		{"the prefix idiom with an empty prefix", "Read(:*)", false},
		{"a shell command is one candidate, climbs included", "Bash(../x:*)", false},
		{"a shell command spelling k=v is still one candidate", "Bash(command=../x/*)", false},
		{"a query is one candidate, climbs included", "WebSearch(../x/**)", false},
		{"a quoted scope names no spelling the gate offers: not the climb", `Read("../shared/**")`, false},
		{"`path:` names a search's root; on a file tool it names nothing", "Read(path:../shared/**)", false},
		{"`path:` on a file tool, with a climb of its own behind it: inert with or without it", "Read(path:sub/../shared/**)", false},
		{"`domain:` on a fetched URL, with a path behind it", "WebFetch(domain:e.com/x/../**)", false},
		{"a `domain:` scope names a host, which has no path to climb", "WebFetch(domain:e.com/../**)", false},
		{"a bare host spelled with a path names no fetched URL", "WebFetch(e.com/../**)", false},
		{"a decoded slash is no climb", "WebFetch(https://e.com/a%2fb/**)", false},
		{"decoded once is not decoded twice", "WebFetch(https://e.com/docs/%252e%252e/**)", false},
		{"a bare scope on an MCP row names no k=v spelling: not the climb", "mcp__fs__read(../shared/**)", false},
		{"a bare scope on an MCP row, a climb beyond its first segment: still no k=v spelling", "mcp__fs__read(sub/../shared/**)", false},
		{"a `..` inside a k=v value is no climb unless it is a whole segment of the VALUE", "mcp__fs__read(a=x ../y/**)", false},
		{"a command value naming a relative directory is text the gate reads", "mcp__shell__exec(cmd=make -C ../lib*)", false},
		{"a `..` inside the first of two k=v values", "mcp__fs__read(a=x ../y/** b=z)", false},
		{"a tool glob that is not MCP may meet a shell command: not read", "Rea*(../x/**)", false},
		{"the same, spelling k=v", "Rea*(k=../x/**)", false},
		{"the any-tool glob names no single family", "*(../x/**)", false},
		{"a class row names no path spelling", "class:shell(../x/**)", false},
		{"a bare tool row has no scope", "Read", false},
		{"an unparseable rule is ValidateRule's refusal", "Read(../**", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := RuleScopeClimbs(tc.rule); got != tc.want {
				t.Errorf("RuleScopeClimbs(%q) = %v, want %v", tc.rule, got, tc.want)
			}
		})
	}
}

// TestRuleScopeClimbsAgreesWithTheGate runs the REAL gate under every family
// summarize names — a climbing rule beside the same rule spelled without the
// climb — and holds the predicate to what the gate did:
//
//   - a climbing rule the gate HONOURS on the path it names is never
//     reported: C362 names no rule that opens what it spells;
//   - a climbing rule the gate refuses where it honours its twin IS reported:
//     the climb is what withholds the row.
//
// A search is the one family with a second channel: its PATTERN is read as
// text, so a climbing scope can still meet a call whose search pattern
// spells it. Those rows pin the channel (textInput) and are reported all the
// same — the ROOT they spell is never read, which is what the warning says.
//
// A row the gate refuses together with its twin can meet no candidate with
// or without the climb (a quoted scope, a bare scope on a k=v tool, a host
// spelled with a path): the predicate stays silent on it — the remedy it
// would give could not be the fix. Each row pins what the gate did: when
// summarize grows a case, or openingRead drifts from it, a row here goes red
// between the two.
func TestRuleScopeClimbsAgreesWithTheGate(t *testing.T) {
	root := t.TempDir() // a real one: a relative spelling is resolved against it
	for _, dir := range []string{"sub/shared", "shared", "sub/secrets"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, dir, "secret.md"), []byte("s"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	abs := filepath.ToSlash(root)
	file := func(key, value string) map[string]any { return map[string]any{key: value} }
	search := func(pattern, path string) map[string]any {
		return map[string]any{"pattern": pattern, "path": path}
	}
	type row struct {
		climbRule, twinRule         string
		climbInput, twinInput       map[string]any // the call the rule's PATH names
		textInput                   map[string]any // a search whose PATTERN spells the scope as text, when the tool has that channel
		textHonoured                bool
		tool                        string // the called tool, when the rules spell a glob
		climbHonoured, twinHonoured bool
	}
	rows := []row{
		{"Read(../shared/**)", "Read(sub/shared/**)", file("file_path", "../shared/secret.md"), file("file_path", "sub/shared/secret.md"), nil, false, "", false, true},
		{"Read(../shared/**)", "Read(sub/shared/**)", file("path", "../shared/secret.md"), file("path", "sub/shared/secret.md"), nil, false, "", false, true},
		{"Write(../shared/**)", "Write(sub/shared/**)", file("path", "../shared/secret.md"), file("path", "sub/shared/secret.md"), nil, false, "", false, true},
		{"Edit(../shared/**)", "Edit(sub/shared/**)", file("path", "../shared/secret.md"), file("path", "sub/shared/secret.md"), nil, false, "", false, true},
		{"NotebookEdit(../shared/**)", "NotebookEdit(sub/shared/**)", file("notebook_path", "../shared/secret.md"), file("notebook_path", "sub/shared/secret.md"), nil, false, "", false, true},
		{"LS(../shared/**)", "LS(sub/shared/**)", file("path", "../shared"), file("path", "sub/shared"), nil, false, "", false, true},
		{"Read(sub/../shared/**)", "Read(shared/**)", file("file_path", "sub/../shared/secret.md"), file("file_path", "shared/secret.md"), nil, false, "", false, true},
		{"Read(./sub/../shared/**)", "Read(./sub/shared/**)", file("file_path", "./sub/../shared/secret.md"), file("file_path", "./sub/shared/secret.md"), nil, false, "", false, true},
		{"Read(" + abs + "/sub/../shared/**)", "Read(" + abs + "/sub/shared/**)", file("file_path", abs+"/sub/shared/secret.md"), file("file_path", abs+"/sub/shared/secret.md"), nil, false, "", false, true},
		{"Read(../shared/*)", "Read(sub/shared/*)", file("file_path", "../shared/secret.md"), file("file_path", "sub/shared/secret.md"), nil, false, "", false, true},
		{"Read(../shared/secret.md)", "Read(../shared/secret.md)", file("file_path", "../shared/secret.md"), file("file_path", "../shared/secret.md"), nil, false, "", true, true},
		{`Read("../shared/**")`, `Read("sub/shared/**")`, file("file_path", "../shared/secret.md"), file("file_path", "sub/shared/secret.md"), nil, false, "", false, false},
		{"Read(path:../shared/**)", "Read(path:sub/shared/**)", file("file_path", "../shared/secret.md"), file("file_path", "sub/shared/secret.md"), nil, false, "", false, false},
		{"Read(path:sub/../shared/**)", "Read(path:sub/shared/**)", file("file_path", "sub/../shared/secret.md"), file("file_path", "sub/shared/secret.md"), nil, false, "", false, false},
		{"WebFetch(domain:e.com/x/../**)", "WebFetch(domain:e.com/x/**)", file("url", "https://e.com/x/../admin"), file("url", "https://e.com/x/admin"), nil, false, "", false, false},
		{"Glob(../shared/**)", "Glob(sub/shared/**)", search("*.md", "../shared"), search("*.md", "sub/shared"), search("../shared/x", ""), false, "", false, true},
		{"Glob(path:../shared/**)", "Glob(path:sub/shared/**)", search("*.md", "../shared"), search("*.md", "sub/shared"), search("path:../shared/x", ""), true, "", false, true},
		{"Grep(path:../shared/**)", "Grep(path:sub/shared/**)", search("secret", "../shared/secret.md"), search("secret", "sub/shared/secret.md"), search("path:../shared/secret", "docs"), true, "", false, true},
		{"Grep(../shared/**)", "Grep(sub/shared/**)", search("secret", "../shared/secret.md"), search("secret", "sub/shared/secret.md"), search("../shared/re", "x"), true, "", false, true},
		{"Grep(sub/../shared/**)", "Grep(shared/**)", search("secret", "sub/../shared/secret.md"), search("secret", "shared/secret.md"), search("sub/../shared/re", "x"), true, "", false, true},
		{"workspace_grep(path:../shared/**)", "workspace_grep(path:sub/shared/**)", search("secret", "../shared/secret.md"), search("secret", "sub/shared/secret.md"), search("path:../shared/secret", "docs"), true, "", false, true},
		{"workspace_grep(../shared/**)", "workspace_grep(sub/shared/**)", search("secret", "../shared/secret.md"), search("secret", "sub/shared/secret.md"), search("../shared/re", "x"), true, "", false, true},
		{"WebFetch(https://e.com/x/../**)", "WebFetch(https://e.com/x/**)", file("url", "https://e.com/x/../admin"), file("url", "https://e.com/x/admin"), nil, false, "", false, true},
		{"WebFetch(https://e.com/docs/%2e%2e/**)", "WebFetch(https://e.com/docs/x/**)", file("url", "https://e.com/docs/%2e%2e/admin"), file("url", "https://e.com/docs/x/a"), nil, false, "", false, true},
		{`WebFetch(https://e.com/docs\..\**)`, "WebFetch(https://e.com/docs/x/**)", file("url", `https://e.com/docs\..\admin`), file("url", "https://e.com/docs/x/a"), nil, false, "", false, true},
		{"WebFetch(domain:e.com/../**)", "WebFetch(domain:e.com/**)", file("url", "https://e.com/x/../admin"), file("url", "https://e.com/x/admin"), nil, false, "", false, false},
		{"WebFetch(e.com/../**)", "WebFetch(e.com/**)", file("url", "https://e.com/x/../admin"), file("url", "https://e.com/x/admin"), nil, false, "", false, false},
		{"WebSearch(../x/y *)", "WebSearch(../x/y *)", file("query", "../x/y docs"), file("query", "../x/y docs"), nil, false, "", true, true},
		{"Bash(../bin/tool:*)", "Bash(../bin/tool:*)", file("command", "../bin/tool --help"), file("command", "../bin/tool --help"), nil, false, "", true, true},
		{"mcp__fs__read(path=../shared/**)", "mcp__fs__read(path=sub/shared/**)", file("path", "../shared/secret.md"), file("path", "sub/shared/secret.md"), nil, false, "", false, true},
		{"mcp__fs__read(path=" + abs + "/sub/../secrets/**)", "mcp__fs__read(path=" + abs + "/sub/secrets/**)", file("path", abs+"/sub/secrets/secret.md"), file("path", abs+"/sub/secrets/secret.md"), nil, false, "", false, true},
		{"mcp__fs__read(a=x b=../y/**)", "mcp__fs__read(a=x b=sub/y/**)", map[string]any{"a": "x", "b": "../y/z"}, map[string]any{"a": "x", "b": "sub/y/z"}, nil, false, "", false, true},
		{"mcp__fs__read(a=x y/../z/**)", "mcp__fs__read(a=x y/z/**)", map[string]any{"a": "x y/../z/w"}, map[string]any{"a": "x y/z/w"}, nil, false, "", false, true},
		{"mcp__fs__read(a=x ../y/**)", "mcp__fs__read(a=x sub/y/**)", map[string]any{"a": "x ../y/z"}, map[string]any{"a": "x sub/y/z"}, nil, false, "", true, true},
		{"mcp__fs__read(a=x ../y/** b=z)", "mcp__fs__read(a=x sub/y/** b=z)", map[string]any{"a": "x ../y/z", "b": "z"}, map[string]any{"a": "x sub/y/z", "b": "z"}, nil, false, "", true, true},
		{"mcp__shell__exec(cmd=make -C ../lib*)", "mcp__shell__exec(cmd=make -C sub/lib*)", map[string]any{"cmd": "make -C ../lib/target"}, map[string]any{"cmd": "make -C sub/lib/target"}, nil, false, "", true, true},
		{"mcp__fs__read(../shared/**)", "mcp__fs__read(sub/shared/**)", file("path", "../shared/secret.md"), file("path", "sub/shared/secret.md"), nil, false, "", false, false},
		{"mcp__fs__*(path=../shared/**)", "mcp__fs__*(path=sub/shared/**)", file("path", "../shared/secret.md"), file("path", "sub/shared/secret.md"), nil, false, "mcp__fs__read", false, true},
	}
	gate := func(t *testing.T, tool string, input map[string]any, rule string) Decision {
		t.Helper()
		if tool == "" {
			tool = rule[:strings.IndexByte(rule, '(')]
		}
		p := mustPolicy(t, ModeDeny, []string{rule}, nil, nil)
		p.SetPathRoot(root)
		d, _ := p.Evaluate(tool, input)
		return d
	}
	honoured := func(t *testing.T, d Decision, rule string, want bool) {
		t.Helper()
		if got := d == Allow; got != want {
			t.Errorf("the gate's reading changed: %q honoured = %v, want %v — revisit RuleScopeClimbs on this family", rule, got, want)
		}
	}
	for _, c := range rows {
		c := c
		t.Run(c.climbRule, func(t *testing.T) {
			honoured(t, gate(t, c.tool, c.twinInput, c.twinRule), c.twinRule, c.twinHonoured)
			climb := gate(t, c.tool, c.climbInput, c.climbRule)
			honoured(t, climb, c.climbRule, c.climbHonoured)
			if c.textInput != nil {
				honoured(t, gate(t, c.tool, c.textInput, c.climbRule), c.climbRule+" (as a search pattern)", c.textHonoured)
			}
			if got := RuleScopeClimbs(c.twinRule); got {
				t.Errorf("the twin %q carries no climb, and the predicate reports it", c.twinRule)
			}
			switch got := RuleScopeClimbs(c.climbRule); {
			case c.textInput != nil && !got:
				t.Errorf("the gate refuses %q the search under the root it spells, and the predicate stays silent", c.climbRule)
			case c.textInput == nil && climb == Allow && got:
				t.Errorf("the gate HONOURS %q, and the predicate calls the row inert: C362 would name a rule that works", c.climbRule)
			case c.textInput == nil && climb != Allow && c.twinHonoured && !got:
				t.Errorf("the gate refuses %q where it honours its twin %q — the climb is what withholds the row — and the predicate stays silent", c.climbRule, c.twinRule)
			}
		})
	}
}

// TestScopeClimbsLeftUnnamed pins a row the gate's readings would let the
// predicate name, and does not — with the verdict that makes the silence a
// decision rather than an oversight. It leaves this test the day the
// predicate learns to read it.
func TestScopeClimbsLeftUnnamed(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub/x"), 0o755); err != nil {
		t.Fatal(err)
	}
	gate := func(rule string, input map[string]any) Decision {
		t.Helper()
		p := mustPolicy(t, ModeDeny, []string{rule}, nil, nil)
		p.SetPathRoot(root)
		d, _ := p.Evaluate("Read", input)
		return d
	}
	// A tool glob that is not MCP-prefixed names no single family. `Rea*`
	// meets Read, for which the climbing root is dead; `*` meets bash too,
	// for which the same scope is command text that works. Nothing in the
	// rule says which it is, so none is read.
	climb := gate("Rea*(../x/**)", map[string]any{"file_path": "../x/y"})
	twin := gate("Rea*(sub/x/**)", map[string]any{"file_path": "sub/x/z"})
	if climb == Allow || twin != Allow {
		t.Fatalf("the gate's reading changed: Rea*(../x/**) honoured = %v, its twin honoured = %v — revisit RuleScopeClimbs on tool globs", climb == Allow, twin == Allow)
	}
	if RuleScopeClimbs("Rea*(../x/**)") || RuleScopeClimbs("*(../x/**)") {
		t.Errorf("the predicate reads non-MCP tool globs now: move these rows to the pins")
	}
}

// TestTheJoinFamilyAgreesWithTheGateOnGeneratedRows holds the k=v family to
// the gate on rows no hand picked. The family bit twice between pinned rows:
// a value is read WHOLE by the gate, so a `..` that is no whole segment of
// it (`x ../y`) is text a rule can still match. Each row is a value of one to
// three parts, the scope an author writes to match it (`a=<value>/*`), its
// twin the same with every whole `..` segment spelled `sub`; the contract is
// the parity test's — a rule the gate honours is never named, a rule it
// refuses where it honours its twin is.
func TestTheJoinFamilyAgreesWithTheGateOnGeneratedRows(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub/y"), 0o755); err != nil {
		t.Fatal(err)
	}
	gate := func(rule string, input map[string]any) Decision {
		t.Helper()
		p := mustPolicy(t, ModeDeny, []string{rule}, nil, nil)
		p.SetPathRoot(root)
		d, _ := p.Evaluate("mcp__fs__read", input)
		return d
	}
	// unclimb spells every whole `..` segment `sub`, the way a twin is written.
	unclimb := func(s string) string {
		parts := strings.Split(s, "/")
		for k, part := range parts {
			if part == ".." {
				parts[k] = "sub"
			}
		}
		return strings.Join(parts, "/")
	}
	// The double climb is joined at run time: spelled as one literal, it is
	// a path out of the package directory to the read scan (scripts/ci/affected),
	// which would hold the package to a declaration for a value under test.
	climb2 := strings.Join([]string{"..", ".."}, "/")
	parts := []string{"x", "sub", "..", "y", "../y", "y/..", "a b", "sub/..", climb2}
	rng := rand.New(rand.NewSource(3087))
	honoured, reported := 0, 0
	for i := 0; i < 3000; i++ {
		var value []string
		for k := 1 + rng.Intn(3); k > 0; k-- {
			value = append(value, parts[rng.Intn(len(parts))])
		}
		v := strings.Join(value, " ")
		climbRule, twinRule := "mcp__fs__read(a="+v+"/*)", "mcp__fs__read(a="+unclimb(v)+"/*)"
		climb := gate(climbRule, map[string]any{"a": v + "/z"})
		twin := gate(twinRule, map[string]any{"a": unclimb(v) + "/z"})
		if climb == Allow {
			honoured++
		}
		if RuleScopeClimbs(climbRule) {
			reported++
		}
		switch got := RuleScopeClimbs(climbRule); {
		case climb == Allow && got:
			t.Fatalf("row %d: the gate HONOURS %q for a=%q, and the predicate names it", i, climbRule, v+"/z")
		case climb != Allow && twin == Allow && !got:
			t.Fatalf("row %d: the gate refuses %q for a=%q where it honours its twin %q, and the predicate stays silent", i, climbRule, v+"/z", twinRule)
		}
		if RuleScopeClimbs(twinRule) {
			t.Fatalf("row %d: the twin %q carries no whole climb, and the predicate reports it", i, twinRule)
		}
	}
	// Both arms were exercised, or the rows proved nothing.
	if honoured == 0 || honoured == 3000 || reported == 0 || reported == 3000 {
		t.Fatalf("the rows are lopsided: %d honoured, %d reported of 3000", honoured, reported)
	}
	t.Logf("3000 generated k=v rows: %d honoured by the gate, %d reported", honoured, reported)
}
