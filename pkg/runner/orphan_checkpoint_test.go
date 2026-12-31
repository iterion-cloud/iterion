package runner

import (
	"errors"
	"testing"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A transient adoption failure still lets the runner check the engine floor.
// With a compatible workflow the launch must never run from the entry, and
// the queue must get another chance to adopt the checkpoint under its lease.
func TestOrphanCheckpointRetriesAfterFailedPromotion(t *testing.T) {
	t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
	ctx := store.WithIdentity(t.Context(), "team-1", "u1")
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "orphan-checkpoint"
	queuedAt := parkedWithCheckpoint(t, ctx, fs, id, store.RunStatusFailedResumable)
	claim(t, ctx, fs, id)
	st := &casFailingStore{FilesystemRunStore: fs, fail: true}
	r := &Runner{cfg: Config{Store: st, WorkDir: t.TempDir(), Logger: iterlog.Nop()}, lockLivenessOverride: true, maxDeliverOverride: 4}
	msg := parkingRunMessage(t, id)
	msg.V, msg.TenantID, msg.OwnerID = queue.SchemaVersion, "team-1", "u1"
	msg.PublishedAtRFC = queuedAt.Add(time.Millisecond).Format(time.RFC3339Nano)
	bound, pre := pickedUp(t, r, msg)
	runCtx, err := store.BindRunValueFormat(store.WithIdentity(bound, msg.TenantID, msg.OwnerID), pre.preRun)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(runningAdoptionFloor + time.Hour)
	adopt := r.adoptRunningUnderLock(runCtx, msg, pre.preRun, &fakeDelivery{delivered: 2}, now)
	if !adopt.proceed || st.fail || msg.Resume != nil {
		t.Fatal("the failed adoption should still allow preflight")
	}
	err = r.executeRun(runCtx, msg, nil, nil)
	if !errors.Is(err, runtime.ErrStartHasCheckpoint) || !errors.Is(err, runtime.ErrAdmissionStopped) || !stoppedAttempt(err) {
		t.Fatalf("the launch did not stop at the existing cursor: %v", err)
	}
	if got := loadStatus(t, fs, id); got.Status != store.RunStatusRunning || got.Checkpoint == nil || got.Checkpoint.NodeID != "gate" || got.ExecutionEpoch != pre.preRun.ExecutionEpoch {
		t.Fatal("the failed adoption changed the execution or its checkpoint")
	}
	if out := r.stoppedAttemptOutcome(runCtx, msg, err, 2); !isNakAction(out.action) {
		t.Fatalf("lost the chance to retry orphan adoption: %s", out.op)
	}
	if out := r.stoppedAttemptOutcome(runCtx, msg, err, r.maxDeliver()); isNakAction(out.action) {
		t.Fatal("requested a redelivery after the last attempt")
	}
	if out := r.stoppedAttemptOutcome(runCtx, msg, runtime.ErrAdmissionStopped, 2); out.action != actionAck {
		t.Fatal("unrelated stopped admission became retryable")
	}
	next := r.adoptRunningUnderLock(runCtx, msg, pre.preRun, &fakeDelivery{delivered: 3}, now)
	if !next.proceed || msg.Resume == nil || loadStatus(t, fs, id).Status != store.RunStatusFailedResumable {
		t.Fatalf("next delivery failed to adopt the cursor: %s", next.op)
	}
}
