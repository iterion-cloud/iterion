package runtime

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// The exclusion probe judges the exact path it is given: a name holding a
// glob character is not judged by another file's ignore status, and an
// ignored path is reported ignored — check-ignore takes its pathspec as
// written and accepts the `top` magic the probe spells.
func TestGitAddRefusesExclusionOf_JudgesTheExactPath(t *testing.T) {
	dir := t.TempDir()
	gittest.Run(t, dir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("ab\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ab", "a[bc]"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	top, ok := gitTopLevel(dir)
	if !ok {
		t.Fatal("no work tree top")
	}
	if !gitAddRefusesExclusionOf(dir, top, "ab") {
		t.Errorf("the ignored path ab is not reported ignored")
	}
	if gitAddRefusesExclusionOf(dir, top, "a[bc]") {
		t.Errorf("a[bc] is judged ignored, by ab's rule")
	}
}
