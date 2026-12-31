package bots

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/catalogtest"
	"github.com/iterion-cloud/iterion/pkg/bundle"
)

// Why a trusted run's per-run forge token may write its repository: the
// bot pushes through the git gateway (forge.push), declares
// forge.token_scopes.repository at write, or its workflow declares
// `worktree: auto` — the last two because the runner banks the run's
// commits host-side to refs/heads/iterion/run-<id>. Any one is enough.
const (
	writesByPush       = "push"
	writesByRepository = "repository"
	writesByWorktree   = "worktree"
)

// catalogRepositoryWrite is every catalog bot whose run writes its
// repository, and why. A bot not listed gets a read-only token: it must not
// commit in its workspace (its commits would not bank). A bot that starts
// committing declares forge.token_scopes.repository: write and is listed
// here.
var catalogRepositoryWrite = map[string][]string{
	// Pushers (each also declares repository write, which forge.push needs).
	"app-dev":             {writesByPush, writesByRepository, writesByWorktree},
	"branch-improve-loop": {writesByPush, writesByRepository, writesByWorktree},
	"dep-update-guard":    {writesByPush, writesByRepository},
	"docs-refresh":        {writesByPush, writesByRepository, writesByWorktree},
	"feature-dev":         {writesByPush, writesByRepository, writesByWorktree},
	"feed-watch":          {writesByPush, writesByRepository},
	"instrument":          {writesByPush, writesByRepository, writesByWorktree},
	"product-docs":        {writesByPush, writesByRepository, writesByWorktree},
	"prod-watch":          {writesByPush, writesByRepository},
	"security-posture":    {writesByPush, writesByRepository},
	"vuln-watch":          {writesByPush, writesByRepository},
	"whole-improve-loop":  {writesByPush, writesByRepository},
	// Workflows that declare `worktree: auto` and commit in stride.
	"adr-cartograph":   {writesByWorktree},
	"bmady":            {writesByWorktree},
	"devbox-setup":     {writesByWorktree},
	"e2e-coverage":     {writesByWorktree},
	"feature-gap-fill": {writesByWorktree},
	"secured-renovacy": {writesByWorktree},
	"test-coverage":    {writesByWorktree},
	"wiki-gen":         {writesByWorktree},
	// Bots that commit in their workspace without a worktree declaration,
	// and say so in their manifest.
	"adr-rechallenge":  {writesByRepository},
	"arbitrate":        {writesByRepository},
	"assessment":       {writesByRepository},
	"campaign":         {writesByRepository},
	"golden-master":    {writesByRepository},
	"modernize":        {writesByRepository},
	"sec-audit-source": {writesByRepository},
}

// catalogPureReaders are bots the token rule must keep read-only; they are
// asserted by name so a later change to the rule cannot widen them unseen.
var catalogPureReaders = []string{"review-pr", "copilot", "revi-converse", "rgaa-review", "gitops-warden"}

// Every catalog bot's reasons to write its repository are exactly the ones
// listed: its manifest's forge.push and repository scope, and its main
// workflow's `worktree: auto` declaration (an unset field, which resolves to
// the auto default, does not count). The split is the per-run token's: a
// listed bot's trusted run gets contents write, every other bot's run read.
func TestCatalogBotsRepositoryWrite(t *testing.T) {
	manifests, err := filepath.Glob("*/manifest.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(manifests) < len(catalogRepositoryWrite) {
		t.Fatalf("read %d manifests, fewer than the %d writers listed", len(manifests), len(catalogRepositoryWrite))
	}
	seen := map[string]bool{}
	for _, path := range manifests {
		slug := filepath.Dir(path)
		seen[slug] = true
		m, err := bundle.LoadManifest(path)
		if err != nil {
			t.Errorf("%s: load: %v", path, err)
			continue
		}
		main := filepath.Join(slug, "main.bot")
		if _, err := os.Stat(main); err != nil {
			t.Errorf("%s: %v", slug, err)
			continue
		}
		wf := catalogtest.CompileBotFile(t, main)
		var got []string
		if m.Forge.PushMode() != bundle.ForgePushNone {
			got = append(got, writesByPush)
		}
		if m.Forge.WritesRepository() {
			got = append(got, writesByRepository)
		}
		if wf.DeclaresWorktreeAuto() {
			got = append(got, writesByWorktree)
		}
		want := catalogRepositoryWrite[slug]
		if !slices.Equal(got, want) {
			t.Errorf("%s writes its repository by [%s], want [%s]", slug, strings.Join(got, " "), strings.Join(want, " "))
		}
	}
	for slug := range catalogRepositoryWrite {
		if !seen[slug] {
			t.Errorf("catalog bot %s is listed as a writer and has no manifest", slug)
		}
	}
	for _, slug := range catalogPureReaders {
		if !seen[slug] {
			t.Errorf("pure reader %s has no manifest", slug)
		}
		if _, listed := catalogRepositoryWrite[slug]; listed {
			t.Errorf("pure reader %s is listed as a writer", slug)
		}
	}
}
