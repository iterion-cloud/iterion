package commands

import "testing"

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
