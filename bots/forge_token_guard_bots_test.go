package bots

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/dsl/ir"
)

// guardBotsCloneCarrier are the dependency-guard bots that may DECLARE
// forge_token: the publisher seals a run's clone credential from a declared
// secret name, so a bot that clones keeps the declaration as that carrier
// while no node, prompt or skill of it reads the value. Every other bot of
// the group declares no secret at all.
var guardBotsCloneCarrier = map[string]bool{
	"dep-update-guard":  true,
	"supply-shield":     false,
	"supply-shield-cve": false,
}

// guardBotsTokenReadExemptNode is the one node of dep-update-guard still
// allowed to read forge_token: the delivery probe, byte-shared with
// branch-improve-loop (bots/delivery_probe_drift_test.go) and rewritten
// token-free in both copies by its own change. The entry goes with it.
var guardBotsTokenReadExemptNode = map[string]string{
	"dep-update-guard": "delivery_probe",
}

// forgeTokenNames are the spellings an agent or a script would use to reach
// a forge, tracker or registry credential: the secret names, the env vars a
// forge CLI reads, and GitLab's token header.
var forgeTokenNames = []string{
	"forge_token", "FORGE_TOKEN", "tracker_token", "registry_token", "dependabot_tokens",
	"GH_TOKEN", "GITHUB_TOKEN", "GITLAB_TOKEN", "GL_TOKEN", "FORGEJO_TOKEN", "GITEA_TOKEN", "PRIVATE-TOKEN",
}

var secretRefPattern = regexp.MustCompile(`\{\{-?\s*secrets\.[A-Za-z0-9_]+`)

// TestGuardBotsHoldNoForgeToken pins the dependency-guard bots
// (dep-update-guard, supply-shield, supply-shield-cve) to the run grant:
// every forge read and gesture goes through the server's run-grant
// endpoints and every push through the run's git gateway, so none of them
// declares a forge, tracker or registry token beyond the clone credential's
// carrier, no node references a secret outside the exempt node, and no
// prompt, script or skill names a token to reach the forge with.
func TestGuardBotsHoldNoForgeToken(t *testing.T) {
	names := make([]string, 0, len(guardBotsCloneCarrier))
	for bot := range guardBotsCloneCarrier {
		names = append(names, bot)
	}
	sort.Strings(names)
	for _, bot := range names {
		t.Run(bot, func(t *testing.T) {
			wf := compileBot(t, bot)
			if wf == nil {
				t.Fatalf("%s does not compile", bot)
			}
			for name := range wf.Secrets {
				if name == "forge_token" && guardBotsCloneCarrier[bot] {
					continue
				}
				t.Errorf("%s declares secret %q: the bot reaches the forge through its run grant and its git gateway, never a token", bot, name)
			}

			exempt := ""
			if id, ok := guardBotsTokenReadExemptNode[bot]; ok {
				node, ok := wf.Nodes[id].(*ir.ToolNode)
				if !ok {
					t.Fatalf("%s: the exempt node %q is not a tool node any more: drop the exemption", bot, id)
				}
				exempt = node.Command + node.Script
			}
			raw, err := os.ReadFile(filepath.Join(botsDir(t), bot, "main.bot"))
			if err != nil {
				t.Fatal(err)
			}
			src := string(raw)
			inFile := secretRefPattern.FindAllString(src, -1)
			inExempt := secretRefPattern.FindAllString(exempt, -1)
			if len(inFile) != len(inExempt) {
				t.Errorf("%s references a secret outside %q: %d secret reference(s) in main.bot, %d in the exempt node (%v)",
					bot, guardBotsTokenReadExemptNode[bot], len(inFile), len(inExempt), inFile)
			}

			// Everything an agent or a script reads, outside the exempt node:
			// main.bot without its `##` comments and the secret's own
			// declaration line, and every bundled skill.
			text := strings.Replace(src, exempt, "", 1)
			var lines []string
			for _, line := range strings.Split(text, "\n") {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "##") || (guardBotsCloneCarrier[bot] && trimmed == "forge_token:") {
					continue
				}
				lines = append(lines, line)
			}
			sources := map[string]string{"main.bot": strings.Join(lines, "\n")}
			skills, _ := filepath.Glob(filepath.Join(botsDir(t), bot, "skills", "*.md"))
			for _, p := range skills {
				b, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				sources["skills/"+filepath.Base(p)] = string(b)
			}
			for where, body := range sources {
				for _, name := range forgeTokenNames {
					if strings.Contains(body, name) {
						t.Errorf("%s/%s names %s: no prompt, script or skill of this bot reaches the forge with a token", bot, where, name)
					}
				}
			}
		})
	}
}
