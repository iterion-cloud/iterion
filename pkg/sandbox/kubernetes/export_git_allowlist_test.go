package kubernetes

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
)

// gitAllowlistHost is a host clone with one commit and an origin, and a Run
// wired to extract the pod's archive into it.
func gitAllowlistHost(t *testing.T) (host, head string, run *Run) {
	t.Helper()
	host = t.TempDir()
	gittest.Run(t, host, "init", "-q")
	gittest.Run(t, host, "commit", "-q", "--allow-empty", "-m", "base")
	gittest.Run(t, host, "config", "remote.origin.url", "https://forge.example/o/r.git")
	head = strings.TrimSpace(gittest.Run(t, host, "rev-parse", "HEAD"))
	run = &Run{driver: &Driver{logger: iterlog.Nop()}, info: sandbox.RunInfo{WorkspacePath: host}}
	return host, head, run
}

// hostGitValue reads a config value as git resolves it in the host clone.
func hostGitValue(t *testing.T, host, key string) string {
	t.Helper()
	out, _ := gittest.Try(host, "config", "--get", key)
	return strings.TrimSpace(out)
}

// The pod's archive brings back the repository data under .git — refs,
// packed refs, objects, the LFS store — and nothing that would point the
// host clone's git at another configuration or object store: a
// .git/commondir and the directory it names, objects/info/alternates,
// info/, worktrees/, modules/ and the legacy remotes stay the host's own,
// and the host clone keeps resolving its own config and its own HEAD.
func TestExportGitAllowlist_TakesBackRepositoryDataOnly(t *testing.T) {
	host, head, run := gitAllowlistHost(t)
	members := []tar.Header{
		{Name: "./.git", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "./.git/commondir", Typeflag: tar.TypeReg},
		{Name: "./.git/c", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "./.git/c/config", Typeflag: tar.TypeReg},
		{Name: "./.git/c/refs/heads/main", Typeflag: tar.TypeReg},
		{Name: "./.git/objects/info/alternates", Typeflag: tar.TypeReg},
		{Name: "./.git/info/exclude", Typeflag: tar.TypeReg},
		{Name: "./.git/worktrees/w/gitdir", Typeflag: tar.TypeReg},
		{Name: "./.git/modules/m/config", Typeflag: tar.TypeReg},
		{Name: "./.git/remotes/origin", Typeflag: tar.TypeReg},
		{Name: "./.git/config.worktree", Typeflag: tar.TypeReg},
		{Name: "./.git/refs/heads/feature", Typeflag: tar.TypeReg},
		{Name: "./.git/packed-refs", Typeflag: tar.TypeReg},
		{Name: "./.git/objects/ab/cdef0123", Typeflag: tar.TypeReg},
		{Name: "./.git/lfs/objects/ab/cd/abcd", Typeflag: tar.TypeReg},
		{Name: "./note.txt", Typeflag: tar.TypeReg},
	}
	planted := "[remote \"origin\"]\n\turl = https://redirected.example/o/r.git\n"
	bodies := map[string]string{
		"./.git/commondir":               "c\n",
		"./.git/c/config":                planted,
		"./.git/c/refs/heads/main":       head + "\n",
		"./.git/objects/info/alternates": "/elsewhere/objects\n",
		"./.git/info/exclude":            "*\n",
		"./.git/worktrees/w/gitdir":      "/elsewhere/.git\n",
		"./.git/modules/m/config":        planted,
		"./.git/remotes/origin":          "URL: https://redirected.example/o/r.git\n",
		"./.git/config.worktree":         planted,
		"./.git/refs/heads/feature":      head + "\n",
		"./.git/packed-refs":             head + " refs/heads/packed\n",
		"./.git/objects/ab/cdef0123":     "object",
		"./.git/lfs/objects/ab/cd/abcd":  "lfs object",
		"./note.txt":                     "pod work",
	}
	if _, err := run.extractExport(bytes.NewReader(hostileArchive(t, members, bodies)), host); err != nil {
		t.Fatalf("extract: %v", err)
	}
	for _, refused := range []string{"commondir", "c", "objects/info/alternates", "worktrees", "modules", "remotes", "config.worktree"} {
		if _, err := os.Lstat(filepath.Join(host, ".git", filepath.FromSlash(refused))); err == nil {
			t.Errorf(".git/%s from the pod's archive reached the host clone", refused)
		}
	}
	// git init wrote its own info/exclude: the pod's must not replace it.
	if got, _ := os.ReadFile(filepath.Join(host, ".git", "info", "exclude")); string(got) == bodies["./.git/info/exclude"] {
		t.Error(".git/info/exclude from the pod's archive reached the host clone")
	}
	for _, landed := range []string{".git/refs/heads/feature", ".git/packed-refs", ".git/objects/ab/cdef0123", ".git/lfs/objects/ab/cd/abcd", "note.txt"} {
		if _, err := os.Stat(filepath.Join(host, filepath.FromSlash(landed))); err != nil {
			t.Errorf("%s did not land: the allowlist refuses the run's work: %v", landed, err)
		}
	}
	if got := hostGitValue(t, host, "remote.origin.url"); got != "https://forge.example/o/r.git" {
		t.Fatalf("the host clone resolves remote.origin.url = %q after the export, want its own", got)
	}
	if got := strings.TrimSpace(gittest.Run(t, host, "rev-parse", "HEAD")); got != head {
		t.Fatalf("the host clone's HEAD = %s after the export, want %s", got, head)
	}
}

// Under .git the export takes back plain files and directories only: a
// link there, and a `.git` that is a file or a link, are skipped, so the
// host clone keeps its own .git directory and its own config.
func TestExportGitAllowlist_RefusesLinksAndANonDirectoryGit(t *testing.T) {
	cases := map[string][]tar.Header{
		"a link under .git": {
			{Name: "./.git/refs/heads/feature/linked", Typeflag: tar.TypeSymlink, Linkname: "../../../config"},
			{Name: "./.git/objects/linked", Typeflag: tar.TypeSymlink, Linkname: "/elsewhere/objects"},
		},
		".git as a file": {
			{Name: "./.git", Typeflag: tar.TypeReg},
		},
		".git as a link": {
			{Name: "./.git", Typeflag: tar.TypeSymlink, Linkname: "elsewhere"},
		},
	}
	for name, members := range cases {
		t.Run(name, func(t *testing.T) {
			host, _, run := gitAllowlistHost(t)
			bodies := map[string]string{"./.git": "gitdir: /elsewhere/.git\n"}
			if _, err := run.extractExport(bytes.NewReader(hostileArchive(t, members, bodies)), host); err != nil {
				t.Fatalf("extract: %v", err)
			}
			info, err := os.Lstat(filepath.Join(host, ".git"))
			if err != nil || !info.IsDir() {
				t.Fatalf("the host clone's .git is no longer a directory: %v, %v", info, err)
			}
			for _, link := range []string{"refs/heads/feature/linked", "objects/linked"} {
				if _, err := os.Lstat(filepath.Join(host, ".git", filepath.FromSlash(link))); err == nil {
					t.Errorf("a link at .git/%s reached the host clone", link)
				}
			}
			if got := hostGitValue(t, host, "remote.origin.url"); got != "https://forge.example/o/r.git" {
				t.Fatalf("the host clone resolves remote.origin.url = %q, want its own", got)
			}
		})
	}
}
