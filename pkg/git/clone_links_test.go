package git

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A clone without links checks a committed symbolic link out as a plain file
// holding the link's text, on both clone paths — a named ref, and a commit
// pin whose checkout runs after the clone. The plain clone of the same
// repository keeps the link, so the assertion cannot pass on a host that
// never materialises links.
func TestShallowCloneWithoutLinksChecksOutALinkAsItsText(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs a privilege the Windows lane does not hold")
	}
	target := filepath.Join(t.TempDir(), "environ")
	writeCloneTestFile(t, target, "SECRET=host-value\n")
	source := t.TempDir()
	gitCloneTest(t, source, "init", "-q", "-b", "main")
	gitCloneTest(t, source, "config", "user.name", "Clone Test")
	gitCloneTest(t, source, "config", "user.email", "clone@example.invalid")
	writeCloneTestFile(t, filepath.Join(source, "ok.md"), "# ok\n")
	if err := os.Symlink(target, filepath.Join(source, "leak.md")); err != nil {
		t.Fatal(err)
	}
	gitCloneTest(t, source, "add", "-A")
	gitCloneTest(t, source, "commit", "-qm", "linked")
	sha := strings.TrimSpace(gitCloneTest(t, source, "rev-parse", "HEAD"))
	bare := filepath.Join(t.TempDir(), "origin.git")
	gitCloneTest(t, source, "clone", "--bare", source, bare)
	url := "file://" + bare

	control := filepath.Join(t.TempDir(), "control")
	if err := shallowClone(context.Background(), url, "main", control); err != nil {
		t.Fatalf("control clone: %v", err)
	}
	if fi, err := os.Lstat(filepath.Join(control, "leak.md")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("control clone leak.md = %v, %v; want a link, or this test proves nothing", fi, err)
	}

	for _, ref := range []string{"main", sha} {
		dest := filepath.Join(t.TempDir(), "checkout")
		if err := shallowCloneWithoutLinks(context.Background(), url, ref, dest); err != nil {
			t.Fatalf("clone without links at %s: %v", ref, err)
		}
		leak := filepath.Join(dest, "leak.md")
		fi, err := os.Lstat(leak)
		if err != nil {
			t.Fatal(err)
		}
		if !fi.Mode().IsRegular() {
			t.Fatalf("at %s, leak.md has mode %v, want a regular file", ref, fi.Mode())
		}
		if body := string(readCloneTestFile(t, leak)); body != target {
			t.Fatalf("at %s, leak.md reads %q, want the link's text %q", ref, body, target)
		}
	}
}
