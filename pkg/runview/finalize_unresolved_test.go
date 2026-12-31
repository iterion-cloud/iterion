package runview

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/gittest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// manyConflictsRun leaves a run in MergeStatusConflicted with n files in
// conflict and returns its service and id.
func manyConflictsRun(t *testing.T, n int) (*Service, string) {
	t.Helper()
	dir := t.TempDir()
	storeDir := filepath.Join(dir, "store")
	repoDir := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		return strings.TrimSpace(gittest.Run(t, repoDir, args...))
	}
	write := func(content string) {
		t.Helper()
		for i := range n {
			if err := os.WriteFile(filepath.Join(repoDir, fmt.Sprintf("f%03d.txt", i)), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	git("init", "-q", "-b", "main")
	git("config", "user.email", "t@t.t")
	git("config", "user.name", "t")
	git("config", "commit.gpgsign", "false")
	write("base\n")
	git("add", ".")
	git("commit", "-qm", "base")
	base := git("rev-parse", "HEAD")
	git("checkout", "-qb", "iterion/run/many")
	write("run\n")
	git("commit", "-qam", "run")
	final := git("rev-parse", "HEAD")
	git("checkout", "-q", "main")
	write("main\n")
	git("commit", "-qam", "main")

	logger := iterlog.Nop()
	st, err := store.New(storeDir, store.WithLogger(logger))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const runID = "run-many-conflicts"
	if _, err := st.CreateRun(ctx, runID, "wf", nil); err != nil {
		t.Fatal(err)
	}
	r, err := st.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	r.Worktree, r.RepoRoot, r.WorkDir = true, repoDir, repoDir
	r.BaseCommit, r.FinalCommit, r.FinalBranch = base, final, "iterion/run/many"
	r.Status, r.MergeStrategy = store.RunStatusFinished, store.MergeStrategySquash
	if err := st.SaveRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(storeDir, WithLogger(logger))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PerformMergeCtx(ctx, runID, MergeRequest{}); err == nil {
		t.Fatal("the merge succeeded, want a conflict")
	}
	if loaded, err := st.LoadRun(ctx, runID); err != nil || loaded.MergeStatus != store.MergeStatusConflicted {
		t.Fatalf("merge status after the merge: %v, want conflicted", err)
	}
	return svc, runID
}

// A finalize refused for unresolved paths names a bounded sample of them,
// however many are left, and says there are more.
func TestFinalizeMergeAfterConflict_NamesABoundedSampleOfTheUnresolved(t *testing.T) {
	svc, runID := manyConflictsRun(t, finalizeUnresolvedNamed+5)
	_, err := svc.FinalizeMergeAfterConflict(context.Background(), runID, "")
	if err == nil || !strings.Contains(err.Error(), "still unresolved") {
		t.Fatalf("FinalizeMergeAfterConflict = %v, want a refusal for unresolved paths", err)
	}
	if named := strings.Count(err.Error(), ".txt"); named != finalizeUnresolvedNamed {
		t.Fatalf("the refusal names %d paths, want %d: %v", named, finalizeUnresolvedNamed, err)
	}
	if !strings.Contains(err.Error(), "and more") {
		t.Fatalf("the refusal does not say more paths are left: %v", err)
	}
}

// A finalize under the sample bound names every unresolved path.
func TestFinalizeMergeAfterConflict_NamesEveryUnresolvedUnderTheBound(t *testing.T) {
	svc, runID := manyConflictsRun(t, 3)
	_, err := svc.FinalizeMergeAfterConflict(context.Background(), runID, "")
	if err == nil || strings.Count(err.Error(), ".txt") != 3 || strings.Contains(err.Error(), "and more") {
		t.Fatalf("FinalizeMergeAfterConflict = %v, want the 3 unresolved paths named", err)
	}
}

// The finalize's unmerged listing follows its caller: a git that hangs is
// stopped once the request's context ends.
func TestFinalizeMergeAfterConflict_StopsItsListingWhenTheCallerLeaves(t *testing.T) {
	svc, runID := manyConflictsRun(t, 2)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := svc.FinalizeMergeAfterConflict(ctx, runID, "")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("FinalizeMergeAfterConflict over a hanging git = %v, want context.DeadlineExceeded", err)
	}
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("the finalize returned after %s, want soon after its caller left", el)
	}
}
