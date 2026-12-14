package safepath

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGuardNameRefusesWhatCannotBeWrittenUnderARoot(t *testing.T) {
	for _, name := range []string{"/etc/passwd", "../up", "a/../../b", "./a/../../b", "/"} {
		if err := GuardName(name); err == nil {
			t.Errorf("GuardName(%q) = nil, want a refusal", name)
		}
	}
	for _, name := range []string{"a/b.txt", "./a/b.txt", ".", "", "a/./b", "a/..b/c"} {
		if err := GuardName(name); err != nil {
			t.Errorf("GuardName(%q) = %v, want nil", name, err)
		}
	}
}

// The lexical check and the filesystem one answer different questions: a name
// with no ".." in it still escapes when a component of the path it names is a
// symlink out of the root. The OS follows that link at open time.
func TestJoinRefusesAPathThroughASymlinkOutOfTheRoot(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "out")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink("real", filepath.Join(root, "inside")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Join(root, "out/landed.txt"); err == nil {
		t.Error("Join accepted a path through a symlink leaving the root")
	}
	if _, err := Join(root, "inside/kept.txt"); err != nil {
		t.Errorf("Join refused a path through a link that stays inside the root: %v", err)
	}
	got, err := Join(root, "a/b.txt")
	if err != nil {
		t.Fatalf("Join(a/b.txt) = %v", err)
	}
	if want := filepath.Join(root, "a", "b.txt"); got != want {
		t.Errorf("Join = %q, want %q", got, want)
	}
	if _, err := Join(root, "../escaped.txt"); err == nil {
		t.Error("Join accepted a lexical escape")
	}
}

// Landing answers with the file a write REACHES, which is what a decision
// taken from a path — an exclusion list, an allow-list — has to be about: a
// link turns one name into another file, and the name says nothing about it.
func TestLandingResolvesTheParentChain(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("hooks", filepath.Join(root, "x")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	abs, err := Join(root, "x/pre-push")
	if err != nil {
		t.Fatal(err)
	}
	got, err := Landing(root, abs)
	if err != nil {
		t.Fatal(err)
	}
	if got != "hooks/pre-push" {
		t.Errorf("Landing = %q, want %q: a decision taken on the name would miss the file", got, "hooks/pre-push")
	}
	// A path whose parent does not exist yet lands where it is named.
	abs, err = Join(root, "new/dir/file.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Landing(root, abs); err != nil || got != "new/dir/file.txt" {
		t.Errorf("Landing = %q (%v), want the name itself", got, err)
	}
}

func TestAssertNoEscapingSymlinkIgnoresWhatDoesNotExistYet(t *testing.T) {
	root := t.TempDir()
	if err := AssertNoEscapingSymlink(root, filepath.Join(root, "not", "created", "yet.txt")); err != nil {
		t.Errorf("AssertNoEscapingSymlink = %v, want nil: a component that does not exist cannot be a symlink", err)
	}
	if err := AssertNoEscapingSymlink(root, filepath.Join(filepath.Dir(root), "elsewhere")); err == nil ||
		!strings.Contains(err.Error(), "outside root") {
		t.Errorf("AssertNoEscapingSymlink on a path outside the root = %v, want a refusal", err)
	}
}

// A resolution that fails names the component the caller's path holds and
// the OS error, never where the resolution got to: the link's target, or
// the real spelling of a symlinked ancestor of the root. Neither is a name
// the caller gave, and a refusal crossing to a client names none of it
// (#4282). The errno stays in the chain.
func TestAFailedResolutionNamesTheLinkNotItsTarget(t *testing.T) {
	base := t.TempDir()
	for _, dir := range []string{"plain/b", "real-data/b"} {
		if err := os.MkdirAll(filepath.Join(base, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("real-data", filepath.Join(base, "srv")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	for _, row := range []struct {
		name, root, link, hidden string
	}{
		{"a link dangling outside the root", filepath.Join(base, "plain", "b"), "../nowhere.bot", "nowhere"},
		{"a link dangling under a symlinked ancestor", filepath.Join(base, "srv", "b"), "gone.bot", "real-data"},
	} {
		t.Run(row.name, func(t *testing.T) {
			link := filepath.Join(row.root, "l.bot")
			if err := os.Symlink(row.link, link); err != nil {
				t.Fatal(err)
			}
			refusals := map[string]error{}
			_, refusals["Join"] = Join(row.root, filepath.Base(link))
			_, refusals["Landing"] = Landing(row.root, filepath.Join(link, "x"))
			for name, err := range refusals {
				if err == nil {
					t.Fatalf("%s accepted a link that does not resolve", name)
				}
				if strings.Contains(err.Error(), row.hidden) {
					t.Errorf("%s names what the link resolves to (%q): %v", name, row.hidden, err)
				}
				if !strings.Contains(err.Error(), link+": lstat: no such file or directory") {
					t.Errorf("%s does not name the link %s and its errno: %v", name, link, err)
				}
				if !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s lost the errno from its chain: %v", name, err)
				}
			}
		})
	}
}

// A root reached through a symlinked ancestor — macOS /var -> /private/var,
// a server data dir mounted through a link — is compared in the spelling a
// link's resolution reaches: a link that stays inside the root is kept, and
// one that leaves it is refused, whichever spelling of the root the caller
// holds. One scenario per guard: Join's walk (AssertNoEscapingSymlink) on a
// link member, Landing on a write made through a linked directory.
func TestARootUnderASymlinkedAncestorKeepsItsInnerLinks(t *testing.T) {
	base := t.TempDir()
	for _, dir := range []string{"real-data/b/workflows", "outside"} {
		if err := os.MkdirAll(filepath.Join(base, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(base, "real-data", "b", "workflows", "child.bot"), []byte("workflow child:\n  entry: done\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real-data", filepath.Join(base, "srv")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	real := filepath.Join(base, "real-data", "b")
	for name, target := range map[string]string{
		"l.bot":   "workflows/child.bot",
		"wf":      "workflows",
		"out.bot": "../../outside",
		"outdir":  "../../outside",
	} {
		if err := os.Symlink(target, filepath.Join(real, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []struct{ name, root string }{
		{"through the symlinked ancestor", filepath.Join(base, "srv", "b")},
		{"through the real path", real},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Run("AssertNoEscapingSymlink", func(t *testing.T) {
				if _, err := Join(row.root, "l.bot"); err != nil {
					t.Errorf("Join refused a link that stays inside the root: %v", err)
				}
				_, err := Join(row.root, "out.bot")
				if err == nil || !strings.Contains(err.Error(), "symlink escaping root") {
					t.Errorf("Join(out.bot) = %v, want the escaping link refused", err)
				}
			})
			t.Run("Landing", func(t *testing.T) {
				abs, err := Join(row.root, "wf/new.bot")
				if err != nil {
					t.Fatalf("Join(wf/new.bot) = %v", err)
				}
				if got, err := Landing(row.root, abs); err != nil || got != "workflows/new.bot" {
					t.Errorf("Landing(wf/new.bot) = %q (%v), want %q", got, err, "workflows/new.bot")
				}
				// Landing alone: Join would refuse the escaping link first.
				got, err := Landing(row.root, filepath.Join(row.root, "outdir", "x"))
				if err == nil || !strings.Contains(err.Error(), "lands outside root") {
					t.Errorf("Landing(outdir/x) = %q (%v), want a write through the escaping link refused", got, err)
				}
			})
		})
	}
}
