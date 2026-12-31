package mongo

import (
	"context"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestHandOverStaysInItsTenant: the execution's epoch is no key to the run of
// another tenant. A hand-over from outside changes nothing, and the run's own
// still lands.
func TestHandOverStaysInItsTenant(t *testing.T) {
	s, ctx := correctionMongoStore(t), retryCtx()
	r, err := s.CreateRun(ctx, "run", "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	a, ok, err := s.AcquireRunExecutionIf(ctx, r.ID, mongoExecutionExpected(r), store.ExecutionStart)
	if err != nil || !ok {
		t.Fatalf("acquire: %v %v", ok, err)
	}
	if ok, err := s.UpdateRunOutcome(ctx, r.ID, store.RunStatusCancelled, "stop", store.RunOutcomeMeta{Code: store.FailureCancelled, PublisherCancel: true}, []store.RunStatus{store.RunStatusRunning}); err != nil || !ok {
		t.Fatalf("cancel: %v %v", ok, err)
	}
	cp := &store.Checkpoint{NodeID: "stopped"}
	if ok, err := s.HandOverCancelledCheckpoint(store.WithTenant(context.Background(), "other-tenant"), a, cp, nil); ok {
		t.Fatalf("HANDED_OVER_ACROSS_TENANTS: %v", err)
	}
	if ok, err := s.HandOverCancelledCheckpoint(ctx, a, cp, nil); err != nil || !ok {
		t.Fatalf("NOT_HANDED_OVER: %v %v", ok, err)
	}
}
