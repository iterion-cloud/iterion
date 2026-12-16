package secrets

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	gitlib "github.com/iterion-cloud/iterion/pkg/git"
	"github.com/iterion-cloud/iterion/pkg/pluginsource"
)

func contextGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", gitlib.NoAutoMaintenance(args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

// A context bound at a link that stays in the repository delivers the
// linked document, through the real fetcher the server wires and the real
// rooted read.
func TestContextBoundAtAnInRepoLinkDeliversItsTarget(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs a privilege the Windows lane does not hold")
	}
	origin := t.TempDir()
	contextGit(t, origin, "init", "--quiet", "-b", "main")
	if err := os.MkdirAll(filepath.Join(origin, "runbooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origin, "runbooks", "runbook-v3.md"), []byte("# Runbook v3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("runbook-v3.md", filepath.Join(origin, "runbooks", "current.md")); err != nil {
		t.Fatal(err)
	}
	contextGit(t, origin, "add", "-A")
	contextGit(t, origin, "commit", "-m", "init")
	contextGit(t, origin, "tag", "v1.0.0")

	f := &pluginsource.Fetcher{CacheDir: t.TempDir(), AllowFileTransport: true}
	dir, err := f.Fetch(context.Background(), pluginsource.PluginSource{
		TenantID: "team-1", Name: "botctx-b1", GitURL: origin, Ref: "v1.0.0",
	})
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	got, err := readContextFile(dir, "runbooks/current.md", DefaultMaxContextBytes)
	if err != nil || string(got) != "# Runbook v3\n" {
		t.Fatalf("context bound at an in-repo link = %q, %v; want the linked document", got, err)
	}
	if got, err := readContextFile(dir, ".git/config", DefaultMaxContextBytes); err == nil {
		t.Fatalf("a binding read the clone's config: %q", got)
	}
}

// A context binding names a remote: a path of this host, or file:// in any
// dress, is refused at the write, and a remote URL is accepted.
func TestContextBindingValidateRefusesARepositoryOfThisHost(t *testing.T) {
	for _, url := range []string{"/srv/other-team-checkout", "file:///srv/x", "file://x@y:1/srv/x"} {
		b := BotSecretBinding{Kind: BindingKindContext, SecretNameForWorkflow: "runbook",
			Context: &ContextSource{GitURL: url, Ref: "v1", Path: "a.md"}}
		if err := b.Validate(); err == nil {
			t.Errorf("context.git_url %q was accepted", url)
		}
	}
	b := BotSecretBinding{Kind: BindingKindContext, SecretNameForWorkflow: "runbook",
		Context: &ContextSource{GitURL: "https://git.example/org/runbooks.git", Ref: "v1", Path: "a.md"}}
	if err := b.Validate(); err != nil {
		t.Fatalf("a remote context source was refused: %v", err)
	}
}

// A context ref is never an option of the fetch.
func TestContextBindingValidateRefusesAnOptionShapedRef(t *testing.T) {
	b := BotSecretBinding{Kind: BindingKindContext, SecretNameForWorkflow: "runbook",
		Context: &ContextSource{GitURL: "https://git.example/org/runbooks.git", Ref: "--upload-pack=id", Path: "a.md"}}
	if err := b.Validate(); err == nil {
		t.Fatal("an option-shaped context.ref was accepted")
	}
}
