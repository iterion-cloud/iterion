package commands

import (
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

// A command file saved with CRLF line endings carries the same frontmatter
// as its LF twin. The `allowed-tools:` list is the load-bearing key: read as
// absent, it says "no restriction declared" and the command runs with the
// node's whole tool set, while the YAML header lands in the prompt.
//
// Mutation: drop the CRLF fold at the top of stripFrontmatter and
// AllowedTools comes back nil, with the header left in Body.
func TestLookupWorkspaceReadsACRLFFrontmatter(t *testing.T) {
	ws := t.TempDir()
	writeCommand(t, ws, "ship.md", "---\r\ndescription: Ship the release\r\nallowed-tools: [Read]\r\n---\r\nShip it.\r\n")

	cmd, ok, err := LookupWorkspace(ws, "ship", 0)
	if err != nil || !ok {
		t.Fatalf("LookupWorkspace(ship) = (ok=%v, err=%v), want the command found", ok, err)
	}
	if !slices.Equal(cmd.AllowedTools, []string{"Read"}) {
		t.Errorf("AllowedTools = %#v (nil=%v), want [Read]: the CRLF header's narrowing was lost", cmd.AllowedTools, cmd.AllowedTools == nil)
	}
	if cmd.Body != "Ship it." {
		t.Errorf("Body = %q, want %q with the CRLF header stripped", cmd.Body, "Ship it.")
	}
	if cmd.Description != "Ship the release" {
		t.Errorf("Description = %q, want the CRLF header's description %q", cmd.Description, "Ship the release")
	}
}

// A quoted `description:` is a YAML string, so its quotes are syntax, not
// text: both quote styles read as the bare value.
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
