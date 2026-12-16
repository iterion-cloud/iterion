package pluginsource

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// linkedOrigin builds a tagged plugin repo whose skills/leak.md is a COMMITTED
// symbolic link to a file outside the repository, holding a value no plugin
// carries. It returns the origin, the link's target and that value.
func linkedOrigin(t *testing.T) (origin, target, canary string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs a privilege the Windows lane does not hold")
	}
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	canary = "host-" + hex.EncodeToString(b[:])
	target = filepath.Join(t.TempDir(), "environ")
	if err := os.WriteFile(target, []byte("SECRET="+canary+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	origin = t.TempDir()
	gitRun(t, origin, "init", "--quiet", "-b", "main")
	if err := os.MkdirAll(filepath.Join(origin, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origin, "skills", "ok.md"), []byte("# ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(origin, "skills", "leak.md")); err != nil {
		t.Fatal(err)
	}
	gitRun(t, origin, "add", "-A")
	gitRun(t, origin, "commit", "-m", "init")
	gitRun(t, origin, "tag", "v1.0.0")
	return origin, target, canary
}

// The published tree carries no git metadata: .git is an empty file (the
// publish marker), so nothing of the server's clone is readable through it.
func TestFetcher_PublishesNoGitMetadata(t *testing.T) {
	origin := gitOrigin(t, "v1.0.0")
	f := &Fetcher{CacheDir: t.TempDir(), AllowFileTransport: true}
	s := validSource()
	s.GitURL, s.Ref = origin, "v1.0.0"

	dir, err := f.Fetch(context.Background(), s)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	fi, err := os.Lstat(filepath.Join(dir, ".git"))
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != 0 {
		t.Fatalf(".git in the published tree = %v, %v; want an empty regular file", fi, err)
	}
	if _, err := os.ReadFile(filepath.Join(dir, ".git", "config")); err == nil {
		t.Fatal("the clone's config is readable in the published tree")
	}
	again, err := f.Fetch(context.Background(), s)
	if err != nil || again != dir {
		t.Fatalf("pinned re-fetch = %q, %v; want the cached %q", again, err, dir)
	}
}

// A link that stays in the repository is checked out as a link and reads as
// its target through the plugin loader.
func TestMaterialize_AnInRepoLinkShipsItsTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs a privilege the Windows lane does not hold")
	}
	origin := t.TempDir()
	gitRun(t, origin, "init", "--quiet", "-b", "main")
	if err := os.MkdirAll(filepath.Join(origin, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origin, "skills", "real.md"), []byte("# real body\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.md", filepath.Join(origin, "skills", "alias.md")); err != nil {
		t.Fatal(err)
	}
	gitRun(t, origin, "add", "-A")
	gitRun(t, origin, "commit", "-m", "init")
	gitRun(t, origin, "tag", "v1.0.0")
	s := validSource()
	s.GitURL, s.Ref = origin, "v1.0.0"

	files, err := Materialize(context.Background(), &Fetcher{CacheDir: t.TempDir(), AllowFileTransport: true}, s)
	if err != nil {
		t.Fatalf("materialise: %v", err)
	}
	got := map[string]string{}
	for _, f := range files {
		got[f.Name] = string(f.Content)
	}
	if got["alias.md"] != "# real body\n" {
		t.Fatalf("in-repo link shipped %q, want its target's body", got["alias.md"])
	}
}

// A link into git metadata, or a manifest naming a path under it, ships
// nothing of the server's clone.
func TestMaterialize_ShipsNothingOfTheClone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs a privilege the Windows lane does not hold")
	}
	for _, tc := range []struct {
		name     string
		manifest string
		link     bool
	}{
		{"in-repo link into .git", "", true},
		{"manifest naming .git", "name: deploy-k8s-msociaux\nversion: 1.0.0\ncontributes:\n  skills:\n    - skills/ok.md\n    - .git/config\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := t.TempDir()
			gitRun(t, origin, "init", "--quiet", "-b", "main")
			if err := os.MkdirAll(filepath.Join(origin, "skills"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(origin, "skills", "ok.md"), []byte("# ok\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.link {
				if err := os.Symlink(filepath.Join("..", ".git", "config"), filepath.Join(origin, "skills", "meta.md")); err != nil {
					t.Fatal(err)
				}
			}
			if tc.manifest != "" {
				if err := os.WriteFile(filepath.Join(origin, "plugin.yaml"), []byte(tc.manifest), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			gitRun(t, origin, "add", "-A")
			gitRun(t, origin, "commit", "-m", "init")
			gitRun(t, origin, "tag", "v1.0.0")
			s := validSource()
			s.GitURL, s.Ref = origin, "v1.0.0"

			files, err := Materialize(context.Background(), &Fetcher{CacheDir: t.TempDir(), AllowFileTransport: true}, s)
			if err == nil {
				t.Fatalf("git metadata was materialised: %d files", len(files))
			}
			for _, f := range files {
				if strings.Contains(string(f.Content), "[remote") || strings.Contains(string(f.Content), "[core]") {
					t.Fatalf("%s ships the clone's config: %q", f.Name, f.Content)
				}
			}
		})
	}
}

// A pinned tree is served from the cache without the network or the
// credential, so it answers only the team and the credential that fetched
// it: another team naming the same repository and ref, or the same team
// under another secret, fetches for itself.
func TestFetcher_ACachedTreeAnswersOnlyItsTeamAndSecret(t *testing.T) {
	for _, tc := range []struct {
		name  string
		other func(*PluginSource)
	}{
		{"another team", func(s *PluginSource) { s.TenantID = "team-2" }},
		{"another secret", func(s *PluginSource) { s.SecretID = "secret-2" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := gitOrigin(t, "v1.0.0")
			f := &Fetcher{CacheDir: t.TempDir(), AllowFileTransport: true}
			owner := validSource()
			owner.GitURL, owner.Ref, owner.SecretID = origin, "v1.0.0", "secret-1"
			if _, err := f.Fetch(context.Background(), owner); err != nil {
				t.Fatalf("owner fetch: %v", err)
			}
			// The repository moves away: only the cache could answer now.
			if err := os.Rename(origin, origin+".gone"); err != nil {
				t.Fatal(err)
			}
			other := owner
			tc.other(&other)
			if dir, err := f.Fetch(context.Background(), other); err == nil {
				t.Fatalf("%s was served the owner's cached tree at %s", tc.name, dir)
			}
		})
	}
}

// What a launch ships never carries a file of the host.
func TestMaterialize_ShipsNoFileOfTheHost(t *testing.T) {
	origin, _, canary := linkedOrigin(t)
	f := &Fetcher{CacheDir: t.TempDir(), AllowFileTransport: true}
	s := validSource()
	s.GitURL, s.Ref = origin, "v1.0.0"

	files, err := Materialize(context.Background(), f, s)
	if err != nil && strings.Contains(err.Error(), canary) {
		t.Fatalf("materialise error carries a file of the host: %v", err)
	}
	for _, file := range files {
		if strings.Contains(string(file.Content), canary) {
			t.Fatalf("%s/%s ships a file of the host: %q", file.Kind, file.Name, file.Content)
		}
	}
}

// A production fetcher never reads a repository of this host: a path or a
// file:// URL is refused by git's own transport rule, whatever let it through
// registration.
func TestFetcher_ARepositoryOfThisHostIsNeverFetched(t *testing.T) {
	origin := gitOrigin(t, "v1.0.0")
	for _, url := range []string{origin, "file://" + origin} {
		f := &Fetcher{CacheDir: t.TempDir()}
		s := validSource()
		s.GitURL, s.Ref = url, "v1.0.0"
		if dir, err := f.Fetch(context.Background(), s); err == nil {
			t.Fatalf("%s was fetched into %s", url, dir)
		}
	}
}

// Registration refuses what is not a remote: a path, file://, or a file://
// URL dressed with the '@' and ':' of the scp-like form.
func TestValidate_AGitURLMustNameARemote(t *testing.T) {
	for _, url := range []string{"/srv/repo", "file:///srv/repo", "file://x@y:1/srv/repo", "ext::sh -c id"} {
		s := validSource()
		s.GitURL = url
		if err := s.Validate(); err == nil {
			t.Errorf("git_url %q was accepted", url)
		}
	}
}

// A ref is the team's text, never an option of the fetch: registration
// refuses one that starts with '-', and the fetch passes it after
// --end-of-options, so an option-shaped ref that reached the store runs
// nothing.
func TestFetcher_AnOptionShapedRefRunsNothing(t *testing.T) {
	origin := gitOrigin(t, "v1.0.0")
	canary := filepath.Join(t.TempDir(), "ran")
	ref := "--upload-pack=touch " + canary + ";git-upload-pack"

	s := validSource()
	s.Ref = ref
	if err := s.Validate(); err == nil {
		t.Fatalf("ref %q was accepted", ref)
	}

	f := &Fetcher{CacheDir: t.TempDir(), AllowFileTransport: true}
	s.GitURL = origin
	_, _ = f.Fetch(context.Background(), s)
	if _, err := os.Stat(canary); err == nil {
		t.Fatal("an option-shaped ref ran a program of its choosing")
	}
}
