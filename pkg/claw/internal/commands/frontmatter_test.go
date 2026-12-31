package commands

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A command file that declares no `description:` takes its description from
// the first non-empty body line, trimmed — the fallback the facade documents
// on WorkspaceCommand.Description. Each body opens with blank or
// whitespace-only lines and one file carries frontmatter without a
// description, so neither the raw first line, an untrimmed line nor a
// frontmatter line reads as the answer.
//
// Mutation: drop the fallback in stripFrontmatter and both descriptions come
// back empty.
func TestLookupWorkspaceDescriptionFallsBackToTheFirstBodyLine(t *testing.T) {
	ws := t.TempDir()
	writeCommand(t, ws, "review.md", "\n   \n  Review the diff carefully.  \nThen summarise.\n")
	writeCommand(t, ws, "narrow.md", "---\nallowed-tools: Read\n---\n\nAudit the change.\n")

	for _, tc := range []struct{ name, want string }{
		{"review", "Review the diff carefully."},
		{"narrow", "Audit the change."},
	} {
		cmd, ok, err := LookupWorkspace(ws, tc.name, 0)
		if err != nil || !ok {
			t.Fatalf("LookupWorkspace(%q) = (ok=%v, err=%v), want the command found", tc.name, ok, err)
		}
		if cmd.Description != tc.want {
			t.Errorf("LookupWorkspace(%q).Description = %q, want the first non-empty body line %q", tc.name, cmd.Description, tc.want)
		}
	}
}

// A command file saved with CRLF line endings reads like its LF twin. The
// `allowed-tools:` list is the load-bearing key: read as absent, it says "no
// restriction declared" and the command runs with the node's whole tool set,
// while the YAML header lands in the prompt. The body spans two lines, so
// each CRLF in it has to come back as one line break, not two.
//
// Mutation: drop the CRLF fold at the top of stripFrontmatter and
// AllowedTools comes back nil, with the header left in Body; fold every
// "\r" into "\n" instead of each "\r\n" and the body's line breaks double.
func TestLookupWorkspaceReadsACRLFFrontmatter(t *testing.T) {
	ws := t.TempDir()
	writeCommand(t, ws, "ship-crlf.md", "---\r\ndescription: Ship the release\r\nallowed-tools: [Read]\r\n---\r\nShip it.\r\nThen tag it.\r\n")
	writeCommand(t, ws, "ship-lf.md", "---\ndescription: Ship the release\nallowed-tools: [Read]\n---\nShip it.\nThen tag it.\n")

	for _, name := range []string{"ship-crlf", "ship-lf"} {
		cmd, ok, err := LookupWorkspace(ws, name, 0)
		if err != nil || !ok {
			t.Fatalf("LookupWorkspace(%q) = (ok=%v, err=%v), want the command found", name, ok, err)
		}
		if !slices.Equal(cmd.AllowedTools, []string{"Read"}) {
			t.Errorf("LookupWorkspace(%q).AllowedTools = %#v (nil=%v), want [Read]: the header's narrowing was lost", name, cmd.AllowedTools, cmd.AllowedTools == nil)
		}
		if want := "Ship it.\nThen tag it."; cmd.Body != want {
			t.Errorf("LookupWorkspace(%q).Body = %q, want %q: the header stripped and one line break per line ending", name, cmd.Body, want)
		}
		if cmd.Description != "Ship the release" {
			t.Errorf("LookupWorkspace(%q).Description = %q, want the header's description %q", name, cmd.Description, "Ship the release")
		}
	}
}

// A command file saved with a UTF-8 byte order mark reads like its plain
// twin, alone and before CRLF endings. The mark is the file's encoding, not
// its text: read as text, the file does not open with `---`, so its
// `allowed-tools:` reads as absent — "no restriction declared", the node's
// whole tool set — its YAML header lands in the prompt, and the description
// becomes "\ufeff---". The declared-empty row is the sharpest: a file that
// says "no tools" would mean "all tools". The last row has no frontmatter:
// the mark stays out of the prompt and the description all the same.
//
// Mutation: drop the TrimPrefix of the mark at the top of stripFrontmatter
// and every row reddens — AllowedTools nil, the header left in Body.
func TestLookupWorkspaceReadsABOMFrontmatter(t *testing.T) {
	ws := t.TempDir()
	for _, tc := range []struct {
		name, content string
		tools         []string
		body, desc    string
	}{
		{"bom-read", "\ufeff---\ndescription: Ship the release\nallowed-tools: [Read]\n---\nShip it.\nThen tag it.\n", []string{"Read"}, "Ship it.\nThen tag it.", "Ship the release"},
		{"bom-empty", "\ufeff---\nallowed-tools: []\n---\nShip it.\n", []string{}, "Ship it.", "Ship it."},
		{"bom-crlf", "\ufeff---\r\ndescription: Ship the release\r\nallowed-tools: [Read]\r\n---\r\nShip it.\r\nThen tag it.\r\n", []string{"Read"}, "Ship it.\nThen tag it.", "Ship the release"},
		{"bom-plain", "\ufeffShip it.\n", nil, "Ship it.", "Ship it."},
	} {
		writeCommand(t, ws, tc.name+".md", tc.content)
		cmd, ok, err := LookupWorkspace(ws, tc.name, 0)
		if err != nil || !ok {
			t.Fatalf("LookupWorkspace(%q) = (ok=%v, err=%v), want the command found", tc.name, ok, err)
		}
		if !reflect.DeepEqual(cmd.AllowedTools, tc.tools) {
			t.Errorf("LookupWorkspace(%q).AllowedTools = %#v (nil=%v), want %#v (nil=%v): the header's narrowing was lost", tc.name, cmd.AllowedTools, cmd.AllowedTools == nil, tc.tools, tc.tools == nil)
		}
		if cmd.Body != tc.body {
			t.Errorf("LookupWorkspace(%q).Body = %q, want %q: the header and the mark stay out of the prompt", tc.name, cmd.Body, tc.body)
		}
		if cmd.Description != tc.desc {
			t.Errorf("LookupWorkspace(%q).Description = %q, want %q", tc.name, cmd.Description, tc.desc)
		}
	}
}

// Four live shapes the frontmatter parser meets, each with a wrong answer
// that no other test catches:
//
//   - a block closed at the end of the file, no final newline: its declared
//     `allowed-tools: []` is a narrowing to nothing, and reading the block as
//     body instead turns it into "no restriction declared";
//   - a `# comment` line and a blank line inside the block: neither is a key,
//     and the parser skips them rather than slicing a key out of them;
//   - the same block closed at the end of the file;
//   - a body whose first line is `Key: value` above a `---` rule: the file
//     does not open with `---`, so nothing is frontmatter and every line
//     stays in the prompt.
//
// Mutation: in restOfLineIsBlank, return false at the end of input and the
// two end-of-file blocks lose their narrowing; loop while i <= len(s) and
// both panic; in yamlKey, drop the `i <= 0` skip and both comment files
// panic; in splitFrontmatter, search for the closing line from the start of
// the content, the opening-line check skipped, and the line above the rule
// reads as a frontmatter block: it and the rule leave the body.
func TestLookupWorkspaceFrontmatterEdgeShapes(t *testing.T) {
	ws := t.TempDir()
	for _, tc := range []struct {
		name, content string
		tools         []string
		body          string
	}{
		{"closed-at-eof", "---\nallowed-tools: []\n---", []string{}, ""},
		{"comment-line", "---\n# comment\n\nallowed-tools: [Read]\n---\nDo the thing.\n", []string{"Read"}, "Do the thing."},
		{"comment-line-at-eof", "---\n# comment\n\nallowed-tools: [Read]\n---", []string{"Read"}, ""},
		{"rule-in-body", "Note: read this first\n---\nDo the thing.\n", nil, "Note: read this first\n---\nDo the thing."},
	} {
		writeCommand(t, ws, tc.name+".md", tc.content)
		cmd, ok, err := lookupRecovering(ws, tc.name)
		if err != nil || !ok {
			t.Errorf("LookupWorkspace(%q) = (ok=%v, err=%v), want the command found", tc.name, ok, err)
			continue
		}
		if !reflect.DeepEqual(cmd.AllowedTools, tc.tools) {
			t.Errorf("LookupWorkspace(%q).AllowedTools = %#v (nil=%v), want %#v (nil=%v)", tc.name, cmd.AllowedTools, cmd.AllowedTools == nil, tc.tools, tc.tools == nil)
		}
		if cmd.Body != tc.body {
			t.Errorf("LookupWorkspace(%q).Body = %q, want %q", tc.name, cmd.Body, tc.body)
		}
	}
}

// lookupRecovering calls LookupWorkspace and turns a panic into an error, so
// a parser that panics on one file fails that row rather than the whole test
// binary.
func lookupRecovering(ws, name string) (cmd WorkspaceCommand, ok bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return LookupWorkspace(ws, name, 0)
}

// A `description:` wrapped in one matching pair of double or single quotes
// is a YAML quoted string: the pair is syntax, not text, and the value reads
// bare in both quote styles.
//
// Mutation: drop the quote trim on `description:` and the quotes stay in the
// description.
func TestLookupWorkspaceUnquotesTheDescription(t *testing.T) {
	ws := t.TempDir()
	writeCommand(t, ws, "double.md", "---\ndescription: \"Ship it\"\n---\nbody\n")
	writeCommand(t, ws, "single.md", "---\ndescription: 'Ship it'\n---\nbody\n")

	for _, name := range []string{"double", "single"} {
		cmd, ok, err := LookupWorkspace(ws, name, 0)
		if err != nil || !ok {
			t.Fatalf("LookupWorkspace(%q) = (ok=%v, err=%v), want the command found", name, ok, err)
		}
		if cmd.Description != "Ship it" {
			t.Errorf("LookupWorkspace(%q).Description = %q, want the unquoted %q", name, cmd.Description, "Ship it")
		}
	}
}

// The quotes removed from a `description:` are ONE matching pair, the YAML
// quoted-scalar syntax: a quote inside the pair, or in a value that is not
// one quoted scalar, is text. Each row's expectation is checked against
// yaml.v3's own reading of the same line, so "as YAML reads it" is measured
// rather than claimed. Two rows are decisions rather than parity:
//
//   - `description: ""` reads as the empty string, which is what a string
//     field holds for an absent key too, so the description falls back to
//     the first body line as it does without the key;
//   - `"a" and "b"` opens and ends with a quote but is not one quoted
//     scalar, and yaml.v3 refuses it: the value is kept as written.
//
// Mutation: restore strings.Trim(value, `"'`) in stripFrontmatter and the
// nested-quote rows lose their inner quote at the end ("Say 'hi"), the
// plain row loses its trailing one ("Ship 'it") and the pair row loses the
// inner pair; compare only the first and last byte in cutQuotes and the
// "a" and "b" row is cut into `a" and "b`.
func TestLookupWorkspaceUnquotesOneMatchingPairInTheDescription(t *testing.T) {
	ws := t.TempDir()
	for _, tc := range []struct {
		name, value, want string
		yamlRefuses       bool
	}{
		{name: "double-around-single", value: `"Say 'hi'"`, want: `Say 'hi'`},
		{name: "single-around-double", value: `'Say "hi"'`, want: `Say "hi"`},
		{name: "plain-with-quotes", value: `Ship 'it'`, want: `Ship 'it'`},
		{name: "pair-around-pair", value: `"'quoted'"`, want: `'quoted'`},
		{name: "empty-pair", value: `""`, want: "Body line."},
		{name: "two-scalars", value: `"a" and "b"`, want: `"a" and "b"`, yamlRefuses: true},
	} {
		writeCommand(t, ws, tc.name+".md", "---\ndescription: "+tc.value+"\n---\nBody line.\n")
		cmd, ok, err := LookupWorkspace(ws, tc.name, 0)
		if err != nil || !ok {
			t.Fatalf("LookupWorkspace(%q) = (ok=%v, err=%v), want the command found", tc.name, ok, err)
		}
		if cmd.Description != tc.want {
			t.Errorf("LookupWorkspace(%q).Description = %q, want %q for `description: %s`", tc.name, cmd.Description, tc.want, tc.value)
		}

		var ref struct {
			Description string `yaml:"description"`
		}
		yamlErr := yaml.Unmarshal([]byte("description: "+tc.value+"\n"), &ref)
		switch {
		case tc.yamlRefuses:
			if yamlErr == nil {
				t.Errorf("yaml.v3 reads `description: %s` as %q, the row says it refuses it", tc.value, ref.Description)
			}
		case yamlErr != nil:
			t.Errorf("yaml.v3 refuses `description: %s`: %v", tc.value, yamlErr)
		case tc.name == "empty-pair":
			if ref.Description != "" {
				t.Errorf("yaml.v3 reads `description: %s` as %q, want the empty string the fallback keys on", tc.value, ref.Description)
			}
		case ref.Description != tc.want:
			t.Errorf("yaml.v3 reads `description: %s` as %q, the row expects %q", tc.value, ref.Description, tc.want)
		}
	}
}

// An `allowed-tools:` entry loses ONE matching pair of quotes in each
// shape the parser reads — the inline list, scalar and block list.
// A comma inside a quoted inline entry belongs to the entry, as in a
// YAML flow sequence. The rows marked yaml are checked
// against yaml.v3's reading of the same header. The others pin what YAML
// does not decide: escapes stay as written but do not close the entry; a
// value that is one quoted scalar is split on blanks and commas; quoted
// entries in a bare string are unquoted one by one; `[""]` is a declared
// list with nothing in it, a narrowing to nothing.
//
// Mutation: restore strings.Trim(entry, `"'`) in parseAllowedTools and the
// inline pair-around-pair row loses its inner pair; restore it in
// parseAllowedToolsBlock and the block row does; split the inline list on
// every comma and the quoted-comma rows are cut in two; let a quote open an
// entry anywhere in splitToolEntries and the apostrophe row swallows the
// rest of the list; drop the escape skips in ClosingQuote and the escape
// rows are cut at the escaped quote; skip the unquoting of a value that is
// one quoted scalar and the quoted-string row reads as the single entry
// `Read, Grep`; compare only the first and last byte in cutQuotes and the
// quoted-entries row reads `Read"` and `"Grep`.
func TestLookupWorkspaceUnquotesOneMatchingPairInAllowedTools(t *testing.T) {
	ws := t.TempDir()
	for _, tc := range []struct {
		name, header string
		want         []string
		yaml         bool
	}{
		{"inline-pair-around-pair", `allowed-tools: ["'Read'", Grep]`, []string{"'Read'", "Grep"}, true},
		{"inline-quoted-comma", `allowed-tools: ["Bash(git add, commit)", Read]`, []string{"Bash(git add, commit)", "Read"}, true},
		{"inline-single-quoted-comma", `allowed-tools: ['Bash(echo "a, b")', Read]`, []string{`Bash(echo "a, b")`, "Read"}, true},
		{"inline-apostrophe", `allowed-tools: [Bash(echo it's), Read]`, []string{"Bash(echo it's)", "Read"}, true},
		{"inline-plain-inner-quotes", `allowed-tools: [Bash(echo 'x'), Read]`, []string{"Bash(echo 'x')", "Read"}, true},
		{"inline-double-escape", `allowed-tools: ["Bash(echo \"a, b\")", Read]`, []string{`Bash(echo \"a, b\")`, "Read"}, false},
		{"inline-single-escape", `allowed-tools: ['Bash(echo ''a, b'')', Read]`, []string{`Bash(echo ''a, b'')`, "Read"}, false},
		{"string-quoted-whole", `allowed-tools: "Read, Grep"`, []string{"Read", "Grep"}, false},
		{"string-quoted-entries", `allowed-tools: "Read", "Grep"`, []string{"Read", "Grep"}, false},
		{"inline-empty-pair", `allowed-tools: [""]`, []string{}, false},
		{"block-pair-around-pair", "allowed-tools:\n  - \"'Read'\"\n  - Bash(echo 'x')", []string{"'Read'", "Bash(echo 'x')"}, true},
	} {
		writeCommand(t, ws, tc.name+".md", "---\n"+tc.header+"\n---\nDo the thing.\n")
		cmd, ok, err := LookupWorkspace(ws, tc.name, 0)
		if err != nil || !ok {
			t.Fatalf("LookupWorkspace(%q) = (ok=%v, err=%v), want the command found", tc.name, ok, err)
		}
		if !reflect.DeepEqual(cmd.AllowedTools, tc.want) {
			t.Errorf("LookupWorkspace(%q).AllowedTools = %#v, want %#v for %q", tc.name, cmd.AllowedTools, tc.want, tc.header)
		}
		if !tc.yaml {
			continue
		}
		var ref struct {
			AllowedTools []string `yaml:"allowed-tools"`
		}
		if err := yaml.Unmarshal([]byte(tc.header+"\n"), &ref); err != nil {
			t.Errorf("yaml.v3 refuses %q: %v", tc.header, err)
		} else if !slices.Equal(ref.AllowedTools, tc.want) {
			t.Errorf("yaml.v3 reads %q as %#v, the row expects %#v", tc.header, ref.AllowedTools, tc.want)
		}
	}
}

// referenceToolScalar splits the decoded YAML independently of the
// command parser, keeping separators inside patterns. The dedicated
// quoted-entry cases above also check the grouping of inner quotes.
func referenceToolScalar(s string) []string {
	var parts []string
	depth, start := 0, 0
	for i, r := range s {
		switch r {
		case '(':
			depth++
		case ')':
			depth = max(0, depth-1)
		case ',', ' ', '\t', '\r', '\n':
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	return append(parts, s[start:])
}

// yamlAllowedTools reads the `allowed-tools:` of a one-header YAML document
// with yaml.v3. Scalars accept commas and blanks outside patterns. Lists
// are read item by item, each trimmed, empties dropped.
func yamlAllowedTools(t *testing.T, header string) []string {
	t.Helper()
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(header+"\n"), &doc); err != nil {
		t.Fatalf("yaml.v3 refuses %q: %v", header, err)
	}
	var raw []string
	switch v := doc["allowed-tools"].(type) {
	case string:
		raw = referenceToolScalar(v)
	case []any:
		for _, item := range v {
			raw = append(raw, fmt.Sprint(item))
		}
	default:
		t.Fatalf("yaml.v3 reads `allowed-tools` of %q as %#v, neither a string nor a list", header, v)
	}
	out := []string{}
	for _, entry := range raw {
		if e := strings.TrimSpace(entry); e != "" {
			out = append(out, e)
		}
	}
	return out
}

// A delimiter line may end in blanks, the opening one as the closing one
// already could: an editor that leaves a space or a tab after the opening
// `---` still saves a file that opens with a frontmatter block. Read as body
// instead, the block's `allowed-tools:` reads as absent — the node's whole
// tool set — and its header reaches the prompt. A `----` line is no
// delimiter, padded or not.
//
// Mutation: in splitFrontmatter, cut the exact prefix "---\n" again and the
// four padded rows read as body: AllowedTools nil, the header in Body.
func TestLookupWorkspaceReadsAPaddedDelimiterLine(t *testing.T) {
	ws := t.TempDir()
	for _, tc := range []struct {
		name, content string
		tools         []string
		body          string
	}{
		{"open-space", "--- \nallowed-tools: [Read]\n---\nShip it.\n", []string{"Read"}, "Ship it."},
		{"open-tab", "---\t\nallowed-tools: [Read]\n---\nShip it.\n", []string{"Read"}, "Ship it."},
		{"open-tab-crlf", "---\t\r\nallowed-tools: [Read]\r\n---\r\nShip it.\r\n", []string{"Read"}, "Ship it."},
		{"bom-both-padded", "\ufeff--- \nallowed-tools: [Read]\n---  \nShip it.\n", []string{"Read"}, "Ship it."},
		{"four-dashes", "---- \nallowed-tools: [Read]\n---\nShip it.\n", nil, "---- \nallowed-tools: [Read]\n---\nShip it."},
	} {
		writeCommand(t, ws, tc.name+".md", tc.content)
		cmd, ok, err := lookupRecovering(ws, tc.name)
		if err != nil || !ok {
			t.Errorf("LookupWorkspace(%q) = (ok=%v, err=%v), want the command found", tc.name, ok, err)
			continue
		}
		if !reflect.DeepEqual(cmd.AllowedTools, tc.tools) {
			t.Errorf("LookupWorkspace(%q).AllowedTools = %#v (nil=%v), want %#v (nil=%v)", tc.name, cmd.AllowedTools, cmd.AllowedTools == nil, tc.tools, tc.tools == nil)
		}
		if cmd.Body != tc.body {
			t.Errorf("LookupWorkspace(%q).Body = %q, want %q", tc.name, cmd.Body, tc.body)
		}
	}
}

// The spellings YAML reads as the key `allowed-tools` — double-quoted,
// single-quoted, plain with blanks before its colon — narrow the command
// like the plain key does, each checked against yaml.v3's reading of the
// same header. Missed, the key reads as absent and the node keeps every
// tool; the quoted key was even reported as a key this backend ignores,
// and the spaced one did not make the block frontmatter at all.
//
// Mutation: in yamlKey, drop the quoted-key branch and the two quoted rows
// lose their narrowing; keep the blanks before the colon in the key and the
// two spaced rows do, their header left in the body.
func TestLookupWorkspaceReadsEveryYAMLSpellingOfTheKey(t *testing.T) {
	ws := t.TempDir()
	for _, tc := range []struct{ name, header string }{
		{"double-quoted", `"allowed-tools": [Read]`},
		{"single-quoted", `'allowed-tools': [Read]`},
		{"space-before-colon", `allowed-tools : [Read]`},
		{"tab-before-colon", "allowed-tools\t: [Read]"},
	} {
		writeCommand(t, ws, tc.name+".md", "---\n"+tc.header+"\n---\nShip it.\n")
		cmd, ok, err := lookupRecovering(ws, tc.name)
		if err != nil || !ok {
			t.Errorf("LookupWorkspace(%q) = (ok=%v, err=%v), want the command found", tc.name, ok, err)
			continue
		}
		if want := yamlAllowedTools(t, tc.header); !reflect.DeepEqual(cmd.AllowedTools, want) {
			t.Errorf("LookupWorkspace(%q).AllowedTools = %#v, yaml.v3 reads %#v from %q", tc.name, cmd.AllowedTools, want, tc.header)
		}
		if cmd.Body != "Ship it." {
			t.Errorf("LookupWorkspace(%q).Body = %q, want the header kept out", tc.name, cmd.Body)
		}
		if len(cmd.DiscardedFrontmatter) != 0 {
			t.Errorf("LookupWorkspace(%q).DiscardedFrontmatter = %q, want none: the key is read, not thrown away", tc.name, cmd.DiscardedFrontmatter)
		}
	}
}

// A YAML comment on an `allowed-tools:` line is no part of its value: a
// comment that names tools the command must NOT get — the way an author
// writes it — never adds them. Each row is checked against yaml.v3's
// reading of the same header, in the three value shapes, after a quoted
// scalar or a list's `]` with no blank between (yaml.v3 reads a comment
// there too), and on a block-list entry. A `#` inside a quoted entry, or
// glued to a plain word, is text.
//
// Mutation: return the value unchanged from cutYAMLComment and the comment
// rows name Bash or Write (`Grep  # never Bash`, `Write`); drop the
// directly-after-a-token case and the glued rows do; let a quote open a
// quoted scalar only at the start of the value and the quoted-hash row is
// cut inside its quotes; drop the cut in parseAllowedToolsBlock and the
// block row reads `Read # not Bash, Write`.
func TestLookupWorkspaceCutsAYAMLCommentFromAllowedTools(t *testing.T) {
	ws := t.TempDir()
	for _, tc := range []struct {
		name, header string
		want         []string
	}{
		{"bare", "allowed-tools: Read, Grep  # never Bash, Write", []string{"Read", "Grep"}},
		{"inline", "allowed-tools: [Read] # not Bash, Write", []string{"Read"}},
		{"quoted", `allowed-tools: "Read" # , Bash`, []string{"Read"}},
		{"quoted-glued", `allowed-tools: "Read"# , Bash`, []string{"Read"}},
		{"inline-glued", "allowed-tools: [Read]# , Bash", []string{"Read"}},
		{"quoted-hash", `allowed-tools: [Read, "Bash(echo # x)"] # , Write`, []string{"Read", "Bash(echo # x)"}},
		{"plain-hash", "allowed-tools: Bash(echo#1), Read", []string{"Bash(echo#1)", "Read"}},
		{"block", "allowed-tools:\n  - Read # not Bash, Write\n  - Grep", []string{"Read", "Grep"}},
	} {
		writeCommand(t, ws, tc.name+".md", "---\n"+tc.header+"\n---\nShip it.\n")
		cmd, ok, err := lookupRecovering(ws, tc.name)
		if err != nil || !ok {
			t.Errorf("LookupWorkspace(%q) = (ok=%v, err=%v), want the command found", tc.name, ok, err)
			continue
		}
		if !reflect.DeepEqual(cmd.AllowedTools, tc.want) {
			t.Errorf("LookupWorkspace(%q).AllowedTools = %#v, want %#v for %q", tc.name, cmd.AllowedTools, tc.want, tc.header)
		}
		if ref := yamlAllowedTools(t, tc.header); !slices.Equal(ref, tc.want) {
			t.Errorf("yaml.v3 reads %q as %#v, the row expects %#v", tc.header, ref, tc.want)
		}
	}
}

// Commands share the skill scalar grammar (#4647). Restoring the comma-only
// split loses Grep in the first case. Splitting a pattern or a quoted entry
// at every blank can promote its embedded wildcard to a separate tool.
func TestLookupWorkspaceAllowedToolsScalarSeparators(t *testing.T) {
	ws := t.TempDir()
	for _, tc := range []struct {
		name, value string
		want        []string
	}{
		{"blanks", "Read Grep", []string{"Read", "Grep"}},
		{"comma", "Read, Grep", []string{"Read", "Grep"}},
		{"pattern", "Bash(git add *) Read", []string{"Bash(git add *)", "Read"}},
		{"quoted-close", "Bash(printf ')' word more) Read", []string{"Bash(printf ')' word more)", "Read"}},
		{"quoted-open", `Bash(printf "(") Read`, []string{`Bash(printf "(")`, "Read"}},
		{"apostrophe", "Bash(echo it's) Read", []string{"Bash(echo it's)", "Read"}},
		{"mixed", " Read,\t Grep  , Bash(echo (a, b) * c)  # Write", []string{"Read", "Grep", "Bash(echo (a, b) * c)"}},
		{"quoted-scalar", `"Read Grep" # Write`, []string{"Read", "Grep"}},
		{"single-quote-escape", `'Bash(printf '')'' word more) Read'`, []string{"Bash(printf ')' word more)", "Read"}},
		{"double-quote-escape", `"Bash(printf \")\" word more) Read"`, []string{`Bash(printf ")" word more)`, "Read"}},
		{"quoted-tab", `"Read\tGrep"`, []string{"Read", "Grep"}},
		{"quoted-entry", `Read, 'a * b', Grep`, []string{"Read", "a * b", "Grep"}},
		{"unclosed", "Read Bash(git add * Write", []string{"Read", "Bash(git add * Write"}},
		{"inline-list", `["Read Grep", Bash]`, []string{"Read Grep", "Bash"}},
		{"block-list", "\n  - Read Grep\n  - Bash", []string{"Read Grep", "Bash"}},
	} {
		writeCommand(t, ws, tc.name+".md", "---\nallowed-tools: "+tc.value+"\n---\nShip it.\n")
		cmd, ok, err := LookupWorkspace(ws, tc.name, 0)
		if err != nil || !ok {
			t.Fatalf("LookupWorkspace(%q) = (ok=%v, err=%v), want the command found", tc.name, ok, err)
		}
		if !slices.Equal(cmd.AllowedTools, tc.want) {
			t.Errorf("allowed-tools: %s read as %#v, want %#v", tc.value, cmd.AllowedTools, tc.want)
		}
	}
}

// A comma inside parentheses belongs to its tool pattern, in every value
// shape: `Bash(echo a, *, b)` is one Bash pattern, never a `*` entry that
// opens every tool. A bracket at one end of a value only is text, as YAML
// reads it: `Read, Bash]` names no Bash. An unclosed parenthesis keeps the
// rest of the list in its pattern, which narrows rather than widens.
//
// Mutation: split on a comma whatever the depth in splitToolEntries and the
// parenthesised rows gain `*`; trim a bracket at each end independently in
// parseAllowedTools and the one-bracket row reads Bash.
func TestLookupWorkspaceKeepsAParenthesisedPatternWhole(t *testing.T) {
	ws := t.TempDir()
	for _, tc := range []struct {
		name, header string
		want         []string
	}{
		{"bare", "allowed-tools: Bash(echo a, *, b), Read", []string{"Bash(echo a, *, b)", "Read"}},
		{"quoted-whole", `allowed-tools: "Bash(echo a, *, b)"`, []string{"Bash(echo a, *, b)"}},
		{"inline", "allowed-tools: [Bash(echo a, *, b), Read]", []string{"Bash(echo a, *, b)", "Read"}},
		{"unclosed", "allowed-tools: Bash(echo a, Write, Read", []string{"Bash(echo a, Write, Read"}},
		{"stray-close", "allowed-tools: Read), Grep", []string{"Read)", "Grep"}},
		{"one-bracket", "allowed-tools: Read, Bash]", []string{"Read", "Bash]"}},
	} {
		writeCommand(t, ws, tc.name+".md", "---\n"+tc.header+"\n---\nShip it.\n")
		cmd, ok, err := lookupRecovering(ws, tc.name)
		if err != nil || !ok {
			t.Errorf("LookupWorkspace(%q) = (ok=%v, err=%v), want the command found", tc.name, ok, err)
			continue
		}
		if !reflect.DeepEqual(cmd.AllowedTools, tc.want) {
			t.Errorf("LookupWorkspace(%q).AllowedTools = %#v, want %#v for %q", tc.name, cmd.AllowedTools, tc.want, tc.header)
		}
	}
}

// The parser never names a tool that yaml.v3's reading of the same
// `allowed-tools:` line does not name: over every value of up to four
// tokens drawn from tool names, the wildcard and YAML's punctuation, each
// entry the parser returns that folds to a known name (`read`, `bash`,
// `*`) must fold to an entry of yaml.v3's value too. The fold is the one
// the scope applies: lower case, trimmed, cut at a `(` past the first byte.
// yaml.v3's string value splits on its commas and blanks outside
// parentheses, each piece losing one matching pair of quotes. A list
// value is taken item by item. Values yaml.v3 refuses are skipped.
//
// Mutation: return the value unchanged from cutYAMLComment and a comment
// widens the list (`#,Bash`, which yaml.v3 reads as null); trim a bracket
// at each end independently and a stray `]` does (`Read,Bash]`).
func TestParseAllowedToolsNeverNamesAToolYAMLDoesNot(t *testing.T) {
	fold := func(s string) string {
		n := strings.ToLower(strings.TrimSpace(s))
		if i := strings.IndexByte(n, '('); i > 0 {
			n = n[:i]
		}
		return n
	}
	known := map[string]bool{"read": true, "bash": true, "*": true}
	tokens := []string{"Read", "Bash", "*", ",", " ", "#", `"`, "'", "[", "]", "(", ")", `\`}
	checked := 0
	var value []string
	var walk func(depth int)
	walk = func(depth int) {
		if len(value) > 0 {
			v := strings.Join(value, "")
			var doc map[string]any
			if yaml.Unmarshal([]byte("allowed-tools: "+v+"\n"), &doc) == nil {
				ref := map[string]bool{}
				switch y := doc["allowed-tools"].(type) {
				case string:
					for _, piece := range referenceToolScalar(y) {
						ref[fold(unquoteScalar(strings.TrimSpace(piece)))] = true
					}
				case []any:
					for _, item := range y {
						if s, ok := item.(string); ok {
							ref[fold(s)] = true
						}
					}
				}
				checked++
				_, _, _, got := stripFrontmatter("---\nallowed-tools: " + v + "\n---\nBody\n")
				for _, entry := range got {
					if n := fold(entry); known[n] && !ref[n] {
						t.Errorf("allowed-tools: %s reads %q, naming %q; yaml.v3 reads %#v", v, got, n, doc["allowed-tools"])
						break
					}
				}
			}
		}
		if depth == 0 {
			return
		}
		for _, tok := range tokens {
			value = append(value, tok)
			walk(depth - 1)
			value = value[:len(value)-1]
		}
	}
	walk(4)
	if checked < 10000 {
		t.Fatalf("compared %d values with yaml.v3, want the enumeration to reach at least 10000", checked)
	}
}

// A description of up to 120 runes is kept whole; a longer one keeps its
// first 117 runes and ends in "...", whether it comes from the body or from
// `description:`. The runes are two bytes each, so a byte count reads the
// 120-rune line as over the cap.
//
// Mutation: compare the rune count with 117 instead of 120, or compare the
// byte length instead of the rune count, and the 120-rune description is
// cut; skip the cap and both long descriptions come back whole.
func TestLookupWorkspaceCapsTheDescriptionAt120Runes(t *testing.T) {
	ws := t.TempDir()
	whole := strings.Repeat("é", 120)
	long := strings.Repeat("é", 121)
	capped := strings.Repeat("é", 117) + "..."
	writeCommand(t, ws, "whole.md", whole+"\n")
	writeCommand(t, ws, "long.md", long+"\n")
	writeCommand(t, ws, "declared.md", "---\ndescription: "+long+"\n---\nbody\n")

	for _, tc := range []struct{ name, want string }{
		{"whole", whole},
		{"long", capped},
		{"declared", capped},
	} {
		cmd, ok, err := LookupWorkspace(ws, tc.name, 0)
		if err != nil || !ok {
			t.Fatalf("LookupWorkspace(%q) = (ok=%v, err=%v), want the command found", tc.name, ok, err)
		}
		if cmd.Description != tc.want {
			t.Errorf("LookupWorkspace(%q).Description = %q, want %q", tc.name, cmd.Description, tc.want)
		}
	}
}
