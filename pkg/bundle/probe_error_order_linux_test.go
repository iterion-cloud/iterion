//go:build linux

package bundle

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// procSelfMem reads back EIO at offset 0: a manifest.yaml symlinked to it
// meets a transient errno on every read, deterministically.
const procSelfMem = "/proc/self/mem"

// eioManifest swaps dir's manifest for a symlink to procSelfMem.
func eioManifest(t *testing.T, dir string) {
	t.Helper()
	m := filepath.Join(dir, ManifestFile)
	if err := os.Rename(m, m+".real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(procSelfMem, m); err != nil {
		t.Fatal(err)
	}
}

func requireProcSelfMemEIO(t *testing.T) {
	t.Helper()
	if _, err := os.ReadFile(procSelfMem); !errors.Is(err, syscall.EIO) {
		t.Skipf("reading %s gives %v here, not EIO: no deterministic transient errno to inject", procSelfMem, err)
	}
}

// A skills/ or presets/ loop (foreign, met first in dirMarkers order) beside
// a manifest whose read meets a transient EIO: the bundle's main.bot and its
// workflows/ export both answer the EIO, so a subbot refusal stays untyped
// and is retried, rather than the loop's ELOOP or a "not a bundle" verdict
// that compiles the export alone.
func TestBundleProbe_ATransientManifestErrorOutweighsAForeignMarker(t *testing.T) {
	requireProcSelfMemEIO(t)
	for _, marker := range []string{DirSkills, DirPresets} {
		t.Run(marker, func(t *testing.T) {
			dir := probedBundle(t)
			loopAt(t, filepath.Join(dir, marker))
			eioManifest(t, dir)
			for _, entry := range []string{MainBotFile, filepath.Join("workflows", "export.bot")} {
				b, err := OpenForWorkflow(filepath.Join(dir, entry))
				if b != nil || !errors.Is(err, syscall.EIO) {
					t.Fatalf("OpenForWorkflow(%s) beside a %s loop and an EIO manifest = (%v, %v), want the manifest's EIO", entry, marker, dirOf(b), err)
				}
			}
		})
	}
}

// The same bundle nested in an outer one: its export never opens as the
// outer bundle's. The walk stops at the directory whose manifest met the
// transient errno and answers it.
func TestOwningDir_ATransientManifestErrorStopsTheClimb(t *testing.T) {
	requireProcSelfMemEIO(t)
	outer := t.TempDir()
	if err := os.WriteFile(filepath.Join(outer, MainBotFile), []byte("workflow w:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(outer, DirSkills), 0o755); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(outer, "kid")
	if err := os.Rename(probedBundle(t), dir); err != nil {
		t.Fatal(err)
	}
	loopAt(t, filepath.Join(dir, DirSkills))
	eioManifest(t, dir)
	b, err := OpenForWorkflow(filepath.Join(dir, "workflows", "export.bot"))
	if b != nil || !errors.Is(err, syscall.EIO) {
		t.Fatalf("OpenForWorkflow(kid/workflows/export.bot) inside an outer bundle = (%v, %v), want kid's EIO, never the outer bundle %s", dirOf(b), err, outer)
	}
}

// longTargetAt makes p a symlink to a path whose single component is longer
// than NAME_MAX: every stat through it fails ENAMETOOLONG, an error that is
// neither an absence nor foreign.
func longTargetAt(t *testing.T, p string) {
	t.Helper()
	if err := os.Symlink("/"+strings.Repeat("a", 300), p); err != nil {
		t.Fatal(err)
	}
}

// manifestlessBundle is probedBundle without its manifest: the markers that
// remain decide.
func manifestlessBundle(t *testing.T, dir string) {
	t.Helper()
	if err := os.Rename(filepath.Join(dir, ManifestFile), filepath.Join(dir, "manifest.moved")); err != nil {
		t.Fatal(err)
	}
	loopAt(t, filepath.Join(dir, DirSkills))
	longTargetAt(t, filepath.Join(dir, DirPresets))
}

// The skills/presets branch ranks its errors as the manifest branch does: a
// presets/ stat that fails ENAMETOOLONG outweighs the skills/ loop met
// before it, at the directory itself and on the climb from an export, which
// never opens as an outer bundle's.
func TestBundleProbe_ANonForeignMarkerErrorOutweighsAnEarlierLoop(t *testing.T) {
	dir := probedBundle(t)
	manifestlessBundle(t, dir)
	if _, err := ProbeDirForMainBot(filepath.Join(dir, MainBotFile)); !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Fatalf("ProbeDirForMainBot beside a skills/ loop and a presets/ ENAMETOOLONG = %v, want the presets' ENAMETOOLONG", err)
	}

	outer := t.TempDir()
	if err := os.WriteFile(filepath.Join(outer, MainBotFile), []byte("workflow w:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(outer, DirSkills), 0o755); err != nil {
		t.Fatal(err)
	}
	kid := filepath.Join(outer, "kid")
	if err := os.Rename(probedBundle(t), kid); err != nil {
		t.Fatal(err)
	}
	manifestlessBundle(t, kid)
	b, err := OpenForWorkflow(filepath.Join(kid, "workflows", "export.bot"))
	if b != nil || !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Fatalf("OpenForWorkflow(kid/workflows/export.bot) inside an outer bundle = (%v, %v), want kid's ENAMETOOLONG, never the outer bundle %s", dirOf(b), err, outer)
	}
}

func dirOf(b *Bundle) string {
	if b == nil {
		return "<nil>"
	}
	return b.Dir
}
