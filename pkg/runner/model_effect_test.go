package runner

import (
	"context"
	"testing"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The previous owner can still finish as the adopter is writing its decision.
// Exercise the real FS CAS with a same-status write between read and commit.
type orphanEffectRace struct {
	*store.FilesystemRunStore
	before func()
}

func (s *orphanEffectRace) UpdateRunOutcomeIf(ctx context.Context, id string, expected store.RunOutcomeExpectation, status store.RunStatus, reason string, meta store.RunOutcomeMeta, from []store.RunStatus) (bool, string, error) {
	if s.before != nil {
		s.before()
		s.before = nil
	}
	return s.FilesystemRunStore.UpdateRunOutcomeIf(ctx, id, expected, status, reason, meta, from)
}

func TestPendingModelEffectOrphanAdoption(t *testing.T) {
	for _, tc := range []string{"orphan", "live", "no authority", "late completion", "late dispatch", "write error"} {
		t.Run(tc, func(t *testing.T) {
			fs, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			const id = "orphan"
			ctx := store.WithIdentity(t.Context(), "team-1", "u1")
			doc := seedRunningRun(t, fs, id)
			grant := store.RunExecutionAuthority{RunID: id, Epoch: doc.ExecutionEpoch}
			arm := func() {
				if ok, err := fs.ArmModelEffectIf(ctx, id, grant, "effect"); err != nil || !ok {
					t.Fatalf("arm: %t %v", ok, err)
				}
			}
			st := &orphanEffectRace{FilesystemRunStore: fs}
			var bank store.RunStore = st
			if tc == "late dispatch" {
				st.before = arm
			} else {
				arm()
			}
			if tc == "late completion" {
				st.before = func() {
					write := store.WithModelEffectContinuation(ctx, grant, "effect")
					if err := fs.SaveCheckpoint(write, id, &store.Checkpoint{NodeID: "next"}); err != nil {
						t.Fatal(err)
					}
				}
			}
			if tc == "write error" {
				bank = &casFailingStore{FilesystemRunStore: fs, fail: true}
			}
			r := &Runner{cfg: Config{Store: bank, Logger: iterlog.Nop()}, lockLivenessOverride: tc != "no authority"}
			msg := &queue.RunMessage{RunID: id, TenantID: "team-1", OwnerID: "u1", Resume: &queue.ResumeSpec{Force: true}}
			bound, pre := pickedUp(t, r, msg)
			now := pre.preRun.UpdatedAt.Add(runningAdoptionFloor + time.Minute)
			if tc == "live" {
				now = pre.preRun.UpdatedAt
			}
			out := r.adoptRunningUnderLock(bound, msg, pre.preRun, &fakeDelivery{delivered: 2}, now)
			got := loadStatus(t, fs, id)
			if out.proceed || st.before != nil || msg.Resume.CauseFromRun {
				t.Fatal("adopted a delivery without a safe checkpoint")
			}
			if tc == "orphan" {
				if out.action != actionAck || got.Status != store.RunStatusFailedResumable || !got.PendingModelEffects["effect"] ||
					got.FailureCode != store.FailureAmbiguousEffect || got.ContinuationState != store.ContinuationFinal || got.ContinuationUntil != nil {
					t.Fatalf("orphan outcome = %s/%s/%s, %s", got.Status, got.FailureCode, got.ContinuationState, out.op)
				}
				if retry := dispositionForStatus(msg, got); retry.proceed || retry.action != actionAck {
					t.Fatal("a stale forced resume replayed the orphan")
				}
				return
			}
			if got.Status != store.RunStatusRunning || got.ExecutionEpoch != grant.Epoch || got.PendingModelEffects["effect"] != (tc != "late completion") {
				t.Fatal("adoption clobbered the previous owner's state")
			}
			if tc == "late completion" && got.Checkpoint.NodeID != "next" {
				t.Fatal("lost the owner's continuation")
			}
			if tc != "no authority" && !isNakAction(out.action) {
				t.Fatalf("expected a fresh observation, got %s", out.op)
			}
		})
	}
}

func TestPendingModelEffectAfterPickupStopsWithoutMutation(t *testing.T) {
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "late-reservation"
	ctx := store.WithIdentity(t.Context(), "team-1", "u1")
	doc := seedRunningRun(t, s, id)
	r := &Runner{cfg: Config{Store: s, Logger: iterlog.Nop()}}
	msg := &queue.RunMessage{RunID: id, TenantID: "team-1", OwnerID: "u1", Resume: &queue.ResumeSpec{Force: true}}
	bound, _ := pickedUp(t, r, msg)
	a := store.RunExecutionAuthority{RunID: id, Epoch: doc.ExecutionEpoch}
	if ok, err := s.ArmModelEffectIf(ctx, id, a, "effect"); err != nil || !ok {
		t.Fatalf("arm: %v", err)
	}
	before := loadStatus(t, s, id)
	err = r.executeRun(bound, msg, nil, nil)
	after := loadStatus(t, s, id)
	if !stoppedAttempt(err) || !runtime.IsAmbiguousEffect(err) || !a.Matches(after) || after.CASVersion != before.CASVersion || !after.PendingModelEffects["effect"] {
		t.Fatalf("delivery replaced an active reservation: %v", err)
	}
}

type armDuringIRRead struct {
	fakeIRBlobs
	*store.FilesystemRunStore
	arm func()
}

func (s *armDuringIRRead) GetIRBlob(context.Context, string) ([]byte, error) {
	s.arm()
	return nil, context.DeadlineExceeded
}

func TestPendingModelEffectDuringWorkflowLoad(t *testing.T) {
	fs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "late-workflow"
	ctx := store.WithIdentity(t.Context(), "team-1", "u1")
	doc := seedRunningRun(t, fs, id)
	a := store.RunExecutionAuthority{RunID: id, Epoch: doc.ExecutionEpoch}
	var armed *store.Run
	bank := &armDuringIRRead{FilesystemRunStore: fs, arm: func() {
		if ok, err := fs.ArmModelEffectIf(ctx, id, a, "effect"); err != nil || !ok {
			t.Fatalf("arm: %v", err)
		}
		armed = loadStatus(t, fs, id)
	}}
	r := &Runner{cfg: Config{Store: bank, Logger: iterlog.Nop()}}
	msg := &queue.RunMessage{RunID: id, TenantID: "team-1", OwnerID: "u1", IRRef: &queue.IRRef{StorageKey: "fixture"}}
	bound, _ := pickedUp(t, r, msg)
	err = r.executeRun(bound, msg, nil, nil)
	after := loadStatus(t, fs, id)
	if err == nil || armed == nil || !a.Matches(after) || after.CASVersion != armed.CASVersion || !after.PendingModelEffects["effect"] || after.PreEngineRefusal != nil {
		t.Fatalf("workflow load refusal displaced a live model owner: %v", err)
	}
}

func TestPendingModelEffectRefusesUsageRetry(t *testing.T) {
	st := &cancelAwareStore{run: &store.Run{
		ID: "run-a", Status: store.RunStatusFailedResumable, PendingModelEffects: map[string]bool{"a": true},
	}}
	r := &Runner{cfg: Config{Store: st}}
	err := weeklyWindowErr(time.Now().UTC().Add(30 * time.Hour))
	got := r.armUsageWindowRetry(t.Context(), err, usageMsg("run-a"), spentNothing, iterlog.Nop())
	if got != usageRetryNotApplicable || st.armed {
		t.Fatalf("outcome = %v, armed = %t", got, st.armed)
	}
}
