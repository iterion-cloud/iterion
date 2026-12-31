package main

import (
	"strings"
	"testing"
)

func TestReleaseNotesAreTheAddedSectionVerbatim(t *testing.T) {
	const header = "# Changelog\n\nGenerated from Conventional Commits at each release."
	older := header + "\n\n## [1.0.0](https://example.invalid) (2026-01-01)\n\n* first\n"
	// written is what @release-it/conventional-changelog writes: the header,
	// the new section, the older file without its header.
	written := func(section string) string {
		return header + "\n\n" + strings.TrimSpace(section) + "\n\n" + "## [1.0.0](https://example.invalid) (2026-01-01)\n\n* first" + "\n"
	}
	for _, tc := range []struct {
		name, newer, older, version, want, wantErr string
	}{
		{name: "shell and Markdown punctuation survive", newer: written(punctuated), older: older, version: "1.1.0", want: punctuated},
		{name: "an unclosed fence does not swallow the older sections", newer: written("## [1.1.0](x) (d)\n\n* BREAKING: migrate with\n```sh\nsed -i s/a/b/ c\n"), older: older, version: "1.1.0",
			want: "## [1.1.0](x) (d)\n\n* BREAKING: migrate with\n```sh\nsed -i s/a/b/ c\n"},
		{name: "a heading-looking line in the section is text", newer: written("## [1.1.0](x) (d)\n\n~~~\n## [1.0.9](y)\n~~~\n* after"), older: older, version: "1.1.0",
			want: "## [1.1.0](x) (d)\n\n~~~\n## [1.0.9](y)\n~~~\n* after\n"},
		{name: "a first release", newer: header + "\n\n## 1.0.0 (2026-12-11)\n\n* x\n", older: header + "\n", version: "1.0.0", want: "## 1.0.0 (2026-12-11)\n\n* x\n"},
		{name: "the newest section is another version", newer: older, older: older, version: "1.1.0", wantErr: "newest section is 1.0.0, not 1.1.0"},
		{name: "a rewritten older section", newer: header + "\n\n## [1.1.0](x)\n\n* y\n\n## [1.0.0](https://example.invalid) (2026-01-01)\n\n* rewritten\n", older: older, version: "1.1.0", wantErr: "rewrote more than its own section"},
		{name: "no section at all", newer: header + "\n", older: header + "\n", version: "1.1.0", wantErr: "no section heading for 1.1.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := releaseNotes([]byte(tc.newer), []byte(tc.older), tc.version)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("notes\n got %q\nwant %q", got, tc.want)
			}
		})
	}
}
