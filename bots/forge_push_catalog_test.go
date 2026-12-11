package bots

import (
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/bundle"
)

// catalogForgePush is what each catalog bot may push through the runner's
// git gateway: its own branches (G3), its own state branch (G4) or the
// dependency pull request head it guards (G5). Every bot not listed pushes
// nothing.
var catalogForgePush = map[string]string{
	"feature-dev":         bundle.ForgePushBranches,
	"app-dev":             bundle.ForgePushBranches,
	"instrument":          bundle.ForgePushBranches,
	"whole-improve-loop":  bundle.ForgePushBranches,
	"branch-improve-loop": bundle.ForgePushBranches,
	"docs-refresh":        bundle.ForgePushBranches,
	"product-docs":        bundle.ForgePushBranches,
	"feed-watch":          bundle.ForgePushStateRef,
	"prod-watch":          bundle.ForgePushStateRef,
	"vuln-watch":          bundle.ForgePushStateRef,
	"security-posture":    bundle.ForgePushStateRef,
	"dep-update-guard":    bundle.ForgePushPRHead,
}

// Every catalog manifest declares the push allowance its bot's group owns,
// and no other bot declares one: a new pusher is a decision made here.
func TestCatalogBotsDeclareTheirForgePush(t *testing.T) {
	manifests, err := filepath.Glob("*/manifest.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(manifests) < len(catalogForgePush) {
		t.Fatalf("read %d manifests, fewer than the %d pushers listed", len(manifests), len(catalogForgePush))
	}
	seen := map[string]bool{}
	for _, path := range manifests {
		slug := filepath.Dir(path)
		m, err := bundle.LoadManifest(path)
		if err != nil {
			t.Errorf("%s: load: %v", path, err)
			continue
		}
		want, listed := catalogForgePush[slug]
		if !listed {
			want = bundle.ForgePushNone
		}
		seen[slug] = listed
		if got := m.Forge.PushMode(); got != want {
			t.Errorf("%s declares forge.push %q, want %q", slug, got, want)
		}
	}
	for slug := range catalogForgePush {
		if !seen[slug] {
			t.Errorf("catalog bot %s is listed as a pusher and has no manifest", slug)
		}
	}
}
