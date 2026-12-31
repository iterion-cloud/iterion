package storetest

import (
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// testMarkConsumedIdempotent holds MarkConsumed to one transition and one
// user_message_consumed event per row: a second acknowledgement of a row
// already consumed settles silently, a cancelled row settles silently, and
// a row still queued is reported without being returned for retry.
func testMarkConsumedIdempotent(t *testing.T, s store.RunStore) {
	t.Helper()
	ctx := testCtx()
	const runID = "run_mc"
	if _, err := s.CreateRun(ctx, runID, "demo", nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for i, id := range []string{"m1", "m2", "m3"} {
		if err := s.AppendQueuedMessage(ctx, runID, store.QueuedUserMessage{ID: id, Text: id, QueuedAt: now.Add(time.Duration(i) * time.Millisecond)}); err != nil {
			t.Fatalf("AppendQueuedMessage(%s): %v", id, err)
		}
	}
	if err := s.UpdateQueuedMessageStatus(ctx, runID, "m1", store.QueuedMessageStatusDelivered, store.QueuedMessageStatusQueued); err != nil {
		t.Fatalf("deliver m1: %v", err)
	}
	if err := s.UpdateQueuedMessageStatus(ctx, runID, "m3", store.QueuedMessageStatusCancelled, store.QueuedMessageStatusQueued); err != nil {
		t.Fatalf("cancel m3: %v", err)
	}
	consumedEvents := func() int {
		t.Helper()
		events, err := s.LoadEvents(ctx, runID)
		if err != nil {
			t.Fatalf("LoadEvents: %v", err)
		}
		n := 0
		for _, ev := range events {
			if ev.Type == store.EventUserMessageConsumed {
				n++
			}
		}
		return n
	}
	for attempt := 1; attempt <= 2; attempt++ {
		unacked, err := store.MarkConsumed(ctx, s, nil, runID, []string{"m1"})
		if err != nil || len(unacked) != 0 {
			t.Fatalf("acknowledgement %d of m1 = (%v, %v), want (none, nil)", attempt, unacked, err)
		}
		if n := consumedEvents(); n != 1 {
			t.Fatalf("after acknowledgement %d of m1: %d user_message_consumed events, want 1", attempt, n)
		}
	}
	if unacked, err := store.MarkConsumed(ctx, s, nil, runID, []string{"m3"}); err != nil || len(unacked) != 0 {
		t.Fatalf("acknowledging cancelled m3 = (%v, %v), want (none, nil)", unacked, err)
	}
	unacked, err := store.MarkConsumed(ctx, s, nil, runID, []string{"m2"})
	if err == nil || len(unacked) != 0 {
		t.Fatalf("acknowledging queued m2 = (%v, %v), want an error and nothing to retry", unacked, err)
	}
	if n := consumedEvents(); n != 1 {
		t.Fatalf("%d user_message_consumed events in all, want 1", n)
	}
	rows, err := s.ListQueuedMessages(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]store.QueuedMessageStatus{"m1": store.QueuedMessageStatusConsumed, "m2": store.QueuedMessageStatusQueued, "m3": store.QueuedMessageStatusCancelled}
	for _, row := range rows {
		if row.Status != want[row.ID] {
			t.Errorf("row %s status = %s, want %s", row.ID, row.Status, want[row.ID])
		}
	}
}
