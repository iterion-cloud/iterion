package bots

import (
	"path/filepath"
	"sort"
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

// tierPending names the shipped bots whose manifest does not declare its tier
// yet, each with the reason. Keep it SHRINKING: an entry whose manifest now
// declares a tier fails the gate until it is removed here.
var tierPending = map[string]string{
	"branch-improve-loop": "its manifest is held by another live change; proposed tier: stable",
	"dep-update-guard":    "its manifest is held by another live change; proposed tier: beta",
	"gitops-warden":       "its manifest is held by another live change; proposed tier: alpha",
	"review-pr":           "its manifest is held by another live change; proposed tier: stable",
	"rgaa-review":         "its manifest is held by another live change; proposed tier: alpha",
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
	seen := map[string]bool{}
	for _, path := range manifests {
		bot := filepath.Dir(path)
		seen[bot] = true
		m, err := bundle.LoadManifest(path)
		if err != nil {
			t.Errorf("%s: load: %v", path, err)
			continue
		}
		if m == nil {
			t.Errorf("%s: no manifest read", path)
			continue
		}
		reason, pending := tierPending[bot]
		switch {
		case pending && m.Tier != "":
			t.Errorf("%s declares tier %q but is still listed in tierPending (%s): remove the entry", path, m.Tier, reason)
		case pending:
		case m.Tier == "":
			t.Errorf("%s declares no tier — every shipped bot declares one of: %s", path, bundle.KnownBotTiersJoined())
		}
	}
	var stale []string
	for bot := range tierPending {
		if !seen[bot] {
			stale = append(stale, bot)
		}
	}
	sort.Strings(stale)
	for _, bot := range stale {
		t.Errorf("tierPending names %q, which ships no manifest under bots/: remove the entry", bot)
	}
}
