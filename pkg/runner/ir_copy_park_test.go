package runner

import (
	"context"
	"testing"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// ledgerLockHeldStore is a store whose run lock is held elsewhere and that
// records IR copies.
type ledgerLockHeldStore struct {
	lockHeldStore
	*store.MemIRCopyLedger
}

// A runner that parks a delivery on the DLQ re-references the IR copy its
// message names first: the park starts the message's second life, and a
// replay within the DLQ's retention must still load its program (ADR-186).
// Red when the park leaves the copy at its publication time — the reaper
// would reclaim it while the parked message can still be replayed.
func TestDLQPark_ReReferencesTheIRCopyItsMessageNames(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "held-final-ir"
	seedRunningRun(t, st, id)
	ledger := store.NewMemIRCopyLedger()
	published := time.Now().UTC().Add(-20 * time.Hour).Truncate(time.Millisecond)
	c := storetest.IRCopyFixture(id, 1, published)
	if err := ledger.RecordIRCopy(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: Config{Store: ledgerLockHeldStore{lockHeldStore{st}, ledger}, Logger: iterlog.Nop()}, maxDeliverOverride: 3}
	parks := 0
	r.dlqArchive = func(context.Context, jsDelivery, string) error {
		parks++
		return nil
	}
	msg := &queue.RunMessage{RunID: id, TenantID: "team-1", OwnerID: "u1", IRRef: &queue.IRRef{StorageKey: c.StorageKey, Backend: queue.IRBackendS3}}
	if _, ok, _ := r.acquireRunLock(context.Background(), msg, &fakeDelivery{delivered: 3}, iterlog.Nop()); ok || parks != 1 {
		t.Fatalf("the final delivery was not parked: ok=%v parks=%d", ok, parks)
	}
	got, ok := ledger.Copy(c.ID)
	if !ok || !got.ReferencedAt.After(published) {
		t.Fatalf("the parked message's IR copy keeps its publication reference %s (record %+v, %v)", published, got, ok)
	}
}
