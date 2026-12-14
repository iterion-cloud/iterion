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

// A `bot://` source the studio's in-process runner cannot resolve is
// refused with the consumer bundle's files named relative to the parent
// workflow and the server work dir's files (its bots.lock, its .botz tree)
// relative to that work dir — never by an absolute server path: the
// refusal is the parent's failure on the run console (#4295). The refusal
// stays untyped, the OS error stays in its chain, and the CLI's resolver
// keeps the absolute names.
func TestInProcessSubbotRunnerCutsTheBotSourceRefusal(t *testing.T) {
	if _, err := os.ReadFile(procSelfMem); !errors.Is(err, syscall.EIO) {
		t.Fatalf("precondition: reading %s = %v, want EIO", procSelfMem, err)
	}
	for _, row := range []struct {
		name string
		// arm lays the consumer bundle (at consumer) and the work dir's
		// lock and install (at workDir).
		arm   func(t *testing.T, consumer, workDir string)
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
			name: "a bots.lock that does not parse",
			arm: func(t *testing.T, consumer, workDir string) {
				writeFile(t, consumer, "manifest.yaml", consumerManifest)
				writeFile(t, workDir, "bots.lock", "version: [broken\n")
			},
			want: "bot dependencies: parse bots.lock: ",
		},
		{
			name: "a bots.lock without the dependency",
			arm: func(t *testing.T, consumer, workDir string) {
				writeFile(t, consumer, "manifest.yaml", consumerManifest)
				writeFile(t, workDir, "bots.lock", "version: 1\ndependencies: {}\n")
			},
			want: `has no exact "shared" entry in bots.lock`,
		},
		{
			name: "a dependency not materialized",
			arm: func(t *testing.T, consumer, workDir string) {
				writeFile(t, consumer, "manifest.yaml", consumerManifest)
				writeFile(t, workDir, "bots.lock", botsLock(strings.Repeat("0", 64)))
			},
			want:  `bot dependency "shared" is not materialized at .botz/shared; run`,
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
			want:  "read .botz/shared/manifest.yaml: input/output error",
			errno: syscall.EIO,
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			// The parent lies outside the work dir — the store's materialised
			// copy of a bundle's main does — so each root is cut on its own.
			consumerRoot, workDir := t.TempDir(), gittest.SourceRepo(t)
			consumer := filepath.Join(consumerRoot, "bots", "consumer")
			parent := filepath.Join(consumer, "main.bot")
			writeFile(t, consumer, "main.bot", "workflow consumer:\n  entry: done\n")
			row.arm(t, consumer, workDir)
			svc, err := NewService(t.TempDir(), WithLogger(iterlog.Nop()), WithWorkDir(workDir))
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
			for _, abs := range []string{consumerRoot, workDir} {
				if strings.Contains(text, abs) {
					t.Errorf("the refusal names the server's absolute path %s: %v", abs, refusal)
				}
			}
			if !strings.Contains(text, row.want) {
				t.Errorf("the refusal does not read %q: %v", row.want, refusal)
			}
			if row.errno != 0 && !errors.Is(refusal, row.errno) {
				t.Errorf("the refusal lost %v from its chain: %v", row.errno, refusal)
			}
			var typed *runtime.RuntimeError
			if errors.As(refusal, &typed) {
				t.Errorf("the refusal is typed %s, want the untyped error a retry re-drives: %v", typed.Code, refusal)
			}
			_, cliErr := subbotsource.NewResolver(subbotsource.ResolverOptions{WorkDir: workDir}).Resolve(t.Context(), parent, source)
			if cliErr == nil || !strings.Contains(cliErr.Error(), consumerRoot) && !strings.Contains(cliErr.Error(), workDir) {
				t.Errorf("the CLI's resolver no longer names an absolute path: %v", cliErr)
			}
		})
	}
}
