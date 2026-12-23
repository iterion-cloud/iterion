package commands

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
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
