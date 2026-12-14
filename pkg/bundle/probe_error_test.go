package bundle

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// probedBundle writes a bundle marked by its manifest alone, with a sibling
// entry and a workflows/ export, and returns its directory.
func probedBundle(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "kid")
	for name, body := range map[string]string{
		ManifestFile:           "name: kid\nschema_version: 1\n",
		"prompts/sys.md":       "You are the child.\n",
		MainBotFile:            "workflow w:\n",
		"extend.bot":           "workflow w:\n",
		"workflows/export.bot": "workflow w:\n",
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// loopAt replaces the entry at p with a symlink to itself: every open or
// stat through it fails ELOOP, an error that is not the entry's absence.
func loopAt(t *testing.T, p string) {
	t.Helper()
	if err := os.Rename(p, p+".moved"); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(p), p); err != nil {
		t.Fatal(err)
	}
}

// A manifest the bundle probe cannot read — an open that fails for another
// reason than the file's absence — is the error of every probe that answers
// for the bundle's main.bot or a sibling entry, never the "not a bundle"
// verdict that compiles a bundle's workflow alone; the wrappers that answer
// without an error keep answering "".
func TestBundleProbe_AnUnreadableManifestIsTheProbesError(t *testing.T) {
	for _, marker := range []string{ManifestFile, ManifestFileAlt} {
		t.Run(marker, func(t *testing.T) {
			dir := probedBundle(t)
			if marker == ManifestFileAlt {
				// The only manifest is the .yml one: a manifest.yaml that
				// marks decides the claim before the .yml is probed.
				if err := os.Rename(filepath.Join(dir, ManifestFile), filepath.Join(dir, "manifest.moved")); err != nil {
					t.Fatal(err)
				}
			}
			loopAt(t, filepath.Join(dir, marker))
			main := filepath.Join(dir, MainBotFile)
			if b, err := OpenForWorkflow(main); b != nil || !errors.Is(err, syscall.ELOOP) {
				t.Errorf("OpenForWorkflow main.bot = (%v, %v), want the probe's ELOOP", b, err)
			}
			for name, probe := range map[string]func() (string, error){
				"ProbeDirForMainBot": func() (string, error) { return ProbeDirForMainBot(main) },
				"ProbeDirForEntry":   func() (string, error) { return ProbeDirForEntry(filepath.Join(dir, "extend.bot")) },
			} {
				if got, err := probe(); got != "" || !errors.Is(err, syscall.ELOOP) {
					t.Errorf("%s = (%q, %v), want the probe's ELOOP", name, got, err)
				}
			}
			if got := DirForMainBot(main); got != "" {
				t.Errorf("DirForMainBot = %q, want \"\" for a directory it cannot decide", got)
			}
			if claimed, _, reason := DirClaim(dir); claimed || !strings.Contains(reason, syscall.ELOOP.Error()) {
				t.Errorf("DirClaim = (%v, %q), want unclaimed with the probe's error as its reason", claimed, reason)
			}
		})
	}
}

// A skills/ or presets/ marker whose stat fails for another reason than its
// absence does not outweigh a marker that claims the directory: a valid
// manifest beside it still makes a bundle on every surface — discovery's
// DirClaim included, which would otherwise list the bundle's workflows/ and
// plugins/ as loose bots — and the openers then hand the stat's error up
// from the bundle's layout. With no other marker, the unprobed one is the
// probes' error.
func TestBundleProbe_AClaimingMarkerOutweighsOneThatCannotBeProbed(t *testing.T) {
	for _, marker := range []string{DirSkills, DirPresets} {
		t.Run(marker+" beside a valid manifest", func(t *testing.T) {
			dir := probedBundle(t)
			loopAt(t, filepath.Join(dir, marker))
			main := filepath.Join(dir, MainBotFile)
			export := filepath.Join(dir, "workflows", "export.bot")
			if claimed, openable, reason := DirClaim(dir); !claimed || !openable {
				t.Errorf("DirClaim = (%v, %v, %q), want claimed and openable by its manifest", claimed, openable, reason)
			}
			for name, probe := range map[string]func() (string, error){
				"ProbeDirForMainBot": func() (string, error) { return ProbeDirForMainBot(main) },
				"ProbeDirForEntry":   func() (string, error) { return ProbeDirForEntry(filepath.Join(dir, "extend.bot")) },
			} {
				if got, err := probe(); got != dir || err != nil {
					t.Errorf("%s = (%q, %v), want (%q, nil)", name, got, err, dir)
				}
			}
			for name, open := range map[string]func() (*Bundle, error){
				"OpenForWorkflow main.bot":         func() (*Bundle, error) { return OpenForWorkflow(main) },
				"OpenForWorkflow export":           func() (*Bundle, error) { return OpenForWorkflow(export) },
				"OpenForWorkflowHandedOver export": func() (*Bundle, error) { return OpenForWorkflowHandedOver(export) },
			} {
				if b, err := open(); b != nil || !errors.Is(err, syscall.ELOOP) {
					t.Errorf("%s = (%v, %v), want the layout stat's ELOOP", name, b, err)
				}
			}
		})
		t.Run(marker+" alone", func(t *testing.T) {
			dir := probedBundle(t)
			if err := os.Remove(filepath.Join(dir, ManifestFile)); err != nil {
				t.Fatal(err)
			}
			loopAt(t, filepath.Join(dir, marker))
			main := filepath.Join(dir, MainBotFile)
			if got, err := ProbeDirForMainBot(main); got != "" || !errors.Is(err, syscall.ELOOP) {
				t.Errorf("ProbeDirForMainBot = (%q, %v), want the probe's ELOOP", got, err)
			}
			if b, err := OpenForWorkflow(main); b != nil || !errors.Is(err, syscall.ELOOP) {
				t.Errorf("OpenForWorkflow main.bot = (%v, %v), want the probe's ELOOP", b, err)
			}
			if claimed, _, reason := DirClaim(dir); claimed || !strings.Contains(reason, syscall.ELOOP.Error()) {
				t.Errorf("DirClaim = (%v, %q), want unclaimed with the probe's error as its reason", claimed, reason)
			}
		})
	}
}

// The walk up from a workflow file reads a permission or a symlink loop met
// at an ANCESTOR's main.bot or marker as that directory being nobody's
// bundle, and climbs on: such a file may be another user's (a shared /tmp),
// and the loose workflows below it stay loose. The file's own directory
// still hands the same error up — a main.bot beside a manifest it cannot
// read is refused, never compiled alone.
func TestOwningDir_AnAncestorsPermissionOrLoopIsNoBundle(t *testing.T) {
	type tree struct{ shared, deep, ownMain string }
	build := func(t *testing.T) tree {
		t.Helper()
		shared := filepath.Join(t.TempDir(), "shared")
		deep := filepath.Join(shared, "me", "proj", "x.bot")
		for _, p := range []string{filepath.Join(shared, MainBotFile), deep} {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("workflow w:\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(shared, ManifestFile), []byte("name: shared\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return tree{shared: shared, deep: deep, ownMain: filepath.Join(shared, MainBotFile)}
	}
	for _, tc := range []struct {
		name    string
		errno   syscall.Errno
		root    bool
		prepare func(t *testing.T, tr tree)
	}{
		{"manifest without read permission", syscall.EACCES, false, func(t *testing.T, tr tree) {
			if err := os.Chmod(filepath.Join(tr.shared, ManifestFile), 0); err != nil {
				t.Fatal(err)
			}
		}},
		{"manifest in a symlink loop", syscall.ELOOP, true, func(t *testing.T, tr tree) {
			loopAt(t, filepath.Join(tr.shared, ManifestFile))
		}},
		{"main.bot in a symlink loop", syscall.ELOOP, true, func(t *testing.T, tr tree) {
			loopAt(t, tr.ownMain)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.root && os.Geteuid() == 0 {
				t.Skip("root reads a file of mode 0")
			}
			tr := build(t)
			tc.prepare(t, tr)
			if b, err := OpenForWorkflow(tr.deep); b != nil || err != nil {
				t.Errorf("OpenForWorkflow of a loose file below = (%v, %v), want (nil, nil)", b, err)
			}
			if got := OwningDir(tr.deep); got != "" {
				t.Errorf("OwningDir of a loose file below = %q, want \"\"", got)
			}
			if tc.name == "main.bot in a symlink loop" {
				return
			}
			if b, err := OpenForWorkflow(tr.ownMain); b != nil || !errors.Is(err, tc.errno) {
				t.Errorf("OpenForWorkflow of the main.bot beside it = (%v, %v), want the probe's %v", b, err, tc.errno)
			}
		})
	}
}

// A manifest.yaml that is no regular file answers "is not a regular file"
// even when its open fails — a socket (ENXIO), a symlink to a directory the
// caller cannot read (EACCES): neither can ever be a manifest, so the
// main.bot beside it opens loose, as beside a fifo.
func TestManifestVerdict_ANonRegularFileWhoseOpenFailsIsNotAManifest(t *testing.T) {
	for _, tc := range []struct {
		name    string
		root    bool
		prepare func(t *testing.T, manifest string)
	}{
		{"socket", true, func(t *testing.T, manifest string) {
			if err := syscall.Mknod(manifest, syscall.S_IFSOCK|0o644, 0); err != nil {
				t.Fatalf("mknod a socket: %v", err)
			}
			if _, err := os.Open(manifest); !errors.Is(err, syscall.ENXIO) {
				t.Fatalf("precondition: opening a socket = %v, want ENXIO", err)
			}
		}},
		{"symlink to an unreadable directory", false, func(t *testing.T, manifest string) {
			target := filepath.Join(filepath.Dir(manifest), "locked")
			if err := os.Mkdir(target, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(target, 0o755) })
			if err := os.Symlink("locked", manifest); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Open(manifest); !errors.Is(err, syscall.EACCES) {
				t.Fatalf("precondition: opening it = %v, want EACCES", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.root && os.Geteuid() == 0 {
				t.Skip("root opens a directory of mode 0")
			}
			dir := t.TempDir()
			main := filepath.Join(dir, MainBotFile)
			if err := os.WriteFile(main, []byte("workflow w:\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			tc.prepare(t, filepath.Join(dir, ManifestFile))
			if b, err := OpenForWorkflow(main); b != nil || err != nil {
				t.Errorf("OpenForWorkflow = (%v, %v), want (nil, nil)", b, err)
			}
			if claimed, _, reason := DirClaim(dir); claimed || reason != ManifestFile+" is not a regular file" {
				t.Errorf("DirClaim = (%v, %q), want unclaimed, %q", claimed, reason, ManifestFile+" is not a regular file")
			}
		})
	}
}

// A layout directory whose stat fails for another reason than its absence
// is the open's error: read as absent, its prompts or skills would vanish
// from the run without a word.
func TestOpenDir_ALayoutDirectoryThatCannotBeStattedIsTheOpensError(t *testing.T) {
	for _, layout := range LayoutDirs {
		t.Run(layout, func(t *testing.T) {
			dir := probedBundle(t)
			loopAt(t, filepath.Join(dir, layout))
			b, err := OpenDir(dir)
			if b != nil || !errors.Is(err, syscall.ELOOP) {
				t.Fatalf("OpenDir = (%+v, %v), want the stat's ELOOP", b, err)
			}
			if p := filepath.Join(dir, layout); strings.Count(err.Error(), p) != 1 {
				t.Fatalf("OpenDir's error %q names %s %d times, want once", err, p, strings.Count(err.Error(), p))
			}
		})
	}
}

// Absence still answers "not a bundle", unchanged: no marker at all, a
// manifest that is a dangling symlink (ENOENT), and a draft path whose
// "directory" is a file (ENOTDIR) — a loose workflow, (nil, nil).
func TestBundleProbe_AbsenceIsNoBundle(t *testing.T) {
	loose := t.TempDir()
	looseMain := filepath.Join(loose, MainBotFile)
	if err := os.WriteFile(looseMain, []byte("workflow w:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dangling := t.TempDir()
	danglingMain := filepath.Join(dangling, MainBotFile)
	if err := os.WriteFile(danglingMain, []byte("workflow w:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nowhere.yaml", filepath.Join(dangling, ManifestFile)); err != nil {
		t.Fatal(err)
	}
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"no marker":                  looseMain,
		"dangling manifest symlink":  danglingMain,
		"a file as the draft's dir":  filepath.Join(notDir, MainBotFile),
		"a file as the export's dir": filepath.Join(notDir, "x.bot"),
	} {
		t.Run(name, func(t *testing.T) {
			if b, err := OpenForWorkflow(path); b != nil || err != nil {
				t.Errorf("OpenForWorkflow = (%v, %v), want (nil, nil)", b, err)
			}
			if got, err := ProbeDirForMainBot(path); got != "" || err != nil {
				t.Errorf("ProbeDirForMainBot = (%q, %v), want (\"\", nil)", got, err)
			}
			if got, err := ProbeDirForEntry(path); got != "" || err != nil {
				t.Errorf("ProbeDirForEntry = (%q, %v), want (\"\", nil)", got, err)
			}
		})
	}
}
