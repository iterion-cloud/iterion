package catalogclaims

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/sweepwalk"
	"github.com/iterion-cloud/iterion/pkg/bundle"
)

// TestBotTaxonomyVocabularyParity holds the studio's TS mirror of the
// navigation vocabulary to the Go source of truth (pkg/bundle/vocab.go).
// The mirror drives display order on every studio surface; two
// hand-synced copies without a guard drift in silence. Only the
// CATEGORIES are mirrored — the tag seed's consumers are Go-only, so a
// TS copy would be a third source with no reader.
func TestBotTaxonomyVocabularyParity(t *testing.T) {
	body, err := os.ReadFile(filepath.Join(sweepwalk.ModuleRoot(t), "studio", "src", "lib", "botTaxonomy.ts"))
	if err != nil {
		t.Fatalf("read studio mirror: %v", err)
	}
	if err := studioCategoriesMatch(string(body), goCategorySlugs()); err != nil {
		t.Fatal(err)
	}
}

// TestStudioCategoryParityReadsEverySlug: the parity check reads every
// entry the BOT_CATEGORIES declaration carries — an entry the capture
// skipped (a hyphen, a digit, an empty slug, a single-quoted or
// backquoted slug, a quoted key, a spread) would let a longer studio set
// compare equal to the Go one. A line it cannot read as one entry fails,
// and so do the spellings that hide a line from the reader while the TS
// runtime keeps it: a template literal or a block comment opened on an
// entry line, and a commented-out declaration ahead of the live one.
func TestStudioCategoryParityReadsEverySlug(t *testing.T) {
	want := []string{"build", "verify"}
	decl := func(entries ...string) string {
		var b strings.Builder
		b.WriteString("export const BOT_CATEGORIES: readonly BotCategory[] = [\n")
		for _, e := range entries {
			fmt.Fprintf(&b, "  { slug: %q, title: \"T\", tagline: \"t\" },\n", e)
		}
		b.WriteString("];\n")
		return b.String()
	}
	// withLine appends raw lines to the build/verify declaration.
	withLine := func(lines string) string {
		d := decl("build", "verify")
		return strings.TrimSuffix(d, "];\n") + "  " + lines + "\n];\n"
	}
	// head opens the declaration with its build entry, for the rows that
	// spell the verify entry themselves.
	head := "export const BOT_CATEGORIES: readonly BotCategory[] = [\n  { slug: \"build\", title: \"T\", tagline: \"t\" },\n"
	uncategorized := "export const UNCATEGORIZED = {\n  slug: \"\",\n  title: \"Uncategorized\",\n} satisfies BotCategory;\n"
	for _, tc := range []struct {
		name  string
		src   string
		match bool
	}{
		{"the same set", decl("build", "verify") + uncategorized, true},
		{"an extra hyphenated slug", decl("build", "verify", "legacy-v2"), false},
		{"an extra slug with a digit", decl("build", "verify", "v2"), false},
		{"an extra empty slug", decl("build", "verify", ""), false},
		{"a hyphenated slug in place of one", decl("build", "ver-ify"), false},
		{"the order swapped", decl("verify", "build"), false},
		{"no declaration", uncategorized, false},
		{"an extra single-quoted slug", withLine(`{ slug: 'legacy', title: "T", tagline: "t" },`), false},
		{"an extra backquoted slug", withLine("{ slug: `legacy`, title: \"T\", tagline: \"t\" },"), false},
		{"an extra quoted key", withLine(`{ "slug": "legacy", title: "T", tagline: "t" },`), false},
		{"an extra slug with no space", withLine(`{ slug:"legacy", title: "T", tagline: "t" },`), false},
		{"an extra spread", withLine(`...LEGACY_CATEGORIES,`), false},
		{"two entries on one line", withLine(`{ slug: "legacy", title: "T", tagline: "t" }, { slug: "old", title: "T", tagline: "t" },`), false},
		{"an entry over several lines", withLine("{\n    slug: \"legacy\",\n    title: \"T\",\n    tagline: \"t\",\n  },"), false},
		{"a comment line and a blank line", withLine("// a comment\n"), true},
		{"an extra slug after a template literal", head + "  { slug: \"verify\", title: \"T\", tagline: `t },\n  // ` }, { slug: \"legacy\", title: \"T\", tagline: \"t\" },\n];\n", false},
		{"an extra slug after a block comment", head + "  { slug: \"verify\", title: \"T\", tagline: \"t\" /* },\n  // */ }, { slug: \"legacy\", title: \"T\", tagline: \"t\" },\n];\n", false},
		{"a slug inside a block comment", "export const BOT_CATEGORIES: readonly BotCategory[] = [\n  { slug: \"build\", title: \"T\", tagline: \"t\" /* },\n  { slug: \"verify\", title: \"T\", tagline: \"t\" */ },\n];\n", false},
		{"a commented-out declaration before the live one", "/*\n" + decl("build", "verify") + "*/\n" + decl("build", "verify", "legacy"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := studioCategoriesMatch(tc.src, want)
			if tc.match && err != nil {
				t.Fatalf("a mirror equal to the Go set was refused: %v", err)
			}
			if !tc.match && err == nil {
				t.Fatalf("a mirror that differs from the Go set %q compared equal:\n%s", want, tc.src)
			}
		})
	}
}

func goCategorySlugs() []string {
	var slugs []string
	for _, c := range bundle.BotCategories {
		slugs = append(slugs, c.Slug)
	}
	return slugs
}

// studioCategoryEntry is the one line shape a BOT_CATEGORIES entry may
// take: one object on one line, its slug first, double-quoted. Its tail
// carries no backquote and no '*': a template literal or a block comment
// opened there would hide the next line from this reader while the TS
// runtime still reads it.
var studioCategoryEntry = regexp.MustCompile("^\\{ slug: \"([^\"]*)\",[^{}*`]*\\},?$")

// studioCategoryDecl captures the body of the BOT_CATEGORIES declaration.
var studioCategoryDecl = regexp.MustCompile(`(?s)export const BOT_CATEGORIES: readonly BotCategory\[\] = \[(.*?)\];`)

// studioCategoriesMatch reads every entry of the studio's BOT_CATEGORIES
// declaration and holds the slugs to want, set AND order (the canonical
// ORDER is part of the contract). Each line of the declaration is blank, a
// `//` comment, or one entry of the studioCategoryEntry shape; any other
// line fails. The source carries exactly one declaration, so a
// commented-out copy is never read in place of the live one. The
// UNCATEGORIZED entry sits outside the declaration and is not read.
func studioCategoriesMatch(src string, want []string) error {
	decls := studioCategoryDecl.FindAllStringSubmatch(src, -1)
	if len(decls) != 1 {
		return fmt.Errorf("studio/src/lib/botTaxonomy.ts carries %d `export const BOT_CATEGORIES: readonly BotCategory[] = [...];` declarations, want exactly 1", len(decls))
	}
	var got []string
	for _, line := range strings.Split(decls[0][1], "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		m := studioCategoryEntry.FindStringSubmatch(line)
		if m == nil {
			return fmt.Errorf("studio BOT_CATEGORIES line %q is not one entry `{ slug: \"…\", … },` on one line: the parity check reads no other shape", line)
		}
		got = append(got, m[1])
	}
	if !slices.Equal(got, want) {
		return fmt.Errorf("studio BOT_CATEGORIES slugs = %q, Go bundle.BotCategories = %q (the set AND its order are the contract)", got, want)
	}
	return nil
}
