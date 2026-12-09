package bots

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/internal/catalogtest"
	"github.com/SocialGouv/iterion/pkg/dsl/ir"
)

// watcherBots keep their state on their own state branch (forge.push:
// state_ref) and read the forge only through the server: none of them may
// hold a forge, tracker or registry token.
var watcherBots = []string{"feed-watch", "prod-watch", "vuln-watch"}

// watcherRefusedTokenSecrets are the token secrets no watcher declares at all.
var watcherRefusedTokenSecrets = []string{
	"dependabot_tokens", "tracker_token", "registry_token",
	"github_token", "gitlab_token", "forgejo_token",
	"GH_TOKEN", "GITHUB_TOKEN", "GITLAB_TOKEN", "FORGEJO_TOKEN",
}

// watcherForgeTokenReads are the ways a program or a prompt reads the forge token:
// the template, the mounted file's name, the env channel the engine hands a
// body, and the forge CLIs' own token variables.
var watcherForgeTokenReads = []string{
	"secrets.forge_token", "__ITERION_SECRET_forge_token__",
	"GH_TOKEN", "GITHUB_TOKEN", "GITLAB_TOKEN", "FORGEJO_TOKEN",
	"secrets.dependabot_tokens", "secrets.tracker_token", "secrets.registry_token",
}

// TestWatcherBotsHoldNoForgeToken pins the watchers' credential surface: no
// token secret but `forge_token`, which stays declared only as the carrier
// the cloud publisher resolves the clone credential from, and which nothing
// in the bundle — a node's program, a prompt, a skill — reads.
func TestWatcherBotsHoldNoForgeToken(t *testing.T) {
	for _, bot := range watcherBots {
		t.Run(bot, func(t *testing.T) {
			rel := filepath.Join(bot, "main.bot")
			pr := catalogtest.ParseBotUnit(rel)
			if pr.File == nil {
				t.Fatalf("%s does not parse", rel)
			}
			cr := ir.Compile(pr.File)
			if cr.Workflow == nil {
				t.Fatalf("%s does not compile", rel)
			}
			for _, name := range watcherRefusedTokenSecrets {
				if cr.Workflow.Secrets[name] != nil {
					t.Errorf("%s declares the secret %s: its forge reads go through the server and its pushes through the run's git gateway", bot, name)
				}
			}
			// The cloud publisher resolves a run's clone credential only from a
			// declared secret name: until that resolution stops reading the
			// declaration, dropping it leaves the run without a clone.
			if cr.Workflow.Secrets["forge_token"] == nil {
				t.Errorf("%s no longer declares forge_token, which the publisher resolves the clone credential from", bot)
			}
			sources := map[string]string{rel: watcherUncommented(t, rel)}
			skills, err := filepath.Glob(filepath.Join(bot, "skills", "*.md"))
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range skills {
				b, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				sources[path] = string(b)
			}
			for path, text := range sources {
				for _, read := range watcherForgeTokenReads {
					if strings.Contains(text, read) {
						t.Errorf("%s reads %s: nothing in %s may read a forge token", path, read, bot)
					}
				}
			}
		})
	}
}

// watcherUncommented returns a .bot file without its `##` comment lines: a comment
// that names the token reads nothing.
func watcherUncommented(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(rel)
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "##") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}
