//go:build iterion_exact

package mongo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/cloudsched"
	"github.com/iterion-cloud/iterion/pkg/lease"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// transientLaunchErr carries the label mongo.Session.WithTransaction replays
// its callback on: the driver aborts the transaction, rolling the insert
// back, and runs the callback again.
type transientLaunchErr struct{}

func (transientLaunchErr) Error() string { return "injected transient transaction error" }

func (transientLaunchErr) HasErrorLabel(label string) bool {
	return label == "TransientTransactionError"
}

// TestMongoExactLaunchReplaysTheSealedBirthThroughTheScheduleGuard is the
// replay invariant of ADR-181 D3 on the Exact arm, through the guard
// cloudsched installs (MongoStore.WithSchedule): the first attempt of the
// guard's transaction inserts the birth, then fails with a transient label,
// and the driver replays the callback. Each attempt inserts the very bytes
// the seal minted before the guard, so the row is written once, with the
// birth identity the caller's receipt holds, born Exact × Incarnation. A
// launch the admission parked replays the same, its retry armed by the
// birth's insert.
func TestMongoExactLaunchReplaysTheSealedBirthThroughTheScheduleGuard(t *testing.T) {
	s, ctx := valueFormatMongo(t, true)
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
			p, err := store.FreezeRunLaunch(ctx, &store.Run{ID: id, WorkflowName: "wf", Inputs: map[string]any{"big": json.Number("9007199254740993"), "lexeme": json.Number("1.10")}})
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
				attempts  int
				inserted  [][]byte
				receipt   *store.Run
				launchErr error
				receipts  int64
			)
			ok, err := sched.WithSchedule(ctx, "schedule-"+id, func(fctx context.Context) {
				replaying := store.WithLaunchPersistenceGuard(fctx, func(_ context.Context, write func(context.Context) error) error {
					return store.PersistLaunch(fctx, func(tx context.Context) error {
						attempts++
						if err := write(tx); err != nil {
							return err
						}
						raw, err := s.runs.FindOne(tx, bson.M{"_id": id}).Raw()
						if err != nil {
							return err
						}
						inserted = append(inserted, slices.Clone(raw))
						if attempts == 1 {
							return transientLaunchErr{}
						}
						return nil
					})
				})
				receipt, launchErr = store.PersistLaunchBirth(replaying, s, p)
				var leaseDoc struct {
					LaunchCommits int64 `bson:"launch_commits"`
				}
				if err := s.db.Collection(lease.Collection).FindOne(ctx, bson.M{"_id": "schedule-launch:schedule-" + id}).Decode(&leaseDoc); err != nil {
					t.Errorf("reading the guard's receipt: %v", err)
				}
				receipts = leaseDoc.LaunchCommits
			})
			if err != nil || !ok {
				t.Fatalf("WithSchedule: ok=%v err=%v", ok, err)
			}
			if launchErr != nil {
				t.Fatalf("a replayed launch birth: %v", launchErr)
			}
			if attempts != 2 || len(inserted) != 2 {
				t.Fatalf("attempts = %d, inserted %d: the transient label must replay the callback once", attempts, len(inserted))
			}
			if !bytes.Equal(inserted[0], inserted[1]) {
				t.Fatalf("the replay inserted other bytes than the first attempt:\n%s\n%s", bson.Raw(inserted[0]), bson.Raw(inserted[1]))
			}
			stored, err := s.runs.FindOne(ctx, bson.M{"_id": id}).Raw()
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(stored, inserted[1]) {
				t.Fatal("the committed row differs from the bytes the attempts inserted")
			}
			if n, err := s.runs.CountDocuments(ctx, bson.M{"_id": id}); err != nil || n != 1 {
				t.Fatalf("rows = %d, %v: want the birth written once", n, err)
			}
			if receipts != 1 {
				t.Fatalf("launch_commits = %d, want 1: only the committed attempt counts", receipts)
			}
			header, err := store.RunDataHeaderFromBSON(ctx, stored)
			if err != nil {
				t.Fatal(err)
			}
			if header.Format != store.ExactValueFormat || header.Protocol != store.IncarnationRunData || header.BirthID == "" || header.BirthID != receipt.BirthID {
				t.Fatalf("stored header %+v, receipt birth %q: want Exact × Incarnation under the receipt's birth", header, receipt.BirthID)
			}
			var row struct {
				Version int64  `bson:"version"`
				Status  string `bson:"status"`
				Retry   bson.M `bson:"retry_state"`
			}
			if err := bson.Unmarshal(stored, &row); err != nil {
				t.Fatal(err)
			}
			if row.Version != 1 || receipt.CASVersion != 1 {
				t.Fatalf("stored version %d, receipt %d: want 1", row.Version, receipt.CASVersion)
			}
			if parked && (row.Status != string(store.RunStatusFailedResumable) || row.Retry["attempts"] == nil) {
				t.Fatalf("parked birth stored status %q retry %v: want failed_resumable with its retry armed", row.Status, row.Retry)
			}
		})
	}
}

// TestMongoLaunchBirthInsertRefusesAPolicyMovedSinceTheSeal: a birth sealed
// under the legacy policy re-reads the policy inside the lock of its insert
// (LaunchResolution.Verify): once the exact-births step is applied, or while
// it is applying, the insert is refused and nothing is written, whether the
// store minted the binding or the spec stated it. The FS twin is
// TestLaunchBirthInsertRefusesAPolicyMovedSinceTheSeal.
func TestMongoLaunchBirthInsertRefusesAPolicyMovedSinceTheSeal(t *testing.T) {
	s, ctx := valueFormatMongo(t, true)
	storetest.GrantExactBirths(t)
	freezes := map[string]func(id string) (*store.RunLaunchPreimage, error){
		"store-bound": func(id string) (*store.RunLaunchPreimage, error) {
			return store.FreezeRunLaunch(ctx, &store.Run{ID: id, WorkflowName: "wf"})
		},
		"explicit legacy": func(id string) (*store.RunLaunchPreimage, error) {
			return store.FreezeRunCreateSpec(ctx, store.RunCreateSpec{ID: id, WorkflowName: "wf", Format: store.LegacyValueFormat}, store.Run{ID: id, WorkflowName: "wf"})
		},
	}
	for _, state := range []store.ExactBirthsLedgerState{store.ExactBirthsApplied, store.ExactBirthsApplying} {
		for name, freeze := range freezes {
			t.Run(state.String()+"/"+name, func(t *testing.T) {
				id := "sealed-legacy-" + state.String() + "-" + name
				p, err := freeze(id)
				if err != nil {
					t.Fatal(err)
				}
				birth, err := s.SealRunLaunch(ctx, p)
				if err != nil {
					t.Fatal(err)
				}
				storetest.SetExactBirthsLedger(t, s, state)
				if err := birth.Insert(ctx); !errors.Is(err, store.ErrBirthRefused) {
					t.Fatalf("an insert after the ledger moved to %s: %v, want ErrBirthRefused", state, err)
				}
				requireNoMongoRun(t, s, id)
			})
		}
	}
}
