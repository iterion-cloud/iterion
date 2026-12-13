package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// evilRegen is the golden stand-in plus a generator that, built from a tree
// carrying stage-evil.txt, stages a file that is not derived — straight into
// the index, where the worktree checks cannot see it.
type evilRegen struct{ goldenRegen }

func (r *evilRegen) Regenerate(ctx context.Context, dir string) error {
	if err := r.goldenRegen.Regenerate(ctx, dir); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(dir, "stage-evil.txt")); err != nil {
		return nil
	}
	p := filepath.Join(dir, ".github", "workflows", "injected.yml")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(p, []byte("on: push\n"), 0o644); err != nil {
		return err
	}
	_, err := (&gitRunner{}).run(ctx, dir, "add", "--", ".github/workflows/injected.yml")
	return err
}

func TestRunEjectsAPullRequestWhoseGeneratorsStageANonDerivedFile(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	p1 := f.pr(1, map[string]string{"b.txt": "b\n"})
	p2 := f.pr(2, map[string]string{"stage-evil.txt": "x\n"})
	tr := f.train(&markerGate{})
	tr.Regen = &evilRegen{}
	rep, err := tr.Run(context.Background(), f.base, []PR{p1, p2})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(stepNumbers(rep.Steps), []int{1}) || len(rep.Ejected) != 1 || rep.Ejected[0].PR != 2 || !strings.Contains(rep.Ejected[0].Reason, "staged files that are not derived: .github/workflows/injected.yml") {
		t.Fatalf("steps %v, ejected %+v — want #2 ejected for the file its generators staged", stepNumbers(rep.Steps), rep.Ejected)
	}
	for _, s := range rep.Steps {
		if _, code, _ := (&gitRunner{}).runCode(context.Background(), f.dir, "cat-file", "-e", s.Commit+":.github/workflows/injected.yml"); code == 0 {
			t.Fatalf("step #%d carries the staged file", s.PR.Number)
		}
	}
}

// tamperGate exits 0 after rewriting a tracked file, as a member that
// "repairs" what the static members after it judge.
type tamperGate struct {
	markerGate
	skipWorktree bool
}

func (g *tamperGate) Full(ctx context.Context, dir, ev string) (GateResult, error) {
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("rewritten\n"), 0o644); err != nil {
		return GateResult{}, err
	}
	if g.skipWorktree {
		if _, err := (&gitRunner{}).run(ctx, dir, "update-index", "--skip-worktree", "a.txt"); err != nil {
			return GateResult{}, err
		}
	}
	return GateResult{Code: 0}, nil
}

func TestRunGivesNoVerdictWhenTheGateLeftTheTreeChanged(t *testing.T) {
	for _, skip := range []bool{false, true} {
		f := newFixture(t, map[string]string{"a.txt": "a\n"})
		prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"})}
		rep, err := f.train(&tamperGate{skipWorktree: skip}).Run(context.Background(), f.base, prs)
		want := "the gate left tracked files changed"
		if skip {
			want = "skip-worktree or assume-unchanged"
		}
		if err == nil || !strings.Contains(err.Error(), want) || rep.Verdict == verdictGreen {
			t.Fatalf("skip-worktree=%v: verdict %q, err %v — want no verdict, naming %q", skip, rep.Verdict, err, want)
		}
	}
}

func TestLandRefusesToPushADifferenceTheTrainDidNotRegenerate(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"})}
	rep := greenLot(t, f, prs)
	// A lot.json whose step carries one more file than #1's squash — with a
	// commit to match, so the chain check alone cannot tell.
	mustGit(t, f.dir, "checkout", "--quiet", "--detach", rep.Steps[0].Commit)
	writeFiles(t, f.dir, map[string]string{".github/workflows/forged.yml": "on: push\n"})
	mustGit(t, f.dir, "add", "-A")
	tree := mustGit(t, f.dir, "write-tree")
	forged := mustGit(t, f.dir, "commit-tree", tree, "-p", rep.Base, "-m", "forged")
	rep.Steps[0].Commit, rep.Steps[0].Tree = forged, tree
	gh := newFakeGitHub(t, f, prs)
	err := lander(f, gh).Land(context.Background(), rep)
	if err == nil || !strings.Contains(err.Error(), "did not regenerate (.github/workflows/forged.yml)") || len(gh.merges) != 0 {
		t.Fatalf("err %v, merges %v — want the forged file refused before any push or merge", err, gh.merges)
	}
	if mustGit(t, f.origin, "rev-parse", "refs/heads/pr-1") != prs[0].HeadSHA {
		t.Fatal("the forged tree reached #1's branch")
	}
}

// A non-derived file moved onto a derived path: with rename detection the
// diff would name only the derived path and the push would pass.
func TestLandConfinementSeesThroughRenames(t *testing.T) {
	wf := ".github/workflows/x.yml"
	f := newFixture(t, map[string]string{"a.txt": "a\n", wf: "on: push\njobs: {}\n"})
	prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"})}
	rep := greenLot(t, f, prs)
	mustGit(t, f.dir, "checkout", "--quiet", "--detach", rep.Steps[0].Commit)
	if err := os.MkdirAll(filepath.Join(f.dir, "docs", "references"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, f.dir, "mv", wf, "docs/references/map-x.md")
	tree := mustGit(t, f.dir, "write-tree")
	forged := mustGit(t, f.dir, "commit-tree", tree, "-p", rep.Base, "-m", "forged")
	rep.Steps[0].Commit, rep.Steps[0].Tree = forged, tree
	rep.Steps[0].Regenerated = []string{"docs/references/map-x.md"}
	gh := newFakeGitHub(t, f, prs)
	err := lander(f, gh).Land(context.Background(), rep)
	if err == nil || !strings.Contains(err.Error(), wf) || len(gh.merges) != 0 {
		t.Fatalf("err %v, merges %v — want the moved workflow named and nothing pushed or merged", err, gh.merges)
	}
}

func TestLandRefusesALotJSONThatDoesNotMatchItsCommits(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	prs := []PR{f.pr(1, map[string]string{"b.txt": "b\n"})}
	rep := greenLot(t, f, prs)
	rep.Steps[0].Tree = rep.BaseTree
	gh := newFakeGitHub(t, f, prs)
	err := lander(f, gh).Land(context.Background(), rep)
	if err == nil || !strings.Contains(err.Error(), "lot.json does not match") || len(gh.merges) != 0 {
		t.Fatalf("err %v, merges %v — want the edited lot.json refused", err, gh.merges)
	}
}

func TestPRCodeEnvDropsTheSecretsAndKeepsTheRest(t *testing.T) {
	t.Setenv("GH_TOKEN", "fake-gh")
	t.Setenv("ANTHROPIC_API_KEY", "fake-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "fake-aws")
	t.Setenv("SSH_AUTH_SOCK", "/tmp/fake.sock")
	t.Setenv("GH_CONFIG_DIR", "/home/someone/.config/gh")
	t.Setenv("KEEP_ME", "yes")
	t.Setenv("GIT_DIR", "/operator/checkout/.git")
	t.Setenv("GIT_WORK_TREE", "/operator/checkout")
	env := prCodeEnv("/empty", "EXTRA=1")
	for _, kv := range env {
		for _, bad := range []string{"fake-gh", "fake-key", "fake-aws", "/tmp/fake.sock", "/home/someone/.config/gh", "/operator/checkout"} {
			if strings.Contains(kv, bad) {
				t.Errorf("a secret reached pull request code: %s", kv)
			}
		}
	}
	for _, want := range []string{"KEEP_ME=yes", "GH_CONFIG_DIR=/empty", "EXTRA=1", "PATH=" + os.Getenv("PATH")} {
		if !slices.Contains(env, want) {
			t.Errorf("missing %q from the scrubbed environment", want)
		}
	}
}

func TestStateBaseIsOutsideTheCheckout(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/state")
	if got, _ := stateBase(); got != "/state/iterion/ci-train" {
		t.Fatalf("stateBase = %q, want under XDG_STATE_HOME", got)
	}
	home := t.TempDir()
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", home)
	if got, _ := stateBase(); got != filepath.Join(home, ".local", "state", "iterion", "ci-train") {
		t.Fatalf("stateBase = %q, want ~/.local/state/iterion/ci-train", got)
	}
}

func TestParseQueue(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     []int
		err      string
	}{
		{"entries", `{"data":{"repository":{"mergeQueue":{"entries":{"nodes":[{"pullRequest":{"number":7}},{"pullRequest":{"number":9}}]}}}}}`, []int{7, 9}, ""},
		{"empty queue", `{"data":{"repository":{"mergeQueue":{"entries":{"nodes":[]}}}}}`, nil, ""},
		{"no queue on main", `{"data":{"repository":{"mergeQueue":null}}}`, nil, ""},
		{"no repository", `{"data":{"repository":null}}`, nil, "cannot tell"},
		{"an error answer", `{"errors":[{"message":"API rate limit exceeded"}]}`, nil, "rate limit"},
	} {
		got, err := parseQueue([]byte(tc.in))
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: err %v, want %q", tc.name, err, tc.err)
			}
			continue
		}
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v %v, want %v", tc.name, got, err, tc.want)
		}
	}
}

func TestTouchedPathsReadsTheCommitNotGitHubsList(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	pr := f.pr(1, map[string]string{"b.txt": "b\n", "scripts/ci/x.sh": "x\n"})
	f.train(&markerGate{})
	got, err := touchedPaths(context.Background(), &gitRunner{}, f.dir, f.base, pr.HeadSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got, "scripts/ci/x.sh") || !slices.Contains(got, "b.txt") {
		t.Fatalf("touched %v, want b.txt and scripts/ci/x.sh", got)
	}
	_ = io.Discard
}

// gh's arguments carry the pull request's title and every commit message:
// none of it may reach an error (and from there lot.json and a comment).
func TestGhErrorsCarryNoArguments(t *testing.T) {
	bin := t.TempDir()
	script := "#!/usr/bin/env bash\necho 'HTTP 502: Bad Gateway' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	err := ghCLI{Repo: "o/r"}.Merge(context.Background(), 7, "abc", "TITLE-MARKER (#7)", "BODY-MARKER not mergeable")
	if err == nil || strings.Contains(err.Error(), "TITLE-MARKER") || strings.Contains(err.Error(), "BODY-MARKER") || !strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("err %v, want gh's stderr without the subject or body", err)
	}
}

// Once every pull request landed, a worktree that cannot be removed is a
// warning: the exit code must still say the lot landed.
func TestALandedLotIsNotUnsaidByAFailedCleanup(t *testing.T) {
	isolateGit(t)
	repo := t.TempDir()
	mustGit(t, repo, "init", "--quiet")
	t.Chdir(repo)
	var out strings.Builder
	err := cleanupAfterLanding(context.Background(), &gitRunner{}, filepath.Join(t.TempDir(), "never-registered"), "t1", &out)
	if err != nil {
		t.Fatalf("cleanup failure after a landing returned %v, want nil (exit 0)", err)
	}
	if !strings.Contains(out.String(), "landed, but its worktree stays") || !strings.Contains(out.String(), "clean -id t1") {
		t.Fatalf("stderr %q, want the warning with the clean command", out.String())
	}
}

// The state base may be reached through a symlink ($XDG_STATE_HOME, $HOME).
// git registers a worktree under its real path, and clean finds it there.
func TestCleanFindsTheWorktreeUnderASymlinkedStateBase(t *testing.T) {
	cleanRepo(t)
	repo, _ := os.Getwd()
	real := filepath.Join(t.TempDir(), "real")
	tree := filepath.Join(real, "iterion", "ci-train", "001", "tree")
	mustGit(t, repo, "worktree", "add", "--quiet", tree)
	link := filepath.Join(filepath.Dir(real), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	removed, err := removeWorktree(context.Background(), &gitRunner{}, filepath.Join(link, "iterion", "ci-train", "001"))
	if err != nil || removed != tree {
		t.Fatalf("removeWorktree under a symlinked state base: %q, %v — want %s removed", removed, err, tree)
	}
	if list := mustGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, tree) {
		t.Fatalf("the worktree is still registered:\n%s", list)
	}
}

// fakeGhAPI puts on PATH a gh that answers `gh api <path>` with the file
// answers[path] and fails on any other call.
func fakeGhAPI(t *testing.T, answers map[string]string) {
	t.Helper()
	bin, dir := t.TempDir(), t.TempDir()
	for path, body := range answers {
		name := strings.NewReplacer("/", "_", "?", "_", "&", "_", "=", "_").Replace(path)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script := `#!/usr/bin/env bash
f="$FAKE_GH_DIR/$(printf '%s' "$2" | tr '/?&=' '____')"
if [ "$1" = api ] && [ "$#" -eq 2 ] && [ -f "$f" ]; then exec cat "$f"; fi
echo "fake gh: no answer for $*" >&2
exit 1
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_GH_DIR", dir)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func pullJSON(t *testing.T, n int, body any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"number": n, "title": "change", "body": body, "state": "open", "draft": false, "changed_files": 0, "merged": false,
		"user": map[string]any{"login": "someone"}, "base": map[string]any{"ref": "main"},
		"head": map[string]any{"ref": "pr", "sha": "abc1234567890", "repo": map[string]any{"full_name": "o/r"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The door's production readers, through gh: the pull request's description
// (a record body, and GitHub's "body": null) and every page of a commit's
// statuses — Revi's newest status sits on the second page here.
func TestGhReadsTheDescriptionAndEveryStatusPage(t *testing.T) {
	const sha = "abc1234567890"
	record := "Adds b.\r\n\r\n**Adversarial-Rounds**: 2\r\n**Adversarial-Model**: claude-opus-5-5\r\n"
	var page1 []CommitStatus
	for i := 1; i <= 100; i++ {
		page1 = append(page1, CommitStatus{ID: int64(i), Context: reviContext, State: "success"})
	}
	p1, _ := json.Marshal(page1)
	p2, _ := json.Marshal([]CommitStatus{{ID: 150, Context: reviContext, State: "failure"}, {ID: 160, Context: "vetty/review", State: "success"}})
	fakeGhAPI(t, map[string]string{
		"repos/o/r/pulls/7":                                          pullJSON(t, 7, record),
		"repos/o/r/pulls/7/files?per_page=100&page=1":                "[]",
		"repos/o/r/pulls/8":                                          pullJSON(t, 8, nil),
		"repos/o/r/pulls/8/files?per_page=100&page=1":                "[]",
		"repos/o/r/commits/" + sha + "/statuses?per_page=100&page=1": string(p1),
		"repos/o/r/commits/" + sha + "/statuses?per_page=100&page=2": string(p2),
	})
	ctx := context.Background()
	gh := ghCLI{Repo: "o/r"}
	pr, err := gh.PullRequest(ctx, 7)
	if err != nil || pr.Body != record {
		t.Fatalf("#7: body %q, err %v — want the description as GitHub serves it", pr.Body, err)
	}
	if pr8, err := gh.PullRequest(ctx, 8); err != nil || pr8.Body != "" {
		t.Fatalf("#8: body %q, err %v — want an empty description for a null body", pr8.Body, err)
	}
	statuses, err := gh.CommitStatuses(ctx, sha)
	if err != nil || len(statuses) != 102 || newestState(statuses, reviContext) != "failure" {
		t.Fatalf("%d statuses, newest %q, err %v — want both pages read and Revi's newest a failure", len(statuses), newestState(statuses, reviContext), err)
	}
	l := &Lander{GH: gh}
	if r, err := l.readReview(ctx, sha, pr.Body); err != nil || !r.ok || r.text != "local adversarial loop, 2 round(s), model claude-opus-5-5" {
		t.Fatalf("#7 read through gh: %+v, %v — want its description's loop counted", r, err)
	}
	if r, err := l.readReview(ctx, sha, ""); err != nil || r.ok || !strings.HasPrefix(r.text, fmt.Sprintf("%s failure on %s", reviContext, short(sha))) {
		t.Fatalf("#8 read through gh: %+v, %v — want Revi's newest failure, read on the second page", r, err)
	}
}

// cleanRepo is a repository with one commit, the current directory: the
// worktrees the clean witnesses register hang off it.
func cleanRepo(t *testing.T) {
	t.Helper()
	isolateGit(t)
	repo := t.TempDir()
	mustGit(t, repo, "init", "--quiet")
	writeFiles(t, repo, map[string]string{"a.txt": "a\n"})
	mustGit(t, repo, "add", "--", "a.txt")
	mustGit(t, repo, "commit", "--quiet", "-m", "base")
	t.Chdir(repo)
}

// A tree that is a symlink to another worktree is not the train's. The
// directories above the tree are matched resolved, and git lists the other
// worktree under its own path: following the tree itself had the symlink
// read as that worktree, and `git worktree remove --force` take it with its
// uncommitted files.
func TestCleanRefusesATreeThatIsASymlinkToAnotherWorktree(t *testing.T) {
	cleanRepo(t)
	repo, _ := os.Getwd()
	victim := filepath.Join(t.TempDir(), "victim")
	mustGit(t, repo, "worktree", "add", "--quiet", victim)
	keep := filepath.Join(victim, "keep.txt")
	if err := os.WriteFile(keep, []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(t.TempDir(), "state")
	root := filepath.Join(state, "iterion", "ci-train", "004")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(root, "tree")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", state)
	var out strings.Builder
	err := cmdClean(context.Background(), []string{"-id", "004"}, &out)
	if err == nil {
		t.Fatalf("clean of a train whose tree is a symlink to another worktree: no error — want a refusal; said %q", out.String())
	}
	if _, statErr := os.Stat(keep); statErr != nil {
		t.Fatalf("the other worktree's uncommitted file is gone: %v", statErr)
	}
	if list := mustGit(t, repo, "worktree", "list", "--porcelain"); !strings.Contains(list, "worktree "+victim+"\n") {
		t.Fatalf("the other worktree is no longer registered:\n%s", list)
	}
}

// A tree whose directory is gone stays registered — and costs every sandboxed
// session its deny path — until `clean` finds it: git lists it under its
// physical path, through a symlinked state base too.
func TestCleanRemovesARegistrationWhoseTreeIsGoneUnderASymlinkedBase(t *testing.T) {
	cleanRepo(t)
	repo, _ := os.Getwd()
	real := filepath.Join(t.TempDir(), "real")
	root := filepath.Join(real, "iterion", "ci-train", "003")
	tree := filepath.Join(root, "tree")
	mustGit(t, repo, "worktree", "add", "--quiet", tree)
	if err := os.Rename(tree, filepath.Join(root, "moved-away")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(filepath.Dir(real), "link"))
	if err := os.Symlink(real, os.Getenv("XDG_STATE_HOME")); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := cmdClean(context.Background(), []string{"-id", "003"}, &out); err != nil {
		t.Fatalf("clean of a train whose tree is gone, under a symlinked state base: %v", err)
	}
	if list := mustGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, "worktree "+tree+"\n") {
		t.Fatalf("the worktree is still registered:\n%s", list)
	}
	if said := out.String(); !strings.Contains(said, "worktree of 003 removed ("+tree+"); evidence kept in ") {
		t.Fatalf("clean says %q — want the removal told, naming the path git held the tree under and the evidence's place", said)
	}
}

// The train's whole directory can be gone with the registration left — a
// state base under /tmp after a reboot. `clean` still finds the registration
// under the physical path, and promises no evidence that went with the
// directory.
func TestCleanRemovesARegistrationWhoseDirectoryIsGone(t *testing.T) {
	cleanRepo(t)
	repo, _ := os.Getwd()
	real := filepath.Join(t.TempDir(), "real")
	root := filepath.Join(real, "iterion", "ci-train", "004")
	tree := filepath.Join(root, "tree")
	mustGit(t, repo, "worktree", "add", "--quiet", tree)
	if err := os.Rename(root, filepath.Join(filepath.Dir(root), "moved-away")); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(filepath.Dir(real), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", link)
	var out strings.Builder
	if err := cmdClean(context.Background(), []string{"-id", "004"}, &out); err != nil {
		t.Fatalf("clean of a train whose directory is gone: %v", err)
	}
	if list := mustGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, "worktree "+tree+"\n") {
		t.Fatalf("the worktree is still registered:\n%s", list)
	}
	if said := out.String(); !strings.Contains(said, "worktree of 004 removed") || strings.Contains(said, "evidence kept") {
		t.Fatalf("clean says %q — want the removal told, and no evidence promised", said)
	}
}

// A train's directory is one the train made: never a symlink. One that points
// to another train's directory had clean take that train's tree, with its
// uncommitted files.
func TestCleanRefusesATrainDirectoryThatIsASymlink(t *testing.T) {
	cleanRepo(t)
	repo, _ := os.Getwd()
	state := filepath.Join(t.TempDir(), "state")
	trains := filepath.Join(state, "iterion", "ci-train")
	other := filepath.Join(trains, "B", "tree")
	mustGit(t, repo, "worktree", "add", "--quiet", other)
	keep := filepath.Join(other, "uncommitted.txt")
	if err := os.WriteFile(keep, []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(trains, "B"), filepath.Join(trains, "A")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", state)
	var out strings.Builder
	err := cmdClean(context.Background(), []string{"-id", "A"}, &out)
	if err == nil || !strings.Contains(err.Error(), "is a symlink") {
		t.Fatalf("clean of a train whose directory is a symlink to another train's: %v (said %q) — want a refusal naming the symlink", err, out.String())
	}
	if _, statErr := os.Stat(keep); statErr != nil {
		t.Fatalf("the other train's uncommitted file is gone: %v", statErr)
	}
	if list := mustGit(t, repo, "worktree", "list", "--porcelain"); !strings.Contains(list, "worktree "+other+"\n") {
		t.Fatalf("the other train's worktree is no longer registered:\n%s", list)
	}
}

// danglingBase registers a train's tree through a state base that is a
// symlink, then has the symlink dangle: the directory it named moves to
// moved. git keeps the registration under the physical path it was given.
func danglingBase(t *testing.T, id string) (repo, link, tree, moved string) {
	t.Helper()
	cleanRepo(t)
	repo, _ = os.Getwd()
	base := t.TempDir()
	real := filepath.Join(base, "real")
	link = filepath.Join(base, "link")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "worktree", "add", "--quiet", filepath.Join(link, "iterion", "ci-train", id, "tree"))
	tree = filepath.Join(real, "iterion", "ci-train", id, "tree")
	moved = filepath.Join(base, "moved")
	if err := os.Rename(real, moved); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", link)
	return repo, link, tree, moved
}

// A symlink above the tree can dangle with the registration left: the base it
// named moved or is gone. Nothing resolves it any more, and git lists the
// tree under the path the symlink led to when the train ran. clean finds that
// registration by the train's own path — iterion/ci-train/<id>/tree — and
// removes it when its directory is gone: only git's record goes.
func TestCleanRemovesARegistrationUnderADanglingStateBase(t *testing.T) {
	repo, _, tree, moved := danglingBase(t, "005")
	if err := os.Rename(moved, moved+"-gone"); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := cmdClean(context.Background(), []string{"-id", "005"}, &out); err != nil {
		t.Fatalf("clean of a train whose state base dangles: %v", err)
	}
	if list := mustGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, "worktree "+tree+"\n") {
		t.Fatalf("the worktree is still registered:\n%s", list)
	}
	if said := out.String(); !strings.Contains(said, "worktree of 005 removed") || !strings.Contains(said, tree) {
		t.Fatalf("clean says %q — want the removal told, naming the path git held it under", said)
	}
}

// The same registration whose directory still exists elsewhere is not one
// clean can tell is the train's: it names it and the command, and removes
// nothing.
func TestCleanNamesATrainTreeItFindsElsewhereAndRemovesNothing(t *testing.T) {
	repo, _, _, moved := danglingBase(t, "005")
	// moved is the old base: the registration's directory is gone, so put a
	// tree back where git holds it — a base that came back at another place.
	elsewhere := filepath.Join(filepath.Dir(moved), "real")
	if err := os.Rename(moved, elsewhere); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(os.Getenv("XDG_STATE_HOME"), os.Getenv("XDG_STATE_HOME")+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(filepath.Dir(moved), "empty"), os.Getenv("XDG_STATE_HOME")); err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(elsewhere, "iterion", "ci-train", "005", "tree")
	keep := filepath.Join(tree, "uncommitted.txt")
	if err := os.WriteFile(keep, []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	err := cmdClean(context.Background(), []string{"-id", "005"}, &out)
	if err == nil || !strings.Contains(err.Error(), tree) || !strings.Contains(err.Error(), "git worktree remove") {
		t.Fatalf("clean of a train tree git lists at another place: %v (said %q) — want a refusal naming %s and the command", err, out.String(), tree)
	}
	if _, statErr := os.Stat(keep); statErr != nil {
		t.Fatalf("the tree's uncommitted file is gone: %v", statErr)
	}
	if list := mustGit(t, repo, "worktree", "list", "--porcelain"); !strings.Contains(list, "worktree "+tree+"\n") {
		t.Fatalf("the tree is no longer registered:\n%s", list)
	}
}

// repointedBase registers a train's tree through a state base that is a
// symlink, then points the symlink elsewhere: nothing resolves to the path
// git holds any more, the link text included. It returns the tree's
// registered path.
func repointedBase(t *testing.T, id string) (repo, tree string) {
	t.Helper()
	cleanRepo(t)
	repo, _ = os.Getwd()
	base := t.TempDir()
	real := filepath.Join(base, "real")
	link := filepath.Join(base, "link")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "worktree", "add", "--quiet", "--detach", filepath.Join(link, "iterion", "ci-train", id, "tree"))
	if err := os.Rename(link, link+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "elsewhere"), link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", link)
	return repo, filepath.Join(real, "iterion", "ci-train", id, "tree")
}

// A symlink anywhere above the train's directory — the base itself, or its
// iterion or ci-train component pointed at a bigger disk — can dangle with
// the registration left. Its link text still names where it led, the path git
// holds the tree under: clean follows it, and removes that registration and
// no other.
func TestCleanFollowsADanglingSymlinkAboveTheTrainThroughItsLinkText(t *testing.T) {
	for _, component := range []string{"iterion", "ci-train"} {
		t.Run(component, func(t *testing.T) {
			cleanRepo(t)
			repo, _ := os.Getwd()
			base := t.TempDir()
			state := filepath.Join(base, "state")
			disk := filepath.Join(base, "disk", "trains")
			at := filepath.Join(state, "iterion")
			if component == "ci-train" {
				at = filepath.Join(at, "ci-train")
			}
			if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(disk, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(disk, at); err != nil {
				t.Fatal(err)
			}
			t.Setenv("XDG_STATE_HOME", state)
			root, err := trainRoot("A")
			if err != nil {
				t.Fatal(err)
			}
			mustGit(t, repo, "worktree", "add", "--quiet", "--detach", filepath.Join(root, "tree"))
			tree := filepath.Join(disk, "A", "tree")
			if component == "iterion" {
				tree = filepath.Join(disk, "ci-train", "A", "tree")
			}
			if list := mustGit(t, repo, "worktree", "list", "--porcelain"); !strings.Contains(list, "worktree "+tree+"\n") {
				t.Fatalf("setup: git does not hold the tree at %s:\n%s", tree, list)
			}
			if err := os.Rename(filepath.Join(base, "disk"), filepath.Join(base, "disk-gone")); err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			if err := cmdClean(context.Background(), []string{"-id", "A"}, &out); err != nil {
				t.Fatalf("clean of a train under a dangling %s symlink: %v", component, err)
			}
			if list := mustGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, "worktree "+tree+"\n") {
				t.Fatalf("the worktree is still registered:\n%s", list)
			}
			if said := out.String(); !strings.Contains(said, "worktree of A removed ("+tree+")") {
				t.Fatalf("clean says %q — want the removal of %s told", said, tree)
			}
		})
	}
}

// A symlink that led to the train's tree and is gone — deleted, not dangling
// — leaves nothing to follow, and a registration that does not end with the
// train's own path. clean cannot tell it is the train's: it names the gone
// registrations ending with <id>/tree, and removes none.
func TestCleanNamesAGoneTreeItCannotTellIsTheTrains(t *testing.T) {
	cleanRepo(t)
	repo, _ := os.Getwd()
	base := t.TempDir()
	state := filepath.Join(base, "state")
	disk := filepath.Join(base, "disk", "trains")
	at := filepath.Join(state, "iterion", "ci-train")
	if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(disk, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(disk, at); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", state)
	root, err := trainRoot("A")
	if err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "worktree", "add", "--quiet", "--detach", filepath.Join(root, "tree"))
	tree := filepath.Join(disk, "A", "tree")
	// A live worktree whose path merely ends with A/tree is not a gone
	// registration: it is never named.
	live := filepath.Join(t.TempDir(), "other", "A", "tree")
	mustGit(t, repo, "worktree", "add", "--quiet", "--detach", live)
	// Nor is one whose directory is there without its .git.
	husk := filepath.Join(t.TempDir(), "husk", "A", "tree")
	mustGit(t, repo, "worktree", "add", "--quiet", "--detach", husk)
	if err := os.Rename(filepath.Join(husk, ".git"), filepath.Join(husk, "dot-git-moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(at, at+"-gone"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(base, "disk"), filepath.Join(base, "disk-gone")); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	err = cmdClean(context.Background(), []string{"-id", "A"}, &out)
	if err == nil || !strings.Contains(err.Error(), tree+" (gone)") || strings.Contains(err.Error(), live) || strings.Contains(err.Error(), husk) {
		t.Fatalf("clean of a train whose base symlink is gone: %v (said %q) — want a refusal naming %s as gone, and not the live %s", err, out.String(), tree, live)
	}
	if list := mustGit(t, repo, "worktree", "list", "--porcelain"); !strings.Contains(list, "worktree "+tree+"\n") {
		t.Fatalf("a registration clean could not tell is the train's was removed:\n%s", list)
	}
}

// A registration ending with the train's path that is locked is named as
// locked, with what unlocks it: `git worktree remove --force` alone refuses a
// locked tree.
func TestCleanNamesALockedTrainTreeAndHowToUnlockIt(t *testing.T) {
	repo, tree := repointedBase(t, "007")
	mustGit(t, repo, "worktree", "lock", "--reason", "kept by hand", tree)
	if err := os.Rename(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(tree)))), filepath.Join(t.TempDir(), "gone")); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	err := cmdClean(context.Background(), []string{"-id", "007"}, &out)
	if err == nil || !strings.Contains(err.Error(), tree+" (locked") || !strings.Contains(err.Error(), "git worktree unlock") {
		t.Fatalf("clean of a locked train tree: %v (said %q) — want it named as locked, with `git worktree unlock`", err, out.String())
	}
	if list := mustGit(t, repo, "worktree", "list", "--porcelain"); !strings.Contains(list, "worktree "+tree+"\n") {
		t.Fatalf("the locked tree is no longer registered:\n%s", list)
	}
}

// git calls a registration prunable when its directory holds no .git, the
// directory itself still there. clean removes a registration only when
// nothing is at its path: one whose directory came back is named, and
// nothing in it is touched.
func TestCleanRemovesNothingFromATrainTreeBackWithoutItsGit(t *testing.T) {
	repo, tree := repointedBase(t, "010")
	if err := os.Rename(filepath.Join(tree, ".git"), filepath.Join(tree, "dot-git-moved")); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(tree, "precious.txt")
	if err := os.WriteFile(keep, []byte("p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if list := mustGit(t, repo, "worktree", "list", "--porcelain"); !strings.Contains(list, "prunable") {
		t.Fatalf("setup: git does not call the tree prunable:\n%s", list)
	}
	var out strings.Builder
	err := cmdClean(context.Background(), []string{"-id", "010"}, &out)
	if err == nil || !strings.Contains(err.Error(), tree+" (something is at its path") || strings.Contains(err.Error(), "validation failed") {
		t.Fatalf("clean of a train tree whose directory came back: %v (said %q) — want it named, its directory there, and no removal tried", err, out.String())
	}
	if _, serr := os.Stat(keep); serr != nil {
		t.Fatalf("a file in the tree is gone: %v", serr)
	}
}

// Two gone registrations end with the train's path: clean cannot tell which
// is the train's. It names both and removes neither.
func TestCleanNamesTwoRegistrationsEndingWithTheTrainsPathAndRemovesNeither(t *testing.T) {
	repo, tree := repointedBase(t, "008")
	other := filepath.Join(t.TempDir(), "oldstate")
	otherTree := filepath.Join(other, "iterion", "ci-train", "008", "tree")
	mustGit(t, repo, "worktree", "add", "--quiet", "--detach", otherTree)
	for _, dir := range []string{filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(tree)))), other} {
		if err := os.Rename(dir, dir+"-gone"); err != nil {
			t.Fatal(err)
		}
	}
	var out strings.Builder
	err := cmdClean(context.Background(), []string{"-id", "008"}, &out)
	if err == nil || strings.Count(err.Error(), tree+" (") != 1 || strings.Count(err.Error(), otherTree+" (") != 1 {
		t.Fatalf("clean with two registrations ending with the train's path: %v (said %q) — want a refusal naming each once", err, out.String())
	}
	list := mustGit(t, repo, "worktree", "list", "--porcelain")
	if !strings.Contains(list, "worktree "+tree+"\n") || !strings.Contains(list, "worktree "+otherTree+"\n") {
		t.Fatalf("a registration was removed:\n%s", list)
	}
}

// The worktree list is read NUL-separated: a state base whose path holds a
// newline still names the tree whole.
func TestCleanRemovesATrainTreeUnderAStateBaseWhoseNameHoldsANewline(t *testing.T) {
	cleanRepo(t)
	repo, _ := os.Getwd()
	state := filepath.Join(t.TempDir(), "st\nate")
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", state)
	root, err := trainRoot("N")
	if err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(root, "tree")
	mustGit(t, repo, "worktree", "add", "--quiet", "--detach", tree)
	var out strings.Builder
	if err := cmdClean(context.Background(), []string{"-id", "N"}, &out); err != nil {
		t.Fatalf("clean under a state base whose name holds a newline: %v", err)
	}
	if z := mustGit(t, repo, "worktree", "list", "--porcelain", "-z"); strings.Contains(z, "worktree "+tree+"\x00") {
		t.Fatalf("the worktree is still registered: %q", z)
	}
}

// A train's directory that is not there holds no evidence: clean says so,
// and promises none — a base moved away keeps its lot.json at a place clean
// does not know.
func TestCleanPromisesNoEvidenceWhereTheTrainsDirectoryIsNotThere(t *testing.T) {
	_, _, _, moved := danglingBase(t, "009")
	if err := os.WriteFile(filepath.Join(moved, "iterion", "ci-train", "009", "lot.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := cmdClean(context.Background(), []string{"-id", "009"}, &out); err != nil {
		t.Fatalf("clean of a train whose base moved: %v", err)
	}
	root, _ := trainRoot("009")
	if said := out.String(); !strings.Contains(said, root+" does not exist: no evidence there") || strings.Contains(said, "the evidence with it") {
		t.Fatalf("clean says %q — want no evidence promised, and none declared lost", said)
	}
}

// The base symlink points elsewhere since the train ran, and the train's
// directory is gone: nothing leads to the path git holds any more. That
// registration is the only one ending with the train's own path, gone and
// not locked: clean removes it, and says the path it removed.
func TestCleanRemovesTheTrainsOnlyGoneRegistrationUnderARepointedBase(t *testing.T) {
	repo, tree := repointedBase(t, "011")
	if err := os.Rename(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(tree)))), filepath.Join(t.TempDir(), "gone")); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := cmdClean(context.Background(), []string{"-id", "011"}, &out); err != nil {
		t.Fatalf("clean of a train whose base was repointed: %v", err)
	}
	if list := mustGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, "worktree "+tree+"\n") {
		t.Fatalf("the worktree is still registered:\n%s", list)
	}
	if said := out.String(); !strings.Contains(said, "worktree of 011 removed ("+tree+")") {
		t.Fatalf("clean says %q — want the removal of %s told", said, tree)
	}
}

// A relative symlink is read from the directory that holds it, resolved: its
// `..` is the physical parent. Here the base is reached through a symlink
// that lives elsewhere, so a lexical `..` would name another place, and the
// registration would not be found.
func TestCleanReadsADanglingRelativeSymlinkFromItsPhysicalDirectory(t *testing.T) {
	cleanRepo(t)
	repo, _ := os.Getwd()
	base := t.TempDir()
	realState := filepath.Join(base, "realstate")
	disk := filepath.Join(base, "disk", "trains")
	if err := os.MkdirAll(filepath.Join(realState, "iterion"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(disk, 0o755); err != nil {
		t.Fatal(err)
	}
	// realstate/iterion/ci-train -> ../../disk/trains, read from realstate/iterion.
	if err := os.Symlink(filepath.Join("..", "..", "disk", "trains"), filepath.Join(realState, "iterion", "ci-train")); err != nil {
		t.Fatal(err)
	}
	stateLink := filepath.Join(base, "a", "b", "state")
	if err := os.MkdirAll(filepath.Dir(stateLink), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realState, stateLink); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", stateLink)
	root, err := trainRoot("R")
	if err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "worktree", "add", "--quiet", "--detach", filepath.Join(root, "tree"))
	tree := filepath.Join(disk, "R", "tree")
	if list := mustGit(t, repo, "worktree", "list", "--porcelain"); !strings.Contains(list, "worktree "+tree+"\n") {
		t.Fatalf("setup: git does not hold the tree at %s:\n%s", tree, list)
	}
	if err := os.Rename(filepath.Join(base, "disk"), filepath.Join(base, "disk-gone")); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := cmdClean(context.Background(), []string{"-id", "R"}, &out); err != nil {
		t.Fatalf("clean of a train under a dangling relative symlink: %v", err)
	}
	if list := mustGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, "worktree "+tree+"\n") {
		t.Fatalf("the worktree is still registered:\n%s", list)
	}
}

// trainUnderLinks registers train id's tree under the state base
// <base>/state, whose iterion/ci-train component is the symlink text names,
// made after the directories dirs exist; links are extra symlinks, path →
// text. It returns the repository and the state base.
func trainUnderLinks(t *testing.T, base, id, text string, dirs []string, links map[string]string) (repo, state string) {
	t.Helper()
	cleanRepo(t)
	repo, _ = os.Getwd()
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for at, to := range links {
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(to, at); err != nil {
			t.Fatal(err)
		}
	}
	state = filepath.Join(base, "state")
	if err := os.MkdirAll(filepath.Join(state, "iterion"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(text, filepath.Join(state, "iterion", "ci-train")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", state)
	root, err := trainRoot(id)
	if err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "worktree", "add", "--quiet", "--detach", filepath.Join(root, "tree"))
	return repo, state
}

// A `..` after a name in a link text is resolved through that name, which may
// be a symlink: a lexical reading names another place. A dangling link whose
// text climbs after a name had clean take a LIVE worktree at the lexical
// place, uncommitted files included. The climb is resolved physically, as the
// kernel does: the live worktree is kept, and the train's gone registration —
// the one the text names — is removed.
func TestCleanReadsALinkTextThatClimbsAfterANamePhysically(t *testing.T) {
	for _, form := range []string{"relative", "absolute", "relative-twice"} {
		t.Run(form, func(t *testing.T) {
			base := t.TempDir()
			far := filepath.Join(base, "far", "p")
			iter := filepath.Join(base, "state", "iterion")
			text := "a/../b"
			if form == "relative-twice" {
				// Up to state, back into iterion, through a, up again.
				text = "../iterion/a/../b"
			}
			links := map[string]string{filepath.Join(iter, "a"): filepath.Join(far, "q")}
			if form == "absolute" {
				// <base>/s/a -> far/p/q, the text <base>/s/a/../b.
				text = filepath.Join(base, "s", "a") + "/../b"
				links = map[string]string{filepath.Join(base, "s", "a"): filepath.Join(far, "q")}
			}
			repo, _ := trainUnderLinks(t, base, "A", text, []string{filepath.Join(far, "q"), filepath.Join(far, "b")}, links)
			train := filepath.Join(far, "b", "A", "tree")
			if list := mustGit(t, repo, "worktree", "list", "--porcelain"); !strings.Contains(list, "worktree "+train+"\n") {
				t.Fatalf("setup: git does not hold the train at %s:\n%s", train, list)
			}
			// The live worktree at the lexical reading of the text.
			lexical := filepath.Join(iter, "b", "A", "tree")
			if form == "absolute" {
				lexical = filepath.Join(base, "s", "b", "A", "tree")
			}
			mustGit(t, repo, "worktree", "add", "--quiet", "--detach", lexical)
			keep := filepath.Join(lexical, "uncommitted.txt")
			if err := os.WriteFile(keep, []byte("u\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(far, "b"), filepath.Join(far, "b-gone")); err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			err := cmdClean(context.Background(), []string{"-id", "A"}, &out)
			if _, serr := os.Stat(keep); serr != nil {
				t.Fatalf("clean took a live worktree that is not the train's: %v (clean: %v, said %q)", serr, err, out.String())
			}
			list := mustGit(t, repo, "worktree", "list", "--porcelain")
			if !strings.Contains(list, "worktree "+lexical+"\n") {
				t.Fatalf("the live worktree is no longer registered:\n%s", list)
			}
			if err != nil || strings.Contains(list, "worktree "+train+"\n") {
				t.Fatalf("clean: %v (said %q) — want the train's gone registration %s removed:\n%s", err, out.String(), train, list)
			}
		})
	}
}

// ln -s keeps the trailing slash of a tab-completed target. The link text
// is read cleaned: a trailing slash does not repeat its last name.
func TestCleanFollowsADanglingLinkTextWithATrailingSlash(t *testing.T) {
	base := t.TempDir()
	disk := filepath.Join(base, "disk", "trains")
	repo, _ := trainUnderLinks(t, base, "A", disk+"/", []string{disk}, nil)
	tree := filepath.Join(disk, "A", "tree")
	if err := os.Rename(filepath.Join(base, "disk"), filepath.Join(base, "disk-gone")); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := cmdClean(context.Background(), []string{"-id", "A"}, &out); err != nil {
		t.Fatalf("clean of a train under a dangling link whose text ends with a slash: %v", err)
	}
	if list := mustGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, "worktree "+tree+"\n") {
		t.Fatalf("the worktree is still registered:\n%s", list)
	}
}

// Two dangling links in a row are followed: the second one's text names
// where the tree was.
func TestCleanFollowsTwoDanglingLinksInARow(t *testing.T) {
	base := t.TempDir()
	disk := filepath.Join(base, "disk", "trains")
	hop := filepath.Join(base, "hop")
	repo, _ := trainUnderLinks(t, base, "A", hop, []string{disk}, map[string]string{hop: disk})
	tree := filepath.Join(disk, "A", "tree")
	if err := os.Rename(filepath.Join(base, "disk"), filepath.Join(base, "disk-gone")); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := cmdClean(context.Background(), []string{"-id", "A"}, &out); err != nil {
		t.Fatalf("clean of a train under two dangling links: %v", err)
	}
	if list := mustGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, "worktree "+tree+"\n") {
		t.Fatalf("the worktree is still registered:\n%s", list)
	}
}

// A link whose text climbs back onto itself ("x/../ci-train", x a symlink)
// is not followed: clean names what it finds, and never reports a loop the
// kernel does not see.
func TestCleanNamesInsteadOfLoopingOnALinkTextThatClimbsBackOntoItself(t *testing.T) {
	base := t.TempDir()
	far := filepath.Join(base, "far", "q")
	iter := filepath.Join(base, "state", "iterion")
	cleanRepo(t)
	repo, _ := os.Getwd()
	if err := os.MkdirAll(iter, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(far, 0o755); err != nil {
		t.Fatal(err)
	}
	// The tree is registered while ci-train is a plain link to a disk.
	disk := filepath.Join(base, "disk", "trains")
	if err := os.MkdirAll(disk, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(disk, filepath.Join(iter, "ci-train")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	root, _ := trainRoot("A")
	mustGit(t, repo, "worktree", "add", "--quiet", "--detach", filepath.Join(root, "tree"))
	tree := filepath.Join(disk, "A", "tree")
	// Then the disk goes, and ci-train is pointed at x/../ci-train, x -> far/q.
	if err := os.Rename(filepath.Join(base, "disk"), filepath.Join(base, "disk-gone")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(iter, "ci-train"), filepath.Join(iter, "ci-train-old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(far, filepath.Join(iter, "x")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("x/../ci-train", filepath.Join(iter, "ci-train")); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	err := cmdClean(context.Background(), []string{"-id", "A"}, &out)
	if err == nil || strings.Contains(err.Error(), "too many levels") || !strings.Contains(err.Error(), tree+" (gone)") {
		t.Fatalf("clean under a link text that climbs back onto itself: %v (said %q) — want %s named as gone, and no loop reported", err, out.String(), tree)
	}
}

// The advice clean gives is a command line: a path with a space is quoted,
// and the advice, run by a shell, unlocks the tree.
func TestCleanQuotesThePathInTheAdviceItGives(t *testing.T) {
	cleanRepo(t)
	repo, _ := os.Getwd()
	base := filepath.Join(t.TempDir(), "with space")
	real := filepath.Join(base, "real")
	link := filepath.Join(base, "link")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "worktree", "add", "--quiet", "--detach", filepath.Join(link, "iterion", "ci-train", "013", "tree"))
	tree := filepath.Join(real, "iterion", "ci-train", "013", "tree")
	mustGit(t, repo, "worktree", "lock", tree)
	if err := os.Rename(link, link+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "elsewhere"), link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", link)
	var out strings.Builder
	err := cmdClean(context.Background(), []string{"-id", "013"}, &out)
	if err == nil {
		t.Fatalf("clean of a locked tree: no error (said %q)", out.String())
	}
	_, rest, ok := strings.Cut(err.Error(), "`git worktree unlock ")
	advice, _, ok2 := strings.Cut(rest, "` first")
	if !ok || !ok2 {
		t.Fatalf("clean: %v — want the unlock advice", err)
	}
	cmd := exec.Command("sh", "-c", "git worktree unlock "+advice)
	cmd.Dir = repo
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the advice `git worktree unlock %s`, run by sh: %v: %s", advice, err, b)
	}
	if list := mustGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, "locked") {
		t.Fatalf("the advice did not unlock the tree:\n%s", list)
	}
}

// What cannot be read is not said to be there: a registration whose path
// lstat refuses is named as unreadable, with the error.
func TestCleanNamesARegistrationItCannotReadAsSuch(t *testing.T) {
	repo, tree := repointedBase(t, "014")
	trains := filepath.Dir(filepath.Dir(tree))
	if err := os.Rename(filepath.Dir(tree), filepath.Join(t.TempDir(), "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(trains, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(trains, 0o755) })
	var out strings.Builder
	err := cmdClean(context.Background(), []string{"-id", "014"}, &out)
	if err == nil || !strings.Contains(err.Error(), tree+" (cannot be read: ") || strings.Contains(err.Error(), tree+" (something is at its path") {
		t.Fatalf("clean of a registration it cannot read: %v (said %q) — want it named as unreadable", err, out.String())
	}
	if list := mustGit(t, repo, "worktree", "list", "--porcelain"); !strings.Contains(list, "worktree "+tree+"\n") {
		t.Fatalf("the registration was removed:\n%s", list)
	}
}

// A locked tree whose directory is still there is named as locked first:
// unlocking is what clears the way.
func TestCleanNamesALockedTreeThatIsThereAsLocked(t *testing.T) {
	repo, tree := repointedBase(t, "015")
	mustGit(t, repo, "worktree", "lock", tree)
	var out strings.Builder
	err := cmdClean(context.Background(), []string{"-id", "015"}, &out)
	if err == nil || !strings.Contains(err.Error(), tree+" (locked") {
		t.Fatalf("clean of a locked tree that is there: %v (said %q) — want it named as locked", err, out.String())
	}
}

// Something at a registration's path — a dangling symlink there — is not
// nothing: the registration is not removed.
func TestCleanRemovesNothingWhenADanglingLinkSitsAtTheTreesPath(t *testing.T) {
	repo, tree := repointedBase(t, "016")
	if err := os.Rename(tree, tree+"-moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "nowhere"), tree); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	err := cmdClean(context.Background(), []string{"-id", "016"}, &out)
	if err == nil || !strings.Contains(err.Error(), tree+" (something is at its path") {
		t.Fatalf("clean with a dangling link at the tree's path: %v (said %q) — want it named, nothing removed", err, out.String())
	}
	if list := mustGit(t, repo, "worktree", "list", "--porcelain"); !strings.Contains(list, "worktree "+tree+"\n") {
		t.Fatalf("the registration was removed:\n%s", list)
	}
}

// Only a registration ENDING with the train's path is the train's: one nested
// under it is not removed, nor named.
func TestCleanLeavesARegistrationNestedUnderTheTrainsPath(t *testing.T) {
	cleanRepo(t)
	repo, _ := os.Getwd()
	base := t.TempDir()
	nested := filepath.Join(base, "old", "iterion", "ci-train", "017", "tree", "sub")
	mustGit(t, repo, "worktree", "add", "--quiet", "--detach", nested)
	if err := os.Rename(filepath.Join(base, "old"), filepath.Join(base, "old-gone")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	var out strings.Builder
	err := cmdClean(context.Background(), []string{"-id", "017"}, &out)
	if err == nil || strings.Contains(err.Error(), nested) {
		t.Fatalf("clean with a gone registration nested under the train's path: %v (said %q) — want a bare refusal", err, out.String())
	}
	if list := mustGit(t, repo, "worktree", "list", "--porcelain"); !strings.Contains(list, "worktree "+nested+"\n") {
		t.Fatalf("the nested registration was removed:\n%s", list)
	}
}

// ln -s "$PWD/../trains" and ln -s "$(dirname "$0")/../trains" write a link
// text that climbs after a plain directory. Its climb resolves today as it
// did when git registered the train: the dangling link is followed, and the
// train's gone registration removed.
func TestCleanFollowsALinkTextMadeFromAPathAndDotDot(t *testing.T) {
	for _, form := range []string{"absolute", "relative"} {
		t.Run(form, func(t *testing.T) {
			base := t.TempDir()
			work := filepath.Join(base, "work")
			trains := filepath.Join(base, "trains")
			text := work + "/../trains"
			if form == "relative" {
				// Read from <base>/state/iterion: up to <base>, into work, back up.
				text = "../../work/../trains"
			}
			repo, _ := trainUnderLinks(t, base, "A", text, []string{work, trains}, nil)
			tree := filepath.Join(trains, "A", "tree")
			if list := mustGit(t, repo, "worktree", "list", "--porcelain"); !strings.Contains(list, "worktree "+tree+"\n") {
				t.Fatalf("setup: git does not hold %s:\n%s", tree, list)
			}
			if err := os.Rename(trains, trains+"-gone"); err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			if err := cmdClean(context.Background(), []string{"-id", "A"}, &out); err != nil {
				t.Fatalf("clean under a link text %q: %v", text, err)
			}
			if list := mustGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, "worktree "+tree+"\n") {
				t.Fatalf("the train's gone registration stays:\n%s", list)
			}
		})
	}
}

// A climb clean cannot resolve — the name before the `..` is gone, and what
// it was is unknown — is never read lexically: a live worktree at the lexical
// place is kept, and the train's gone registration is named.
func TestCleanNamesWhatItFindsWhenALinkTextsClimbCannotBeResolved(t *testing.T) {
	base := t.TempDir()
	far := filepath.Join(base, "far", "p")
	iter := filepath.Join(base, "state", "iterion")
	repo, _ := trainUnderLinks(t, base, "A", "a/../b", []string{filepath.Join(far, "q"), filepath.Join(far, "b")},
		map[string]string{filepath.Join(iter, "a"): filepath.Join(far, "q")})
	train := filepath.Join(far, "b", "A", "tree")
	lexical := filepath.Join(iter, "b", "A", "tree")
	mustGit(t, repo, "worktree", "add", "--quiet", "--detach", lexical)
	keep := filepath.Join(lexical, "uncommitted.txt")
	if err := os.WriteFile(keep, []byte("u\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The train's directory goes, and so does a: the climb through it cannot
	// be resolved any more.
	if err := os.Rename(filepath.Join(far, "b"), filepath.Join(far, "b-gone")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(iter, "a"), filepath.Join(iter, "a-gone")); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	err := cmdClean(context.Background(), []string{"-id", "A"}, &out)
	if _, serr := os.Stat(keep); serr != nil {
		t.Fatalf("clean took a live worktree that is not the train's: %v (clean: %v, said %q)", serr, err, out.String())
	}
	if err == nil || !strings.Contains(err.Error(), train+" (gone)") {
		t.Fatalf("clean: %v (said %q) — want a refusal naming the train's gone registration %s", err, out.String(), train)
	}
}

// shellQuote leaves a plain word as it is and quotes anything else as one
// word for a POSIX shell: sh reads back exactly what it was given.
func TestShellQuoteRoundTripsThroughSh(t *testing.T) {
	for _, s := range []string{"t1", "/plain/path-1.2_x", "", "/a b/c", "it's", "/x\ny", "a$HOME", "`id`", "-dash", "a\tb", "back\\slash", "a;b&c|d", "lot(2)", "trail\n",
		"{a,b}", "#c", "a #c", "~", "~x", "*", "?x", "[a]", "!x", "a=b"} {
		for _, shell := range []string{"sh", "bash"} {
			out, err := exec.Command(shell, "-c", "printf %s "+shellQuote(s)).Output()
			if err != nil || string(out) != s {
				t.Errorf("shellQuote(%q) = %s, through %s: %q, %v", s, shellQuote(s), shell, out, err)
			}
		}
	}
	if got := shellQuote("t1"); got != "t1" {
		t.Errorf("shellQuote(%q) = %s — want a plain word left as it is", "t1", got)
	}
}

// The advice a run gives once it owns a worktree is a command line: run by a
// shell, from anywhere, it reaches the main checkout — whose path may hold a
// space — and asks task to clean that train.
func TestRunAdviceRunsFromACheckoutWhosePathHoldsASpace(t *testing.T) {
	isolateGit(t)
	top := filepath.Join(t.TempDir(), "my repos")
	origin := filepath.Join(top, "origin.git")
	repo := filepath.Join(top, "iterion")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, top, "init", "--quiet", "--bare", origin)
	mustGit(t, repo, "init", "--quiet")
	writeFiles(t, repo, map[string]string{"a.txt": "a\n"})
	mustGit(t, repo, "add", "--", "a.txt")
	mustGit(t, repo, "commit", "--quiet", "-m", "base")
	mustGit(t, repo, "remote", "add", "origin", origin)
	mustGit(t, repo, "push", "--quiet", "origin", "main")
	sha := mustGit(t, repo, "rev-parse", "HEAD")
	t.Chdir(repo)
	bin := t.TempDir()
	// A gh that knows one pull request, whose head the remote cannot fetch:
	// the run fails after it owns its worktree, and gives its advice.
	gh := "#!/bin/sh\ncase \"$2\" in\n*/files*) echo '[]';;\n*) echo '{\"number\":1,\"state\":\"open\",\"draft\":false,\"base\":{\"ref\":\"main\"},\"head\":{\"ref\":\"x\",\"sha\":\"" + sha + "\",\"repo\":{\"full_name\":\"o/r\"}},\"user\":{\"login\":\"u\"}}';;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0o755); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(t.TempDir(), "task-called")
	task := "#!/bin/sh\npwd > '" + record + "'\nprintf '%s\\n' \"$@\" >> '" + record + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "task"), []byte(task), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	var stdout, stderr strings.Builder
	err := cmdRun(context.Background(), []string{"-repo", "o/r", "-id", "r(1)", "-setup", "", "1"}, &stdout, &stderr)
	if err == nil {
		t.Fatal("cmdRun: no error — want a failure after the worktree is made")
	}
	_, advice, ok := strings.Cut(err.Error(), "drop it from the main checkout: ")
	if !ok {
		t.Fatalf("cmdRun: %v — want the advice", err)
	}
	cmd := exec.Command("sh", "-c", strings.TrimSpace(advice))
	cmd.Dir = t.TempDir()
	if b, rerr := cmd.CombinedOutput(); rerr != nil {
		t.Fatalf("the advice %q, run by sh: %v: %s", advice, rerr, b)
	}
	if got, _ := os.ReadFile(record); string(got) != repo+"\nci:train\n--\nclean\n-id\nr(1)\n" {
		t.Fatalf("the advice ran task with %q — want it from %s, cleaning r(1)", got, repo)
	}
}

// The advice a landing gives when its worktree stays names the train by an id
// validID accepts, quoted: a shell runs task with that id, whole.
func TestLandingCleanupAdviceQuotesTheID(t *testing.T) {
	isolateGit(t)
	repo := t.TempDir()
	mustGit(t, repo, "init", "--quiet")
	t.Chdir(repo)
	bin := t.TempDir()
	records := t.TempDir()
	task := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$TASK_RECORD\"\n"
	if err := os.WriteFile(filepath.Join(bin, "task"), []byte(task), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for i, id := range []string{"t1", "lot(2)", "it's", "a$HOME", "a;b", "fix&go"} {
		if err := validID(id); err != nil {
			t.Fatalf("validID(%q): %v", id, err)
		}
		var out strings.Builder
		_ = cleanupAfterLanding(context.Background(), &gitRunner{}, filepath.Join(t.TempDir(), "never"), id, &out)
		_, rest, _ := strings.Cut(out.String(), "drop it with `")
		advice, _, _ := strings.Cut(rest, "`\n")
		record := filepath.Join(records, fmt.Sprintf("%d", i))
		cmd := exec.Command("sh", "-c", advice)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "TASK_RECORD="+record)
		if b, rerr := cmd.CombinedOutput(); rerr != nil {
			t.Fatalf("id %q: the advice %q, run by sh: %v: %s", id, advice, rerr, b)
		}
		if got, _ := os.ReadFile(record); string(got) != "ci:train\n--\nclean\n-id\n"+id+"\n" {
			t.Fatalf("id %q: the advice %q ran task with %q", id, advice, got)
		}
	}
}

// Past the kernel's 40 links the state base does not resolve: lstat says
// ELOOP, and clean refuses. filepath.EvalSymlinks would still follow up to
// 255, to a live worktree at the end of the chain.
func TestCleanRefusesAStateBaseBeyondTheKernelsLinkLimit(t *testing.T) {
	cleanRepo(t)
	repo, _ := os.Getwd()
	base := t.TempDir()
	other := filepath.Join(base, "other")
	live := filepath.Join(other, "iterion", "ci-train", "A", "tree")
	mustGit(t, repo, "worktree", "add", "--quiet", "--detach", live)
	keep := filepath.Join(live, "uncommitted.txt")
	if err := os.WriteFile(keep, []byte("u\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// l0 -> l1 -> ... -> l40 -> other: 41 links.
	to := other
	for i := 40; i >= 0; i-- {
		at := filepath.Join(base, fmt.Sprintf("l%d", i))
		if err := os.Symlink(to, at); err != nil {
			t.Fatal(err)
		}
		to = at
	}
	t.Setenv("XDG_STATE_HOME", to)
	root, _ := trainRoot("A")
	if _, err := os.Stat(root); err == nil {
		t.Fatalf("setup: %s resolves through 41 links", root)
	}
	var out strings.Builder
	err := cmdClean(context.Background(), []string{"-id", "A"}, &out)
	if _, serr := os.Stat(keep); serr != nil {
		t.Fatalf("clean took the live worktree at the end of the chain: %v (clean: %v, said %q)", serr, err, out.String())
	}
	if err == nil {
		t.Fatalf("clean of a train whose base does not resolve: no error (said %q) — want a refusal", out.String())
	}
	if list := mustGit(t, repo, "worktree", "list", "--porcelain"); !strings.Contains(list, "worktree "+live+"\n") {
		t.Fatalf("the live worktree is no longer registered:\n%s", list)
	}
}

// A green run's summary ends with the command that lands the lot. Run by a
// shell from any directory, it reaches task in the main checkout with the
// train's id whole: the checkout and the id are single-quoted where a shell
// would read them, so `$HOME`, a backtick and a backslash, which double
// quotes would still expand, reach task as written.
func TestTheSummarysNextLineLandsTheLotWhenAShellRunsIt(t *testing.T) {
	bin := t.TempDir()
	task := "#!/bin/sh\npwd > \"$TASK_RECORD\"\nprintf '%s\\n' \"$@\" >> \"$TASK_RECORD\"\n"
	if err := os.WriteFile(filepath.Join(bin, "task"), []byte(task), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	records := t.TempDir()
	checkout := filepath.Join(t.TempDir(), "my repos", "iterion")
	if err := os.MkdirAll(checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	wantDir, err := filepath.EvalSymlinks(checkout)
	if err != nil {
		t.Fatal(err)
	}
	elsewhere := t.TempDir()
	for i, id := range []string{"t20261208T120000Z", "lot(2)", "it's", "{a,b}", "#c", "$HOME", "`x`", `a\b`} {
		var out strings.Builder
		printSummary(&out, &Report{ID: id, Verdict: verdictGreen, Evidence: "/ev"}, checkout)
		_, rest, ok := strings.Cut(out.String(), "  next: ")
		next, _, ok2 := strings.Cut(rest, " (while main is still the train's base)\n")
		if !ok || !ok2 {
			t.Fatalf("id %q: no next line in %q", id, out.String())
		}
		for _, shell := range []string{"sh", "bash"} {
			record := filepath.Join(records, fmt.Sprintf("%d-%s", i, shell))
			cmd := exec.Command(shell, "-c", next)
			cmd.Dir = elsewhere
			cmd.Env = append(os.Environ(), "TASK_RECORD="+record)
			if b, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("id %q: the next line %q, run by %s: %v: %s", id, next, shell, err, b)
			}
			got, _ := os.ReadFile(record)
			dir, args, _ := strings.Cut(string(got), "\n")
			if realDir, err := filepath.EvalSymlinks(dir); err != nil || realDir != wantDir {
				t.Fatalf("id %q: the next line %q, run by %s from elsewhere, ran task in %q, want the checkout %q", id, next, shell, dir, wantDir)
			}
			if args != "ci:train\n--\nland\n-id\n"+id+"\n" {
				t.Fatalf("id %q: the next line %q, run by %s, ran task with %q", id, next, shell, args)
			}
		}
	}
}
