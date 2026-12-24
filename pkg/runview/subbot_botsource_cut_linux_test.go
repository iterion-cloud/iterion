//go:build linux

package runview

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/pkg/bundle"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/subbotsource"
)

// consumerManifest declares the dependency the bot:// source names.
const consumerManifest = "name: consumer\nschema_version: 1\ndependencies:\n  workflows:\n    - name: shared\n"

// sharedManifest is the installed dependency's manifest, exporting main.bot.
const sharedManifest = "name: shared\nversion: 1.0.0\nschema_version: 1\nenabled: false\nexports:\n  workflows:\n    - id: plan\n      path: main.bot\n"

// botsLock is a bots.lock pinning the dependency shared at hash.
func botsLock(hash string) string {
	return fmt.Sprintf("version: 1\ndependencies:\n  shared:\n    source: https://example.test/shared.git\n    ref: v1.0.0\n    bundle_sha256: %s\n", hash)
}

// installShared materialises the dependency under <workDir>/.botz/shared
// and returns its content hash.
func installShared(t *testing.T, workDir string) string {
	t.Helper()
	installed := filepath.Join(workDir, ".botz", "shared")
	writeFile(t, installed, "main.bot", "workflow shared:\n  entry: done\n")
	writeFile(t, installed, "manifest.yaml", sharedManifest)
	hash, err := bundle.ContentHashDir(installed)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

// botSourceLayout places the parent workflow's consumer bundle and the
// server work dir relative to each other: consumer is the directory of the
// parent workflow, workDir the service's work dir, absolute the
// directories no refusal may name, and work the work dir as a name relative
// to the parent's directory when it lies under it ("" otherwise).
type botSourceLayout struct {
	consumer, workDir string
	absolute          []string
	work              string
}

// botSourceLayouts are the placements the cut must hold under: the parent
// outside the work dir (the store's materialised copy of a bundle's main),
// under it (a checkout's own bot), the work dir as an inner segment of the
// parent's path and the parent's directory as one of the work dir's (a
// short container work dir such as /work, beside /data/work/...), and the
// work dir under the parent's directory.
func botSourceLayouts(t *testing.T) map[string]func(t *testing.T) botSourceLayout {
	t.Helper()
	return map[string]func(t *testing.T) botSourceLayout{
		"the parent outside the work dir": func(t *testing.T) botSourceLayout {
			root, workDir := t.TempDir(), gittest.SourceRepo(t)
			return botSourceLayout{consumer: filepath.Join(root, "bots", "consumer"), workDir: workDir, absolute: []string{root, workDir}}
		},
		"the parent under the work dir": func(t *testing.T) botSourceLayout {
			workDir := gittest.SourceRepo(t)
			return botSourceLayout{consumer: filepath.Join(workDir, "bots", "consumer"), workDir: workDir, absolute: []string{workDir}}
		},
		"the work dir an inner segment of the parent's path": func(t *testing.T) botSourceLayout {
			outer, workDir := t.TempDir(), gittest.SourceRepo(t)
			return botSourceLayout{consumer: filepath.Join(outer, workDir, "bots", "consumer"), workDir: workDir, absolute: []string{outer, workDir}}
		},
		"the parent's directory an inner segment of the work dir": func(t *testing.T) botSourceLayout {
			root, outer := t.TempDir(), t.TempDir()
			consumer := filepath.Join(root, "bots", "consumer")
			// A colon can introduce a file name or end a directory component.
			workDir := filepath.Join(outer, "archive:", consumer)
			if err := os.MkdirAll(workDir, 0o755); err != nil {
				t.Fatal(err)
			}
			gittest.InitRepo(t, workDir)
			return botSourceLayout{consumer: consumer, workDir: workDir, absolute: []string{root, outer}}
		},
		"the work dir extends its sibling's name with a space": func(t *testing.T) botSourceLayout {
			root := t.TempDir()
			consumer := filepath.Join(root, "consumer")
			workDir := consumer + " work"
			if err := os.MkdirAll(workDir, 0o755); err != nil {
				t.Fatal(err)
			}
			gittest.InitRepo(t, workDir)
			return botSourceLayout{consumer: consumer, workDir: workDir, absolute: []string{root}}
		},
		"the work dir under the parent's directory": func(t *testing.T) botSourceLayout {
			root := t.TempDir()
			consumer := filepath.Join(root, "bots", "consumer")
			workDir := filepath.Join(consumer, "w")
			if err := os.MkdirAll(workDir, 0o755); err != nil {
				t.Fatal(err)
			}
			gittest.InitRepo(t, workDir)
			return botSourceLayout{consumer: consumer, workDir: workDir, absolute: []string{root}, work: "w/"}
		},
	}
}

// A `bot://` source the studio's in-process runner cannot resolve is
// refused with the files of the consumer bundle (at the parent workflow's
// directory or above it) named relative to the parent, and the server work
// dir's other files (its bots.lock, its .botz tree) relative to that work
// dir — never by an absolute server path, nor by a name mangled where one
// directory is an inner segment of the other's path: the refusal is the
// parent's failure on the run console (#4295). The refusal stays untyped,
// the OS error stays in its chain, and the CLI's resolver keeps the
// absolute names.
func TestInProcessSubbotRunnerCutsTheBotSourceRefusal(t *testing.T) {
	if _, err := os.ReadFile(procSelfMem); !errors.Is(err, syscall.EIO) {
		t.Fatalf("precondition: reading %s = %v, want EIO", procSelfMem, err)
	}
	for _, row := range []struct {
		name string
		// parent is the parent workflow's file under consumer ("main.bot"
		// when empty).
		parent string
		// arm lays the consumer bundle (at consumer) and the work dir's
		// lock and install (at workDir).
		arm func(t *testing.T, consumer, workDir string)
		// want is the text the refusal reads, {w} standing for the work dir
		// as the parent's directory names it.
		want  string
		errno syscall.Errno
	}{
		{
			name: "a consumer manifest whose read meets EIO",
			arm: func(t *testing.T, consumer, workDir string) {
				symlinkIn(t, consumer, "manifest.yaml", procSelfMem)
			},
			want:  "read manifest.yaml: input/output error",
			errno: syscall.EIO,
		},
		{
			name:   "a consumer manifest whose read meets EIO above the parent's directory",
			parent: "workflows/p.bot",
			arm: func(t *testing.T, consumer, workDir string) {
				writeFile(t, consumer, "main.bot", "workflow consumer:\n  entry: done\n")
				symlinkIn(t, consumer, "manifest.yaml", procSelfMem)
			},
			want:  "read ../manifest.yaml: input/output error",
			errno: syscall.EIO,
		},
		{
			name: "a bots.lock that does not parse",
			arm: func(t *testing.T, consumer, workDir string) {
				writeFile(t, consumer, "manifest.yaml", consumerManifest)
				writeFile(t, workDir, "bots.lock", "version: [broken\n")
			},
			want: "bot dependencies: parse {w}bots.lock: ",
		},
		{
			name: "a bots.lock without the dependency",
			arm: func(t *testing.T, consumer, workDir string) {
				writeFile(t, consumer, "manifest.yaml", consumerManifest)
				writeFile(t, workDir, "bots.lock", "version: 1\ndependencies: {}\n")
			},
			want: `has no exact "shared" entry in {w}bots.lock`,
		},
		{
			name: "a dependency not materialized",
			arm: func(t *testing.T, consumer, workDir string) {
				writeFile(t, consumer, "manifest.yaml", consumerManifest)
				writeFile(t, workDir, "bots.lock", botsLock(strings.Repeat("0", 64)))
			},
			want:  `bot dependency "shared" is not materialized at {w}.botz/shared; run`,
			errno: syscall.ENOENT,
		},
		{
			name: "an installed manifest whose read meets EIO",
			arm: func(t *testing.T, consumer, workDir string) {
				writeFile(t, consumer, "manifest.yaml", consumerManifest)
				hash := installShared(t, workDir)
				writeFile(t, workDir, "bots.lock", botsLock(hash))
				installed := filepath.Join(workDir, ".botz", "shared")
				if err := os.Remove(filepath.Join(installed, "manifest.yaml")); err != nil {
					t.Fatal(err)
				}
				symlinkIn(t, installed, "manifest.yaml", procSelfMem)
			},
			want:  "read {w}.botz/shared/manifest.yaml: input/output error",
			errno: syscall.EIO,
		},
	} {
		for layoutName, layout := range botSourceLayouts(t) {
			t.Run(row.name+"/"+layoutName, func(t *testing.T) {
				t.Setenv("HOME", t.TempDir())
				l := layout(t)
				rel := row.parent
				if rel == "" {
					rel = "main.bot"
				}
				parent := filepath.Join(l.consumer, rel)
				writeFile(t, l.consumer, rel, "workflow consumer:\n  entry: done\n")
				row.arm(t, l.consumer, l.workDir)
				svc, err := NewService(t.TempDir(), WithLogger(iterlog.Nop()), WithWorkDir(l.workDir))
				if err != nil {
					t.Fatal(err)
				}
				defer stopService(t, svc)
				if _, err := svc.store.CreateRun(t.Context(), "parent", "parent", nil); err != nil {
					t.Fatal(err)
				}
				const source = "bot://shared/plan"
				_, refusal := svc.subbotRunnerFor(parent, iterlog.Nop())(boundLegacySubbotFixture(t, t.Context(), "parent"), runtime.SubbotRequest{
					ParentRunID: "parent", NodeID: "child", ReattachKey: "child", Source: source,
				})
				if refusal == nil {
					t.Fatal("the fixture no longer arms the case: the source resolved")
				}
				text := refusal.Error()
				if !strings.HasPrefix(text, `resolve child "`+source+`": `) {
					t.Fatalf("the refusal is not the source's resolve refusal: %v", refusal)
				}
				for _, abs := range l.absolute {
					if strings.Contains(text, abs) {
						t.Errorf("the refusal names the server's absolute path %s: %v", abs, refusal)
					}
				}
				if want := strings.ReplaceAll(row.want, "{w}", l.work); !strings.Contains(text, want) {
					t.Errorf("the refusal does not read %q: %v", want, refusal)
				}
				if row.errno != 0 && !errors.Is(refusal, row.errno) {
					t.Errorf("the refusal lost %v from its chain: %v", row.errno, refusal)
				}
				var typed *runtime.RuntimeError
				if errors.As(refusal, &typed) {
					t.Errorf("the refusal is typed %s, want the untyped error a retry re-drives: %v", typed.Code, refusal)
				}
				_, cliErr := subbotsource.NewResolver(subbotsource.ResolverOptions{WorkDir: l.workDir}).Resolve(t.Context(), parent, source)
				if cliErr == nil || !strings.Contains(cliErr.Error(), l.consumer) && !strings.Contains(cliErr.Error(), l.workDir) {
					t.Errorf("the CLI's resolver no longer names an absolute path: %v", cliErr)
				}
			})
		}
	}
}
