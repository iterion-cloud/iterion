package floorsalign

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	gitlib "github.com/iterion-cloud/iterion/pkg/git"
)

// releaseItBin is the installed release-it. tests.yml's test-unit and
// race-shard jobs install the node dependencies before the Go tests, and
// under CI a missing release-it fails this test; locally it skips.
func releaseItBin(t *testing.T) string {
	t.Helper()
	bin, err := filepath.Abs(filepath.Join("..", "..", "node_modules", ".bin", "release-it"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bin); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("release-it is not installed (%v): this probe of the release cut must run in CI", err)
		}
		t.Skipf("release-it is not installed (%v): run `corepack pnpm install`", err)
	}
	return bin
}

// The hook slot the wiring names is one release-it actually fires, and what
// it writes is in the working tree the release commit is made of. Both are claims .release-it.mjs
// makes in prose, and neither is falsifiable by reading it: a hook key
// release-it does not know is not an error, it is a no-op — the release is
// cut, the pins keep their pending number, and the release test stays green
// because a pin left at the next minor is exactly what its ahead arm wants.
// The rot would surface one cut later, as a release that cannot be made.
//
// So the slot is exercised against the real release-it, on a repository
// small enough to cut in a test, in the mode version.yml runs it — files
// only: no commit, no tag, no push (ADR-187; scripts/ci/releaseflow commits
// the working tree through the API, and its harness covers that commit). A
// tracked file the hook rewrites must come back rewritten, with nothing
// committed.
func TestTheHookSlotFiresAndItsWriteLandsInTheReleasedTree(t *testing.T) {
	bin := releaseItBin(t)
	root := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("package.json", `{"name":"hook-probe","private":true,"version":"1.0.0"}`)
	write("pin.txt", "pending\n")
	write(".release-it.json", `{
  "git": {"requireUpstream": false, "commit": false, "push": false, "tag": false},
  "npm": {"publish": false},
  "github": {"release": false},
  "hooks": {"before:git:beforeRelease": "node -e \"require('fs').writeFileSync('pin.txt','cut\\n')\""}
}`)
	gittest.Run(t, root, "init", "-q")
	// release-it spawns its own git, which does not inherit gittest's
	// identity: the probe repository carries its own.
	gittest.Run(t, root, "config", "user.email", "probe@example.invalid")
	gittest.Run(t, root, "config", "user.name", "hook probe")
	gittest.Run(t, root, "config", "commit.gpgSign", "false")
	// release-it's git children are not gittest's, so the repository
	// carries the refusal itself: git >= 2.48 ends a commit by forking
	// `git maintenance run --auto --detach`, which outlives the process
	// and writes under .git while t.TempDir() removes it (#821, #828).
	gittest.Run(t, root, "config", "maintenance.auto", "false")
	gittest.Run(t, root, "config", "gc.auto", "0")
	gittest.Run(t, root, "add", ".")
	gittest.Run(t, root, "commit", "-q", "-m", "chore: seed the probe")
	seeded := lastLine(gittest.Run(t, root, "rev-parse", "HEAD"))

	cmd := exec.Command(bin, "patch", "--ci")
	cmd.Dir = root
	// The operator's global config must not decide this verdict: a
	// core.hooksPath, a signing key or an inherited GIT_DIR would redden a
	// probe that has nothing to do with them.
	cmd.Env = append(gitlib.SanitizeEnv(os.Environ()),
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_SYSTEM="+os.DevNull,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("release-it refused the probe cut: %v\n%s", err, out)
	}

	if head := lastLine(gittest.Run(t, root, "rev-parse", "HEAD")); head != seeded {
		t.Fatalf("release-it committed (HEAD %s, seeded %s): version.yml runs it files-only", head, seeded)
	}
	if version, err := os.ReadFile(filepath.Join(root, "package.json")); err != nil || !strings.Contains(string(version), `"version":"1.0.1"`) {
		t.Fatalf("package.json is %s (%v), want the 1.0.1 bump — the probe did not cut", version, err)
	}
	written, err := os.ReadFile(filepath.Join(root, "pin.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(written) != "cut\n" {
		t.Fatalf("pin.txt in the working tree is %q, want %q: release-it 21 no longer fires `before:git:beforeRelease` when it does not commit, so cmd/release-floors would realign nothing and no gate would say so\n%s", written, "cut\n", out)
	}
}

// lastLine is git's answer without the diagnostics it may have written
// first: gittest reports the combined output, and a GIT_TRACE in the
// environment would otherwise decide the verdict.
func lastLine(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
