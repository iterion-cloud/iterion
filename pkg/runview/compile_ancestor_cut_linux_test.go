//go:build linux

package runview

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// tooLongTarget is a symlink target whose one component exceeds NAME_MAX:
// a stat through the link meets ENAMETOOLONG, an error the bundle walk
// stops on at any level (it is no permission and no loop).
var tooLongTarget = "/" + strings.Repeat("a", 300)

// ancestorBundleChild writes a bundle at <root>/bots/x — a main.bot and a
// workflows/ export at depth sub — arms it with arm, and returns the
// temporary root, the bundle directory and the export's path.
func ancestorBundleChild(t *testing.T, sub string, arm func(t *testing.T, dir string)) (root, dir, child string) {
	t.Helper()
	root = t.TempDir()
	dir = filepath.Join(root, "bots", "x")
	writeFile(t, dir, "main.bot", "workflow x:\n  entry: done\n")
	child = filepath.Join(dir, filepath.FromSlash(sub), "child.bot")
	if err := os.MkdirAll(filepath.Dir(child), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(child, []byte("workflow child:\n  entry: done\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	arm(t, dir)
	return root, dir, child
}

func symlinkIn(t *testing.T, dir, name, target string) {
	t.Helper()
	if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
}

// A launch of a workflows/ export whose bundle walk fails at an ANCESTOR
// of the export's directory — a probe the walk cannot answer there, or the
// open of the bundle it found there — names what it met relative to the
// launched file, never by the server's absolute path (#1970, #4280): the
// run console answers the refusal verbatim. The errno words stay in the
// text after a path-like name, and the OS error stays in the chain, so a
// transient one still reads as retryable (runtime.SubbotChildRefusal).
// The CLI's opener keeps the absolute names the operator typed.
func TestCompileForLaunchCutsTheBundleWalksAncestorPaths(t *testing.T) {
	if _, err := os.ReadFile(procSelfMem); !errors.Is(err, syscall.EIO) {
		t.Fatalf("precondition: reading %s = %v, want EIO", procSelfMem, err)
	}
	for _, row := range []struct {
		name  string
		sub   string
		arm   func(t *testing.T, dir string)
		want  string
		errno syscall.Errno
	}{
		{
			name: "presets/ in a symlink loop beside a manifest",
			sub:  "workflows",
			arm: func(t *testing.T, dir string) {
				writeFile(t, dir, "manifest.yaml", "name: x\nschema_version: 1\n")
				symlinkIn(t, dir, "presets", "presets")
			},
			want:  "stat ../presets: too many levels of symbolic links",
			errno: syscall.ELOOP,
		},
		{
			name: "presets/ the probe cannot stat",
			sub:  "workflows",
			arm: func(t *testing.T, dir string) {
				symlinkIn(t, dir, "presets", tooLongTarget)
			},
			want:  "bundle: probe presets: stat ../presets: file name too long",
			errno: syscall.ENAMETOOLONG,
		},
		{
			name: "a manifest the walk cannot parse",
			sub:  "workflows",
			arm: func(t *testing.T, dir string) {
				writeFile(t, dir, "manifest.yaml", "schema_version: 99\nname: [broken\n")
			},
			want: "parse manifest ../manifest.yaml",
		},
		{
			name: "a manifest whose read meets EIO",
			sub:  "workflows",
			arm: func(t *testing.T, dir string) {
				symlinkIn(t, dir, "manifest.yaml", procSelfMem)
			},
			want:  "bundle: probe manifest.yaml: read ../manifest.yaml: input/output error",
			errno: syscall.EIO,
		},
		{
			name: "a manifest whose read meets EIO, two levels up",
			sub:  "workflows/deep",
			arm: func(t *testing.T, dir string) {
				symlinkIn(t, dir, "manifest.yaml", procSelfMem)
			},
			want:  "read ../../manifest.yaml: input/output error",
			errno: syscall.EIO,
		},
		{
			name: "a main.bot the walk cannot stat",
			sub:  "workflows",
			arm: func(t *testing.T, dir string) {
				if err := os.Remove(filepath.Join(dir, "main.bot")); err != nil {
					t.Fatal(err)
				}
				symlinkIn(t, dir, "main.bot", tooLongTarget)
			},
			want:  "bundle: probe ../main.bot: stat ../main.bot: file name too long",
			errno: syscall.ENAMETOOLONG,
		},
		{
			name: "an export the open cannot find",
			sub:  "workflows",
			arm: func(t *testing.T, dir string) {
				writeFile(t, dir, "manifest.yaml", "name: x\nschema_version: 1\nexports:\n  workflows:\n    - id: gone\n      path: other/gone.bot\n")
			},
			want:  "stat ../other/gone.bot: no such file or directory",
			errno: syscall.ENOENT,
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			root, dir, child := ancestorBundleChild(t, row.sub, row.arm)
			_, _, _, err := compileForLaunch(child, "", "", "", "", store.RunTrustDefault)
			if err == nil {
				t.Fatal("the fixture no longer arms the case: the launch compiled")
			}
			text := err.Error()
			if strings.Contains(text, root) {
				t.Errorf("the refusal names the server's absolute path %s: %v", root, err)
			}
			if !strings.Contains(text, row.want) {
				t.Errorf("the refusal does not read %q: %v", row.want, err)
			}
			if row.errno != 0 && !errors.Is(err, row.errno) {
				t.Errorf("the refusal lost %v from its chain: %v", row.errno, err)
			}
			if row.errno == syscall.EIO {
				var typed *runtime.RuntimeError
				if ref := runtime.SubbotChildRefusal(`compile child "child.bot"`, err); errors.As(ref, &typed) {
					t.Errorf("a transient errno cut from its path reads as deterministic (%s): %v", typed.Code, ref)
				}
				cut := errors.New(text)
				if ref := runtime.SubbotChildRefusal(`compile child "child.bot"`, cut); errors.As(ref, &typed) {
					t.Errorf("the cut text alone no longer reads as a transient errno (%s): %v", typed.Code, ref)
				}
			}
			if _, cliErr := OpenWorkflowPathBundle(child); cliErr == nil || !strings.Contains(cliErr.Error(), dir) {
				t.Errorf("the CLI's opener no longer names the bundle's absolute path %s: %v", dir, cliErr)
			}
		})
	}
}

// A launch of a workflows/ export whose compile fails on a file of the
// bundle the walk OPENED — a prompt that cannot be read, an include of a
// prompt that is not there — names that file relative to the launched
// file, never by the server's absolute path (#4280): the bundle's
// directory is an ancestor of the export's, which the cut at the export's
// own directory cannot reach. The OS error stays in the chain; the CLI's
// compile keeps the absolute names the operator typed.
func TestCompileForLaunchCutsTheOpenedBundlesPaths(t *testing.T) {
	if _, err := os.ReadFile(procSelfMem); !errors.Is(err, syscall.EIO) {
		t.Fatalf("precondition: reading %s = %v, want EIO", procSelfMem, err)
	}
	const child = "schema out:\n  ok: bool\n\nagent a:\n  model: \"m\"\n  output: out\n  system: helper\n\nworkflow child:\n  entry: a\n  a -> done\n"
	for _, row := range []struct {
		name  string
		arm   func(t *testing.T, dir string)
		want  string
		errno syscall.Errno
	}{
		{
			name: "a prompt including a prompt that is not there",
			arm: func(t *testing.T, dir string) {
				writeFile(t, dir, "prompts/helper.md", "Helper.\n{{include \"gone.md\"}}\n")
			},
			want: `include "gone.md": stat ../prompts/gone.md: no such file or directory`,
		},
		{
			name: "a prompt that is a dangling symlink",
			arm: func(t *testing.T, dir string) {
				writeFile(t, dir, "prompts/helper.md", "Helper.")
				symlinkIn(t, filepath.Join(dir, "prompts"), "promised.md", filepath.Join(dir, "nowhere"))
			},
			want:  "stat ../prompts/promised.md: no such file or directory",
			errno: syscall.ENOENT,
		},
		{
			name: "a prompt whose read meets EIO",
			arm: func(t *testing.T, dir string) {
				writeFile(t, dir, "prompts/helper.md", "Helper.")
				symlinkIn(t, filepath.Join(dir, "prompts"), "eio.md", procSelfMem)
			},
			want:  "read ../prompts/eio.md: input/output error",
			errno: syscall.EIO,
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			root, dir, path := ancestorBundleChild(t, "workflows", func(t *testing.T, dir string) {
				writeFile(t, dir, "manifest.yaml", "name: x\nschema_version: 1\nexports:\n  workflows:\n    - id: child\n      path: workflows/child.bot\n")
				writeFile(t, filepath.Join(dir, "workflows"), "child.bot", child)
				row.arm(t, dir)
			})
			_, _, b, err := compileForLaunch(path, "", "", "", "", store.RunTrustDefault)
			if err == nil {
				t.Fatal("the fixture no longer arms the case: the launch compiled")
			}
			if b == nil || b.Dir != dir {
				t.Fatalf("the launch did not open the export's bundle %s (got %v): %v", dir, b, err)
			}
			text := err.Error()
			if strings.Contains(text, root) {
				t.Errorf("the refusal names the server's absolute path %s: %v", root, err)
			}
			if !strings.Contains(text, row.want) {
				t.Errorf("the refusal does not read %q: %v", row.want, err)
			}
			if row.errno != 0 && !errors.Is(err, row.errno) {
				t.Errorf("the refusal lost %v from its chain: %v", row.errno, err)
			}
			if _, _, _, cliErr := CompileWorkflowPath(path, "", store.RunTrustDefault); cliErr == nil || !strings.Contains(cliErr.Error(), dir) {
				t.Errorf("the CLI's compile no longer names the bundle's absolute path %s: %v", dir, cliErr)
			}
		})
	}
}
