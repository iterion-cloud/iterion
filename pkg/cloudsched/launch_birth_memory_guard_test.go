package cloudsched

import (
	"context"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	drivermongo "go.mongodb.org/mongo-driver/v2/mongo"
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

// TestMemoryScheduleGuardBirthJoinsNoCallerTransaction: under the schedule
// guard that runs no transaction (MemoryStore.WithSchedule), a birth on a
// context that carries the caller's running transaction joins none of it. A
// birth's insert joins only a transaction its guard marked as its own
// (store.WithLaunchTransaction), which this guard never does: the row is
// committed before the caller's transaction ends and survives its abort, so
// the receipt names a run that exists. A join keyed on the guard's presence
// would hand out a receipt for a row the caller's abort rolls back.
func TestMemoryScheduleGuardBirthJoinsNoCallerTransaction(t *testing.T) {
	rst, _, ctx := launchBirthMongo(t)
	runs := rst.DB().Collection("runs")
	var (
		receipt   *store.Run
		launchErr error
		before    int64
		countErr  error
	)
	ok, err := NewMemoryStore().WithSchedule(ctx, "memory-guard-caller-tx", func(gctx context.Context) {
		session, err := rst.DB().Client().StartSession()
		if err != nil {
			t.Fatal(err)
		}
		defer session.EndSession(context.WithoutCancel(ctx))
		if err := session.StartTransaction(); err != nil {
			t.Fatal(err)
		}
		sc := drivermongo.NewSessionContext(gctx, session)
		p, err := store.FreezeRunLaunch(sc, &store.Run{ID: "caller-tx", WorkflowName: "wf"})
		if err != nil {
			t.Fatal(err)
		}
		receipt, launchErr = store.PersistLaunchBirth(sc, rst, p)
		if launchErr == nil {
			before, countErr = runs.CountDocuments(ctx, bson.M{"_id": "caller-tx", "birth_id": receipt.BirthID})
		}
		if err := session.AbortTransaction(ctx); err != nil {
			t.Fatal(err)
		}
	})
	if err != nil || !ok {
		t.Fatalf("WithSchedule: ok=%v err=%v", ok, err)
	}
	if launchErr != nil || receipt == nil || receipt.BirthID == "" {
		t.Fatalf("a birth under the guard that runs no transaction, on the caller's transaction: receipt %+v, %v", receipt, launchErr)
	}
	if countErr != nil || before != 1 {
		t.Fatalf("rows under the receipt's birth before the caller's transaction ended = %d, %v: want the one the birth committed", before, countErr)
	}
	if n, err := runs.CountDocuments(ctx, bson.M{"_id": "caller-tx", "birth_id": receipt.BirthID}); err != nil || n != 1 {
		t.Fatalf("rows under the receipt's birth after the caller's abort = %d, %v: want the one the birth committed", n, err)
	}
}
