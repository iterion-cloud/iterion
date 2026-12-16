package runtime

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// linkConflictRepo builds a repository whose main and feature branches both
// rewrite the link p from a common base, main pointing it at target, then
// squash-merges feature into main: a link modify/modify conflict that leaves
// main's link in the worktree.
func linkConflictRepo(t *testing.T, target string) (dir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	dir = t.TempDir()
	run := func(args ...string) {
		t.Helper()
		gittest.Run(t, dir, args...)
	}
	link := func(to string) {
		t.Helper()
		p := filepath.Join(dir, "p")
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err := os.Symlink(to, p); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q", "-b", "main")
	link("base-target")
	run("add", "p")
	run("commit", "-qm", "base")
	run("checkout", "-qb", "feature")
	link("feature-target")
	run("add", "p")
	run("commit", "-qm", "feature")
	run("checkout", "-q", "main")
	link(target)
	run("add", "p")
	run("commit", "-qm", "main")
	// The conflict is the point, so the non-zero exit is expected.
	_, _ = gittest.Try(dir, "merge", "--squash", "feature")
	return dir
}

// canaryFile writes a file outside any repository and returns its path and
// content.
func canaryFile(t *testing.T) (path, content string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "outside.txt")
	content = "CANARY-CONTENT\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, content
}

// A conflict on a path the index records as a symbolic link is answered by
// an explicit refusal: the file stays listed, and the bytes of the file the
// link names are never read.
func TestParseConflicts_RefusesALinkConflict(t *testing.T) {
	target, content := canaryFile(t)
	dir := linkConflictRepo(t, target)
	det, err := ParseConflicts(dir)
	if err != nil {
		t.Fatalf("ParseConflicts: %v", err)
	}
	if len(det.Files) != 1 || det.Files[0].Path != "p" {
		t.Fatalf("Files = %+v, want the one conflicted link p", det.Files)
	}
	f := det.Files[0]
	if strings.Contains(f.Content, strings.TrimSpace(content)) {
		t.Fatalf("the conflict carries the content of the file the link names: %q", f.Content)
	}
	if !strings.Contains(f.ReadErr, "symbolic link") || !strings.Contains(f.ReadErr, "resolve it with git") {
		t.Fatalf("ReadErr = %q, want the refusal of a symbolic link", f.ReadErr)
	}
}

// Staging a resolution for a conflicted link is refused, and the file the
// link names keeps its bytes.
func TestStageResolvedFile_RefusesALinkConflict(t *testing.T) {
	target, content := canaryFile(t)
	dir := linkConflictRepo(t, target)
	err := StageResolvedFile(dir, "p", "WRITTEN-THROUGH-THE-LINK\n")
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("StageResolvedFile = %v, want the refusal of a symbolic link", err)
	}
	after, rerr := os.ReadFile(target)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if string(after) != content {
		t.Fatalf("the file the link names now holds %q", after)
	}
}

// regularConflictRepo leaves a content conflict on the regular file name
// (a slash-separated path).
func regularConflictRepo(t *testing.T, name string) (dir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	dir = t.TempDir()
	run := func(args ...string) {
		t.Helper()
		gittest.Run(t, dir, args...)
	}
	full := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q", "-b", "main")
	write("base\n")
	run("add", name)
	run("commit", "-qm", "base")
	run("checkout", "-qb", "feature")
	write("feature\n")
	run("commit", "-qam", "feature")
	run("checkout", "-q", "main")
	write("main\n")
	run("commit", "-qam", "main")
	_, _ = gittest.Try(dir, "merge", "--squash", "feature")
	return dir
}

// A conflicted path the index records as a regular file, whose worktree
// entry has become a symbolic link, is neither read nor written through:
// the worktree entry itself must be a regular file, whether the link names
// a file outside the repository or one inside it.
func TestConflictFiles_RefuseAWorktreeLinkAtARegularPath(t *testing.T) {
	for _, inside := range []bool{false, true} {
		name := "outside"
		if inside {
			name = "inside"
		}
		t.Run(name, func(t *testing.T) {
			dir := regularConflictRepo(t, "f.txt")
			target, content := canaryFile(t)
			linkText := target
			if inside {
				target = filepath.Join(dir, ".git", "canary")
				if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				linkText = filepath.Join(".git", "canary")
			}
			p := filepath.Join(dir, "f.txt")
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(linkText, p); err != nil {
				t.Fatal(err)
			}
			det, err := ParseConflicts(dir)
			if err != nil {
				t.Fatalf("ParseConflicts: %v", err)
			}
			if len(det.Files) != 1 {
				t.Fatalf("Files = %+v, want f.txt", det.Files)
			}
			if f := det.Files[0]; strings.Contains(f.Content, strings.TrimSpace(content)) || f.ReadErr == "" {
				t.Errorf("conflict = %+v, want a refusal that reads nothing", f)
			}
			if err := StageResolvedFile(dir, "f.txt", "WRITTEN-THROUGH-THE-LINK\n"); err == nil {
				t.Error("StageResolvedFile wrote through a link")
			}
			if after, _ := os.ReadFile(target); string(after) != content {
				t.Fatalf("the file the link names now holds %q", after)
			}
		})
	}
}

// A conflicted path that leaves the repository through a linked directory
// is neither read nor written: the conflict on d/f.txt stays, and d becomes
// a link to a directory outside the repository.
func TestConflictFiles_StayInsideTheRepository(t *testing.T) {
	dir := regularConflictRepo(t, "d/f.txt")
	outside, content := canaryFile(t)
	if err := os.Rename(filepath.Join(dir, "d"), filepath.Join(t.TempDir(), "d")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(outside, filepath.Join(filepath.Dir(outside), "f.txt")); err != nil {
		t.Fatal(err)
	}
	outside = filepath.Join(filepath.Dir(outside), "f.txt")
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(dir, "d")); err != nil {
		t.Fatal(err)
	}
	det, err := ParseConflicts(dir)
	if err != nil {
		t.Fatalf("ParseConflicts: %v", err)
	}
	if len(det.Files) != 1 || det.Files[0].Path != "d/f.txt" {
		t.Fatalf("Files = %+v, want d/f.txt", det.Files)
	}
	if f := det.Files[0]; strings.Contains(f.Content, strings.TrimSpace(content)) || f.ReadErr == "" {
		t.Errorf("conflict = %+v, want a refusal that reads nothing", f)
	}
	if err := StageResolvedFile(dir, "d/f.txt", "escaped\n"); err == nil {
		t.Error("StageResolvedFile wrote through a linked directory")
	}
	if after, _ := os.ReadFile(outside); string(after) != content {
		t.Fatalf("the file outside the repository now holds %q", after)
	}
}

// A regular conflict still parses and stages.
func TestConflictFiles_RegularConflictStillResolves(t *testing.T) {
	dir := regularConflictRepo(t, "f.txt")
	det, err := ParseConflicts(dir)
	if err != nil || len(det.Files) != 1 || det.Files[0].ReadErr != "" || len(det.Files[0].Hunks) != 1 {
		t.Fatalf("ParseConflicts = %+v, %v", det, err)
	}
	if err := StageResolvedFile(dir, "f.txt", "resolved\n"); err != nil {
		t.Fatalf("StageResolvedFile: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "f.txt")); string(got) != "resolved\n" {
		t.Fatalf("f.txt = %q", got)
	}
}
