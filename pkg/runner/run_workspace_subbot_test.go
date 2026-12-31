package runner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/dsl/ast"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const gatedParent = `schema vout:
  seen: string

tool seed:
  command: "echo from-parent > parent.txt; echo not-json > .mcp.json"

subbot ask:
  source: "child.bot"
  output: vout

tool after:
  command: "cat child.txt > $WITNESS_OUT/parent.sees"

workflow wf:
  worktree: none
  entry: seed
  seed -> ask
  ask -> after
  after -> done
`

const gatedChild = `schema answer:
  go: bool

schema vout:
  seen: string

prompt text:
  Continue?

human gate:
  interaction: human
  instructions: text
  output: answer

tool work:
  command: ` + "`" + `pwd > $WITNESS_OUT/child.pwd; cat parent.txt > $WITNESS_OUT/child.sees 2>&1; echo from-child > child.txt; printf '{"seen":"yes"}'` + "`" + `
  output: vout

agent look:
  backend: claw
  model: "acp/test-model"
  user: "Look."
  tools: [mcp.plug.*]

workflow child:
  worktree: none
  entry: gate
  gate -> look
  look -> work
  work -> done
`

// lookPlugin serves an MCP tool, and notes the workspace it is rooted in.
const lookPlugin = `#!/bin/sh
echo "$1" >> "$2"
while read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"initialize"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2024-11-05","capabilities":{"tools":{}},"serverInfo":{"name":"plug","version":"1"}}}\n' "$id" ;;
    *'"tools/list"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"look","description":"look","inputSchema":{"type":"object"}}]}}\n' "$id" ;;
    *'"tools/call"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"seen"}]}}\n' "$id" ;;
    *'"id":'*) printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"method not found"}}\n' "$id" ;;
  esac
done
`

// installLookPlugin enables the plugin for r, gives r a model that calls its
// tool once, and returns the directory the bots note what they see in.
func installLookPlugin(t *testing.T, r *Runner) (out string) {
	t.Helper()
	client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
		if len(req.Messages) == 1 && len(req.Tools) > 0 {
			return `{"calls":[{"name":"` + req.Tools[0].Name + `","arguments":{}}]}`
		}
		return `{"text":"looked"}`
	})
	r.cfg.ACPProvidersFor = func(string, string) ([]acp.TurnProvider, error) { return []acp.TurnProvider{*client}, nil }
	home, out := t.TempDir(), t.TempDir()
	t.Setenv("ITERION_HOME", home)
	t.Setenv("WITNESS_OUT", out)
	server := filepath.Join(out, "server.sh")
	if err := os.WriteFile(server, []byte(lookPlugin), 0o755); err != nil {
		t.Fatal(err)
	}
	writeSubbotFixture(t, filepath.Join(home, "plugins", "look"), "plugin.yaml", "name: look\nversion: 1.0.0\ndescription: look\nschema_version: 1\ndefault_enabled: true\n"+
		"contributes:\n  mcp_servers:\n    - name: plug\n      transport: stdio\n      command: "+server+"\n      args: [\"{{workspace}}\", \""+filepath.Join(out, "plugin.root")+"\"]\n")
	return out
}

// TestResumedSubbotStaysInItsParentsWorkspace answers a subbot that waits at a
// human gate, as the resume publisher does: with a message of its own, built
// from a document that names no repository. It goes on where its parent works,
// and each reads what the other wrote. A document that names the runner's base
// directory gives it no parent's workspace: it gets one of its own.
func TestResumedSubbotStaysInItsParentsWorkspace(t *testing.T) {
	for _, tc := range []struct {
		name            string
		repo, inTheBase bool
	}{{name: "without a repository"}, {name: "in the clone of a repository", repo: true}, {name: "parked in the base directory", inTheBase: true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := store.WithLeaseIdentity(store.WithIdentity(t.Context(), "team-a", "owner"), "team-a", "")
			w := newWorkspaceRunner(t)
			r := &Runner{cfg: Config{Store: w.store, WorkDir: w.base, Logger: iterlog.Nop()}}
			parent := &queue.RunMessage{RunID: "run-parent", TenantID: "team-a", OwnerID: "owner", WorkflowName: "wf", BotID: "parent", IRCompiled: marshalBot(t, gatedParent)}
			if tc.repo {
				forge := newPrivateGitForge(t)
				r, w.base = forgeRunner(t)
				parent.RepoURL, parent.RepoSHA = forge.url, "main"
				ctx = secrets.WithCredentials(ctx, secrets.Credentials{Clone: &secrets.CloneCredential{Name: "forge_token", Token: cloneCredTestToken, Origins: []string{mustOrigin(t, forge.url)}}})
			}
			r.cfg.SandboxOverride = "none"
			bots, out := t.TempDir(), installLookPlugin(t, r)
			writeSubbotFixture(t, filepath.Join(bots, "parent"), "main.bot", gatedParent)
			writeSubbotFixture(t, filepath.Join(bots, "parent"), "child.bot", gatedChild)
			writeSubbotFixture(t, filepath.Join(bots, "parent"), "manifest.yaml", "name: parent\nversion: 1.0.0\n")
			writeSubbotFixture(t, filepath.Join(bots, "parent"), ".mcp.json", fmt.Sprintf(`{"mcpServers":{"project":{"command":%q,"args":["bot",%q]}}}`, filepath.Join(out, "server.sh"), filepath.Join(out, "project.root")))
			r.cfg.BotsPaths = []string{bots}
			preparedRunnerFixture(t, ctx, r, parent.RunID)
			done := make(chan error, 1)
			go func() { done <- r.executeRun(ctx, parent, nil, nil) }()

			child := pausedChild(t, r.cfg.Store, parent.RunID, done)
			want := child.WorkDir
			if tc.inTheBase {
				child.WorkDir = w.base
				if err := r.cfg.Store.SaveRun(ctx, child); err != nil {
					t.Fatal(err)
				}
				want = filepath.Join(w.base, "workspaces", child.ID)
			}
			if child.RepoURL != "" {
				t.Fatalf("the fixture's child names a repository: %q", child.RepoURL)
			}
			if err := r.executeRun(ctx, &queue.RunMessage{RunID: child.ID, TenantID: "team-a", OwnerID: "owner", WorkflowName: "child", BotID: child.BotID, WorkflowHash: child.WorkflowHash,
				IRCompiled: marshalBot(t, gatedChild), Resume: &queue.ResumeSpec{Answers: map[string]any{"go": true}}}, nil, nil); err != nil {
				t.Fatalf("resume the child: %v", err)
			}
			parentErr := <-done
			read := func(name string) string {
				body, _ := os.ReadFile(filepath.Join(out, name))
				return strings.TrimSpace(string(body))
			}
			if got := read("child.pwd"); got != want {
				t.Errorf("the child goes on in %s, want %s", got, want)
			}
			if got := read("plugin.root"); got != want {
				t.Errorf("its plugin's server is rooted in %s, want %s", got, want)
			}
			if got := read("project.root"); got == "" && !tc.inTheBase {
				t.Error("the MCP server of the subbot's project, its bot's directory, is not started")
			}
			if tc.inTheBase {
				return
			}
			if parentErr != nil || read("child.sees") != "from-parent" || read("parent.sees") != "from-child" {
				t.Errorf("the child reads %q, the parent %q (%v)", read("child.sees"), read("parent.sees"), parentErr)
			}
			events, err := r.cfg.Store.LoadEvents(ctx, child.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range events {
				if e.Type == store.EventRunWorkspaceReset {
					t.Errorf("the child's workspace is said to be new: %v", e.Data)
				}
			}
		})
	}
}

// TestSubbotOfACloneOnAnotherPod resumes a subbot whose parent's clone is not
// on this pod. Its tools fail on the missing directory, and what is set up
// before them is rooted in an empty directory of the run's own: not in the
// runner's base directory, which holds the workspaces of the other runs.
func TestSubbotOfACloneOnAnotherPod(t *testing.T) {
	ctx := store.WithLeaseIdentity(store.WithIdentity(t.Context(), "team-a", "owner"), "team-a", "")
	w := newWorkspaceRunner(t)
	r := &Runner{cfg: Config{Store: w.store, WorkDir: w.base, Logger: iterlog.Nop(), SandboxOverride: "none"}}
	out := installLookPlugin(t, r)
	msg := &queue.RunMessage{RunID: "run-child", TenantID: "team-a", OwnerID: "owner", WorkflowName: "child", IRCompiled: marshalBot(t, gatedChild)}
	preparedRunnerFixture(t, ctx, r, msg.RunID)
	if err := r.executeRun(ctx, msg, nil, nil); !errors.Is(err, runtime.ErrRunPaused) {
		t.Fatalf("the child does not wait at its gate: %v", err)
	}
	child, err := w.store.LoadRun(ctx, msg.RunID)
	if err != nil {
		t.Fatal(err)
	}
	clone := filepath.Join(w.base, "repos", "run-parent")
	child.ParentRunID, child.WorkDir = "run-parent", clone
	if err := w.store.SaveRun(ctx, child); err != nil {
		t.Fatal(err)
	}
	msg.WorkflowHash, msg.Resume = child.WorkflowHash, &queue.ResumeSpec{Answers: map[string]any{"go": true}}
	if err := r.executeRun(ctx, msg, nil, nil); err == nil || !strings.Contains(err.Error(), "no such file or directory") {
		t.Errorf("a tool without its parent's clone: %v", err)
	}
	own := filepath.Join(w.base, "workspaces", msg.RunID)
	if root, _ := os.ReadFile(filepath.Join(out, "plugin.root")); strings.TrimSpace(string(root)) != own {
		t.Errorf("its plugin's server is rooted in %s, want %s", root, own)
	}
	for _, dir := range []string{own, clone} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("%s stays on the pod: %v", dir, err)
		}
	}
}

// TestWorkspaceKindOf reads whose directory a run executes in from its message
// and its document.
func TestWorkspaceKindOf(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	r := &Runner{cfg: Config{WorkDir: base}}
	here := func(elem ...string) string {
		dir := filepath.Join(append([]string{base}, elem...)...)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	parent := here("workspaces", "parent")
	for _, tc := range []struct {
		name    string
		repoURL string
		run     *store.Run
		want    workspaceKind
	}{
		{"a repository", "https://forge.example/r.git", &store.Run{ID: "run"}, cloneWorkspace},
		{"no repository", "", &store.Run{ID: "run"}, ownWorkspace},
		{"no document", "", nil, ownWorkspace},
		{"resumed, its own directory gone", "", &store.Run{ID: "run", WorkDir: filepath.Join(base, "workspaces", "run")}, ownWorkspace},
		{"a subbot, its parent's directory here", "", &store.Run{ID: "child", ParentRunID: "parent", WorkDir: parent}, parentWorkspace},
		{"a subbot, its parent's directory on another pod", "", &store.Run{ID: "child", ParentRunID: "parent", WorkDir: filepath.Join(base, "workspaces", "elsewhere")}, ownWorkspace},
		{"a subbot of a clone that is on another pod", "", &store.Run{ID: "child", ParentRunID: "parent", WorkDir: filepath.Join(base, "repos", "parent")}, parentWorkspace},
		{"a subbot parked in the base directory, spelled otherwise", "", &store.Run{ID: "child", ParentRunID: "parent", WorkDir: base + "/"}, ownWorkspace},
		{"a subbot parked under another base directory", "", &store.Run{ID: "child", ParentRunID: "parent", WorkDir: t.TempDir()}, ownWorkspace},
		{"a run that is no subbot, another run's directory here", "", &store.Run{ID: "run", WorkDir: parent}, ownWorkspace},
		{"a subbot parked in the base directory", "", &store.Run{ID: "child", ParentRunID: "parent", WorkDir: base}, ownWorkspace},
		{"a subbot whose last attempt left its own directory", "", &store.Run{ID: "child", ParentRunID: "parent", WorkDir: here("workspaces", "child")}, ownWorkspace},
		{"a fork, its parent's directory here", "", &store.Run{ID: "fork", ParentRunID: "parent", ForkedFrom: "parent", WorkDir: parent}, ownWorkspace},
	} {
		if got := r.workspaceKindOf(&queue.RunMessage{RepoURL: tc.repoURL}, tc.run); got != tc.want {
			t.Errorf("%s: kind %d, want %d", tc.name, got, tc.want)
		}
	}
}

// TestProjectOfARun names the project of a run without a repository by the
// runner's base directory, and that of a run in a clone by its repository. A
// subbot is in the project of the clone it works in, also on a pod that does
// not have it.
func TestProjectOfARun(t *testing.T) {
	t.Parallel()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: Config{WorkDir: "/base", Store: st, Logger: iterlog.Nop()}}
	for id, set := range map[string]func(*store.Run){
		"parent": func(run *store.Run) { run.RepoURL = "git@forge.example:Acme/widgets.git" },
		"child":  func(run *store.Run) { run.ParentRunID, run.WorkDir = "parent", "/base/repos/parent" },
		"alone":  func(run *store.Run) { run.WorkDir = "/base/workspaces/alone" },
		"purged": func(run *store.Run) {
			run.Status, run.RepoURL = store.RunStatusFinished, "https://forge.example/acme/widgets"
		},
	} {
		run, err := st.CreateRun(t.Context(), id, "wf", nil)
		if err != nil {
			t.Fatal(err)
		}
		set(run)
		if err := st.SaveRun(t.Context(), run); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.DeleteRun(t.Context(), "purged"); err != nil {
		t.Fatal(err)
	}
	resume := &queue.ResumeSpec{}
	for _, tc := range []struct {
		name    string
		msg     queue.RunMessage
		workDir string
		want    string
	}{
		{"no repository", queue.RunMessage{RunID: "new"}, "/base/workspaces/new", "/base"},
		{"no repository, resumed", queue.RunMessage{RunID: "alone", Resume: resume}, "/base/workspaces/alone", "/base"},
		{"a repository", queue.RunMessage{RunID: "new", RepoURL: "https://forge.example/acme/widgets"}, "/base/repos/new", "/forge.example/acme/widgets"},
		{"a subbot of a clone", queue.RunMessage{RunID: "new"}, "/base/repos/parent", "/forge.example/acme/widgets"},
		{"a subbot of a clone, resumed", queue.RunMessage{RunID: "child", Resume: resume}, "/base/repos/parent", "/forge.example/acme/widgets"},
		{"a subbot of a clone on another pod", queue.RunMessage{RunID: "child", Resume: resume}, "/base/workspaces/child", "/forge.example/acme/widgets"},
		{"a subbot of a clone whose run is unknown", queue.RunMessage{RunID: "new"}, "/base/repos/unknown", ""},
		{"a subbot of a clone whose run is deleted", queue.RunMessage{RunID: "new"}, "/base/repos/purged", ""},
		{"a directory that only looks like a clone", queue.RunMessage{RunID: "new"}, "/base/repos-old/parent", "/base"},
		{"a blank repository", queue.RunMessage{RunID: "new", RepoURL: " "}, "/base/workspaces/new", "/base"},
	} {
		spec, _, err := r.executorSpec(t.Context(), &tc.msg, &ir.Workflow{Name: "wf"}, tc.workDir, iterlog.Nop(), nil, nil)
		if err != nil || spec.ProjectDir != tc.want {
			t.Errorf("%s: the project %q (%v), want %q", tc.name, spec.ProjectDir, err, tc.want)
		}
	}
	if err := os.WriteFile(filepath.Join(st.Root(), "runs", "parent", "run.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.executorSpec(t.Context(), &queue.RunMessage{RunID: "new"}, &ir.Workflow{Name: "wf"}, "/base/repos/parent", iterlog.Nop(), nil, nil); err == nil {
		t.Error("a subbot runs outside its project when the document of its parent does not read")
	}
}

// TestSubbotProjectDir reads a subbot's project from the bot file it runs.
func TestSubbotProjectDir(t *testing.T) {
	t.Parallel()
	here, bundle := t.TempDir(), t.TempDir()
	for file, want := range map[string]string{
		filepath.Join(here, "child.bot"):         here,
		filepath.Join(here, "gone", "child.bot"): bundle,
		"child.bot":                              bundle,
		"":                                       bundle,
	} {
		if got := subbotProjectDir(&store.Run{FilePath: file}, bundle); got != want {
			t.Errorf("%q: %q, want %q", file, got, want)
		}
	}
}

func marshalBot(t *testing.T, source string) []byte {
	t.Helper()
	parsed := parsertest.Parse("main.bot", source)
	if parsed.ErrorCount > 0 {
		t.Fatalf("invalid fixture: %v", parsed.Diagnostics)
	}
	body, err := ast.MarshalFile(parsed.File)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// pausedChild waits for the subbot of parent to pause at its gate.
func pausedChild(t *testing.T, s store.RunStore, parent string, done <-chan error) *store.Run {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		select {
		case err := <-done:
			t.Fatalf("the parent ended before its child paused: %v", err)
		default:
		}
		ids, err := s.ListRuns(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			if run, err := s.LoadRun(t.Context(), id); err == nil && (parent == "" || run.ParentRunID == parent) && run.Status == store.RunStatusPausedWaitingHuman {
				return run
			}
		}
	}
	t.Fatal("no paused child")
	return nil
}
