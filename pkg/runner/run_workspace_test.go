package runner

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/dsl/ast"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// workspaceRunner is one runner that takes runs without a repository.
type workspaceRunner struct {
	t     *testing.T
	store store.RunStore
	base  string
	// resume, when set, is what the next run is resumed with.
	resume *queue.ResumeSpec
}

func newWorkspaceRunner(t *testing.T) *workspaceRunner {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_HOME", t.TempDir())
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &workspaceRunner{t: t, store: st, base: t.TempDir()}
}

// run executes one claw node whose declaration ends with extra. The model makes
// calls one per turn, then answers; run returns the result of each.
func (w *workspaceRunner) run(tenant, runID, extra string, contributions *queue.Contributions, calls ...string) []string {
	t := w.t
	t.Helper()
	parsed := parsertest.Parse("main.bot", "agent work:\n  backend: claw\n  model: \"acp/test-model\"\n  user: \"Work.\"\n"+extra+
		"  tool_max_steps: 6\nworkflow wf:\n  entry: work\n  worktree: none\n  work -> done\n")
	if parsed.ErrorCount > 0 {
		t.Fatalf("invalid fixture: %v", parsed.Diagnostics)
	}
	body, err := ast.MarshalFile(parsed.File)
	if err != nil {
		t.Fatal(err)
	}
	var results []string
	turn := 0
	client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
		if turn > 0 {
			var out []string
			for _, block := range req.Messages[len(req.Messages)-1].Content {
				for _, part := range block.Content {
					out = append(out, part.Text)
				}
			}
			results = append(results, strings.Join(out, "\n"))
		}
		turn++
		if turn > len(calls) {
			return `{"text":"done"}`
		}
		return `{"calls":[` + calls[turn-1] + `]}`
	})
	r := &Runner{cfg: Config{Store: w.store, WorkDir: w.base, SandboxOverride: "none", Logger: iterlog.Nop(),
		ACPProvidersFor: func(string, string) ([]acp.TurnProvider, error) { return []acp.TurnProvider{*client}, nil }}}
	ctx := store.WithLeaseIdentity(store.WithIdentity(t.Context(), tenant, "owner"), tenant, "")
	preparedRunnerFixture(t, ctx, r, runID)
	msg := &queue.RunMessage{RunID: runID, TenantID: tenant, OwnerID: "owner", WorkflowName: "wf", BotID: "notes", IRCompiled: body, Contributions: contributions, Resume: w.resume}
	if err := r.executeRun(ctx, msg, nil, nil); err != nil {
		t.Fatalf("run %s: %v", runID, err)
	}
	return results
}

func toolCall(t *testing.T, name string, arguments map[string]string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"name": name, "arguments": arguments})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestRunWithoutARepositoryHasItsOwnWorkspace takes two runs of two tenants on
// one runner. Each starts from an empty workspace that holds its own skills
// alone, and leaves nothing behind.
func TestRunWithoutARepositoryHasItsOwnWorkspace(t *testing.T) {
	w := newWorkspaceRunner(t)
	list := toolCall(t, "bash", map[string]string{"command": "find . -type f | sort; pwd"})
	skill := func(name string) *queue.Contributions {
		return &queue.Contributions{Library: []queue.LibrarySkillFile{{Name: name, Description: name, Content: []byte("body of " + name)}}}
	}
	var workspaces []string
	for _, tc := range []struct{ tenant, run, skill string }{{"team-a", "run-a", "first"}, {"team-b", "run-b", "second"}} {
		got := w.run(tc.tenant, tc.run, "  skills: [\""+tc.skill+"\"]\n  tools: [bash]\n", skill(tc.skill), list,
			toolCall(t, "bash", map[string]string{"command": "echo " + tc.tenant + " > notes.txt"}), list)
		if len(got) != 3 {
			t.Fatalf("%s: %d results", tc.run, len(got))
		}
		if strings.Contains(got[0], "notes.txt") || !strings.Contains(got[0], ".claude/skills/"+tc.skill+".md") {
			t.Errorf("%s starts from:\n%s", tc.run, got[0])
		}
		for _, other := range []string{"first", "second"} {
			if other != tc.skill && strings.Contains(got[0], other) {
				t.Errorf("%s starts with the skill %q:\n%s", tc.run, other, got[0])
			}
		}
		if !strings.Contains(got[2], "notes.txt") {
			t.Errorf("%s does not keep what it writes:\n%s", tc.run, got[2])
		}
		lines := strings.Split(strings.TrimSpace(got[2]), "\n")
		workspaces = append(workspaces, lines[len(lines)-1])
	}
	if workspaces[0] == workspaces[1] || slices.Contains(workspaces, w.base) {
		t.Errorf("workspaces: %v, runner base %s", workspaces, w.base)
	}
	for _, dir := range workspaces {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("workspace %s outlives its run: %v", dir, err)
		}
	}
	if _, err := os.Stat(filepath.Join(w.base, ".claude")); !os.IsNotExist(err) {
		t.Errorf("the runner's base directory holds a run's skills: %v", err)
	}
}

// TestRunWithoutARepositoryKeepsItsBotsMemory writes a note in one run and reads
// it in the next: the workspace is new, the project the memory is kept under is
// the one it always was.
func TestRunWithoutARepositoryKeepsItsBotsMemory(t *testing.T) {
	for name, memory := range map[string]string{
		"structured": "  memory:\n    enabled: true\n    scope: \"notes\"\n    read: true\n    write: true\n    visibility: \"bot\"\n",
		"scope":      "  memory:\n    enabled: true\n    scope: \"notes\"\n    read: true\n    write: true\n",
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorkspaceRunner(t)
			w.run("team-a", "run-1", memory+"  tools: [bash]\n", &queue.Contributions{},
				toolCall(t, "memory_write", map[string]string{"path": "MEMORY.md", "content": "kept across runs"}))
			got := w.run("team-a", "run-2", memory+"  tools: [bash]\n", &queue.Contributions{},
				toolCall(t, "memory_read", map[string]string{"path": "MEMORY.md"}))
			if len(got) != 1 || !strings.Contains(got[0], "kept across runs") {
				t.Fatalf("the second run reads %q", got)
			}
			key := filepath.Join(os.Getenv("ITERION_HOME"), "projects", store.EncodeWorkDirKey(w.base))
			if _, err := os.Stat(key); err != nil {
				t.Errorf("the memory left the project it was kept under: %v", err)
			}
		})
	}
}

// TestRunWithoutARepositoryRestartsEmpty prepares the workspace of a run whose
// attempt died on this pod after a node. Nothing that attempt wrote is there,
// and the run's timeline says so; a first attempt records nothing.
func TestRunWithoutARepositoryRestartsEmpty(t *testing.T) {
	w := newWorkspaceRunner(t)
	r := &Runner{cfg: Config{Store: w.store, WorkDir: w.base, Logger: iterlog.Nop()}}
	ctx := store.WithIdentity(t.Context(), "team-a", "owner")
	if _, err := w.store.CreateRun(ctx, "run-a", "wf", nil); err != nil {
		t.Fatal(err)
	}
	prepare := func(wantResets int) string {
		t.Helper()
		dir, _, err := r.prepareWorkspace(ctx, &queue.RunMessage{RunID: "run-a", TenantID: "team-a"}, nil, ownWorkspace)
		if err != nil {
			t.Fatal(err)
		}
		if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
			t.Errorf("the workspace starts with %v (%v)", left, err)
		}
		events, err := w.store.LoadEvents(ctx, "run-a")
		if err != nil {
			t.Fatal(err)
		}
		resets := 0
		for _, e := range events {
			if e.Type == store.EventRunWorkspaceReset {
				resets++
				if _, repo := e.Data["repo_url"]; repo || e.Data["reason"] != "redelivery" {
					t.Errorf("reset event: %v", e.Data)
				}
			}
		}
		if resets != wantResets {
			t.Errorf("%d reset events, want %d", resets, wantResets)
		}
		return dir
	}
	dir := prepare(0)
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "half-done.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := w.store.SaveCheckpoint(ctx, "run-a", &store.Checkpoint{NodeID: "work"}); err != nil {
		t.Fatal(err)
	}
	prepare(1)

	// A workspace that cannot be made is an error, and no fresh start.
	r.cfg.WorkDir = filepath.Join(dir, "a-file")
	if err := os.WriteFile(r.cfg.WorkDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.prepareWorkspace(ctx, &queue.RunMessage{RunID: "run-a", TenantID: "team-a"}, nil, ownWorkspace); err == nil {
		t.Error("a workspace under a file was prepared")
	}
	r.cfg.WorkDir = w.base
	events, err := w.store.LoadEvents(ctx, "run-a")
	if err != nil {
		t.Fatal(err)
	}
	if n := countResets(events); n != 1 {
		t.Errorf("%d reset events after a failed preparation, want 1", n)
	}
}

func countResets(events []*store.Event) int {
	n := 0
	for _, e := range events {
		if e.Type == store.EventRunWorkspaceReset {
			n++
		}
	}
	return n
}

// TestRunWithoutARepositoryResumesInItsOwnWorkspace pauses a run whose document
// names the runner's base directory, then resumes it: the attempt works in the
// directory made for it, and the project paths its nodes are told are named
// after that one. A directory the first attempt locked is removed with the rest.
func TestRunWithoutARepositoryResumesInItsOwnWorkspace(t *testing.T) {
	w := newWorkspaceRunner(t)
	parsed := parsertest.Parse("main.bot", `schema answer:
  go: bool

vars:
  memory: string = "${PROJECT_MEMORY_DIR}"
  scratch: string = "${PROJECT_SCRATCH_DIR}"

prompt ask:
  Continue?

tool first:
  command: "mkdir -p locked; echo x > locked/f; chmod 555 locked"

human gate:
  interaction: human
  instructions: ask
  output: answer

tool second:
  command: "pwd > where.txt; echo {{vars.memory}} {{vars.scratch}} > project.txt"

workflow wf:
  worktree: none
  entry: first
  first -> gate
  gate -> second
  second -> done
`)
	if parsed.ErrorCount > 0 {
		t.Fatalf("invalid fixture: %v", parsed.Diagnostics)
	}
	body, err := ast.MarshalFile(parsed.File)
	if err != nil {
		t.Fatal(err)
	}
	left := t.TempDir()
	r := &Runner{cfg: Config{Store: w.store, WorkDir: w.base, SandboxOverride: "none", Logger: iterlog.Nop()}, runWorkspaceSeam: gatherWorkspaces(t, left)}
	ctx := store.WithLeaseIdentity(store.WithIdentity(t.Context(), "team-a", "owner"), "team-a", "")
	preparedRunnerFixture(t, ctx, r, "run-a")
	msg := &queue.RunMessage{RunID: "run-a", TenantID: "team-a", OwnerID: "owner", WorkflowName: "wf", IRCompiled: body}
	if err := r.executeRun(ctx, msg, nil, nil); !errors.Is(err, runtime.ErrRunPaused) {
		t.Fatalf("want a pause, got %v", err)
	}
	own := filepath.Join(w.base, "workspaces", "run-a")
	if _, err := os.Stat(own); !os.IsNotExist(err) {
		t.Errorf("the paused run leaves its workspace: %v", err)
	}
	run, err := w.store.LoadRun(ctx, "run-a")
	if err != nil {
		t.Fatal(err)
	}
	run.WorkDir = w.base
	if err := w.store.SaveRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	resume := *msg
	resume.Resume = &queue.ResumeSpec{Answers: map[string]any{"go": true}}
	if err := r.executeRun(ctx, &resume, nil, nil); err != nil {
		t.Fatal(err)
	}
	where, err := os.ReadFile(filepath.Join(left, "where.txt"))
	if err != nil || strings.TrimSpace(string(where)) != own {
		t.Errorf("the resumed run works in %q (%v), want %s", where, err, own)
	}
	project, err := os.ReadFile(filepath.Join(left, "project.txt"))
	if n := strings.Count(string(project), "/"+store.EncodeWorkDirKey(own)+"/"); err != nil || n != 2 {
		t.Errorf("the resumed run is told %q (%v), want two paths of %s", project, err, own)
	}
}

// TestForkWithoutARepositoryHasItsOwnWorkspace forks a finished run: the child
// works in a directory of its own, not in its parent's, and leaves neither.
func TestForkWithoutARepositoryHasItsOwnWorkspace(t *testing.T) {
	w := newWorkspaceRunner(t)
	pwd := toolCall(t, "bash", map[string]string{"command": "pwd"})
	w.run("team-a", "parent", "  tools: [bash]\n", &queue.Contributions{}, pwd)
	svc, err := runview.NewService(w.store.Root(), runview.WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	ctx := store.WithIdentity(t.Context(), "team-a", "owner")
	fork, err := svc.Fork(ctx, runview.ForkSpec{RunID: "parent", NodeID: "work", TurnIndex: 0})
	if err != nil {
		t.Fatal(err)
	}
	w.resume = &queue.ResumeSpec{}
	got := w.run("team-a", fork.NewRunID, "  tools: [bash]\n", &queue.Contributions{}, pwd)
	if want := filepath.Join(w.base, "workspaces", fork.NewRunID); len(got) != 1 || strings.TrimSpace(got[0]) != want {
		t.Errorf("the fork works in %q, want %s", got, want)
	}
	if left, err := os.ReadDir(filepath.Join(w.base, "workspaces")); err != nil || len(left) != 0 {
		t.Errorf("left on the runner: %v (%v)", left, err)
	}
}

// seedWorkspace writes one file in the workspace of a run without a
// repository, as a checkout would carry it.
func seedWorkspace(t *testing.T, name, content string) func(string, bool) {
	return func(dir string, ready bool) {
		if !ready {
			return
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Error(err)
		}
	}
}

// gatherWorkspaces copies into dst the files a run without a repository leaves
// in its workspace.
func gatherWorkspaces(t *testing.T, dst string) func(string, bool) {
	return func(dir string, ready bool) {
		if ready {
			return
		}
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			target := filepath.Join(dst, rel)
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			return os.WriteFile(target, body, 0o600)
		})
		if err != nil {
			t.Error(err)
		}
	}
}
