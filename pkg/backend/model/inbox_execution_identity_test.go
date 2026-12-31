package model

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func inboxExecutionFixture(t *testing.T, runIDs ...string) (*store.FilesystemRunStore, *ClawBackend, *scriptedRoute) {
	t.Helper()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, runID := range runIDs {
		if _, err := s.CreateRun(t.Context(), runID, "demo", nil); err != nil {
			t.Fatal(err)
		}
	}
	client := &scriptedRoute{scripts: [][]api.StreamEvent{
		toolUseEvents("tu_1", "echo", `{"msg":"one"}`, 10, 5),
		textEvents("done", 10, 5),
	}}
	reg := NewRegistry()
	reg.Register("test", func(string) (api.APIClient, error) { return client, nil })
	return s, NewClawBackend(reg, EventHooks{}, RetryPolicy{}, WithInbox(&StoreInboxBinder{Store: s})), client
}

func inboxExecutionTask(nodeID string) delegate.Task {
	echo := delegate.ToolDef{
		Name: "echo", Description: "echo", InputSchema: json.RawMessage(`{"type":"object"}`),
		Execute: func(context.Context, json.RawMessage) (string, error) { return "ok", nil },
	}
	return delegate.Task{NodeID: nodeID, Model: "test/test-model", UserPrompt: nodeID, HasTools: true, ToolMaxSteps: 3, ToolDefs: []delegate.ToolDef{echo}}
}

func queueInboxExecutionRow(t *testing.T, s *store.FilesystemRunStore, runID, nodeID, id string) {
	t.Helper()
	if err := s.AppendQueuedMessage(t.Context(), runID, store.QueuedUserMessage{
		ID: id, Text: id, NodeID: nodeID, QueuedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
}

func assertQueuedInboxExecutionRow(t *testing.T, s *store.FilesystemRunStore, runID, id string) {
	t.Helper()
	rows, err := s.ListQueuedMessages(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.ID == id {
			if row.Status != store.QueuedMessageStatusQueued {
				t.Fatalf("row %q status = %q, want queued", id, row.Status)
			}
			return
		}
	}
	t.Fatalf("row %q is absent from run %q", id, runID)
}

func assertInboxUnbound(t *testing.T, s *store.FilesystemRunStore, runID, nodeID string, values ...string) {
	t.Helper()
	events, err := s.LoadEvents(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, ev := range events {
		if ev.Type != store.EventInboxUnbound {
			continue
		}
		count++
		if ev.NodeID != nodeID || ev.RunID != runID {
			t.Fatalf("warning scope = %s/%s, want %s/%s", ev.RunID, ev.NodeID, runID, nodeID)
		}
		reason, _ := ev.Data["reason"].(string)
		for _, value := range values {
			if !strings.Contains(reason, strconv.Quote(value)) {
				t.Fatalf("warning %q missing %q", reason, value)
			}
		}
	}
	if count != 1 {
		t.Fatalf("got %d inbox_unbound events, want one", count)
	}
}

func assertInboxExecutionContinued(t *testing.T, err error, client *scriptedRoute) {
	t.Helper()
	if err != nil {
		t.Fatalf("execution without inbox failed: %v", err)
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	if len(client.calls) != 2 {
		t.Fatalf("got %d model calls, want two", len(client.calls))
	}
}

func TestInboxExecuteWarnsOnMismatchedRun(t *testing.T) {
	t.Parallel()
	const runA, runB = "inbox-foreign-run-a", "inbox-execution-run-b"
	s, backend, client := inboxExecutionFixture(t, runA, runB)
	queueInboxExecutionRow(t, s, runA, "a", "foreign-run-row")
	ctx := WithInboxIdentity(WithRunID(t.Context(), runB), runA, "a")
	_, err := backend.Execute(ctx, inboxExecutionTask("a"))
	assertInboxExecutionContinued(t, err, client)
	assertInboxUnbound(t, s, runB, "a", runA, runB)
	assertQueuedInboxExecutionRow(t, s, runA, "foreign-run-row")
}

func TestInboxExecuteWarnsOnMismatchedIdentityNode(t *testing.T) {
	t.Parallel()
	const runID = "inbox-mismatched-node"
	s, backend, client := inboxExecutionFixture(t, runID)
	queueInboxExecutionRow(t, s, runID, "b", "foreign-node-row")
	ctx := WithInboxIdentity(WithNodeID(WithRunID(t.Context(), runID), "a"), runID, "b")
	_, err := backend.Execute(ctx, inboxExecutionTask("a"))
	assertInboxExecutionContinued(t, err, client)
	assertInboxUnbound(t, s, runID, "a", "a", "b")
	assertQueuedInboxExecutionRow(t, s, runID, "foreign-node-row")
}

func TestInboxExecuteWarnsOnMismatchedContextNode(t *testing.T) {
	t.Parallel()
	const runID = "inbox-mismatched-context-node"
	s, backend, client := inboxExecutionFixture(t, runID)
	queueInboxExecutionRow(t, s, runID, "b", "context-node-row")
	_, err := backend.Execute(WithNodeID(WithRunID(t.Context(), runID), "b"), inboxExecutionTask("a"))
	assertInboxExecutionContinued(t, err, client)
	assertInboxUnbound(t, s, runID, "a", "a", "b")
	assertQueuedInboxExecutionRow(t, s, runID, "context-node-row")
}

func TestInboxExecuteUsesTaskNodeWithoutContextIdentity(t *testing.T) {
	t.Parallel()
	const runID = "inbox-task-node-only"
	s, backend, client := inboxExecutionFixture(t, runID)
	client.onCall = func(n int) {
		if n == 1 {
			queueInboxExecutionRow(t, s, runID, "b", "for-b-only")
			queueInboxExecutionRow(t, s, runID, "a", "for-a-only")
		}
	}
	if _, err := backend.Execute(WithRunID(t.Context(), runID), inboxExecutionTask("a")); err != nil {
		t.Fatal(err)
	}
	if got := client.carried("for-a-only"); got != 1 {
		t.Fatalf("task node a carried its own row %d time(s), want 1", got)
	}
	if got := client.carried("for-b-only"); got != 0 {
		t.Fatalf("task node a carried node b's row %d time(s)", got)
	}
	assertQueuedInboxExecutionRow(t, s, runID, "for-b-only")
}

func TestInboxVerifiedActionRecoveryContinuesUnbound(t *testing.T) {
	t.Parallel()
	s, r, _ := inboxScopeFixture(t)
	queueInboxExecutionRow(t, s, r.ID, "tool", "parent")
	queueInboxExecutionRow(t, s, r.ID, "", "global")
	client := newMockClient(textEvents("done", 10, 5))
	reg := NewRegistry()
	reg.Register("test", func(string) (api.APIClient, error) { return client, nil })
	binder := &StoreInboxBinder{Store: s}
	backendReg := delegate.NewRegistry()
	backendReg.Register(delegate.BackendClaw, NewClawBackend(reg, EventHooks{}, RetryPolicy{}, WithInbox(binder)))
	wf := &ir.Workflow{DefaultBackend: delegate.BackendClaw}
	exec := NewClawExecutor(reg, wf, WithWorkDir(t.TempDir()), WithBackendRegistry(backendReg), WithExecutorInbox(binder))
	pc := `c=$(cat ctr 2>/dev/null || echo 0); c=$((c+1)); printf '%s' "$c" > ctr; test "$c" -ge 3`
	node := &ir.ToolNode{
		BaseNode: ir.BaseNode{ID: "tool"}, Command: "echo recipe-noop", Goal: "recover", Postcondition: pc,
		Policy: ir.PolicyRecover, Recovery: &ir.RecoverySpec{Model: "test/model", MaxAgentAttempts: 1},
	}
	ctx := WithInboxIdentity(WithNodeID(WithRunID(t.Context(), r.ID), "tool"), r.ID, "tool")
	out, err := exec.Execute(ctx, node, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if m := vaMeta(t, out); m["rung"] != "agent_recovery" || m["postcondition_met"] != true {
		t.Fatalf("verified action returned meta %v; want agent recovery success", m)
	}
	assertInboxUnbound(t, s, r.ID, "tool__recover", "tool", "tool__recover")
	assertQueuedInboxExecutionRow(t, s, r.ID, "parent")
	assertQueuedInboxExecutionRow(t, s, r.ID, "global")
}
