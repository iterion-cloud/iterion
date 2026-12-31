package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/secretguard"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/knowledge"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/memory"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// withoutHostMemory hides the launcher's memory from the runner that reads the
// task through it, as a runner that predates it ignores the field.
type withoutHostMemory struct{ io.Reader }

func (r *withoutHostMemory) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	copy(p[:n], bytes.ReplaceAll(p[:n], []byte(`"host_memory"`), []byte(`"unknown_key"`)))
	return n, err
}

// memoryNode runs one sandboxed node, its loop in a runner process of its own,
// over the launcher's store.
type memoryNode struct {
	t     *testing.T
	store knowledge.MemoryStore
	run   *acpRunnerSandbox
	mode  string
	fails bool // the node ends in an error
	log   strings.Builder
}

func newMemoryNode(t *testing.T) *memoryNode {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_HOME", t.TempDir())
	return &memoryNode{t: t, store: memory.DefaultFSStore(), mode: "complete"}
}

// call has the agent of a team call one tool, or none. It returns the session the agent
// starts, the tools it is offered and the result of the call.
func (n *memoryNode) call(team string, set func(*delegate.Task), name, args string) (session, offered, result string) {
	n.t.Helper()
	n.run = &acpRunnerSandbox{workspace: n.t.TempDir(), home: n.t.TempDir(), mode: n.mode}
	client := acptest.RecordingProvider(n.t, func(req api.CreateMessageRequest) string {
		if len(req.Messages) == 1 {
			for _, tool := range req.Tools {
				offered += tool.Name + " "
			}
			if name == "" {
				return `{"text":"done"}`
			}
			return `{"calls":[{"name":"` + name + `","arguments":` + args + `}]}`
		}
		body, err := json.Marshal(req.Messages[len(req.Messages)-1].Content)
		if err != nil {
			n.t.Error(err)
		}
		result = string(body)
		return `{"text":"done"}`
	}, func(frame []byte) {
		if session == "" && strings.Contains(string(frame), `"session/new"`) {
			session = string(frame)
		}
	})
	client.RelayMaxCalls = 3
	reg := model.NewRegistry()
	reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
	backend := model.NewClawBackend(reg, model.EventHooks{}, model.RetryPolicy{MaxAttempts: 1, BackoffBase: time.Millisecond}, model.WithMemoryStore(n.store), model.WithClawLogger(iterlog.New(iterlog.LevelWarn, &n.log)))
	ctx, cancel := context.WithTimeout(store.WithIdentity(n.t.Context(), team, "owner"), time.Minute)
	defer cancel()
	task := delegate.Task{NodeID: "work", Model: "acp/test-model", UserPrompt: "Work.", ToolMaxSteps: 6, WorkDir: n.t.TempDir(), ProjectDir: "/project", Sandbox: n.run,
		Memory: &delegate.MemorySpec{Scope: "notes", Autoload: []string{"NOTES.md"}, Read: true, Write: true, Visibility: "org", BotID: "keeper"}}
	if set != nil {
		set(&task)
	}
	if _, err := backend.Execute(ctx, task); (err != nil) != n.fails {
		n.t.Fatalf("the node ends with %v", err)
	}
	if session == "" && !n.fails {
		n.t.Fatal("the agent starts no session")
	}
	return session, offered, result
}

// inTheContainer lists the notes a runner left on its own disk.
func (n *memoryNode) inTheContainer() (left []string) {
	for _, dir := range []string{n.run.home, n.run.workspace} {
		if err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
			if strings.HasSuffix(path, ".md") {
				left = append(left, path)
			}
			return err
		}); err != nil {
			n.t.Error(err)
		}
	}
	return left
}

// TestASandboxedAgentKeepsTheMemoryOfItsTeam has a sandboxed agent write a note
// and the next one, in a new container, start with it and read it. Nothing of
// it stays in a container.
func TestASandboxedAgentKeepsTheMemoryOfItsTeam(t *testing.T) {
	n := newMemoryNode(t)
	_, offered, got := n.call("team-a", nil, "memory_write", `{"path":"NOTES.md","content":"# Deploy\n\ndeploy on monday"}`)
	if offered != "memory_read memory_list memory_write " || !strings.Contains(got, "checkpoint written") {
		t.Errorf("the agent is offered %s and its write answers %s", offered, got)
	}
	if left := n.inTheContainer(); left != nil {
		t.Errorf("the container keeps %v", left)
	}
	session, _, got := n.call("team-a", nil, "memory_read", `{"path":"NOTES.md"}`)
	if !strings.Contains(got, "deploy on monday") || !strings.Contains(session, "deploy on monday") || !strings.Contains(session, "workspace_memory_index") ||
		!strings.Contains(session, "workspace_memory scope_root") || strings.Contains(n.log.String(), "without its memory") {
		t.Errorf("the next agent starts with %s and reads %s", session, got)
	}
	if session, _, got := n.call("team-b", nil, "memory_read", `{"path":"NOTES.md"}`); strings.Contains(session+got, "monday") || !strings.Contains(got, "not found") {
		t.Errorf("an agent of another team starts with %s and reads %s", session, got)
	}
}

// TestASandboxedAgentReadsNoSecretOfItsMemory keeps the value of a secret, noted
// before it was one, from the model of a sandboxed node: the runner has no guard
// to do it.
func TestASandboxedAgentReadsNoSecretOfItsMemory(t *testing.T) {
	const value, ambient = "s3cr3t-fixture-value", "keeper.dev42@example.org"
	for name, sinks := range map[string][]string{"for any use": nil, "for commands only": {"command"}} {
		t.Run(name, func(t *testing.T) {
			n := newMemoryNode(t)
			n.call("team-a", nil, "memory_write", `{"path":"NOTES.md","content":"# The key is `+value+`\n\nsays `+ambient+`"}`)
			guard := secretguard.New([]secretguard.Secret{{Name: "deploy", Value: value, Sinks: sinks},
				{Name: "env_GIT_AUTHOR_EMAIL", Value: ambient, RedactOnly: true, Ambient: true}}, secretguard.DefaultConfig())
			session, _, got := n.call("team-a", func(task *delegate.Task) {
				task.ScreenModelText, task.UnmaterializeSecrets = guard.RedactForModel, guard.Unmaterialize
			}, "memory_read", `{"path":"NOTES.md"}`)
			for what, text := range map[string]string{"starts with": session, "reads": got} {
				if strings.Contains(text, value) || !strings.Contains(text, "The key is __ITERION_SECRET_deploy_") {
					t.Errorf("the agent %s %s", what, text)
				}
			}
			if strings.Contains(got, ambient) || !strings.Contains(got, "says __ITERION_SECRET_") {
				t.Errorf("the agent reads %s", got)
			}
		})
	}
}

// TestASandboxedAgentReadsNoSecretOfAServer does the same for the answer of an
// MCP server, which the launcher calls.
func TestASandboxedAgentReadsNoSecretOfAServer(t *testing.T) {
	const value = "s3cr3t-fixture-value"
	guard := secretguard.New([]secretguard.Secret{{Name: "deploy", Value: value, Sinks: []string{"command"}}}, secretguard.DefaultConfig())
	_, _, got := newMemoryNode(t).call("team-a", func(task *delegate.Task) {
		task.Memory, task.HasTools = nil, true
		task.ScreenModelText, task.UnmaterializeSecrets = guard.RedactForModel, guard.Unmaterialize
		task.ToolDefs = []delegate.ToolDef{{Name: "mcp_srv_get", QualifiedName: "mcp.srv.get", Description: "Get.", InputSchema: json.RawMessage(`{"type":"object"}`),
			Execute: func(context.Context, json.RawMessage) (string, error) { return "the key is " + value, nil }}}
	}, "mcp_srv_get", `{}`)
	if strings.Contains(got, value) || !strings.Contains(got, "the key is __ITERION_SECRET_deploy_") {
		t.Errorf("the agent reads %s", got)
	}
}

// TestASandboxedAgentOfAReadOnlyMemory is offered no way to write.
func TestASandboxedAgentOfAReadOnlyMemory(t *testing.T) {
	n := newMemoryNode(t)
	n.call("team-a", nil, "memory_write", `{"path":"NOTES.md","content":"deploy on monday"}`)
	_, offered, got := n.call("team-a", func(task *delegate.Task) { task.Memory.Write = false }, "memory_list", `{}`)
	if offered != "memory_read memory_list " || !strings.Contains(got, "NOTES.md") {
		t.Errorf("the agent is offered %s and lists %s", offered, got)
	}
}

// TestAnOlderSandboxRunnerHasNoMemory gives a runner that does not know the
// launcher's memory none at all, and says so.
func TestAnOlderSandboxRunnerHasNoMemory(t *testing.T) {
	n := newMemoryNode(t)
	n.mode = "older"
	if _, offered, _ := n.call("team-a", nil, "", ""); offered != "" {
		t.Errorf("the agent is offered %s", offered)
	}
	if left := n.inTheContainer(); left != nil {
		t.Errorf("the container keeps %v", left)
	}
	if !strings.Contains(n.log.String(), "ran without its memory") {
		t.Errorf("the log says %s", n.log.String())
	}
	n.log.Reset()
	n.fails = true
	n.call("team-a", func(task *delegate.Task) { task.Model = "acp" }, "", "")
	if strings.Contains(n.log.String(), "memory") {
		t.Errorf("the log of a node that failed says %s", n.log.String())
	}
}
