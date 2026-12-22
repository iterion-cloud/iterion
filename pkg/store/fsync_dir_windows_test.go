//go:build windows

package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestExtendedLengthPath(t *testing.T) {
	deep := strings.Repeat(`d\`, 130) + "leaf"
	long := `C:\` + deep
	for _, tc := range []struct{ in, want string }{
		{`C:\short\dir`, `C:\short\dir`},
		{long, `\\?\` + long},
		{`C:/` + strings.ReplaceAll(deep, `\`, "/"), `\\?\` + long},
		{`\\server\share\` + deep, `\\?\UNC\server\share\` + deep},
		// Already extended or a device path: os passes these through, so must we.
		{`\\?\` + long, `\\?\` + long},
		{`//?/` + long, `//?/` + long},
		{`\??\` + long, `\??\` + long},
		{`\\.\` + long, `\\.\` + long},
		{`//./` + long, `//./` + long},
	} {
		if got := extendedLengthPath(tc.in); got != tc.want {
			t.Errorf("extendedLengthPath(%.40q…) = %.60q…, want %.60q…", tc.in, got, tc.want)
		}
	}
}

// chdirToLength makes the working directory a fresh directory of exactly n
// bytes under the test's temp dir, skipping when that dir is too long.
func chdirToLength(t *testing.T, n int) string {
	t.Helper()
	base := t.TempDir()
	pad := n - len(base) - 1
	if pad < 1 {
		t.Skipf("temp dir is %d bytes, no room for a %d-byte working directory", len(base), n)
	}
	cwd := filepath.Join(base, strings.Repeat("c", pad))
	if len(cwd) != n {
		t.Fatalf("working directory is %d bytes, want %d", len(cwd), n)
	}
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	return cwd
}

// A short relative name is long once resolved against a deep working
// directory: os measures the absolute path, and so must fsyncDir. The
// lengths are literal, not derived from windowsMaxDirPath, so they pin the
// threshold through the real filepath.Abs: Abs("rel") is the working
// directory plus 4 bytes, 248 (prefixed) under 244 bytes and 247 (left
// alone) under 243.
func TestExtendedLengthPath_MeasuresARelativePathFromTheWorkingDirectory(t *testing.T) {
	t.Run("absolute 248 bytes", func(t *testing.T) {
		cwd := chdirToLength(t, 244)
		if got, want := extendedLengthPath("rel"), `\\?\`+filepath.Join(cwd, "rel"); got != want {
			t.Fatalf("extendedLengthPath(%q) under a %d-byte cwd = %.60q…, want %.60q…", "rel", len(cwd), got, want)
		}
	})
	t.Run("absolute 247 bytes", func(t *testing.T) {
		cwd := chdirToLength(t, 243)
		if got := extendedLengthPath("rel"); got != "rel" {
			t.Fatalf("extendedLengthPath(%q) under a %d-byte cwd = %.60q…, want it unchanged", "rel", len(cwd), got)
		}
	})
}

// Under a working directory in \\?\ form, filepath.Abs returns a \\?\
// path: both openers must hand it over as is, never wrapped into
// \\?\UNC\?\…, and the sync must reach the directory.
func TestWindowsOpeners_KeepAnExtendedWorkingDirectory(t *testing.T) {
	cwd := chdirToLength(t, 244)
	t.Chdir(`\\?\` + cwd)
	want := `\\?\` + filepath.Join(cwd, "rel")
	if got := extendedLengthPath("rel"); got != want {
		t.Errorf("extendedLengthPath(%q) under an extended cwd = %.60q…, want %.60q…", "rel", got, want)
	}
	if got, err := streamWindowsReadPath("rel"); err != nil || got != want {
		t.Errorf("streamWindowsReadPath(%q) under an extended cwd = %.60q…, %v; want %.60q…, nil", "rel", got, err, want)
	}
	if err := os.Mkdir("rel", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := SyncDir("rel"); err != nil {
		t.Fatalf("SyncDir(%q) under an extended cwd = %v, want nil", "rel", err)
	}
}

// The stream opener passes an extended or device path through on its
// prefix alone, whichever separator it is written with.
func TestStreamWindowsReadPath_KeepsPrefixedPaths(t *testing.T) {
	for _, p := range []string{`\\?\C:\x`, `//?/C:/x`, `\??\C:\x`, `\\.\X`, `//./X`} {
		if got, err := streamWindowsReadPath(p); err != nil || got != p {
			t.Errorf("streamWindowsReadPath(%q) = %q, %v; want it unchanged, nil", p, got, err)
		}
	}
}

// A directory deeper than MAX_PATH syncs like any other: the os package
// writes into it through \\?\ paths, so fsyncDir must reach it too. (On a
// host with long paths enabled this passes either way; the table above is
// what pins the prefix.)
func TestSyncDir_SyncsADirectoryDeeperThanMaxPath(t *testing.T) {
	dir := t.TempDir()
	for len(dir) < 300 {
		dir = filepath.Join(dir, strings.Repeat("d", 40))
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(filepath.Join(dir, "run.json"), []byte("{}"), 0o600); err != nil {
		t.Fatalf("WriteFileAtomic under a %d-char directory = %v, want nil", len(dir), err)
	}
}

// objectAttributesLength is unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{}) on the
// GOARCH this compiles for: when they differ the index below is out of range
// (or the difference overflows uintptr) and the package's tests do not build.
var _ = [1]struct{}{}[unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})-objectAttributesLength]

// openRetainedTestRoot opens dir as an os.Root closed before t's temp dirs
// are removed.
func openRetainedTestRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Errorf("close root %s: %v", dir, err)
		}
	})
	return r
}

// A retained payload root flushes through a handle that can: the handle
// os.Root opens for "." is read-only, and FlushFileBuffers refuses it with
// ERROR_ACCESS_DENIED.
func TestSyncRunPayloadRoot_FlushesARetainedRoot(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "entry"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syncRunPayloadRoot(openRetainedTestRoot(t, dir)); err != nil {
		t.Fatalf("syncRunPayloadRoot on a retained root = %v, want nil", err)
	}
}

// The run-files grant widens and flushes the directory it retains through
// that retained root, the payload view naming "." as
// openRunPayloadDirectory leaves it.
func TestGrantRunFilesDirectory_FlushesTheRetainedDirectory(t *testing.T) {
	p := &runPayloadFile{root: openRetainedTestRoot(t, t.TempDir()), name: ".", strict: true}
	if err := grantRunFilesDirectory(context.Background(), p); err != nil {
		t.Fatalf("grantRunFilesDirectory on a retained directory = %v, want nil", err)
	}
}

// fileInternalInformation is NtQueryInformationFile's FileInternalInformation
// class: the file's 64-bit index on its volume. It needs no access right, so
// it reads the index of the flush handle, which holds FILE_WRITE_DATA alone
// (File.Stat needs FILE_READ_ATTRIBUTES).
const fileInternalInformation = 6

func fileIndexOf(t *testing.T, h windows.Handle) int64 {
	t.Helper()
	var index int64
	if err := windows.NtQueryInformationFile(h, &windows.IO_STATUS_BLOCK{}, (*byte)(unsafe.Pointer(&index)), uint32(unsafe.Sizeof(index)), fileInternalInformation); err != nil {
		t.Fatalf("query the file index: %v", err)
	}
	return index
}

func fileIndexAt(t *testing.T, path string) int64 {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer windows.CloseHandle(h)
	return fileIndexOf(t, h)
}

// The flush handle is the directory the caller holds, wherever it now lives:
// it is opened relative to the held handle, never by name, so a directory
// renamed away and replaced under its old name keeps receiving the flush and
// the replacement never does.
func TestReopenDirForSync_FollowsTheHeldDirectoryAcrossARename(t *testing.T) {
	base := t.TempDir()
	parent := openRetainedTestRoot(t, base)
	if err := parent.Mkdir("a", 0o700); err != nil {
		t.Fatal(err)
	}
	// A root opened through another root shares delete, as every retained
	// incarnation root does, so the directory it holds can be renamed.
	held, err := parent.OpenRoot("a")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	original, moved := filepath.Join(base, "a"), filepath.Join(base, "b")
	if err := os.Rename(original, moved); err != nil {
		t.Fatalf("rename the held directory: %v", err)
	}
	if err := os.Mkdir(original, 0o700); err != nil {
		t.Fatal(err)
	}
	movedIndex, replacementIndex := fileIndexAt(t, moved), fileIndexAt(t, original)
	if movedIndex == replacementIndex {
		t.Fatalf("%s and its replacement %s share the file index %d", moved, original, movedIndex)
	}
	f, err := held.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h, err := reopenDirForSync(f)
	if err != nil {
		t.Fatalf("reopenDirForSync on the held directory = %v, want a handle", err)
	}
	got := fileIndexOf(t, h)
	if err := windows.CloseHandle(h); err != nil {
		t.Fatal(err)
	}
	if got != movedIndex {
		t.Errorf("the flush handle holds file %d, want the held directory %d now at %s (its replacement is %d)", got, movedIndex, moved, replacementIndex)
	}
	if err := syncOpenDirStrict(f); err != nil {
		t.Fatalf("syncOpenDirStrict on the renamed held directory = %v, want nil", err)
	}
}
