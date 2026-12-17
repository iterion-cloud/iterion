package runview

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/secure/gitproxy/gitproxytest"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// treeForge builds a bare forge whose trunk and storage branch grow from a
// common base commit: base, trunk and storage each edit the seed checkout
// before their commit. It returns the directory holding forge.git, the
// storage branch and its tip.
func treeForge(t *testing.T, base, trunk, storage func(work string)) (root, storageBranch, storageSHA string) {
	t.Helper()
	root = t.TempDir()
	bare := filepath.Join(root, "forge.git")
	tgit(t, root, "init", "--bare", "--initial-branch=trunk", bare)
	work := filepath.Join(root, "seed")
	tgit(t, root, "clone", bare, work)
	tgit(t, work, "checkout", "-b", "trunk")
	base(work)
	tgit(t, work, "add", "-A")
	tgit(t, work, "commit", "-m", "base")
	baseSHA := tgit(t, work, "rev-parse", "HEAD")
	trunk(work)
	tgit(t, work, "add", "-A")
	tgit(t, work, "commit", "-m", "trunk")
	tgit(t, work, "push", "origin", "trunk")
	storageBranch = "iterion/run-test"
	tgit(t, work, "checkout", "-b", storageBranch, baseSHA)
	storage(work)
	tgit(t, work, "add", "-A")
	tgit(t, work, "commit", "-m", "run")
	tgit(t, work, "push", "origin", storageBranch)
	return root, storageBranch, tgit(t, work, "rev-parse", "HEAD")
}

// setLink makes name in work a symbolic link to target.
func setLink(t *testing.T, work, name, target string) {
	t.Helper()
	p := filepath.Join(work, name)
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
}

// putFile writes content to name in work.
func putFile(t *testing.T, work, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(work, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// cloudMergeOf serves the forge under root and seeds a repo-targeted run of
// it, in the cloud configuration: strict egress, the forge named by a host
// only the merge's resolver answers, the private-host hatch open since the
// forge is on loopback.
func cloudMergeOf(t *testing.T, root, branch, sha string) (*Service, string) {
	t.Helper()
	mergeEgressFixture(t)
	t.Setenv(mergeAllowPrivateEnv, "1")
	srv, _ := gitproxytest.GitOrigin(t, root, "", true)
	svc, runID := seedRepoTargetedRun(t, t.TempDir(), "https://git.forge.test:"+gitproxytest.Port(t, srv)+"/forge.git", branch, sha)
	WithStrictMergeEgress()(svc)
	svc.mergeResolver = gitproxytest.Resolver{"git.forge.test": "127.0.0.1"}
	return svc, runID
}

// serverFile writes a file that stands for one of the server's own, outside
// every repository, and returns its path and content.
func serverFile(t *testing.T) (path, content string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "server-file.txt")
	content = "SERVER-FILE-CONTENT\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, content
}

// linkConflictForge is a forge whose trunk points the link p at target and
// whose storage branch points it elsewhere (or deletes it): the squash merge
// of a repo-targeted run conflicts on p.
func linkConflictForge(t *testing.T, target string, deleteOnStorage bool) (root, branch, sha string) {
	t.Helper()
	return treeForge(t,
		func(w string) { setLink(t, w, "p", "base-target"); putFile(t, w, "base.txt", "base\n") },
		func(w string) { setLink(t, w, "p", target) },
		func(w string) {
			if deleteOnStorage {
				if err := os.Remove(filepath.Join(w, "p")); err != nil {
					t.Fatal(err)
				}
				return
			}
			setLink(t, w, "p", "other-target")
		})
}

// A conflict on a symbolic link of a repo-targeted run's tree is answered by
// an explicit refusal: the conflict API lists the path with the refusal and
// never the bytes of the file the link names.
func TestRepoTargetedMerge_LinkConflictReadsNoServerFile(t *testing.T) {
	for _, tc := range []struct {
		name   string
		delete bool
	}{{"modify-modify", false}, {"modify-delete", true}} {
		t.Run(tc.name, func(t *testing.T) {
			secret, content := serverFile(t)
			root, branch, sha := linkConflictForge(t, secret, tc.delete)
			svc, runID := cloudMergeOf(t, root, branch, sha)
			_, err := svc.PerformMergeCtx(context.Background(), runID, MergeRequest{Strategy: store.MergeStrategySquash})
			var ce *runtime.MergeConflictError
			if !errors.As(err, &ce) {
				t.Fatalf("fixture: want a merge conflict, got %v", err)
			}
			res, err := svc.GetMergeConflicts(context.Background(), runID)
			if err != nil {
				t.Fatalf("GetMergeConflicts: %v", err)
			}
			if len(res.Files) != 1 || res.Files[0].Path != "p" {
				t.Fatalf("conflict files = %+v, want the link p", res.Files)
			}
			f := res.Files[0]
			if strings.Contains(f.Content, strings.TrimSpace(content)) {
				t.Fatalf("the conflict API returned the bytes of a server file: %q", f.Content)
			}
			if !strings.Contains(f.ReadErr, "symbolic link") {
				t.Fatalf("p: content %q, read_err %q; want the refusal of a symbolic link", f.Content, f.ReadErr)
			}
			// The clone itself holds no link: p is checked out as a plain
			// file holding the link's text.
			_, _, clone, err := svc.loadRunForMerge(context.Background(), runID)
			if err != nil {
				t.Fatal(err)
			}
			if fi, err := os.Lstat(filepath.Join(clone, "p")); err != nil || !fi.Mode().IsRegular() {
				t.Fatalf("the merge clone's p is %v (%v), want a plain file", fi.Mode(), err)
			}
		})
	}
}

// Resolving a conflicted link of a repo-targeted run's tree is refused, and
// the file the link names keeps its bytes.
func TestRepoTargetedMerge_ResolvingALinkConflictWritesNoServerFile(t *testing.T) {
	victim, content := serverFile(t)
	root, branch, sha := linkConflictForge(t, victim, false)
	svc, runID := cloudMergeOf(t, root, branch, sha)
	_, err := svc.PerformMergeCtx(context.Background(), runID, MergeRequest{Strategy: store.MergeStrategySquash})
	var ce *runtime.MergeConflictError
	if !errors.As(err, &ce) {
		t.Fatalf("fixture: want a merge conflict, got %v", err)
	}
	// The run-level route resolves its repository from the run record,
	// which names none for a repo-targeted run; the clone's own root is
	// where a write would land.
	_, _, root2, err := svc.loadRunForMerge(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.StageResolvedFile(root2, "p", "WRITTEN-BY-THE-TEAM\n"); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("StageResolvedFile = %v, want the refusal of a symbolic link", err)
	}
	if err := svc.ResolveMergeConflictFile(context.Background(), runID, "p", "WRITTEN-BY-THE-TEAM\n"); err == nil {
		t.Error("ResolveMergeConflictFile accepted a write to a conflicted link")
	}
	if after, _ := os.ReadFile(victim); string(after) != content {
		t.Fatalf("the server file now holds %q", after)
	}
}

// The merge clone checks a link out as a plain file, and the merge it
// pushes still records every link as a link (mode 120000) with its text:
// one the run left alone and one the run changed.
func TestRepoTargetedMerge_PushesLinksAsLinks(t *testing.T) {
	root, branch, sha := treeForge(t,
		func(w string) {
			setLink(t, w, "kept", "kept-target")
			setLink(t, w, "moved", "old-target")
			putFile(t, w, "base.txt", "base\n")
		},
		func(w string) { putFile(t, w, "trunk.txt", "trunk\n") },
		func(w string) { setLink(t, w, "moved", "new-target"); putFile(t, w, "work.txt", "run\n") })
	svc, runID := cloudMergeOf(t, root, branch, sha)
	res, err := svc.PerformMergeCtx(context.Background(), runID, MergeRequest{Strategy: store.MergeStrategySquash})
	if err != nil {
		t.Fatalf("PerformMergeCtx: %v", err)
	}
	if res.MergeStatus != store.MergeStatusMerged {
		t.Fatalf("merge status = %q, want merged", res.MergeStatus)
	}
	bare := filepath.Join(root, "forge.git")
	for name, want := range map[string]string{"kept": "kept-target", "moved": "new-target"} {
		entry := tgit(t, bare, "ls-tree", "trunk", "--", name)
		if !strings.HasPrefix(entry, "120000 ") {
			t.Errorf("trunk records %s as %q, want mode 120000", name, entry)
		}
		if got := tgit(t, bare, "cat-file", "-p", "trunk:"+name); got != want {
			t.Errorf("trunk's %s points at %q, want %q", name, got, want)
		}
	}
	if got := tgit(t, bare, "cat-file", "-p", "trunk:work.txt"); got != "run" {
		t.Errorf("trunk's work.txt = %q, want the run's work", got)
	}
}

// The merge's git commands in the clone read none of this host's git
// config: a merge driver this host's config defines never runs, even when
// the team's .gitattributes selects it — whether the host's global config
// file or its environment carries the definition.
func TestRepoTargetedMerge_RunsNoHostMergeDriver(t *testing.T) {
	for _, tc := range []struct {
		name   string
		define func(t *testing.T, driver string)
	}{
		{"global config file", func(t *testing.T, driver string) {
			global := filepath.Join(t.TempDir(), "gitconfig")
			if err := os.WriteFile(global, []byte("[merge \"hostdriver\"]\n\tname = host driver\n\tdriver = "+driver+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GIT_CONFIG_GLOBAL", global)
		}},
		{"GIT_CONFIG_COUNT", func(t *testing.T, driver string) {
			t.Setenv("GIT_CONFIG_COUNT", "1")
			t.Setenv("GIT_CONFIG_KEY_0", "merge.hostdriver.driver")
			t.Setenv("GIT_CONFIG_VALUE_0", driver)
		}},
		{"GIT_CONFIG_PARAMETERS", func(t *testing.T, driver string) {
			t.Setenv("GIT_CONFIG_PARAMETERS", "'merge.hostdriver.driver'='"+driver+"'")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ran := filepath.Join(dir, "driver.ran")
			prog := filepath.Join(dir, "driver.sh")
			if err := os.WriteFile(prog, []byte("#!/bin/sh\n: > '"+ran+"'\nexit 0\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			root, branch, sha := treeForge(t,
				func(w string) {
					putFile(t, w, ".gitattributes", "f.txt merge=hostdriver\n")
					putFile(t, w, "f.txt", "base\n")
				},
				func(w string) { putFile(t, w, "f.txt", "trunk\n") },
				func(w string) { putFile(t, w, "f.txt", "run\n") })
			svc, runID := cloudMergeOf(t, root, branch, sha)
			tc.define(t, prog+" %O %A %B")
			_, err := svc.PerformMergeCtx(context.Background(), runID, MergeRequest{Strategy: store.MergeStrategySquash})
			if _, serr := os.Stat(ran); serr == nil {
				t.Fatalf("a merge driver this host's config defines ran (merge: %v)", err)
			}
			var ce *runtime.MergeConflictError
			if !errors.As(err, &ce) {
				t.Fatalf("merge = %v, want the conflict git's own driver leaves", err)
			}
		})
	}
}
