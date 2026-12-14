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

// A marker the bundle probe cannot read — an open or a stat that fails for
// another reason than the entry's absence — is the error of every opener
// and every probe that answers for a workflow path, never the "not a
// bundle" verdict that compiles a bundle's workflow alone; the wrappers
// that answer without an error keep answering "".
func TestBundleProbe_AnErrorOtherThanAbsenceIsTheProbesError(t *testing.T) {
	for _, marker := range []string{ManifestFile, ManifestFileAlt, DirSkills, DirPresets} {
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
			export := filepath.Join(dir, "workflows", "export.bot")
			for name, open := range map[string]func() (*Bundle, error){
				"OpenForWorkflow main.bot":         func() (*Bundle, error) { return OpenForWorkflow(main) },
				"OpenForWorkflow export":           func() (*Bundle, error) { return OpenForWorkflow(export) },
				"OpenForWorkflowHandedOver export": func() (*Bundle, error) { return OpenForWorkflowHandedOver(export) },
			} {
				if b, err := open(); b != nil || !errors.Is(err, syscall.ELOOP) {
					t.Errorf("%s = (%v, %v), want the probe's ELOOP", name, b, err)
				}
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

// A layout directory whose stat fails for another reason than its absence
// is the open's error: read as absent, its prompts or skills would vanish
// from the run without a word.
func TestOpenDir_ALayoutDirectoryThatCannotBeStattedIsTheOpensError(t *testing.T) {
	for _, layout := range LayoutDirs {
		t.Run(layout, func(t *testing.T) {
			dir := probedBundle(t)
			loopAt(t, filepath.Join(dir, layout))
			if b, err := OpenDir(dir); b != nil || !errors.Is(err, syscall.ELOOP) {
				t.Fatalf("OpenDir = (%+v, %v), want the stat's ELOOP", b, err)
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
