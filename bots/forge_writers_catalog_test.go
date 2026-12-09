package bots

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/bundle"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
)

// forgeWriterBots are the catalog bots that ship their work as a pull
// request: they push a branch of their own through the run's git gateway and
// open the pull request — and back-link the source issue — through the
// server's run-write endpoints, under the run's grant. None of them reads a
// forge, tracker or registry credential.
var forgeWriterBots = []string{
	"app-dev", "branch-improve-loop", "docs-refresh", "feature-dev",
	"instrument", "product-docs", "whole-improve-loop",
}

// forgeCredentialCarrier is the one credential secret a writer still
// declares: the publisher seals the run's clone credential from it, and the
// runner's git presents it host-side. Declared, and read by nothing the run
// executes or a model is told.
const forgeCredentialCarrier = "forge_token"

// forgeCredentialSpellings are the ways a bot reads a forge credential: the
// carrier itself, its mount, and the environment tokens a forge CLI reads.
var forgeCredentialSpellings = []string{
	forgeCredentialCarrier,
	"/run/iterion/secrets/",
	"GH_TOKEN", "GITHUB_TOKEN", "GITLAB_TOKEN", "FORGEJO_TOKEN", "GITEA_TOKEN",
}

// workflowTexts is every text a compiled workflow executes or hands a model:
// each prompt body and each tool node's command, script and postcondition.
func workflowTexts(wf *ir.Workflow) map[string]string {
	out := map[string]string{}
	for name, p := range wf.Prompts {
		out["prompt "+name] = p.Body
	}
	for id, n := range wf.Nodes {
		if tn, ok := n.(*ir.ToolNode); ok {
			out["tool "+id] = tn.Command + "\n" + tn.Script + "\n" + tn.Postcondition
		}
	}
	return out
}

// TestForgeWritersHoldNoForgeCredential pins the writers' credential
// surface: the clone carrier declared and unreferenced, no other credential
// secret at all, and no prompt, tool body or skill that reads one.
func TestForgeWritersHoldNoForgeCredential(t *testing.T) {
	for _, bot := range forgeWriterBots {
		t.Run(bot, func(t *testing.T) {
			wf := compileBot(t, bot)
			if wf == nil {
				t.Fatalf("%s does not compile", bot)
			}
			carrier, ok := wf.Secrets[forgeCredentialCarrier]
			if !ok {
				t.Fatalf("%s declares no %s: the publisher seals the run's clone credential from that declaration, so the clone of a private repository would carry none", bot, forgeCredentialCarrier)
			}
			if carrier.HasInlineValue() {
				t.Errorf("%s's %s carries an inline value: the launch's binding never fills it", bot, forgeCredentialCarrier)
			}
			var others []string
			for name := range wf.Secrets {
				lower := strings.ToLower(name)
				if name != forgeCredentialCarrier && (strings.Contains(lower, "token") || strings.Contains(lower, "forge")) {
					others = append(others, name)
				}
			}
			sort.Strings(others)
			if len(others) > 0 {
				t.Errorf("%s declares credential secrets %v: a writer reads the forge through the server with its run grant, and a tracker or registry token a model-driven run may not hold", bot, others)
			}
			texts := workflowTexts(wf)
			skills, err := filepath.Glob(filepath.Join(bot, "skills", "*.md"))
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range skills {
				body, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				texts["skill "+filepath.Base(p)] = string(body)
			}
			var reads []string
			for where, text := range texts {
				for _, spelling := range forgeCredentialSpellings {
					if strings.Contains(text, spelling) {
						reads = append(reads, where+" names "+spelling)
					}
				}
			}
			sort.Strings(reads)
			if len(reads) > 0 {
				t.Errorf("%s reads or tells a model to read a forge credential:\n  %s", bot, strings.Join(reads, "\n  "))
			}
		})
	}
}

// TestForgeWritersOpenThePullRequestThroughTheServer pins the delivery: one
// open_pull node per writer, the same program in each, calling the pull-open
// endpoint under the run grant, and a manifest declaring the scopes that mint
// pull_open and issue_comment beside its push allowance.
func TestForgeWritersOpenThePullRequestThroughTheServer(t *testing.T) {
	manifests := loadCatalogManifests(t)
	var reference, referenceBot string
	for _, bot := range forgeWriterBots {
		wf := compileBot(t, bot)
		if wf == nil {
			t.Fatalf("%s does not compile", bot)
		}
		tn, ok := wf.Nodes["open_pull"].(*ir.ToolNode)
		if !ok {
			t.Errorf("%s has no open_pull tool node: its pull request would be opened by nothing", bot)
			continue
		}
		for _, want := range []string{"{{vars.forge_pull_open_url}}", "{{vars.forge_publish_token}}", "'X-Iterion-Run': tok"} {
			if !strings.Contains(tn.Command, want) {
				t.Errorf("%s/open_pull does not carry %q", bot, want)
			}
		}
		if reference == "" {
			reference, referenceBot = tn.Command, bot
		} else if tn.Command != reference {
			t.Errorf("%s/open_pull differs from %s/open_pull: copy the whole node across, or two writers open pull requests under different rules.\nFirst divergence:\n  %s\n  %s",
				bot, referenceBot, firstDifferingLine(reference, tn.Command), firstDifferingLine(tn.Command, reference))
		}
		m := manifests[bot]
		if m == nil || m.Forge == nil {
			t.Errorf("%s has no forge manifest block", bot)
			continue
		}
		for _, scope := range []string{bundle.ForgeScopeRepository, "pull_requests", "issues"} {
			if m.Forge.TokenScopes[scope] != "write" {
				t.Errorf("%s declares token_scopes.%s %q, want write: pull_open needs pull_requests and repository at write, issue_comment needs issues at write", bot, scope, m.Forge.TokenScopes[scope])
			}
		}
		if got := m.Forge.PushMode(); got != bundle.ForgePushBranches {
			t.Errorf("%s declares forge.push %q, want %q: pull_open serves only a run whose push allowance is branches", bot, got, bundle.ForgePushBranches)
		}
	}
}
