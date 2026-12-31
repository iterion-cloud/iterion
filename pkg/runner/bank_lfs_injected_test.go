package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/runtime"
)

// The bank's runner git reads no host config file, so the LFS filter a
// global `git lfs install` wrote is not what tells it a path is
// LFS-tracked: with git-lfs on PATH, the filters the runner hands git make
// the bank detect the tracked path of a clone whose own config names no
// filter, and upload its objects before the push.
func TestBankUploadsLFSObjectsWithNoFilterInAnyConfigFile(t *testing.T) {
	r, msg, work, _, base := bankFixture(t)
	if err := os.WriteFile(filepath.Join(work, ".gitattributes"), []byte("*.bin filter=lfs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "artefact.bin"), []byte("the run's artefact\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOut(t, work, "add", "-A")
	gitOut(t, work, "commit", "-qm", "the run's work")
	if cfg := gitOut(t, work, "config", "--list", "--local"); strings.Contains(cfg, "filter.lfs") {
		t.Fatalf("fixture: the clone's own config names an LFS filter:\n%s", cfg)
	}
	lfsLog := fakeGitLFS(t, 0)

	r.bankRepoWorkspace(context.Background(), msg, work, base, runtime.WorkspaceIntegrity{}, "finished")

	recorded, err := os.ReadFile(lfsLog)
	if err != nil {
		t.Fatalf("the bank never ran git-lfs: %v", err)
	}
	if !strings.Contains(string(recorded), "push origin") {
		t.Fatalf("the bank's git-lfs calls carry no upload:\n%s", recorded)
	}
}
