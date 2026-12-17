package runtime

import (
	"crypto/rand"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// baseLinkConflictRepo leaves a content conflict on p between two regular
// files whose merge base recorded p as a symbolic link: stage 1 holds the
// link, stages 2 and 3 regular files.
func baseLinkConflictRepo(t *testing.T) (dir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	dir = t.TempDir()
	run := func(args ...string) {
		t.Helper()
		gittest.Run(t, dir, args...)
	}
	p := filepath.Join(dir, "p")
	regular := func(content string) {
		t.Helper()
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q", "-b", "main")
	if err := os.Symlink("base-target", p); err != nil {
		t.Fatal(err)
	}
	run("add", "p")
	run("commit", "-qm", "base")
	run("checkout", "-qb", "feature")
	regular("feature\n")
	run("add", "p")
	run("commit", "-qm", "feature")
	run("checkout", "-q", "main")
	regular("main\n")
	run("add", "p")
	run("commit", "-qm", "main")
	_, _ = gittest.Try(dir, "merge", "--squash", "feature")
	if out := gittest.Run(t, dir, "ls-files", "-u", "-s"); !strings.Contains(out, "120000") || !strings.Contains(out, "100644") {
		t.Fatalf("fixture: the index holds no base link beside regular sides:\n%s", out)
	}
	return dir
}

// A conflict between two regular files is shown and resolved even when the
// merge base recorded the path as a symbolic link: the worktree holds ours
// and theirs, never the base.
func TestConflictFiles_ABaseLinkRefusesNoRegularConflict(t *testing.T) {
	dir := baseLinkConflictRepo(t)
	det, err := ParseConflicts(dir)
	if err != nil {
		t.Fatalf("ParseConflicts: %v", err)
	}
	if len(det.Files) != 1 || det.Files[0].ReadErr != "" || len(det.Files[0].Hunks) != 1 {
		t.Fatalf("Files = %+v, want p with its content and one hunk", det.Files)
	}
	if err := StageResolvedFile(dir, "p", "resolved\n"); err != nil {
		t.Fatalf("StageResolvedFile: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "p")); string(got) != "resolved\n" {
		t.Fatalf("p = %q", got)
	}
}

// A conflicted path reached through a directory that is a symbolic link to
// another directory of the repository (.git) is neither read nor written:
// os.Root keeps the path inside the repository, and the walk keeps it off
// the link.
func TestConflictFiles_RefuseALinkedParentInsideTheRepository(t *testing.T) {
	dir := regularConflictRepo(t, "d/f.txt")
	if err := os.Rename(filepath.Join(dir, "d"), filepath.Join(t.TempDir(), "d")); err != nil {
		t.Fatal(err)
	}
	canary := filepath.Join(dir, ".git", "f.txt")
	const content = "GIT-DIRECTORY-CONTENT\n"
	if err := os.WriteFile(canary, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".git", filepath.Join(dir, "d")); err != nil {
		t.Fatal(err)
	}
	det, err := ParseConflicts(dir)
	if err != nil {
		t.Fatalf("ParseConflicts: %v", err)
	}
	if len(det.Files) != 1 || det.Files[0].Path != "d/f.txt" {
		t.Fatalf("Files = %+v, want d/f.txt", det.Files)
	}
	if f := det.Files[0]; strings.Contains(f.Content, strings.TrimSpace(content)) || !strings.Contains(f.ReadErr, "symbolic link") {
		t.Errorf("conflict = %+v, want the refusal of a linked parent, reading nothing", f)
	}
	if err := StageResolvedFile(dir, "d/f.txt", "WRITTEN-THROUGH-THE-LINK\n"); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("StageResolvedFile = %v, want the refusal of a linked parent", err)
	}
	if after, _ := os.ReadFile(canary); string(after) != content {
		t.Fatalf("the file under .git now holds %q", after)
	}
}

// A conflicted file that has another name (a hard link to a file of .git)
// is neither read nor written.
func TestConflictFiles_RefuseAHardLinkedFile(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("the platform's file info carries no link count")
	}
	dir := regularConflictRepo(t, "f.txt")
	canary := filepath.Join(dir, ".git", "canary")
	const content = "GIT-DIRECTORY-CONTENT\n"
	if err := os.WriteFile(canary, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "f.txt")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(canary, p); err != nil {
		t.Fatal(err)
	}
	det, err := ParseConflicts(dir)
	if err != nil {
		t.Fatalf("ParseConflicts: %v", err)
	}
	if len(det.Files) != 1 {
		t.Fatalf("Files = %+v, want f.txt", det.Files)
	}
	if f := det.Files[0]; strings.Contains(f.Content, strings.TrimSpace(content)) || !strings.Contains(f.ReadErr, "hard links") {
		t.Errorf("conflict = %+v, want the refusal of a hard-linked file, reading nothing", f)
	}
	if err := StageResolvedFile(dir, "f.txt", "WRITTEN-THROUGH-THE-LINK\n"); err == nil || !strings.Contains(err.Error(), "hard links") {
		t.Errorf("StageResolvedFile = %v, want the refusal of a hard-linked file", err)
	}
	if after, _ := os.ReadFile(canary); string(after) != content {
		t.Fatalf("the file under .git now holds %q", after)
	}
}

// multiConflictRepo leaves a content conflict on each regular file of
// names.
func multiConflictRepo(t *testing.T, names ...string) (dir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	dir = t.TempDir()
	run := func(args ...string) {
		t.Helper()
		gittest.Run(t, dir, args...)
	}
	write := func(content string) {
		t.Helper()
		for _, n := range names {
			if err := os.WriteFile(filepath.Join(dir, n), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	run("init", "-q", "-b", "main")
	write("base\n")
	run("add", ".")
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

// randomText is n bytes of base64 text drawn from crypto/rand: content no
// reader compresses or shares.
func randomText(t *testing.T, n int) []byte {
	t.Helper()
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	out := make([]byte, base64.StdEncoding.EncodedLen(n))
	base64.StdEncoding.Encode(out, raw)
	return out[:n]
}

// The conflict listing reads at most the bound of one file of a conflicted
// file: a file of 40 MiB of random content under a 1 MiB bound is refused
// with the variable that raises it, and the listing allocates less than the
// file's size, which reading it whole would allocate at least; a file of
// exactly the bound is read whole.
func TestParseConflicts_ReadsAtMostTheBoundOfOneFile(t *testing.T) {
	t.Setenv(EnvConflictMaxFileMB, "1")
	t.Setenv(EnvConflictMaxTotalMB, "64")
	dir := multiConflictRepo(t, "big.txt", "fit.txt")
	const bigSize = 40 << 20
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), randomText(t, bigSize), 0o644); err != nil {
		t.Fatal(err)
	}
	fit := randomText(t, 1<<20)
	if err := os.WriteFile(filepath.Join(dir, "fit.txt"), fit, 0o644); err != nil {
		t.Fatal(err)
	}
	var before, after goruntime.MemStats
	goruntime.GC()
	goruntime.ReadMemStats(&before)
	det, err := ParseConflicts(dir)
	goruntime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("ParseConflicts: %v", err)
	}
	if len(det.Files) != 2 || det.Files[0].Path != "big.txt" || det.Files[1].Path != "fit.txt" {
		t.Fatalf("Files = %d entries, want big.txt and fit.txt", len(det.Files))
	}
	big := det.Files[0]
	if big.Content != "" || !strings.Contains(big.ReadErr, EnvConflictMaxFileMB) {
		t.Errorf("big.txt: %d bytes of content, read_err %q; want a refusal naming %s", len(big.Content), big.ReadErr, EnvConflictMaxFileMB)
	}
	if got := det.Files[1]; got.ReadErr != "" || got.Content != string(fit) {
		t.Errorf("fit.txt: %d bytes, read_err %q; want its %d bytes", len(got.Content), got.ReadErr, len(fit))
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc >= bigSize {
		t.Errorf("the listing allocated %d MiB for a %d MiB file under a 1 MiB bound", alloc>>20, bigSize>>20)
	}
}

// The conflict listing reads at most the bound of the whole listing: once
// the files listed first have used it, the next is refused with the
// variable that raises it.
func TestParseConflicts_ReadsAtMostTheBoundOfTheListing(t *testing.T) {
	t.Setenv(EnvConflictMaxTotalMB, "1")
	dir := multiConflictRepo(t, "a.txt", "b.txt")
	for _, n := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(dir, n), randomText(t, 600<<10), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	det, err := ParseConflicts(dir)
	if err != nil {
		t.Fatalf("ParseConflicts: %v", err)
	}
	if len(det.Files) != 2 {
		t.Fatalf("Files = %d entries, want a.txt and b.txt", len(det.Files))
	}
	if a := det.Files[0]; a.Path != "a.txt" || a.ReadErr != "" || len(a.Content) != 600<<10 {
		t.Errorf("a.txt: path %q, %d bytes, read_err %q; want its content", a.Path, len(a.Content), a.ReadErr)
	}
	if b := det.Files[1]; b.Path != "b.txt" || b.Content != "" || !strings.Contains(b.ReadErr, EnvConflictMaxTotalMB) {
		t.Errorf("b.txt: path %q, %d bytes, read_err %q; want a refusal naming %s", b.Path, len(b.Content), b.ReadErr, EnvConflictMaxTotalMB)
	}
}

// A bound that is no positive whole number of MiB fails the listing with
// the variable's name, never a silent default.
func TestParseConflicts_RefusesAMalformedBound(t *testing.T) {
	dir := multiConflictRepo(t, "a.txt")
	for _, env := range []string{EnvConflictMaxFileMB, EnvConflictMaxTotalMB} {
		for _, raw := range []string{"0", "-1", "8MiB", "x"} {
			t.Run(env+"="+raw, func(t *testing.T) {
				t.Setenv(env, raw)
				if _, err := ParseConflicts(dir); err == nil || !strings.Contains(err.Error(), env) {
					t.Fatalf("ParseConflicts = %v, want an error naming %s", err, env)
				}
			})
		}
	}
}
