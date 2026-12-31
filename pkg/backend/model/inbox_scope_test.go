package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

type scopeInboxFixture struct {
	store.RunStore
	failLoad bool
	loads    int
}

func (s *scopeInboxFixture) QueuedInboxVersion(string) uint64 { return 7 }
func (s *scopeInboxFixture) LoadPendingQueuedMessages(ctx context.Context, id string) ([]store.QueuedUserMessage, error) {
	s.loads++
	if s.failLoad {
		s.failLoad = false
		return nil, errors.New("temporary read failure")
	}
	return s.RunStore.LoadPendingQueuedMessages(ctx, id)
}
func inboxScopeFixture(t *testing.T) (*store.FilesystemRunStore, *store.Run, context.Context) {
	t.Helper()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.CreateRun(t.Context(), "inbox", "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.CaptureRunDataBinding(store.RunDataHeader{RunID: r.ID, Format: store.LegacyValueFormat, Protocol: r.DataProtocol, BirthID: r.BirthID})
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := store.WithRunDataBinding(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	return s, r, ctx
}
func appendScopeMessage(t *testing.T, s store.RunStore, r *store.Run, id string) {
	t.Helper()
	if err := s.AppendQueuedMessage(t.Context(), r.ID, store.QueuedUserMessage{ID: id, RunID: r.ID, Text: id, QueuedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}
func TestInboxRetainsBindTimeOwner(t *testing.T) {
	t.Parallel()
	s, r, ctx := inboxScopeFixture(t)
	acquire := func() context.Context {
		t.Helper()
		cur, err := s.LoadRun(ctx, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		a, ok, err := s.AcquireRunExecutionIf(ctx, r.ID, store.RunExecutionExpectation{Version: cur.CASVersion, Epoch: cur.ExecutionEpoch, Status: cur.Status, QueuedAt: cur.QueuedAt}, store.ExecutionStart)
		if err != nil || !ok {
			t.Fatalf("acquire: %v %v", ok, err)
		}
		return store.WithInboxOwner(ctx, a)
	}
	h := (&StoreInboxBinder{Store: s}).Bind(acquire(), r.ID)
	appendScopeMessage(t, s, r, "carried")
	if got, err := h.Drain(t.Context()); err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	next := acquire()
	appendScopeMessage(t, s, r, "pending")
	if got, err := h.Drain(next); !errors.Is(err, store.ErrRunConflict) || len(got) != 0 {
		t.Errorf("hook borrowed successor grant: %v %v", got, err)
	}
	if err := h.Consume(t.Context()); !errors.Is(err, store.ErrRunConflict) {
		t.Errorf("detached consume lost original grant: %v", err)
	}
}

func TestInboxRetainsBindTimeIdentity(t *testing.T) {
	t.Parallel()
	s, r, _ := inboxScopeFixture(t)
	appendScopeMessage(t, s, r, "first")
	b, err := store.CaptureRunDataBinding(store.RunDataHeader{RunID: r.ID, Format: store.LegacyValueFormat, BirthID: "different-birth"})
	if err != nil {
		t.Fatal(err)
	}
	stale, err := store.WithRunDataBinding(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	h := (&StoreInboxBinder{Store: s}).Bind(stale, r.ID)
	if got, err := h.Drain(t.Context()); err == nil || len(got) != 0 {
		t.Fatalf("stale hook delivered %v (err=%v), want a refusal", got, err)
	}
	pending, err := s.LoadPendingQueuedMessages(t.Context(), r.ID)
	if err != nil || len(pending) != 1 {
		t.Fatalf("stale hook changed inbox: %d %v", len(pending), err)
	}
}
func TestInboxRetriesFailedLoadAtSameVersion(t *testing.T) {
	t.Parallel()
	s, r, _ := inboxScopeFixture(t)
	appendScopeMessage(t, s, r, "retry")
	wrapper := &scopeInboxFixture{RunStore: s, failLoad: true}
	h := (&StoreInboxBinder{Store: wrapper}).Bind(t.Context(), r.ID)
	if got, err := h.Drain(t.Context()); err == nil || len(got) != 0 {
		t.Fatalf("a failed load must surface: got %v err %v", got, err)
	}
	if got, err := h.Drain(t.Context()); err != nil || len(got) != 1 || got[0] != "retry" {
		t.Fatalf("failed load suppressed retry: %v, loads=%d, err=%v", got, wrapper.loads, err)
	}
}
func TestInboxBoundHookBypassesLegacyDoorbell(t *testing.T) {
	t.Parallel()
	s, r, ctx := inboxScopeFixture(t)
	wrapper := &scopeInboxFixture{RunStore: s}
	h := (&StoreInboxBinder{Store: wrapper}).Bind(ctx, r.ID)
	if got, err := h.Drain(t.Context()); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	appendScopeMessage(t, s, r, "arrived")
	if got, err := h.Drain(t.Context()); err != nil || len(got) != 1 || got[0] != "arrived" {
		t.Fatalf("legacy counter hid bound inbox: %v %v", got, err)
	}
}
func TestInboxCancellationDoesNotConsumeDelivery(t *testing.T) {
	t.Parallel()
	s, r, ctx := inboxScopeFixture(t)
	appendScopeMessage(t, s, r, "cancel")
	h := (&StoreInboxBinder{Store: s}).Bind(ctx, r.ID)
	if got, err := h.Drain(t.Context()); err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := h.Consume(cancelled); err == nil {
		t.Fatal("a cancelled acknowledgement must surface")
	}
	rows, err := s.ListQueuedMessages(t.Context(), r.ID)
	if err != nil || len(rows) != 1 || rows[0].Status != store.QueuedMessageStatusDelivered {
		t.Fatalf("cancel consumed: %v %v", rows, err)
	}
	if err := h.Consume(t.Context()); err != nil {
		t.Fatal(err)
	}
	rows, err = s.ListQueuedMessages(t.Context(), r.ID)
	if err != nil || len(rows) != 1 || rows[0].Status != store.QueuedMessageStatusConsumed {
		t.Fatalf("retry consume: %v %v", rows, err)
	}
}

func TestInboxIdentityOverridesSessionKeysAndRefusesStaleScope(t *testing.T) {
	t.Parallel()
	s, r, ctx := inboxScopeFixture(t)
	for _, m := range []store.QueuedUserMessage{
		{ID: "for-a", RunID: r.ID, Text: "for-a", NodeID: "a", QueuedAt: time.Now()},
		{ID: "for-b", RunID: r.ID, Text: "for-b", NodeID: "b", QueuedAt: time.Now()},
	} {
		if err := s.AppendQueuedMessage(t.Context(), r.ID, m); err != nil {
			t.Fatal(err)
		}
	}
	ctx = WithInboxIdentity(ctx, r.ID, "a")
	if gotRun, gotNode, ok := InboxIdentityFrom(ctx); !ok || gotRun != r.ID || gotNode != "a" {
		t.Fatalf("inbox identity = %q/%q present=%t", gotRun, gotNode, ok)
	}
	if RunIDFromContext(ctx) != "" || NodeIDFromContext(ctx) != "" {
		t.Fatal("dedicated inbox identity enabled session keys")
	}
	h := (&StoreInboxBinder{Store: s}).Bind(ctx, r.ID)
	if got, err := h.Drain(t.Context()); err != nil || len(got) != 1 || got[0] != "for-a" {
		t.Fatalf("node a drain = %v, %v; want only for-a", got, err)
	}
	pending, err := s.LoadPendingQueuedMessages(t.Context(), r.ID)
	if err != nil || len(pending) != 1 || pending[0].ID != "for-b" {
		t.Fatalf("foreign node pending = %+v, %v", pending, err)
	}
	for _, stale := range []context.Context{WithInboxIdentity(ctx, "other", "a"), WithInboxIdentity(ctx, r.ID, "")} {
		h := (&StoreInboxBinder{Store: s}).Bind(stale, r.ID)
		if h != nil {
			t.Fatal("stale identity bound an inbox")
		}
	}
}
