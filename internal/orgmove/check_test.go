package orgmove

import (
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// filesRead is the count `--check` prints when no line names the old path.
var filesRead = regexp.MustCompile(`^rename-module: no line in scope names the old path \(([0-9]+) files read\)\n$`)

func runCheck(t *testing.T, dir string, args ...string) result {
	t.Helper()
	return runScriptArgs(t, script(t), dir, append([]string{"--check"}, args...), "TMPDIR="+t.TempDir())
}

// --check reports a file naming the old path and writes nothing, while a
// full run would rename it: the check is the final check alone.
func TestTheCheckListsTheOldPathAndWritesNothing(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"docs/a.md": "See https://" + oldPath + "/blob/main/x.md.\n",
		"kept.md":   "Moved from " + oldPath + ". <!-- rename-module:keep -->\n",
		"new.md":    "Now at " + newPath + ".\n",
	}
	dir := newRepo(t, files)
	res := runCheck(t, dir)
	expectFiles(t, dir, files)
	if status := gittest.Run(t, dir, "status", "--porcelain"); status != "" {
		t.Fatalf("--check changed the tree:\n%s", status)
	}
	res.expect(t, 1)
	if !strings.Contains(res.stderr, "1 files still name the old path:\n  docs/a.md\n") {
		t.Errorf("stderr %q does not list docs/a.md alone", res.stderr)
	}
}

// A tree that names the new path, and the old one on a kept line only,
// passes, and the check says how many files it read.
func TestTheCheckPassesARenamedTree(t *testing.T) {
	t.Parallel()
	dir := newRepo(t, map[string]string{
		"go.mod":  "module " + newPath + "\n\ngo 1.26\n",
		"kept.md": "Moved from " + oldPath + ". <!-- rename-module:keep -->\n",
		"new.md":  "Now at " + newPath + ".\n",
	})
	tracked := strconv.Itoa(len(strings.Fields(gittest.Run(t, dir, "ls-files"))))
	res := runCheck(t, dir)
	res.expect(t, 0)
	m := filesRead.FindStringSubmatch(res.stdout)
	if m == nil || m[1] != tracked {
		t.Errorf("stdout %q, want the %s tracked files read", res.stdout, tracked)
	}
}

// Anything but --check alone is refused before a file is read or written.
func TestTheCheckTakesNoOtherArgument(t *testing.T) {
	t.Parallel()
	files := map[string]string{"docs/a.md": "See https://" + oldPath + ".\n"}
	dir := newRepo(t, files)
	for _, args := range [][]string{{"--check", "--check"}, {"--chek"}, {"docs/a.md"}} {
		res := runScriptArgs(t, script(t), dir, args, "TMPDIR="+t.TempDir())
		res.expect(t, 2)
		if !strings.Contains(res.stderr, "usage: rename-module.sh [--check]") {
			t.Errorf("args %q: stderr %q, want the usage line", args, res.stderr)
		}
	}
	expectFiles(t, dir, files)
}

// No tracked file of this repository names the old module path: a line
// that brings it back (a pre-rename branch, a pasted import, a doc link)
// fails here. The count rules out a check that read nothing. It needs a git
// work tree: outside one (a source archive) the script exits 2 and the test
// fails, a missing verdict rather than a pass.
func TestThisRepositoryNamesTheOldPathNowhere(t *testing.T) {
	t.Parallel()
	res := runCheck(t, ".")
	res.expect(t, 0)
	m := filesRead.FindStringSubmatch(res.stdout)
	if m == nil {
		t.Fatalf("stdout %q carries no count of files read", res.stdout)
	}
	if n, err := strconv.Atoi(m[1]); err != nil || n < 1000 {
		t.Fatalf("--check read %s files of this repository, want more than 1000", m[1])
	}
}
