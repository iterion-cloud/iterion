//go:build iterion_exact

package cloudpublisher

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// newExactMongoFixture is a Mongo capped fixture whose birth policy is exact:
// the test grant and an applied exact-births ledger.
func newExactMongoFixture(t *testing.T, max int) *mongoCappedFixture {
	t.Helper()
	storetest.RequireIncarnation(t)
	f := newMongoCappedFixture(t, max)
	storetest.GrantExactBirths(t)
	storetest.SetExactBirthsLedger(t, f.rst, store.ExactBirthsApplied)
	return f
}

// launch launches runID on the capped key, under ctx.
func (f *mongoCappedFixture) launch(ctx context.Context, runID string) (runview.LaunchSubmission, error) {
	return f.publisher().SubmitLaunch(ctx, runID, launchSpec(map[string]string{"anthropic": f.keyID}), cappedWorkflow(), &runview.CompiledSource{Hash: "hash"})
}

// observe reads run id through store.ObserveRun, the read a protocol-1 run
// requires.
func (f *mongoCappedFixture) observe(t *testing.T, id string) *store.Run {
	t.Helper()
	_, r, err := store.ObserveRun(f.ctx, f.rst, id)
	if err != nil {
		t.Fatalf("ObserveRun %s: %v", id, err)
	}
	return r
}

// rows counts the documents the runs collection holds under id.
func (f *mongoCappedFixture) rows(t *testing.T, id string) int64 {
	t.Helper()
	n, err := f.rst.DB().Collection("runs").CountDocuments(f.ctx, bson.M{"_id": id})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// underSchedule runs launch inside the schedule guard of schedule, the
// guard's write wrapped by around in the guard's own transaction.
func (f *mongoCappedFixture) underSchedule(t *testing.T, schedule string, around func(tx context.Context, write func(context.Context) error) error, launch func(context.Context)) {
	t.Helper()
	ok, err := f.sched.WithSchedule(f.ctx, schedule, func(fctx context.Context) {
		launch(store.WithLaunchPersistenceGuard(fctx, func(_ context.Context, write func(context.Context) error) error {
			return store.PersistLaunch(fctx, func(tx context.Context) error { return around(tx, write) })
		}))
	})
	if err != nil || !ok {
		t.Fatalf("WithSchedule: ok=%v err=%v", ok, err)
	}
}

// launchTransient carries the label mongo.Session.WithTransaction replays
// its callback on: the driver aborts the transaction, rolling the insert
// back, and runs the callback again.
type launchTransient struct{}

func (launchTransient) Error() string                   { return "injected transient transaction error" }
func (launchTransient) HasErrorLabel(label string) bool { return label == "TransientTransactionError" }

// TestMongoExactCloudLaunchIsBornAndParkedByOneInsert: on Mongo a launch is
// born Exact × Incarnation by the birth port, and a launch its credential
// slot admission parks shares that one insert (SaveParkedLaunchRun's birth):
// it is born failed_resumable on CRED_SLOT_WAIT with its retry armed, never
// published.
func TestMongoExactCloudLaunchIsBornAndParkedByOneInsert(t *testing.T) {
	f := newExactMongoFixture(t, 1)
	if sub, err := f.launch(f.ctx, "holder"); err != nil || sub.Status != store.RunStatusQueued {
		t.Fatalf("the first launch: %+v, %v: want queued", sub, err)
	}
	holder := f.observe(t, "holder")
	requireBornExact(t, holder)
	if holder.Status != store.RunStatusQueued || holder.CASVersion != 1 {
		t.Fatalf("the first launch reads %s at version %d, want queued at version 1", holder.Status, holder.CASVersion)
	}
	sub, err := f.launch(f.ctx, "parked")
	if err != nil || sub.Status != store.RunStatusFailedResumable || sub.FailureCode != store.FailureCredSlotWait {
		t.Fatalf("the launch on the full key: %+v, %v: want failed_resumable/%s", sub, err, store.FailureCredSlotWait)
	}
	parked := f.observe(t, "parked")
	requireBornExact(t, parked)
	if parked.Status != store.RunStatusFailedResumable || parked.FailureCode != store.FailureCredSlotWait || parked.CASVersion != 1 {
		t.Fatalf("the parked launch reads %s/%s at version %d, want failed_resumable/%s born at version 1", parked.Status, parked.FailureCode, parked.CASVersion, store.FailureCredSlotWait)
	}
	if parked.RetryState == nil || parked.RetryState.RetryAfter == nil || parked.RetryState.Reason != store.RetryReasonCredSlot {
		t.Fatalf("the parked launch's retry is %+v, want the credential-slot retry armed by its birth", parked.RetryState)
	}
	if slicesContains(f.published.ids(), "parked") {
		t.Fatal("the parked launch was published")
	}
}

// TestMongoExactCloudLaunchReplaysItsBirthUnderTheScheduleGuard: the guard's
// transaction fails once after the birth's insert with a transient label; the
// driver rolls the insert back and replays the callback, which inserts the
// sealed birth again. The launch succeeds, one row stands, born once.
func TestMongoExactCloudLaunchReplaysItsBirthUnderTheScheduleGuard(t *testing.T) {
	f := newExactMongoFixture(t, 2)
	attempts := 0
	var (
		sub       runview.LaunchSubmission
		launchErr error
	)
	f.underSchedule(t, "exact-replay", func(tx context.Context, write func(context.Context) error) error {
		attempts++
		if err := write(tx); err != nil {
			return err
		}
		if attempts == 1 {
			return launchTransient{}
		}
		return nil
	}, func(ctx context.Context) { sub, launchErr = f.launch(ctx, "replayed") })
	if launchErr != nil || sub.Status != store.RunStatusQueued {
		t.Fatalf("a replayed exact launch: %+v, %v: want queued", sub, launchErr)
	}
	if attempts != 2 {
		t.Fatalf("the guard's write ran %d times, want 2: the transient error must replay it", attempts)
	}
	if n := f.rows(t, "replayed"); n != 1 {
		t.Fatalf("%d rows hold the replayed launch, want 1", n)
	}
	r := f.observe(t, "replayed")
	requireBornExact(t, r)
	if r.CASVersion != 1 || r.Status != store.RunStatusQueued || !slicesContains(f.published.ids(), "replayed") {
		t.Fatalf("the replayed launch reads %s at version %d, published %v: want queued at version 1, published", r.Status, r.CASVersion, f.published.ids())
	}
}

// TestMongoExactCloudLaunchAbortedByItsGuardLeavesNoRunAndGivesItsSlotBack:
// the guard's transaction inserts the birth, then aborts. No row stands, the
// launch reports the abort and adopts no run: its rollback marks no run
// failed and gives back the credential slot its admission reserved, so the
// next launch on the key's one slot is queued.
func TestMongoExactCloudLaunchAbortedByItsGuardLeavesNoRunAndGivesItsSlotBack(t *testing.T) {
	f := newExactMongoFixture(t, 1)
	aborted := errors.New("the schedule's admission is withdrawn after the insert")
	var launchErr error
	f.underSchedule(t, "exact-abort", func(tx context.Context, write func(context.Context) error) error {
		if err := write(tx); err != nil {
			return err
		}
		return aborted
	}, func(ctx context.Context) { _, launchErr = f.launch(ctx, "aborted") })
	if !errors.Is(launchErr, aborted) {
		t.Fatalf("a launch whose guard aborts after the insert: %v, want the abort", launchErr)
	}
	if n := f.rows(t, "aborted"); n != 0 {
		t.Fatalf("%d rows hold the aborted launch, want none", n)
	}
	if strings.Contains(launchErr.Error(), "marked failed") || strings.Contains(launchErr.Error(), "mark run") {
		t.Fatalf("the aborted launch's rollback wrote to a run that was never born: %v", launchErr)
	}
	sub, err := f.launch(f.ctx, "after-abort")
	if err != nil || sub.Status != store.RunStatusQueued {
		t.Fatalf("the next launch on the key's one slot: %+v, %v: want queued — the aborted launch kept its credential slot", sub, err)
	}
	requireBornExact(t, f.observe(t, "after-abort"))
}

// TestMongoExactCloudLaunchCancelledAfterItsBirthEndsTheRow is
// TestExactCloudLaunchCancelledAfterItsBirthEndsTheRow on Mongo: the request
// is cancelled once the guard's write committed the birth, the launch's
// binding to the birth is refused, and the rollback ends the row the birth
// committed, under a context bound to that birth: the row reads
// failed/LAUNCH_FAILED, nothing is published, and the credential slot is
// given back.
func TestMongoExactCloudLaunchCancelledAfterItsBirthEndsTheRow(t *testing.T) {
	f := newExactMongoFixture(t, 1)
	request, cancel := context.WithCancel(f.ctx)
	defer cancel()
	guarded := store.WithLaunchPersistenceGuard(request, func(gctx context.Context, write func(context.Context) error) error {
		if err := write(gctx); err != nil {
			return err
		}
		cancel()
		return nil
	})
	const id = "cancelled-after-birth"
	if _, err := f.launch(guarded, id); !errors.Is(err, context.Canceled) {
		t.Fatalf("a launch whose request is cancelled after its birth: %v, want context.Canceled", err)
	}
	r := f.observe(t, id)
	requireBornExact(t, r)
	if r.Status != store.RunStatusFailed || r.FailureCode != store.FailureLaunchFailed {
		t.Fatalf("run %s reads %s/%s after its launch failed past the birth, want failed/%s: the rollback left the row it committed", id, r.Status, r.FailureCode, store.FailureLaunchFailed)
	}
	if slicesContains(f.published.ids(), id) {
		t.Fatalf("run %s was published by a launch that failed", id)
	}
	sub, err := f.launch(f.ctx, "after-cancel")
	if err != nil || sub.Status != store.RunStatusQueued {
		t.Fatalf("the next launch on the key's one slot: %+v, %v: want queued — the ended row kept its credential slot", sub, err)
	}
}
