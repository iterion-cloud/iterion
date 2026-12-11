package bots

import (
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// credentialDeclarationExemptions are the catalog bots allowed, by name, to
// still declare a clone credential or a model-reach credential, each with
// its reason. An exemption that no longer matches a declaration fails the
// guard: it is removed with the rewrite it waits for.
var credentialDeclarationExemptions = map[string]string{
	"security-posture": "rewrite pending after #4092; its launch is refused by the server until then",
}

// forbiddenCredentialDeclarations lists, sorted, the secrets wf declares
// under a clone credential name (secrets.CloneCredentialNames: the server
// seals a run's clone credential itself and refuses the declaration) or a
// model-reach credential name (secrets.ModelReachCredentialNames: refused
// to a workflow a model drives).
func forbiddenCredentialDeclarations(wf *ir.Workflow) []string {
	var out []string
	for _, name := range slices.Concat(secrets.CloneCredentialNames, secrets.ModelReachCredentialNames) {
		if _, ok := wf.Secrets[name]; ok {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// TestNoCatalogBotDeclaresACloneOrModelReachCredential is the catalog's
// guard: no shipped bot declares a clone credential or a model-reach
// credential, but the named exemptions, each still live.
func TestNoCatalogBotDeclaresACloneOrModelReachCredential(t *testing.T) {
	mains, err := filepath.Glob(filepath.Join(botsDir(t), "*", "main.bot"))
	if err != nil {
		t.Fatal(err)
	}
	if len(mains) == 0 {
		t.Fatal("no catalog bot found: the glob is stale")
	}
	live := map[string]bool{}
	for _, main := range mains {
		bot := filepath.Base(filepath.Dir(main))
		wf := compileBot(t, bot)
		if wf == nil {
			continue
		}
		found := forbiddenCredentialDeclarations(wf)
		if _, exempt := credentialDeclarationExemptions[bot]; exempt {
			live[bot] = len(found) > 0
			continue
		}
		if len(found) > 0 {
			t.Errorf("%s declares %s: the server seals a run's clone credential itself and refuses its declaration, and a model-reach credential is refused to a model-driven run — remove the declaration", bot, strings.Join(found, ", "))
		}
	}
	for _, bot := range slices.Sorted(maps.Keys(credentialDeclarationExemptions)) {
		if !live[bot] {
			t.Errorf("the exemption of %s (%s) no longer matches a declaration of a catalog bot: remove it", bot, credentialDeclarationExemptions[bot])
		}
	}
}

// The guard sees a declaration: a copy of a shipped bot's compiled workflow
// with forge_token added (never the bot's own files) is reported, and so is
// one with tracker_token.
func TestTheCredentialDeclarationGuardSeesAFixtureDeclaration(t *testing.T) {
	wf := compileBot(t, "review-pr")
	if wf == nil {
		t.Fatal("review-pr does not compile")
	}
	if got := forbiddenCredentialDeclarations(wf); len(got) != 0 {
		t.Fatalf("the witness failed: review-pr itself declares %v", got)
	}
	for _, name := range []string{"forge_token", "tracker_token"} {
		fixture := *wf
		fixture.Secrets = maps.Clone(wf.Secrets)
		if fixture.Secrets == nil {
			fixture.Secrets = map[string]*ir.Secret{}
		}
		fixture.Secrets[name] = &ir.Secret{Name: name, As: "file", Optional: true}
		if got := forbiddenCredentialDeclarations(&fixture); !slices.Equal(got, []string{name}) {
			t.Fatalf("a fixture copy declaring %s: the guard reports %v", name, got)
		}
	}
}
