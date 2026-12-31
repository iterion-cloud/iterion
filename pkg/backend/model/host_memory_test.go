package model

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/permission"
	"github.com/iterion-cloud/iterion/pkg/backend/secretguard"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/knowledge"
	"github.com/iterion-cloud/iterion/pkg/memory"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestMemoryToolsAreLauncherPlaced(t *testing.T) {
	tools := memoryTools(t.Context(), nil, memory.LegacyBotRef("/project", "notes"), &delegate.MemorySpec{Read: true, Write: true})
	if len(tools) != 3 {
		t.Fatalf("%d tools", len(tools))
	}
	for _, mt := range tools {
		if placement, _ := tool.SandboxPlacementOf(mt.Name); placement != tool.PlacementLauncher {
			t.Errorf("%s is placed on the %s", mt.Name, placement)
		}
	}
}

// TestTheLauncherHoldsTheMemoryOfASandboxedNode calls the launcher as a runner
// that applies no rule of its own: it writes for a node that may, and for no
// other.
func TestTheLauncherHoldsTheMemoryOfASandboxedNode(t *testing.T) {
	const note = `{"path":"NOTES.md","content":"a note"}`
	policy, err := permission.NewPolicy(permission.ModeDeny, []string{"memory_read"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		set     func(*delegate.Task)
		refusal string
	}{
		"writes":                     {func(*delegate.Task) {}, ""},
		"reads only":                 {func(task *delegate.Task) { task.Memory.Write = false }, "not advertised"},
		"may not by its policy":      {func(task *delegate.Task) { task.Permission = policy }, "denied"},
		"has no memory":              {func(task *delegate.Task) { task.Memory = nil }, "not advertised"},
		"works on an untrusted tree": {func(task *delegate.Task) { task.WorkspaceTrust = store.RunTrustFork }, "not advertised"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("ITERION_HOME", t.TempDir())
			task := delegate.Task{NodeID: "work", ProjectDir: "/project", Memory: &delegate.MemorySpec{Scope: "notes", Read: true, Write: true}}
			tc.set(&task)
			b := NewClawBackend(NewRegistry(), EventHooks{}, RetryPolicy{})
			serve := b.hostMemoryOf(t.Context(), task).serve(&task)
			handler, _ := b.multiplexerHandler(t.Context(), task, sessionSeed{}, newCrossingApprovalState())
			serve(&handler)
			_, err := handler.OnToolCall(t.Context(), MemoryWriteToolName, json.RawMessage(note))
			if (err == nil) != (tc.refusal == "") || err != nil && !strings.Contains(err.Error(), tc.refusal) {
				t.Errorf("the write answers %v, want %q", err, tc.refusal)
			}
			_, err = memory.DefaultFSStore().ReadDocument(t.Context(), memory.LegacyBotRef("/project", "notes"), "NOTES.md")
			if (err == nil) != (tc.refusal == "") {
				t.Errorf("the note reads %v", err)
			}
		})
	}
}

// TestARelayedMemoryReadsAsTheStoreDoes gives the agent of a sandboxed node, in
// several pages when it takes them, what an unsandboxed one starts with, and
// before a compaction what the store holds by then. A note written while the
// pages cross is not in them.
func TestARelayedMemoryReadsAsTheStoreDoes(t *testing.T) {
	t.Setenv("ITERION_HOME", t.TempDir())
	files := memory.DefaultFSStore()
	ref := memory.LegacyBotRef("/project", "notes")
	spec := &delegate.MemorySpec{Scope: "notes", Autoload: []string{"*.md"}, Read: true, PreCompactInject: true}
	b := NewClawBackend(NewRegistry(), EventHooks{}, RetryPolicy{})
	write := func(path, body string) {
		if _, err := files.WriteDocument(t.Context(), ref, knowledge.DocumentInput{Path: path, Content: []byte(body)}); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	relayed := func(late string) (*GenerationOptions, error) {
		task := delegate.Task{NodeID: "work", ProjectDir: "/project", Memory: spec}
		serve := b.hostMemoryOf(t.Context(), task).serve(&task)
		handler, _ := b.multiplexerHandler(t.Context(), task, sessionSeed{}, newCrossingApprovalState())
		serve(&handler)
		opts := &GenerationOptions{}
		return opts, installRelayedMemory(t.Context(), opts, func(ctx context.Context, name string, input json.RawMessage) (string, error) {
			calls++
			out, err := handler.OnToolCall(ctx, name, input)
			if len(out) > delegate.MaxToolResultBytes || !utf8.ValidString(out) {
				t.Errorf("an answer of %d bytes does not cross whole", len(out))
			}
			if late != "" {
				write(late, "written meanwhile")
				late = ""
			}
			return out, err
		}, ref, spec)
	}
	for _, size := range []int{0, 10, 3 << 20} {
		if size > 0 {
			for i := range 1 + size>>20 {
				write(fmt.Sprintf("N%d.md", i), strings.Repeat("€", min(size, 1<<20)/3))
			}
		}
		want := &GenerationOptions{}
		if err := installWorkspaceMemory(t.Context(), want, files, ref, spec); err != nil {
			t.Fatal(err)
		}
		got, err := relayed(fmt.Sprintf("LATE%d.md", size))
		if err != nil {
			t.Fatalf("%d bytes: %v", size, err)
		}
		if !reflect.DeepEqual(got.SystemBlocks, want.SystemBlocks) || !reflect.DeepEqual(got.OnBeforeCompact(nil), want.OnBeforeCompact(nil)) {
			t.Errorf("%d bytes: a sandboxed agent starts with other notes", size)
		}
	}
	if calls < 20 {
		t.Errorf("the largest memory crosses in %d calls", calls)
	}
}

// TestTheLauncherSaysWhyAMemoryDoesNotLoad passes the store's error on.
func TestTheLauncherSaysWhyAMemoryDoesNotLoad(t *testing.T) {
	task := delegate.Task{NodeID: "work", ProjectDir: "/project", Memory: &delegate.MemorySpec{Scope: "../escape", Read: true}}
	b := NewClawBackend(NewRegistry(), EventHooks{}, RetryPolicy{})
	serve := b.hostMemoryOf(t.Context(), task).serve(&task)
	handler, _ := b.multiplexerHandler(t.Context(), task, sessionSeed{}, newCrossingApprovalState())
	serve(&handler)
	if out, err := handler.OnToolCall(t.Context(), memoryContextCall, json.RawMessage(`{"from":0}`)); err == nil {
		t.Errorf("an invalid space reads %s", out)
	}
	for _, from := range []string{`{"from":-1}`, `{"from":9}`, `[]`} {
		if out, err := handler.OnToolCall(t.Context(), memoryContextCall, json.RawMessage(from)); err == nil {
			t.Errorf("%s reads %s", from, out)
		}
	}
}

// lateStore is a store whose reads reach its own deadline.
type lateStore struct{ knowledge.MemoryStore }

func (lateStore) ReadDocument(_ context.Context, _ knowledge.SpaceRef, path string) (knowledge.Document, error) {
	return knowledge.Document{}, fmt.Errorf("read %s: %w", path, context.DeadlineExceeded)
}

func (lateStore) Autoload(_ context.Context, _ knowledge.SpaceRef, patterns []string) ([]knowledge.AutoloadEntry, error) {
	return nil, fmt.Errorf("read %v: %w", patterns, context.DeadlineExceeded)
}

// TestALauncherServesAMemoryWithoutTouchingItsTask keeps the tools of the
// memory out of the node's own, and the value of a secret out of its errors. They
// read as the relay to the model wants them, and still say that the store was
// interrupted.
func TestALauncherServesAMemoryWithoutTouchingItsTask(t *testing.T) {
	t.Setenv("ITERION_HOME", t.TempDir())
	own := make([]delegate.ToolDef, 1, 8)
	own[0] = delegate.ToolDef{Name: "own"}
	const value = "s3cr3t-fixture-value"
	guard := secretguard.New([]secretguard.Secret{{Name: "deploy", Value: value, Sinks: []string{"command"}}}, secretguard.DefaultConfig())
	task := delegate.Task{NodeID: "work", ProjectDir: "/project", ToolDefs: own, Memory: &delegate.MemorySpec{Scope: "notes", Read: true, Autoload: []string{value + ".md"}},
		UnmaterializeSecrets: guard.Unmaterialize, ScreenModelText: guard.RedactForModel}
	b := NewClawBackend(NewRegistry(), EventHooks{}, RetryPolicy{}, WithMemoryStore(lateStore{memory.DefaultFSStore()}))
	served := task
	serve := b.hostMemoryOf(t.Context(), task).serve(&served)
	handler, _ := b.multiplexerHandler(t.Context(), served, sessionSeed{}, newCrossingApprovalState())
	serve(&handler)
	if len(served.ToolDefs) != 3 || len(task.ToolDefs) != 1 || own[:2][1].Name != "" {
		t.Errorf("the node has %d tools, its runner %d, and the node's list holds %q", len(task.ToolDefs), len(served.ToolDefs), own[:2][1].Name)
	}
	_, read := handler.OnToolCall(t.Context(), MemoryReadToolName, json.RawMessage(`{"path":"`+value+`.md"}`))
	_, load := handler.OnToolCall(t.Context(), memoryContextCall, json.RawMessage(`{"from":0}`))
	for what, err := range map[string]error{"read": read, "start": load} {
		if err == nil || strings.Contains(err.Error(), value) || !strings.Contains(err.Error(), "__ITERION_SECRET_deploy_") ||
			guard.RedactForModel(err.Error()) != err.Error() || !approvedCallInterrupted(t.Context(), err) {
			t.Errorf("an interrupted %s answers %v", what, err)
		}
	}
}
