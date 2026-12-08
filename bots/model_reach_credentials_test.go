package bots

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/secrets"
)

// modelReachRefusedToday are the catalog bots whose workflow holds a node a
// model drives AND declares a forge, tracker or registry credential
// (secrets.ModelReachCredentialNames), with the names. Every declaration is
// optional: a team that configured none of them launches as before, and the
// server refuses every launch that resolves one
// (ErrRunForgeCredentialRefused). Each bot is rewritten to read through a
// server-side surface instead, and the rewrite removes its entry here.
var modelReachRefusedToday = map[string][]string{
	// Jira board read by a tool node, mounted for the whole run.
	"docs-refresh": {"tracker_token"},
	// GitLab read_registry token.
	"gitops-warden": {"registry_token"},
	// GitHub PAT with write:packages, used by the publish agent's shell.
	"product-docs": {"registry_token"},
	// Jira or forge issues, read by reviewers with a shell.
	"review-pr": {"tracker_token"},
}

// TestModelReachCredentialsCatalogRefusals pins which catalog bots the
// launch vetter refuses for a model-reach credential, from the compiled
// workflows: a bot gaining such a declaration fails here before it fails at
// launch, and a rewrite that removes one shows here as the entry to drop.
func TestModelReachCredentialsCatalogRefusals(t *testing.T) {
	entries, err := os.ReadDir(botsDir(t))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	toolOnly := map[string][]string{}
	compiled := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(botsDir(t), e.Name(), "main.bot")); err != nil {
			continue
		}
		wf := compileBot(t, e.Name())
		if wf == nil {
			continue
		}
		compiled++
		var names []string
		for _, name := range secrets.ModelReachCredentialNames {
			if _, ok := wf.Secrets[name]; ok {
				names = append(names, name)
			}
		}
		if len(names) == 0 {
			continue
		}
		sort.Strings(names)
		if wf.UsesLLM() {
			got[e.Name()] = names
		} else {
			toolOnly[e.Name()] = names
		}
	}
	if compiled == 0 {
		t.Fatal("no catalog bot compiled — the test is looking in the wrong place")
	}
	var diff []string
	for bot, names := range got {
		if want, ok := modelReachRefusedToday[bot]; !ok || !slices.Equal(want, names) {
			diff = append(diff, bot+" declares "+strings.Join(names, ",")+" in a model-driven workflow")
		}
	}
	for bot, names := range modelReachRefusedToday {
		if _, ok := got[bot]; !ok {
			diff = append(diff, bot+" is pinned with "+strings.Join(names, ",")+" but no longer declares them in a model-driven workflow")
		}
	}
	sort.Strings(diff)
	if len(diff) > 0 {
		t.Fatalf("catalog model-reach refusals drifted (tool-only declarers, served: %v):\n%s", toolOnly, strings.Join(diff, "\n"))
	}
	t.Logf("refused today: %v; tool-only declarers, served: %v", got, toolOnly)
}
