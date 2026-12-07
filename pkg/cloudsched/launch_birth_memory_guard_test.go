package cloudsched

import (
	"context"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestMemoryScheduleGuardBirthCommitsTheRunItsReceiptNames: the schedule
// guard that runs no transaction (MemoryStore.WithSchedule), handed a context
// that carries none, births a run in a transaction of the store's own. The
// row is committed by the time the receipt is handed out, inside the term.
// TestScheduleGuardReplaysASealedLaunchBirth drives the guard that runs its
// write in a transaction; this one holds the other guard of
// store.LaunchPersistenceGuard's contract: it owns no transaction and births
// all the same, so a birth is not refused for the absence of one.
func TestMemoryScheduleGuardBirthCommitsTheRunItsReceiptNames(t *testing.T) {
	rst, _, ctx := launchBirthMongo(t)
	runs := rst.DB().Collection("runs")
	p, err := store.FreezeRunLaunch(ctx, &store.Run{ID: "memory-guarded", WorkflowName: "wf", Inputs: map[string]any{"n": 1}})
	if err != nil {
		t.Fatal(err)
	}
	var (
		receipt   *store.Run
		launchErr error
		committed int64
		countErr  error
	)
	ok, err := NewMemoryStore().WithSchedule(ctx, "memory-guard", func(gctx context.Context) {
		receipt, launchErr = store.PersistLaunchBirth(gctx, rst, p)
		if launchErr != nil {
			return
		}
		committed, countErr = runs.CountDocuments(ctx, bson.M{"_id": "memory-guarded", "birth_id": receipt.BirthID})
	})
	if err != nil || !ok {
		t.Fatalf("WithSchedule: ok=%v err=%v", ok, err)
	}
	if launchErr != nil {
		t.Fatalf("a launch birth under the schedule guard that runs no transaction: %v", launchErr)
	}
	if receipt == nil || receipt.BirthID == "" {
		t.Fatalf("PersistLaunchBirth returned %+v", receipt)
	}
	if countErr != nil || committed != 1 {
		t.Fatalf("rows under the receipt's birth, read once it was handed out = %d, %v, want the one the birth committed", committed, countErr)
	}
}
