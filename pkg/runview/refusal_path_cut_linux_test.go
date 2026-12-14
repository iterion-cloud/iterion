//go:build linux

package runview

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// linkExportManifest exports the workflow l.bot, a link of the bundle.
const linkExportManifest = "name: x\nschema_version: 1\nexports:\n  workflows:\n    - id: l\n      path: l.bot\n"

// A launch whose bundle holds a link that does not resolve — dangling
// toward a file outside the bundle or inside it, a name too long for the
// system, a loop — names the link the bundle holds, relative to the
// launched file, and the OS error: never what the resolution reached (the
// link's target, the real spelling of a symlinked ancestor of the bundle),
// which is a server path outside the launched unit (#4282). The errno stays
// in the chain.
func TestCompileForLaunchNamesTheLinkNotWhatItResolvesTo(t *testing.T) {
	for _, row := range []struct {
		name string
		// link is the target of <bundle>/l.bot.
		link string
		// symlinkedAncestor puts the bundle under a symlink to its real
		// directory, and launches it through the link.
		symlinkedAncestor bool
		launch            string
		want              string
		errno             syscall.Errno
		hidden            string // a word of the resolved target the refusal must not carry
	}{
		{
			name:   "a link dangling outside the bundle, the main launched",
			link:   "../nowhere.bot",
			launch: "main.bot",
			want:   "eval symlink l.bot: lstat: no such file or directory",
			errno:  syscall.ENOENT,
			hidden: "nowhere",
		},
		{
			name:   "a link dangling outside the bundle, an export launched",
			link:   "../nowhere.bot",
			launch: "workflows/child.bot",
			want:   "eval symlink ../l.bot: lstat: no such file or directory",
			errno:  syscall.ENOENT,
			hidden: "nowhere",
		},
		{
			name:              "a link dangling inside a bundle under a symlinked ancestor",
			link:              "gone.bot",
			symlinkedAncestor: true,
			launch:            "workflows/child.bot",
			want:              "eval symlink ../l.bot: lstat: no such file or directory",
			errno:             syscall.ENOENT,
			hidden:            "real-data",
		},
		{
			name:   "a link to a name too long",
			link:   tooLongTarget,
			launch: "workflows/child.bot",
			want:   "eval symlink ../l.bot: lstat: file name too long",
			errno:  syscall.ENAMETOOLONG,
			hidden: strings.Repeat("a", 40),
		},
		{
			name:   "a link to itself",
			link:   "l.bot",
			launch: "workflows/child.bot",
			want:   "eval symlink ../l.bot: EvalSymlinks: too many links",
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			root := t.TempDir()
			realDir := filepath.Join(root, "real-data", "bots", "x")
			dir := realDir
			if row.symlinkedAncestor {
				if err := os.MkdirAll(realDir, 0o755); err != nil {
					t.Fatal(err)
				}
				symlinkIn(t, root, "srv", "real-data")
				dir = filepath.Join(root, "srv", "bots", "x")
			}
			writeFile(t, dir, "main.bot", "workflow x:\n  entry: done\n")
			writeFile(t, dir, "workflows/child.bot", "workflow child:\n  entry: done\n")
			writeFile(t, dir, "manifest.yaml", linkExportManifest)
			symlinkIn(t, dir, "l.bot", row.link)
			_, _, _, err := compileForLaunch(filepath.Join(dir, filepath.FromSlash(row.launch)), "", "", "", "", store.RunTrustDefault)
			if err == nil {
				t.Fatal("the fixture no longer arms the case: the launch compiled")
			}
			text := err.Error()
			if strings.Contains(text, root) {
				t.Errorf("the refusal names the server's absolute path %s: %v", root, err)
			}
			if row.hidden != "" && strings.Contains(text, row.hidden) {
				t.Errorf("the refusal names what the link resolves to (%q): %v", row.hidden, err)
			}
			if !strings.Contains(text, row.want) {
				t.Errorf("the refusal does not read %q: %v", row.want, err)
			}
			if row.errno != 0 && !errors.Is(err, row.errno) {
				t.Errorf("the refusal lost %v from its chain: %v", row.errno, err)
			}
		})
	}
}

// A subbot child the studio's in-process runner cannot compile — its
// bundle walk meets an error at an ancestor of the child's directory, or
// its bundle holds a link that does not resolve — is refused with the
// child's files named relative to the child, never by the server's absolute
// path: the refusal is the parent's failure on the run console (#4282). A
// transient errno keeps its words after the name and its place in the
// chain, so the refusal stays the untyped error a retry re-drives; any
// other is IR_UNLOADABLE. The CLI's compile keeps the absolute names.
func TestInProcessSubbotRunnerCutsTheChildsCompileRefusal(t *testing.T) {
	if _, err := os.ReadFile(procSelfMem); !errors.Is(err, syscall.EIO) {
		t.Fatalf("precondition: reading %s = %v, want EIO", procSelfMem, err)
	}
	for _, row := range []struct {
		name      string
		arm       func(t *testing.T, dir string)
		want      string
		errno     syscall.Errno
		transient bool
	}{
		{
			name: "presets/ the walk cannot stat",
			arm: func(t *testing.T, dir string) {
				symlinkIn(t, dir, "presets", tooLongTarget)
			},
			want:  "stat ../presets: file name too long",
			errno: syscall.ENAMETOOLONG,
		},
		{
			name: "a manifest whose read meets EIO",
			arm: func(t *testing.T, dir string) {
				symlinkIn(t, dir, "manifest.yaml", procSelfMem)
			},
			want:      "read ../manifest.yaml: input/output error",
			errno:     syscall.EIO,
			transient: true,
		},
		{
			name: "an export link dangling outside the bundle",
			arm: func(t *testing.T, dir string) {
				writeFile(t, dir, "manifest.yaml", linkExportManifest)
				symlinkIn(t, dir, "l.bot", "../nowhere.bot")
			},
			want:  "eval symlink ../l.bot: lstat: no such file or directory",
			errno: syscall.ENOENT,
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			root, dir, child := ancestorBundleChild(t, "workflows", row.arm)
			parent := filepath.Join(root, "parent.bot")
			writeFile(t, root, "parent.bot", "workflow parent:\n  entry: done\n")
			svc, err := NewService(t.TempDir(), WithLogger(iterlog.Nop()), WithWorkDir(gittest.SourceRepo(t)))
			if err != nil {
				t.Fatal(err)
			}
			defer stopService(t, svc)
			if _, err := svc.store.CreateRun(t.Context(), "parent", "parent", nil); err != nil {
				t.Fatal(err)
			}
			source, err := filepath.Rel(root, child)
			if err != nil {
				t.Fatal(err)
			}
			source = filepath.ToSlash(source)
			_, refusal := svc.subbotRunnerFor(parent, iterlog.Nop())(boundLegacySubbotFixture(t, t.Context(), "parent"), runtime.SubbotRequest{
				ParentRunID: "parent", NodeID: "child", ReattachKey: "child", Source: source,
			})
			if refusal == nil {
				t.Fatal("the fixture no longer arms the case: the child compiled")
			}
			text := refusal.Error()
			if !strings.Contains(text, `compile child "`+source+`"`) {
				t.Fatalf("the refusal is not the child's compile refusal: %v", refusal)
			}
			if strings.Contains(text, root) {
				t.Errorf("the refusal names the server's absolute path %s: %v", root, refusal)
			}
			if !strings.Contains(text, row.want) {
				t.Errorf("the refusal does not read %q: %v", row.want, refusal)
			}
			if !errors.Is(refusal, row.errno) {
				t.Errorf("the refusal lost %v from its chain: %v", row.errno, refusal)
			}
			var typed *runtime.RuntimeError
			if typedRefusal := errors.As(refusal, &typed); typedRefusal == row.transient {
				t.Errorf("a refusal over %v reads typed=%v, want typed=%v: %v", row.errno, typedRefusal, !row.transient, refusal)
			}
			if row.transient {
				if ref := runtime.SubbotChildRefusal(`compile child "child.bot"`, errors.New(text)); errors.As(ref, &typed) {
					t.Errorf("the cut text alone no longer reads as a transient errno (%s): %v", typed.Code, ref)
				}
			}
			if _, _, _, cliErr := CompileSubbotWorkflow(child, nil, dir, store.RunTrustDefault); cliErr == nil || !strings.Contains(cliErr.Error(), dir) {
				t.Errorf("the CLI's child compile no longer names the bundle's absolute path %s: %v", dir, cliErr)
			}
		})
	}
}
