package bots

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// serverReadBots are the catalog bots whose forge reads and writes go
// through the iterion server with the run's grant, or that only clone and
// bank: none holds a forge, tracker or registry credential a prompt, a skill
// or a node reads.
var serverReadBots = []string{
	// Clone and bank only: the runner presents the clone credential the
	// server sealed from its own git.
	"arbitrate", "assessment", "campaign", "golden-master", "modernize", "gitops-warden", "rgaa-review",
	// PR readers and responders: ticket_fetch (read-issues), thread_read
	// (pr-thread) and publish_reply (pr-thread-reply).
	"review-pr", "revi-converse",
}

// forgeEnvTokenNames are the forge CLIs' own token variables: a bot that
// names one, as a secret or in a prompt, a skill or a node, hands a forge
// credential to whatever reads its environment.
var forgeEnvTokenNames = []string{"GH_TOKEN", "GITHUB_TOKEN", "GITLAB_TOKEN", "FORGEJO_TOKEN", "GITEA_TOKEN"}

// forgeTokenReference matches a reading of the clone carrier: a template
// reference ({{secrets.forge_token}}, its .path), the mounted file, or its
// placeholder named in code.
var forgeTokenReference = regexp.MustCompile(`secrets\.forge_token\b|/run/iterion/secrets/forge_token\b|ITERION_SECRET_["' +]*forge_token`)

// TestServerReadBotsHoldNoForgeCredential holds the bots of serverReadBots
// to their rewrite: no tracker, registry or Dependabot token and no clone
// credential name is declared — the server resolves and seals the clone
// credential itself — no prompt, skill or node of the bot reads one, and no
// file the bot ships names a forge CLI's token variable outside a DSL
// comment.
func TestServerReadBotsHoldNoForgeCredential(t *testing.T) {
	t.Parallel()
	refused := slices.Concat(secrets.ModelReachCredentialNames, forgeEnvTokenNames, secrets.CloneCredentialNames)
	for _, bot := range serverReadBots {
		wf := compileBot(t, bot)
		if wf == nil {
			continue
		}
		for name := range wf.Secrets {
			for _, r := range refused {
				if strings.EqualFold(name, r) {
					t.Errorf("%s declares the secret %q: its forge, tracker and registry reads go through the iterion server with the run's grant, and the run vetter refuses this credential to a model-driven workflow", bot, name)
				}
			}
		}
		for _, hit := range credentialReadings(t, filepath.Join(botsDir(t), bot)) {
			t.Errorf("%s: %s", bot, hit)
		}
	}
}

// credentialReadings lists every line of a bot's shipped files (its .bot
// units and its skills) that reads the clone carrier or names a refused
// token, outside a DSL comment (a line opening on `##`).
func credentialReadings(t *testing.T, dir string) []string {
	t.Helper()
	names := slices.Concat(secrets.ModelReachCredentialNames, forgeEnvTokenNames)
	patterns := make([]*regexp.Regexp, len(names))
	for i, name := range names {
		patterns[i] = regexp.MustCompile(`\b` + name + `\b`)
	}
	var hits []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(dir, path)
		isBot := strings.HasSuffix(path, ".bot")
		isSkill := strings.HasPrefix(rel, "skills"+string(filepath.Separator)) && strings.HasSuffix(path, ".md")
		if !isBot && !isSkill {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(raw), "\n") {
			if isBot && strings.HasPrefix(strings.TrimSpace(line), "##") {
				continue
			}
			if forgeTokenReference.MatchString(line) {
				hits = append(hits, rel+":"+strconv.Itoa(i+1)+" reads the forge_token clone credential: "+strings.TrimSpace(line))
			}
			for j, n := range names {
				if patterns[j].MatchString(line) {
					hits = append(hits, rel+":"+strconv.Itoa(i+1)+" names "+n+": "+strings.TrimSpace(line))
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
	return hits
}

// TestCredentialReadingsSeesEachForm proves the scan reddens on each form it
// claims to recognise, and stays quiet on a DSL comment that names one.
func TestCredentialReadingsSeesEachForm(t *testing.T) {
	t.Parallel()
	for _, line := range []string{
		"  Forge token file: {{secrets.forge_token}}",
		"    tok_path = {{secrets.forge_token.path}}",
		`  -H "Authorization: Bearer $(cat /run/iterion/secrets/forge_token)"`,
		`    PLACEHOLDER = "__ITERION_SECRET_" + "forge_token"`,
		"  Tracker token file: {{secrets.tracker_token}}",
		"    reg_tok = '/run/iterion/secrets/registry_token'",
		"  gh api --header \"Authorization: token $GH_TOKEN\"",
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "main.bot"), []byte("## {{secrets.forge_token}} in a comment\n"+line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		hits := credentialReadings(t, dir)
		if len(hits) != 1 || !strings.Contains(hits[0], "main.bot:2 ") {
			t.Errorf("line %q: hits = %v, want exactly one on line 2", line, hits)
		}
	}
}
