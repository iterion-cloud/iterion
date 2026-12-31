package runview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// regularConflictForge is a forge whose trunk and storage branch each
// rewrite the regular file f.txt: the squash merge of a repo-targeted run
// conflicts on it.
func regularConflictForge(t *testing.T) (root, branch, sha string) {
	t.Helper()
	return treeForge(t,
		func(w string) { putFile(t, w, "f.txt", "base\n") },
		func(w string) { putFile(t, w, "f.txt", "trunk\n") },
		func(w string) { putFile(t, w, "f.txt", "run\n") })
}

// conflictedCloudMerge is a repo-targeted run in the cloud configuration
// whose merge left a conflict on f.txt in the server-side clone, returned
// with the clone's root.
func conflictedCloudMerge(t *testing.T) (svc *Service, runID, clone string) {
	t.Helper()
	root, branch, sha := regularConflictForge(t)
	svc, runID = cloudMergeOf(t, root, branch, sha)
	_, err := svc.PerformMergeCtx(context.Background(), runID, MergeRequest{Strategy: store.MergeStrategySquash})
	var ce *runtime.MergeConflictError
	if !errors.As(err, &ce) {
		t.Fatalf("fixture: want a merge conflict, got %v", err)
	}
	_, _, clone, err = svc.loadRunForMerge(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	return svc, runID, clone
}

// A conflict of a repo-targeted run is resolved by hand through the run: the
// resolution lands in the server-side merge clone, whose path the run record
// does not name.
func TestRepoTargetedMerge_ResolvesAConflictByHand(t *testing.T) {
	svc, runID, clone := conflictedCloudMerge(t)
	if err := svc.ResolveMergeConflictFile(context.Background(), runID, "f.txt", "resolved\n"); err != nil {
		t.Fatalf("ResolveMergeConflictFile: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(clone, "f.txt")); string(got) != "resolved\n" {
		t.Fatalf("the clone's f.txt = %q, want the resolution", got)
	}
	if left, err := runtime.UnmergedPaths(clone); err != nil || len(left) != 0 {
		t.Fatalf("unmerged paths left in the clone: %v (%v)", left, err)
	}
}

// fakeResolverModel serves an OpenAI-compatible chat endpoint that answers
// every request with a call of the resolver's tool carrying files, and
// records each request body.
func fakeResolverModel(t *testing.T, files map[string]string) (bodies func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	answer := struct {
		Files []resolverFile `json:"files"`
	}{}
	for p, c := range files {
		answer.Files = append(answer.Files, resolverFile{Path: p, Content: c})
	}
	args, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, string(body))
		mu.Unlock()
		frame := func(v any) string {
			raw, err := json.Marshal(v)
			if err != nil {
				t.Errorf("fake model: encode frame: %v", err)
			}
			return "data: " + string(raw) + "\n\n"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		out := frame(map[string]any{"id": "c1", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{
			"role": "assistant",
			"tool_calls": []any{map[string]any{
				"index": 0, "id": "call_1", "type": "function",
				"function": map[string]any{"name": "merge_conflict_resolution", "arguments": string(args)},
			}},
		}}}})
		out += frame(map[string]any{"id": "c1", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}})
		out += frame(map[string]any{"id": "c1", "choices": []any{}, "usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 10}})
		out += "data: [DONE]\n\n"
		_, _ = io.WriteString(w, out)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	t.Setenv("OPENAI_API_KEY", "test-key")
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

// A conflict of a repo-targeted run is resolved by the resolver agent
// through the run: the agent reads the conflict from the server-side merge
// clone and its answer is staged there.
func TestRepoTargetedMerge_ResolvesAConflictWithTheAgent(t *testing.T) {
	svc, runID, clone := conflictedCloudMerge(t)
	bodies := fakeResolverModel(t, map[string]string{"f.txt": "agent-resolved\n"})
	res, err := svc.resolveAllConflictsWithAgent(context.Background(), runID, "openai/gpt-5.5")
	if err != nil {
		t.Fatalf("resolveAllConflictsWithAgent: %v", err)
	}
	if len(res.Files) != 0 {
		t.Fatalf("conflicts left: %+v", res.Files)
	}
	if len(bodies()) == 0 {
		t.Fatal("the resolver asked no model")
	}
	if got, _ := os.ReadFile(filepath.Join(clone, "f.txt")); string(got) != "agent-resolved\n" {
		t.Fatalf("the clone's f.txt = %q, want the agent's resolution", got)
	}
}

// localConflictRun is a local run whose squash merge left a content
// conflict on each of names in its repository, returned with that
// repository.
func localConflictRun(t *testing.T, names ...string) (svc *Service, runID, repo string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	dir := t.TempDir()
	storeDir := filepath.Join(dir, "store")
	repo = filepath.Join(dir, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		return gittest.Run(t, repo, args...)
	}
	write := func(content string) {
		t.Helper()
		for _, n := range names {
			if err := os.WriteFile(filepath.Join(repo, n), []byte(content), 0o644); err != nil {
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
	base := strings.TrimSpace(git("rev-parse", "HEAD"))
	git("checkout", "-qb", "iterion/run/test-unread")
	write("run\n")
	git("commit", "-qam", "run")
	final := strings.TrimSpace(git("rev-parse", "HEAD"))
	git("checkout", "-q", "main")
	write("main\n")
	git("commit", "-qam", "main")

	logger := iterlog.Nop()
	st, err := store.New(storeDir, store.WithLogger(logger))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	runID = "run-conflict-unread"
	if _, err := st.CreateRun(ctx, runID, "wf", nil); err != nil {
		t.Fatal(err)
	}
	r, err := st.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	r.Worktree = true
	r.RepoRoot = repo
	r.WorkDir = repo
	r.BaseCommit = base
	r.FinalCommit = final
	r.FinalBranch = "iterion/run/test-unread"
	r.Status = store.RunStatusFinished
	r.MergeStrategy = store.MergeStrategySquash
	if err := st.SaveRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	svc, err = NewService(storeDir, WithLogger(logger))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PerformMergeCtx(ctx, runID, MergeRequest{}); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("fixture: the merge did not conflict (err=%v)", err)
	}
	return svc, runID, repo
}

// A conflicted file the listing could not read (here, over the bound of one
// file) is neither shown to the resolver's model nor overwritten with its
// answer, even when the answer names it; the readable file is resolved.
func TestResolveConflictsWithAgent_NeverShowsNorStagesAnUnreadFile(t *testing.T) {
	t.Setenv(runtime.EnvConflictMaxFileMB, "1")
	svc, runID, repo := localConflictRun(t, "a.txt", "big.txt")
	big := []byte(strings.Repeat("big-file-line\n", (1<<20)/14+1))
	if err := os.WriteFile(filepath.Join(repo, "big.txt"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	bodies := fakeResolverModel(t, map[string]string{"a.txt": "resolved-a\n", "big.txt": "OVERWRITTEN-UNSEEN\n"})
	res, err := svc.resolveAllConflictsWithAgent(context.Background(), runID, "openai/gpt-5.5")
	if err != nil {
		t.Fatalf("resolveAllConflictsWithAgent: %v", err)
	}
	sent := bodies()
	if len(sent) == 0 {
		t.Fatal("the resolver asked no model")
	}
	for _, b := range sent {
		if strings.Contains(b, "big.txt") {
			t.Errorf("the resolver showed the model the unread file big.txt")
		}
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "big.txt")); string(got) != string(big) {
		t.Errorf("big.txt was overwritten with %d bytes the model wrote without seeing it", len(got))
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "a.txt")); string(got) != "resolved-a\n" {
		t.Errorf("a.txt = %q, want the agent's resolution", got)
	}
	if len(res.Files) != 1 || res.Files[0].Path != "big.txt" {
		t.Errorf("conflicts left = %+v, want big.txt alone", res.Files)
	}
}

// hostMergeDriver defines, in a global git config this host carries, a
// merge driver that leaves a mark when it runs; it returns the mark's path.
func hostMergeDriver(t *testing.T) (ran string) {
	t.Helper()
	dir := t.TempDir()
	ran = filepath.Join(dir, "driver.ran")
	prog := filepath.Join(dir, "driver.sh")
	if err := os.WriteFile(prog, []byte("#!/bin/sh\n: > '"+ran+"'\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	global := filepath.Join(dir, "gitconfig")
	cfg := fmt.Sprintf("[commit]\n\tgpgsign = false\n[merge \"hostdriver\"]\n\tname = host driver\n\tdriver = %s %%O %%A %%B\n", prog)
	if err := os.WriteFile(global, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	return ran
}

// A removal of a run's merge clone never takes the host-config isolation
// from a merge that holds the same root: whether the removal lands before
// that merge takes the root or after, the clone the merge makes there after
// the removal runs no merge driver this host's config defines.
func TestRepoTargetedMergeRoot_ARemovalKeepsTheRootIsolated(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	for _, removalFirst := range []bool{true, false} {
		name := "removal after the root is taken"
		if removalFirst {
			name = "removal before the root is taken"
		}
		t.Run(name, func(t *testing.T) {
			ran := hostMergeDriver(t)
			svc, err := NewService(t.TempDir(), WithLogger(iterlog.Nop()))
			if err != nil {
				t.Fatal(err)
			}
			const runID = "run-merge-root-race"
			var dir string
			if removalFirst {
				svc.removeRepoTargetedMergeRoot(runID)
				dir = svc.repoTargetedMergeRoot(runID)
			} else {
				dir = svc.repoTargetedMergeRoot(runID)
				svc.removeRepoTargetedMergeRoot(runID)
			}
			if dir == "" {
				t.Fatal("no merge root")
			}
			// The merge's clone lands at the root after the removal.
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			git := func(args ...string) string {
				t.Helper()
				return gittest.Run(t, dir, args...)
			}
			put := func(name, content string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			git("init", "-q", "-b", "main")
			// The identity the merge commits with lives in the clone's own
			// config, as ensureRepoTargetedMergeRoot writes it.
			git("config", "user.email", "t@t.t")
			git("config", "user.name", "t")
			put(".gitattributes", "f.txt merge=hostdriver\n")
			put("f.txt", "base\n")
			git("add", ".")
			git("commit", "-qm", "base")
			git("checkout", "-qb", "run")
			put("f.txt", "run\n")
			git("commit", "-qam", "run")
			final := strings.TrimSpace(git("rev-parse", "HEAD"))
			git("checkout", "-q", "main")
			put("f.txt", "main\n")
			git("commit", "-qam", "main")
			_, err = runtime.PerformDeferredMerge(runtime.DeferredMergeRequest{
				RepoRoot: dir, Target: "main", BranchToMerge: "run", FinalSHA: final, Strategy: "squash",
			}, iterlog.Nop())
			if _, serr := os.Stat(ran); serr == nil {
				t.Fatalf("a merge driver this host's config defines ran in the merge root (merge: %v)", err)
			}
			var ce *runtime.MergeConflictError
			if !errors.As(err, &ce) {
				t.Fatalf("merge = %v, want the conflict git's own driver leaves", err)
			}
		})
	}
}
