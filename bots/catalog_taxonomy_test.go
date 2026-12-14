package bots

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/bundle"
)

// TestCatalogBotsDeclareKnownCategory is the anti-absence gate for the
// navigation spine: every shipped bot manifest declares a category from
// the closed six-slug set, and every declared tag is in the curated seed.
// The bundlelint consistency gate next door already reddens UNKNOWN
// values (C272/C273 surface as warnings there); this test closes the
// ABSENT-category hole — a shipped bot silently drifting to Uncategorized
// is a catalog regression, not a legitimate state.
func TestCatalogBotsDeclareKnownCategory(t *testing.T) {
	manifests, err := filepath.Glob("*/manifest.yaml")
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if len(manifests) == 0 {
		t.Fatal("no manifests found under bots/*/ — the discovery glob broke")
	}
	for _, path := range manifests {
		m, err := bundle.LoadManifest(path)
		if err != nil {
			t.Errorf("%s: load: %v", path, err)
			continue
		}
		if m == nil {
			continue
		}
		if _, ok := bundle.BotCategoryBySlug(m.Category); !ok {
			t.Errorf("%s: category %q is not in the closed set (%s) — every shipped bot declares one",
				path, m.Category, bundle.KnownBotCategorySlugs())
		}
		for _, tag := range m.Tags {
			if !bundle.IsKnownBotTag(tag) {
				t.Errorf("%s: tag %q is outside the curated seed — seed it in pkg/bundle/vocab.go if intentional",
					path, tag)
			}
		}
		// The safety pair is EXCLUSIVE by definition: a run either commits
		// into the target repo's history or it writes nothing anywhere.
		// Both at once is a contradiction the vocabulary refuses. (Neither
		// is legitimate for bots that never target a repository — the
		// conversational and board-only crew.)
		hasShips, hasReadonly := false, false
		for _, tag := range m.Tags {
			switch tag {
			case "ships-code":
				hasShips = true
			case "read-only":
				hasReadonly = true
			}
		}
		if hasShips && hasReadonly {
			t.Errorf("%s: carries both ships-code and read-only — the safety pair is exclusive", path)
		}
	}
}

// TestCatalogBotsDeclareATier is the catalogue gate of the tier: every
// shipped bot manifest declares one tier of the closed set. The decoder
// already refuses an UNKNOWN tier (bundle.UnknownTierError); this test closes
// the ABSENT one, which the decoder accepts and bundlelint only warns about
// (C275) — a shipped bot outside every tier's roster is a catalogue
// regression, not a legitimate state.
func TestCatalogBotsDeclareATier(t *testing.T) {
	manifests, err := filepath.Glob("*/manifest.yaml")
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if len(manifests) == 0 {
		t.Fatal("no manifests found under bots/*/ — the discovery glob broke")
	}
	for _, path := range manifests {
		m, err := bundle.LoadManifest(path)
		if err != nil {
			t.Errorf("%s: load: %v", path, err)
			continue
		}
		if m == nil {
			t.Errorf("%s: no manifest read", path)
			continue
		}
		if m.Tier == "" {
			t.Errorf("%s declares no tier — every shipped bot declares one of: %s", path, bundle.KnownBotTiersJoined())
		}
	}
}

// TestStudioBotTiersMirrorTheGoSet holds the studio's BOT_TIERS
// (studio/src/lib/botTaxonomy.ts) to bundle.BotTiers, set AND order: a tier
// the Go set gains and the studio lacks renders as a bare neutral label
// with no badge mapping, and nothing else says so. The category mirror has
// its own guard (internal/sweep/catalogclaims/taxonomy_parity_test.go).
func TestStudioBotTiersMirrorTheGoSet(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "studio", "src", "lib", "botTaxonomy.ts"))
	if err != nil {
		t.Fatalf("read the studio mirror: %v", err)
	}
	decl := regexp.MustCompile(`(?s)export const BOT_TIERS = \[(.*?)\] as const;`).FindSubmatch(body)
	if decl == nil {
		t.Fatal("studio/src/lib/botTaxonomy.ts declares no `export const BOT_TIERS = [...] as const;`")
	}
	var tiers []string
	for _, m := range regexp.MustCompile(`"([a-z]+)"`).FindAllSubmatch(decl[1], -1) {
		tiers = append(tiers, string(m[1]))
	}
	if !slices.Equal(tiers, bundle.BotTiers) {
		t.Errorf("studio BOT_TIERS = %q, Go bundle.BotTiers = %q (the set AND its order are the contract)", tiers, bundle.BotTiers)
	}
}
