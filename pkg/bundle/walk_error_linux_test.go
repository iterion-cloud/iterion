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

// The walk from a workflow file to its bundle names the directory it met
// its error at (*WalkError): the ancestor whose probe cannot answer, the
// ancestor whose bundle does not open, or the file's own directory — the
// directory a client boundary cuts the server's layout at. The text and
// the chain stay the error's own: the walk keeps the absolute names.
func TestOpenForWorkflow_AWalkErrorNamesTheDirectoryItWasMetAt(t *testing.T) {
	requireProcSelfMemEIO(t)
	for _, row := range []struct {
		name  string
		entry string
		arm   func(t *testing.T, dir string)
		at    func(dir string) string
		errno syscall.Errno
	}{
		{
			name:  "an ancestor's manifest read meets EIO",
			entry: "workflows/export.bot",
			arm:   eioManifest,
			at:    func(dir string) string { return dir },
			errno: syscall.EIO,
		},
		{
			name:  "an ancestor's main.bot stat names too long a target",
			entry: "workflows/export.bot",
			arm: func(t *testing.T, dir string) {
				main := filepath.Join(dir, MainBotFile)
				if err := os.Remove(main); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("/"+strings.Repeat("a", 300), main); err != nil {
					t.Fatal(err)
				}
			},
			at:    func(dir string) string { return dir },
			errno: syscall.ENAMETOOLONG,
		},
		{
			name:  "an ancestor's bundle does not open",
			entry: "workflows/export.bot",
			arm: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, ManifestFile), []byte("schema_version: 99\nname: [broken\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			at: func(dir string) string { return dir },
		},
		{
			name:  "the file's own directory",
			entry: "workflows/export.bot",
			arm: func(t *testing.T, dir string) {
				if err := os.Symlink("/"+strings.Repeat("a", 300), filepath.Join(dir, "workflows", MainBotFile)); err != nil {
					t.Fatal(err)
				}
			},
			at:    func(dir string) string { return filepath.Join(dir, "workflows") },
			errno: syscall.ENAMETOOLONG,
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			dir := probedBundle(t)
			row.arm(t, dir)
			b, err := OpenForWorkflow(filepath.Join(dir, filepath.FromSlash(row.entry)))
			if b != nil || err == nil {
				t.Fatalf("the fixture no longer arms the case: OpenForWorkflow = (%v, %v)", dirOf(b), err)
			}
			var walk *WalkError
			if !errors.As(err, &walk) {
				t.Fatalf("the walk's error carries no directory: %v", err)
			}
			if want := row.at(dir); walk.Dir != want {
				t.Errorf("the walk's error names %s, want %s: %v", walk.Dir, want, err)
			}
			if !strings.Contains(err.Error(), dir) {
				t.Errorf("the walk's error no longer names its absolute path %s: %v", dir, err)
			}
			if row.errno != 0 && !errors.Is(err, row.errno) {
				t.Errorf("the walk's error lost %v from its chain: %v", row.errno, err)
			}
		})
	}
}
