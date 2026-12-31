package storetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// Transfer the run after the write attempt but before detached reconciliation.
type uncertainInboxWrite struct {
	store.RunStore
	transfer func()
}

func (s uncertainInboxWrite) UpdateQueuedMessageStatus(context.Context, string, string, store.QueuedMessageStatus, ...store.QueuedMessageStatus) error {
	s.transfer()
	return errors.New("commit outcome unknown")
}

func testInboxOwner(t *testing.T, s store.RunStore) {
	ctx := testCtx()
	const id = "inbox-owner"
	r, err := store.CreateRunWithValueFormat(ctx, s, store.RunCreateSpec{ID: id, WorkflowName: "wf", Format: store.LegacyValueFormat, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	ctx, err = store.BindRunValueFormat(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	bank := store.AsObservedExecutionStore(s)
	if bank == nil {
		t.Fatalf("no execution grants on %T", s)
	}
	acquire := func() context.Context {
		t.Helper()
		_, current, err := store.ObserveRun(ctx, s, id)
		if err != nil {
			t.Fatal(err)
		}
		a, ok, err := bank.AcquireRunExecutionIf(ctx, id, store.RunExecutionExpectation{Version: current.CASVersion, Epoch: current.ExecutionEpoch, Status: current.Status, QueuedAt: current.QueuedAt}, store.ExecutionStart)
		if err != nil || !ok {
			t.Fatalf("acquire: %v, %v", ok, err)
		}
		return store.WithInboxOwner(ctx, a)
	}
	enqueue := func(mid string) {
		t.Helper()
		if err := s.AppendQueuedMessage(ctx, id, store.QueuedUserMessage{ID: mid, Text: mid, QueuedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	drain := func(c context.Context, mid string) {
		t.Helper()
		texts, ids, err := store.DrainPending(c, s, nil, id)
		if err != nil || len(ids) != 1 || ids[0] != mid || len(texts) != 1 || texts[0] != mid {
			t.Fatalf("drain %s: %v %v %v", mid, texts, ids, err)
		}
	}
	first, cancel := context.WithCancel(acquire())
	defer cancel()
	enqueue("carried")
	drain(first, "carried")
	enqueue("pending")
	second := acquire()
	err = s.UpdateQueuedMessageStatus(first, id, "pending", store.QueuedMessageStatusDelivered, store.QueuedMessageStatusQueued)
	if !errors.Is(err, store.ErrRunConflict) || !errors.Is(err, store.ErrQueuedWriteNotApplied) {
		t.Fatalf("stale delivery transition: %v", err)
	}
	texts, ids, err := store.DrainPending(first, s, nil, id)
	if !errors.Is(err, store.ErrRunConflict) || len(ids)+len(texts) != 0 {
		t.Errorf("stale delivery: %v %v %v", texts, ids, err)
	}
	cancel()
	left, err := store.MarkConsumed(context.WithoutCancel(first), s, nil, id, []string{"carried"})
	if !errors.Is(err, store.ErrRunConflict) || !errors.Is(err, store.ErrQueuedWriteNotApplied) || len(left) != 1 || left[0] != "carried" {
		t.Errorf("stale detached ack: %v %v", left, err)
	}
	rows, err := s.ListQueuedMessages(ctx, id)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows: %v %v", rows, err)
	}
	for _, row := range rows {
		want := map[string]store.QueuedMessageStatus{"carried": store.QueuedMessageStatusDelivered, "pending": store.QueuedMessageStatusQueued}[row.ID]
		if row.Status != want {
			t.Errorf("%s: %s, want %s", row.ID, row.Status, want)
		}
	}
	drain(second, "pending")
	if left, err := store.MarkConsumed(second, s, nil, id, []string{"pending"}); err != nil || len(left) != 0 {
		t.Fatalf("current ack: %v %v", left, err)
	}

	enqueue("handoff")
	uncertain := uncertainInboxWrite{RunStore: s, transfer: func() { drain(acquire(), "handoff") }}
	events := 0
	texts, ids, err = store.DrainPending(second, uncertain, func(store.Event) { events++ }, id)
	if !errors.Is(err, store.ErrRunConflict) || len(texts)+len(ids)+events != 0 {
		t.Fatalf("stale reconciliation: %v %v events=%d err=%v", texts, ids, events, err)
	}
}

// testInboxOwnerSettlesACancelledRun cancels a run from outside while its
// execution still owes an acknowledgement: what a completed call carried is
// recorded, nothing new is delivered, and the next execution ends that right.
func testInboxOwnerSettlesACancelledRun(t *testing.T, s store.RunStore) {
	ctx := testCtx()
	const id = "inbox-owner-cancelled"
	r, err := store.CreateRunWithValueFormat(ctx, s, store.RunCreateSpec{ID: id, WorkflowName: "wf", Format: store.LegacyValueFormat, Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	if ctx, err = store.BindRunValueFormat(ctx, r); err != nil {
		t.Fatal(err)
	}
	acquire := func() context.Context {
		t.Helper()
		_, current, err := store.ObserveRun(ctx, s, id)
		if err != nil {
			t.Fatal(err)
		}
		a, ok, err := store.AsObservedExecutionStore(s).AcquireRunExecutionIf(ctx, id, store.RunExecutionExpectation{Version: current.CASVersion, Epoch: current.ExecutionEpoch, Status: current.Status, QueuedAt: current.QueuedAt}, store.ExecutionStart)
		if err != nil || !ok {
			t.Fatalf("acquire: %v, %v", ok, err)
		}
		return store.WithInboxOwner(ctx, a)
	}
	for _, mid := range []string{"carried", "owed", "pending"} {
		if err := s.AppendQueuedMessage(ctx, id, store.QueuedUserMessage{ID: mid, Text: mid, QueuedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	first := acquire()
	for _, mid := range []string{"carried", "owed"} {
		if err := s.UpdateQueuedMessageStatus(first, id, mid, store.QueuedMessageStatusDelivered, store.QueuedMessageStatusQueued); err != nil {
			t.Fatal(err)
		}
	}
	changed, err := s.UpdateRunOutcome(ctx, id, store.RunStatusCancelled, "cancelled by operator", store.RunOutcomeMeta{Code: store.FailureCancelled}, []store.RunStatus{store.RunStatusRunning})
	if err != nil || !changed {
		t.Fatalf("cancel: %v %v", changed, err)
	}
	events := 0
	count := func(store.Event) { events++ }
	if texts, _, err := store.DrainPending(first, s, count, id); !errors.Is(err, store.ErrRunConflict) || len(texts) != 0 {
		t.Errorf("delivery to a cancelled execution: %v %v", texts, err)
	}
	// The second call settles by reading the row back.
	for range 2 {
		if left, err := store.MarkConsumed(first, s, count, id, []string{"carried"}); err != nil || len(left) != 0 {
			t.Errorf("ack after the cancel: %v %v", left, err)
		}
	}
	if events != 1 {
		t.Errorf("events = %d, want the one acknowledgement", events)
	}
	refused := func(when string) {
		t.Helper()
		if left, err := store.MarkConsumed(first, s, count, id, []string{"owed"}); !errors.Is(err, store.ErrRunConflict) || len(left) != 1 {
			t.Errorf("ack %s: %v %v", when, left, err)
		}
	}
	if changed, err := s.UpdateRunStatusIf(ctx, id, store.RunStatusRunning, "", []store.RunStatus{store.RunStatusCancelled}); err != nil || !changed {
		t.Fatalf("restart: %v %v", changed, err)
	}
	refused("in a run restarted without a grant")
	acquire()
	refused("after the next acquisition")
	if changed, err := s.UpdateRunOutcome(ctx, id, store.RunStatusCancelled, "", store.RunOutcomeMeta{Code: store.FailureCancelled}, []store.RunStatus{store.RunStatusRunning}); err != nil || !changed {
		t.Fatalf("second cancel: %v %v", changed, err)
	}
	refused("after the next execution was cancelled in turn")
	rows, err := s.ListQueuedMessages(ctx, id)
	if err != nil || len(rows) != 3 {
		t.Fatalf("rows: %v %v", rows, err)
	}
	want := map[string]store.QueuedMessageStatus{"carried": store.QueuedMessageStatusConsumed, "owed": store.QueuedMessageStatusDelivered, "pending": store.QueuedMessageStatusQueued}
	for _, row := range rows {
		if row.Status != want[row.ID] {
			t.Errorf("%s: %s, want %s", row.ID, row.Status, want[row.ID])
		}
	}
}
