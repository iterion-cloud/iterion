package proc

import (
	"os"
	"path/filepath"
	goruntime "runtime"
	"testing"
)

// TestLocateIterionBinary_AbsolutisesARelativeITERIONBIN pins the one
// absolute form every consumer of the resolver relies on: a relative
// ITERION_BIN is stat'd against the engine's cwd, but the path travels to
// subprocesses running with a DIFFERENT cwd (a tool node's workDir, an
// MCP server, a bind-mount source) where a relative path resolves
// elsewhere or nowhere — silently. A shim symlinked to it would dangle
// with the staging reporting success.
//
// Mutation seen red: drop LocateIterionBinary's filepath.Abs tail — the
// resolver returns the bare relative name.
func TestLocateIterionBinary_AbsolutisesARelativeITERIONBIN(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "iterion")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("ITERION_BIN", "iterion") // relative, exists, executable

	got := LocateIterionBinary()
	if !filepath.IsAbs(got) {
		t.Fatalf("LocateIterionBinary() = %q, want an absolute path", got)
	}
	if got != bin {
		t.Fatalf("LocateIterionBinary() = %q, want %q", got, bin)
	}
}

// The fixed install-path tier is injectable: a pinned tier is the one the
// lookup consults, and the restore hands the decision back to the host.
func TestSetInstallPathCandidatesPinsTheFixedTier(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "iterion")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ITERION_BIN", "")
	t.Setenv("HOME", t.TempDir())

	restore := SetInstallPathCandidates(func() []string { return []string{fake} })
	defer restore()
	if got := LocateIterionBinary(); got != fake {
		t.Fatalf("LocateIterionBinary() = %q, want the pinned tier candidate %q", got, fake)
	}

	restore()
	if got := LocateIterionBinary(); got == fake {
		t.Fatal("the pinned candidate survived the restore")
	}
}

// ITERION_BIN keeps its precedence over the fixed tier: the operator's
// escape hatch wins without touching the injected candidates.
func TestInstallTierYieldsToTheEnvOverride(t *testing.T) {
	dir := t.TempDir()
	pinned := filepath.Join(dir, "pinned-iterion")
	envBin := filepath.Join(dir, "env-iterion")
	for _, p := range []string{pinned, envBin} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("ITERION_BIN", envBin)
	t.Setenv("HOME", t.TempDir())

	restore := SetInstallPathCandidates(func() []string { return []string{pinned} })
	defer restore()
	if got := LocateIterionBinary(); got != envBin {
		t.Fatalf("LocateIterionBinary() = %q, want the ITERION_BIN override %q", got, envBin)
	}
}

// isExecutableFileOn decides, per platform, which file the resolver hands to a
// subprocess spawn. Windows reports no permission bits, so there the extension
// decides — and only a binary image (.exe, .com) qualifies, whatever PATHEXT
// lists: a .bat or .cmd runs through cmd.exe, which re-parses the MCP or studio
// client's arguments by its own quoting rules. Linux and darwin read the
// execute bits.
//
// Mutations seen red: the Windows branch replaced by the permission-bit test
// (the .exe/.EXE/.com rows read false, the 0755 .bat and .cmd rows true); ".cmd"
// added to windowsBinaryImageExtensions (the .cmd rows read true).
func TestIsExecutableFileOn(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, mode os.FileMode) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("stub\n"), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil { // umask-proof
			t.Fatal(err)
		}
		return p
	}
	exe := write("iterion.exe", 0o644)
	exeUpper := write("upper.EXE", 0o644)
	com := write("iterion.com", 0o644)
	bat := write("iterion.bat", 0o755)
	cmd := write("iterion.cmd", 0o755)
	cmdUpper := write("upper.CMD", 0o755)
	bare := write("iterion", 0o755)
	plain := write("iterion-plain", 0o644)
	folder := filepath.Join(dir, "folder.exe")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing.exe")

	for _, tc := range []struct {
		goos, pathext, path string
		want                bool
	}{
		// Windows, default PATHEXT (.COM;.EXE;.BAT;.CMD): binary images only.
		{"windows", "", exe, true},
		{"windows", "", exeUpper, true},
		{"windows", "", com, true},
		{"windows", "", bat, false},
		{"windows", "", cmd, false},
		{"windows", "", cmdUpper, false},
		{"windows", "", bare, false},
		{"windows", "", folder, false},
		{"windows", "", missing, false},
		// A custom PATHEXT is honoured, and still limited to .exe/.com.
		{"windows", ".EXE", exe, true},
		{"windows", ".EXE", com, false},
		{"windows", "exe;.Com", com, true},
		{"windows", ".CMD;.BAT", cmd, false},
		{"windows", ".CMD;.BAT", bat, false},
		{"windows", ".CMD;.EXE", cmdUpper, false},
		{"windows", ".CMD;.EXE", exe, true},
		// Linux and darwin: the execute bits decide, the extension does not.
		{"linux", "", bare, true},
		{"linux", "", cmd, true},
		{"linux", "", exe, false},
		{"linux", "", plain, false},
		{"linux", "", folder, false},
		{"linux", "", missing, false},
		{"darwin", "", bare, true},
		{"darwin", "", exe, false},
		{"darwin", "", folder, false},
	} {
		if tc.goos != "windows" && goruntime.GOOS == "windows" {
			continue // this host reports no execute bits to read
		}
		got := isExecutableFileOn(tc.goos, tc.pathext, tc.path)
		if got != tc.want {
			t.Errorf("isExecutableFileOn(%q, %q, %s) = %v, want %v", tc.goos, tc.pathext, filepath.Base(tc.path), got, tc.want)
		}
	}
}
