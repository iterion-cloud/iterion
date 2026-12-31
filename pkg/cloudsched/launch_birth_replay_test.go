package cloudsched

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/lease"
	"github.com/iterion-cloud/iterion/pkg/schedgate"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// The replay invariant of ADR-181 D3 through this package's guard
// (MongoStore.WithSchedule): a launch preimage is sealed before the guard,
// the guard's transaction replays only the sealed birth's insert, and the
// caller adopts the receipt only once the guard committed. The Exact arm of
// the same witness lives beside the Mongo creator
// (pkg/store/mongo/launch_birth_exact_test.go).

// launchBirthBlob is a blob client no legacy birth reaches.
type launchBirthBlob struct{ blob.Client }

// launchTransientErr carries the label mongo.Session.WithTransaction replays
// its callback on: the driver aborts the transaction, rolling the insert
// back, and runs the callback again.
type launchTransientErr struct{}

func (launchTransientErr) Error() string { return "injected transient transaction error" }

func (launchTransientErr) HasErrorLabel(label string) bool {
	return label == "TransientTransactionError"
}

// launchBirthMongo opens a run store and this package's schedule store on
// one fresh database.
func launchBirthMongo(t *testing.T) (*mongostore.Store, *MongoStore, context.Context) {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; requires replica set")
	}
	return launchBirthMongoAt(t, uri)
}

// launchBirthMongoAt is launchBirthMongo on uri: both stores share its client.
func launchBirthMongoAt(t *testing.T, uri string) (*mongostore.Store, *MongoStore, context.Context) {
	t.Helper()
	ctx, cancel := mongotest.Ctx(t)
	t.Cleanup(cancel)
	rst, err := mongostore.New(ctx, mongostore.Config{URI: uri, Database: "iterion_launch_birth_" + strings.ReplaceAll(time.Now().UTC().Format("20060102150405.000000000"), ".", "_"), Blob: launchBirthBlob{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		dctx, dcancel := mongotest.TeardownCtx()
		defer dcancel()
		_ = rst.DB().Drop(dctx)
		_ = rst.Close(dctx)
	})
	if err := EnsureSchema(ctx, rst.DB()); err != nil {
		t.Fatal(err)
	}
	return rst, NewMongoStore(rst.DB()), store.WithIdentity(ctx, "team-a", "u1")
}

// guardedLaunchBirth births p under the schedule guard of schedule, the
// guard's write wrapped by around, and returns the receipt, the guard's
// commit count read inside the term, and the launch's error.
func guardedLaunchBirth(t *testing.T, rst *mongostore.Store, sched *MongoStore, ctx context.Context, schedule string, p *store.RunLaunchPreimage, around func(tx context.Context, write func(context.Context) error) error) (*store.Run, int64, error) {
	t.Helper()
	var (
		receipt   *store.Run
		launchErr error
		commits   int64
	)
	ok, err := sched.WithSchedule(ctx, schedule, func(fctx context.Context) {
		wrapped := store.WithLaunchPersistenceGuard(fctx, func(_ context.Context, write func(context.Context) error) error {
			return store.PersistLaunch(fctx, func(tx context.Context) error { return around(tx, write) })
		})
		receipt, launchErr = store.PersistLaunchBirth(wrapped, rst, p)
		var row bson.M
		if err := rst.DB().Collection(lease.Collection).FindOne(ctx, bson.M{"_id": "schedule-launch:" + schedule}).Decode(&row); err != nil {
			t.Errorf("reading the guard's receipt: %v", err)
		}
		if n, ok := row["launch_commits"].(int64); ok {
			commits = n
		} else if n, ok := row["launch_commits"].(int32); ok {
			commits = int64(n)
		}
	})
	if err != nil || !ok {
		t.Fatalf("WithSchedule: ok=%v err=%v", ok, err)
	}
	return receipt, commits, launchErr
}

// TestScheduleGuardReplaysASealedLaunchBirth: the guard's first attempt
// inserts the birth and fails with a transient label; the driver replays the
// callback, which inserts the very bytes the first attempt did. The row is
// written once, under the birth identity of the caller's receipt, and the
// guard counts one commit. A launch the admission parked replays the same,
// its retry armed by the birth's insert.
func TestScheduleGuardReplaysASealedLaunchBirth(t *testing.T) {
	rst, sched, ctx := launchBirthMongo(t)
	for _, parked := range []bool{false, true} {
		id := "launch"
		if parked {
			id = "parked"
		}
		t.Run(id, func(t *testing.T) {
			p, err := store.FreezeRunLaunch(ctx, &store.Run{ID: id, WorkflowName: "wf", Inputs: map[string]any{"n": 1}})
			if err != nil {
				t.Fatal(err)
			}
			if parked {
				park := store.CapacityPark{Code: store.FailureCredSlotWait, Error: "parked", Reason: store.RetryReasonCredSlot, RetryAfter: time.Now().UTC().Add(time.Hour), Charge: true, MaxAttempts: 2}
				if err := p.Admit(ctx, store.RunLaunchAdmission{Park: &park}); err != nil {
					t.Fatal(err)
				}
			}
			var inserted [][]byte
			receipt, commits, err := guardedLaunchBirth(t, rst, sched, ctx, "replay-"+id, p, func(tx context.Context, write func(context.Context) error) error {
				if err := write(tx); err != nil {
					return err
				}
				raw, err := rst.DB().Collection("runs").FindOne(tx, bson.M{"_id": id}).Raw()
				if err != nil {
					return err
				}
				inserted = append(inserted, slices.Clone(raw))
				if len(inserted) == 1 {
					return launchTransientErr{}
				}
				return nil
			})
			if err != nil {
				t.Fatalf("a replayed launch birth: %v", err)
			}
			if len(inserted) != 2 {
				t.Fatalf("%d attempts inserted: the transient label must replay the callback once", len(inserted))
			}
			if !bytes.Equal(inserted[0], inserted[1]) {
				t.Fatalf("the replay inserted other bytes than the first attempt:\n%s\n%s", bson.Raw(inserted[0]), bson.Raw(inserted[1]))
			}
			stored, err := rst.DB().Collection("runs").FindOne(ctx, bson.M{"_id": id}).Raw()
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(stored, inserted[1]) {
				t.Fatal("the committed row differs from the bytes the attempts inserted")
			}
			var row struct {
				BirthID string `bson:"birth_id"`
				Version int64  `bson:"version"`
				Status  string `bson:"status"`
				Retry   bson.M `bson:"retry_state"`
			}
			if err := bson.Unmarshal(stored, &row); err != nil {
				t.Fatal(err)
			}
			if row.BirthID == "" || row.BirthID != receipt.BirthID || row.Version != 1 || receipt.CASVersion != 1 {
				t.Fatalf("stored birth %q version %d, receipt birth %q version %d", row.BirthID, row.Version, receipt.BirthID, receipt.CASVersion)
			}
			if commits != 1 {
				t.Fatalf("launch_commits = %d, want 1: only the committed attempt counts", commits)
			}
			if parked && (row.Status != string(store.RunStatusFailedResumable) || row.Retry == nil) {
				t.Fatalf("parked birth stored %q with retry %v", row.Status, row.Retry)
			}
		})
	}
}

// TestScheduleGuardAbortLeavesNoBirthAndNoReceipt: the guard's transaction
// aborts after the birth's insert succeeded. No row exists, the guard counts
// no commit, the launch is reported not persisted with its cause, and the
// caller holds no receipt and an unchanged launch; the same preimage births
// on a later attempt.
func TestScheduleGuardAbortLeavesNoBirthAndNoReceipt(t *testing.T) {
	rst, sched, ctx := launchBirthMongo(t)
	launch := &store.Run{ID: "aborted", WorkflowName: "wf", Inputs: map[string]any{"n": 1}}
	before := *launch
	before.Inputs = map[string]any{"n": 1}
	p, err := store.FreezeRunLaunch(ctx, launch)
	if err != nil {
		t.Fatal(err)
	}
	injected := errors.New("injected abort after the insert")
	inserts := 0
	receipt, commits, err := guardedLaunchBirth(t, rst, sched, ctx, "abort", p, func(tx context.Context, write func(context.Context) error) error {
		if err := write(tx); err != nil {
			return err
		}
		inserts++
		return injected
	})
	if inserts != 1 {
		t.Fatalf("the birth's insert ran %d times, want once before the abort", inserts)
	}
	if receipt != nil || !errors.Is(err, schedgate.ErrLaunchNotPersisted) || !errors.Is(err, injected) {
		t.Fatalf("receipt held=%v, err %v: want no receipt and ErrLaunchNotPersisted carrying the abort's cause", receipt != nil, err)
	}
	if n, err := rst.DB().Collection("runs").CountDocuments(ctx, bson.M{"_id": "aborted"}); err != nil || n != 0 {
		t.Fatalf("rows after the abort = %d, %v: want none", n, err)
	}
	if commits != 0 {
		t.Fatalf("launch_commits = %d after the abort, want 0", commits)
	}
	if !reflect.DeepEqual(*launch, before) {
		t.Fatalf("the caller's launch changed: %+v, was %+v", *launch, before)
	}
	r, err := store.PersistLaunchBirth(ctx, rst, p)
	if err != nil {
		t.Fatalf("the preimage after the abort: %v", err)
	}
	if n, err := rst.DB().Collection("runs").CountDocuments(ctx, bson.M{"_id": "aborted", "birth_id": r.BirthID}); err != nil || n != 1 {
		t.Fatalf("the later birth: %d rows under its receipt's birth, %v", n, err)
	}
}
