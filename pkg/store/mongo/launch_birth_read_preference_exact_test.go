//go:build iterion_exact

package mongo

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/cloudsched"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestMongoExactLaunchThroughTheScheduleGuardOnAStoreThatPrefersASecondary
// is the Exact twin of cloudsched's
// TestScheduleGuardBirthsOnAStoreThatPrefersASecondary: on a store whose URI
// prefers a secondary, an exact root births through the schedule guard,
// plain and parked. Its insert reads in the guard's transaction (the policy,
// the namespace an exact birth refuses to share), which reads on the primary
// whatever the URI prefers. It holds the process-wide exact-births grant: not
// parallel (storetest.GrantExactBirths).
func TestMongoExactLaunchThroughTheScheduleGuardOnAStoreThatPrefersASecondary(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		storetest.MissingInfrastructure(t, "ITERION_TEST_MONGO_URI")
	}
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("readPreference", "secondaryPreferred")
	u.RawQuery = q.Encode()
	ctx := store.WithIdentity(t.Context(), "format-tenant", "tester")
	s, err := New(ctx, Config{URI: u.String(), Database: "secondary_preferred_" + bsonNonce(t), Blob: &valueFormatTestBlob{newInMemoryBlob(), newInMemoryBlob()}, RunFilesScratchDir: filepath.Join(t.TempDir(), "runfiles")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.db.Drop(c)
		_ = s.Close(c)
	})
	storetest.GrantExactBirths(t)
	storetest.SetExactBirthsLedger(t, s, store.ExactBirthsApplied)
	if err := cloudsched.EnsureSchema(ctx, s.db); err != nil {
		t.Fatal(err)
	}
	sched := cloudsched.NewMongoStore(s.db)
	for _, parked := range []bool{false, true} {
		id := "exact-launch"
		if parked {
			id = "exact-parked"
		}
		t.Run(id, func(t *testing.T) {
			p, err := store.FreezeRunLaunch(ctx, &store.Run{ID: id, WorkflowName: "wf"})
			if err != nil {
				t.Fatal(err)
			}
			if parked {
				park := store.CapacityPark{Code: store.FailureCredSlotWait, Error: "parked", Reason: store.RetryReasonCredSlot, RetryAfter: time.Now().UTC().Add(time.Hour), Charge: true, MaxAttempts: 2}
				if err := p.Admit(ctx, store.RunLaunchAdmission{Park: &park}); err != nil {
					t.Fatal(err)
				}
			}
			var (
				receipt   *store.Run
				launchErr error
			)
			ok, err := sched.WithSchedule(ctx, "secondary-"+id, func(gctx context.Context) {
				receipt, launchErr = store.PersistLaunchBirth(gctx, s, p)
			})
			if err != nil || !ok {
				t.Fatalf("WithSchedule: ok=%v err=%v", ok, err)
			}
			if launchErr != nil {
				t.Fatalf("an exact launch through the schedule guard, on a store that prefers a secondary: %v", launchErr)
			}
			if receipt == nil || receipt.FormatVersion != int(store.ExactValueFormat) {
				t.Fatalf("PersistLaunchBirth returned %+v, want an exact birth", receipt)
			}
			if n, err := s.runs.CountDocuments(ctx, bson.M{"_id": id, "birth_id": receipt.BirthID}); err != nil || n != 1 {
				t.Fatalf("rows under the receipt's birth = %d, %v: want the one the guard committed", n, err)
			}
		})
	}
}
