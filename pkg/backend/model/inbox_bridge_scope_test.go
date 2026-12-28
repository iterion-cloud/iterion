package model

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

type inboxScopeBridge struct{ drained []string }

func (b *inboxScopeBridge) Execute(_ context.Context, task delegate.Task) (delegate.Result, error) {
	if task.InboxDrain != nil {
		b.drained = task.InboxDrain()
	}
	return delegate.Result{Output: map[string]any{"ok": true}, BackendName: delegate.BackendClaudeCode}, nil
}

// A direct Bind naming no task node still refuses a context node and an
// inbox identity that disagree, rather than letting either one win.
func TestInboxDirectBindRefusesConflictingNodes(t *testing.T) {
	t.Parallel()
	s, r, _ := inboxScopeFixture(t)
	for _, node := range []string{"a", "b"} {
		if err := s.AppendQueuedMessage(t.Context(), r.ID, store.QueuedUserMessage{ID: "for-" + node, Text: "for-" + node, NodeID: node, QueuedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	ctx := WithInboxIdentity(WithNodeID(t.Context(), "a"), r.ID, "b")
	hook := (&StoreInboxBinder{Store: s}).Bind(ctx, r.ID)
	if hook != nil {
		t.Fatal("conflicting nodes bound an inbox")
	}
	assertInboxUnbound(t, s, r.ID, "b", "a", "b")

}

// The bridge's drain closure is scoped to the node it serves: with only the
// run on the context, node a never releases node b's targeted message.
func TestInboxBridgeDrainScopesToItsNode(t *testing.T) {
	t.Parallel()
	s, r, _ := inboxScopeFixture(t)
	for _, node := range []string{"a", "b"} {
		if err := s.AppendQueuedMessage(t.Context(), r.ID, store.QueuedUserMessage{ID: "for-" + node, Text: "for-" + node, NodeID: node, QueuedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	bridge := &inboxScopeBridge{}
	reg := delegate.NewRegistry()
	reg.Register(delegate.BackendClaudeCode, bridge)
	exec := newFallbackExecutor(reg, EventHooks{})
	exec.inbox = &StoreInboxBinder{Store: s}
	if _, err := exec.Execute(WithRunID(t.Context(), r.ID), fallbackAgentNode("a", delegate.BackendClaudeCode, ""), map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if len(bridge.drained) != 1 || bridge.drained[0] != "for-a" {
		t.Fatalf("bridge node a drained %q, want [for-a]", bridge.drained)
	}
}

// Positive controls: a matching identity drains its own node's row, and the
// bridge on node b drains b's row.
func TestInboxMatchingBindAndBridgeControls(t *testing.T) {
	t.Parallel()
	s, r, _ := inboxScopeFixture(t)
	for _, node := range []string{"a", "b"} {
		if err := s.AppendQueuedMessage(t.Context(), r.ID, store.QueuedUserMessage{ID: "for-" + node, Text: "for-" + node, NodeID: node, QueuedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	ctx := WithInboxIdentity(WithNodeID(WithRunID(t.Context(), r.ID), "a"), r.ID, "a")
	hook := (&StoreInboxBinder{Store: s}).Bind(ctx, r.ID)
	got, err := hook.Drain(t.Context())
	if err != nil || len(got) != 1 || got[0] != "for-a" {
		t.Fatalf("matching binder drained %q, err=%v", got, err)
	}
	bridge := &inboxScopeBridge{}
	reg := delegate.NewRegistry()
	reg.Register(delegate.BackendClaudeCode, bridge)
	exec := newFallbackExecutor(reg, EventHooks{})
	exec.inbox = &StoreInboxBinder{Store: s}
	if _, err := exec.Execute(WithNodeID(WithRunID(t.Context(), r.ID), "b"), fallbackAgentNode("b", delegate.BackendClaudeCode, ""), map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if len(bridge.drained) != 1 || bridge.drained[0] != "for-b" {
		t.Fatalf("bridge node b with context node b drained %q", bridge.drained)
	}
}

// countingInboxBinder never refuses and counts its Bind calls, so a test can
// tell the Execute entry guard from a refusal the binder itself would give.
type countingInboxBinder struct {
	mu    sync.Mutex
	binds int
}

func (b *countingInboxBinder) Bind(context.Context, string) InboxHook {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.binds++
	return nil
}

// The Execute entry guard alone refuses a context run and an inbox identity
// that disagree: the binder is never reached and the model still runs.
func TestInboxExecuteEntryGuardSkipsBinding(t *testing.T) {
	t.Parallel()
	const runA, runB = "inbox-entry-guard-a", "inbox-entry-guard-b"
	_, _, client := inboxExecutionFixture(t, runA, runB)
	binder := &countingInboxBinder{}
	reg := NewRegistry()
	reg.Register("test", func(string) (api.APIClient, error) { return client, nil })
	backend := NewClawBackend(reg, EventHooks{}, RetryPolicy{}, WithInbox(binder))
	ctx := WithInboxIdentity(WithRunID(t.Context(), runB), runA, "a")
	_, err := backend.Execute(ctx, inboxExecutionTask("a"))
	assertInboxExecutionContinued(t, err, client)
	binder.mu.Lock()
	defer binder.mu.Unlock()
	if binder.binds != 0 {
		t.Fatalf("the binder was reached %d time(s): want no binding", binder.binds)
	}
}

func TestInboxBridgeRecoveryContinuesUnbound(t *testing.T) {
	t.Parallel()
	s, r, _ := inboxScopeFixture(t)
	if err := s.AppendQueuedMessage(t.Context(), r.ID, store.QueuedUserMessage{
		ID: "operator-run-wide", Text: "operator-run-wide", QueuedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	bridge := &inboxScopeBridge{}
	reg := delegate.NewRegistry()
	reg.Register(delegate.BackendClaudeCode, bridge)
	exec := newFallbackExecutor(reg, EventHooks{})
	exec.defaultBackend = delegate.BackendClaudeCode
	exec.inbox = &StoreInboxBinder{Store: s}
	node := &ir.ToolNode{BaseNode: ir.BaseNode{ID: "tool"}, Goal: "recover", Recovery: &ir.RecoverySpec{Model: "test/model", MaxAgentAttempts: 1}}
	ctx := WithInboxIdentity(WithNodeID(WithRunID(t.Context(), r.ID), "tool"), r.ID, "tool")
	if err := exec.agentRecovery(ctx, node, map[string]any{}, "recipe"); err != nil {
		t.Fatal(err)
	}
	if len(bridge.drained) != 0 {
		t.Fatalf("recovery drained %q", bridge.drained)
	}
	assertInboxUnbound(t, s, r.ID, "tool__recover", "tool", "tool__recover")
	assertQueuedInboxExecutionRow(t, s, r.ID, "operator-run-wide")
}
