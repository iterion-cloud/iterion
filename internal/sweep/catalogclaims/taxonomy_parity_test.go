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
// slug the BOT_CATEGORIES declaration carries, whatever its spelling — an
// entry the capture skipped (a hyphen, a digit, an empty slug) would let a
// longer studio set compare equal to the Go one.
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

// studioCategoriesMatch reads every quoted slug of the studio's
// BOT_CATEGORIES declaration and holds the list to want, set AND order
// (the canonical ORDER is part of the contract). The UNCATEGORIZED entry
// sits outside the declaration and is not read.
func studioCategoriesMatch(src string, want []string) error {
	decl := regexp.MustCompile(`(?s)export const BOT_CATEGORIES: readonly BotCategory\[\] = \[(.*?)\];`).FindStringSubmatch(src)
	if decl == nil {
		return fmt.Errorf("studio/src/lib/botTaxonomy.ts declares no `export const BOT_CATEGORIES: readonly BotCategory[] = [...];`")
	}
	var got []string
	for _, m := range regexp.MustCompile(`slug: "([^"]*)"`).FindAllStringSubmatch(decl[1], -1) {
		got = append(got, m[1])
	}
	if !slices.Equal(got, want) {
		return fmt.Errorf("studio BOT_CATEGORIES slugs = %q, Go bundle.BotCategories = %q (the set AND its order are the contract)", got, want)
	}
	return nil
}
