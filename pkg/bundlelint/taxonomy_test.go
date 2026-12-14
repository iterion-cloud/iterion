package bundlelint

import (
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/bundle"
)

func TestCheckBotTaxonomy_WarnsOnUnknownCategoryAndTags(t *testing.T) {
	m := &bundle.Manifest{
		Category: "pilot",
		Tags:     []string{"security", "brand-new-facet"},
	}
	diags := CheckConsistency(Input{Manifest: m})

	var cat, tag *Diag
	for i := range diags {
		switch diags[i].Code {
		case DiagBotCategoryUnknown:
			c := diags[i]
			cat = &c
		case DiagBotTagUnknown:
			if diags[i].Field == "tags.brand-new-facet" {
				c := diags[i]
				tag = &c
			}
		}
	}
	if cat == nil {
		t.Fatalf("no C272 for unknown category %q; got %+v", m.Category, diags)
	}
	if cat.Severity != SeverityWarning {
		t.Errorf("C272 severity = %v, want warning (an unknown choice is never a rejection)", cat.Severity)
	}
	if !strings.Contains(cat.Hint, "build") || !strings.Contains(cat.Hint, "steer") {
		t.Errorf("C272 hint = %q, want it to name the known slugs", cat.Hint)
	}
	if tag == nil {
		t.Fatalf("no C273 for unknown tag; got %+v", diags)
	}
	if tag.Severity != SeverityWarning {
		t.Errorf("C273 severity = %v, want warning", tag.Severity)
	}
	// The known tag must NOT be flagged: one warning per unknown tag only.
	for _, d := range diags {
		if d.Code == DiagBotTagUnknown && d.Field == "tags.security" {
			t.Errorf("known tag `security` flagged: %+v", d)
		}
	}
}

func TestCheckBotTaxonomy_SilentOnKnownVocabulary(t *testing.T) {
	m := &bundle.Manifest{
		Category: "verify",
		Tags:     bundle.KnownBotTags,
	}
	for _, d := range CheckConsistency(Input{Manifest: m}) {
		if d.Code == DiagBotCategoryUnknown || d.Code == DiagBotTagUnknown {
			t.Errorf("known vocabulary flagged: %+v", d)
		}
	}
}

func TestCheckBotTaxonomy_SilentWithoutCategory(t *testing.T) {
	// Uncategorized is a legitimate state (loose files, third-party
	// bundles): absence of category produces no diagnostic.
	m := &bundle.Manifest{Name: "bare"}
	for _, d := range CheckConsistency(Input{Manifest: m}) {
		if d.Code == DiagBotCategoryUnknown {
			t.Errorf("empty category flagged: %+v", d)
		}
	}
}

// A manifest that declares no tier loads (the decoder accepts it) and is
// warned once, naming every tier of the closed set; one that declares any
// tier of the set is not.
func TestCheckBotTaxonomy_WarnsOnMissingTier(t *testing.T) {
	m, err := bundle.DecodeManifest([]byte("name: untiered\ncategory: verify\n"), "manifest.yaml")
	if err != nil {
		t.Fatalf("a manifest without tier must load: %v", err)
	}
	var missing []Diag
	for _, d := range CheckConsistency(Input{Manifest: m}) {
		if d.Code == DiagBotTierMissing {
			missing = append(missing, d)
		}
	}
	if len(missing) != 1 {
		t.Fatalf("got %d C275 on a manifest without tier, want 1: %+v", len(missing), missing)
	}
	d := missing[0]
	if d.Severity != SeverityWarning {
		t.Errorf("C275 severity = %v, want warning (the bundle loads and runs)", d.Severity)
	}
	if d.Field != "tier" {
		t.Errorf("C275 field = %q, want tier", d.Field)
	}
	for _, tier := range bundle.BotTiers {
		if !strings.Contains(d.Hint, tier) {
			t.Errorf("C275 hint = %q, want it to name the tier %q", d.Hint, tier)
		}
	}

	for _, tier := range bundle.BotTiers {
		m, err := bundle.DecodeManifest([]byte("name: tiered\ntier: "+tier+"\n"), "manifest.yaml")
		if err != nil {
			t.Fatalf("tier %q: %v", tier, err)
		}
		for _, d := range CheckConsistency(Input{Manifest: m}) {
			if d.Code == DiagBotTierMissing {
				t.Errorf("tier %q declared, still warned: %+v", tier, d)
			}
		}
	}
}
