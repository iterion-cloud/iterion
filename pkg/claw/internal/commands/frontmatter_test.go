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
// both panic; in stripFrontmatter, drop the `i <= 0` skip and both comment
// files panic; in splitFrontmatter, cut the prefix "" instead of "---\n"
// and the line above the rule reads as a frontmatter block: it and the rule
// leave the body.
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

// An `allowed-tools:` entry loses ONE matching pair of quotes, in each
// shape the parser reads — the inline list, the comma-separated string, the
// block list — and a comma inside a quoted inline entry belongs to the
// entry, as in a YAML flow sequence. The rows marked yaml are checked
// against yaml.v3's reading of the same header. The others pin what YAML
// does not decide: escapes stay as written but do not close the entry; a
// value that is one quoted scalar is the comma-separated string; quoted
// entries in a bare string are unquoted one by one; `[""]` is a declared
// list with nothing in it, a narrowing to nothing.
//
// Mutation: restore strings.Trim(entry, `"'`) in parseAllowedTools and the
// inline pair-around-pair row loses its inner pair; restore it in
// parseAllowedToolsBlock and the block row does; split the inline list on
// every comma and the quoted-comma rows are cut in two; let a quote open an
// entry anywhere in splitFlowEntries and the apostrophe row swallows the
// rest of the list; drop the escape skips in closingQuote and the escape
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
