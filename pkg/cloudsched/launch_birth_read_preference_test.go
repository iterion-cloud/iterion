package cloudsched

import (
	"context"
	"net/url"
	"os"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestScheduleGuardBirthsOnAStoreThatPrefersASecondary: on a store whose URI
// prefers a secondary, a launch births through the schedule guard
// (MongoStore.WithSchedule) as on any store. The guard's transaction reads on
// the primary, so the insert's reads in it are served: here a child's parent,
// re-read by LaunchResolution.Verify. In a transaction that inherits the URI's
// preference, that read fails, and the launch with it. A child is the legacy
// birth that reads in the guard's transaction; the Exact twin, a root that
// reads its namespace there, plain and parked, is
// TestMongoExactLaunchThroughTheScheduleGuardOnAStoreThatPrefersASecondary
// (pkg/store/mongo, tagged).
func TestScheduleGuardBirthsOnAStoreThatPrefersASecondary(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; requires replica set")
	}
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("readPreference", "secondaryPreferred")
	u.RawQuery = q.Encode()
	rst, sched, ctx := launchBirthMongoAt(t, u.String())
	if _, err := rst.CreateRun(ctx, "parent", "wf", nil); err != nil {
		t.Fatal(err)
	}
	parentCtx, _, err := store.LoadRunWithValueFormat(ctx, rst, "parent")
	if err != nil {
		t.Fatal(err)
	}
	p, err := store.FreezeRunLaunch(parentCtx, &store.Run{ID: "child", WorkflowName: "wf", ParentRunID: "parent"})
	if err != nil {
		t.Fatal(err)
	}
	var (
		receipt   *store.Run
		launchErr error
	)
	ok, err := sched.WithSchedule(ctx, "secondary-preferred", func(gctx context.Context) {
		receipt, launchErr = store.PersistLaunchBirth(gctx, rst, p)
	})
	if err != nil || !ok {
		t.Fatalf("WithSchedule: ok=%v err=%v", ok, err)
	}
	if launchErr != nil {
		t.Fatalf("a child launch through the schedule guard, on a store that prefers a secondary: %v", launchErr)
	}
	if receipt == nil || receipt.BirthID == "" || receipt.ParentRunID != "parent" {
		t.Fatalf("PersistLaunchBirth returned %+v", receipt)
	}
	if n, err := rst.DB().Collection("runs").CountDocuments(ctx, bson.M{"_id": "child", "birth_id": receipt.BirthID}); err != nil || n != 1 {
		t.Fatalf("rows under the receipt's birth = %d, %v: want the one the guard committed", n, err)
	}
}
