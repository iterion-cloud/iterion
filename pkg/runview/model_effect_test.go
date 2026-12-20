package runview

import (
	"context"
	"testing"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestPendingModelEffectRefusesResumeAndFreshChild(t *testing.T) {
	ctx := t.Context()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"parent", "child"} {
		if _, err := st.CreateRun(ctx, id, id, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SetSubbotChild(ctx, "parent", "invoke", "child"); err != nil {
		t.Fatal(err)
	}
	_, child, err := store.ObserveRun(ctx, st, "child")
	if err != nil {
		t.Fatal(err)
	}
	grant := store.RunExecutionAuthority{RunID: child.ID, Epoch: child.ExecutionEpoch}
	if ok, err := st.ArmModelEffectIf(ctx, child.ID, grant, "one"); err != nil || !ok {
		t.Fatalf("arm: %v %v", ok, err)
	}
	svc := &Service{store: noLockAuthorityStore{st}, manager: NewManager(), logger: iterlog.Nop()}
	spec := ResumeSpec{RunID: child.ID, Force: true, Source: "workflow test:"}
	if _, err := svc.Resume(ctx, spec); !runtime.IsAmbiguousEffect(err) {
		t.Fatalf("forced resume: %v", err)
	}
	_, held, err := store.ObserveRun(ctx, st, child.ID)
	if err != nil || !grant.Matches(held) {
		t.Fatalf("a server without a lock reaped the runner: %v", err)
	}
	svc.store = st
	if _, err := svc.Resume(ctx, spec); !runtime.IsAmbiguousEffect(err) {
		t.Fatalf("forced local resume: %v", err)
	}
	_, parked, err := store.ObserveRun(ctx, st, child.ID)
	if err != nil || parked.FailureCode != store.FailureAmbiguousEffect || parked.ContinuationState != store.ContinuationFinal {
		t.Fatalf("orphan not classified: %v", err)
	}
	// A legacy orphan sweep or cancellation can leave a different code.
	if err := st.UpdateRunStatusCoded(ctx, child.ID, store.RunStatusFailedResumable, "lost", store.FailureProcessOrphaned); err != nil {
		t.Fatal(err)
	}
	if err := svc.PreflightResume(ctx, spec); !runtime.IsAmbiguousEffect(err) {
		t.Fatalf("preflight accepted the stale failure code: %v", err)
	}
	_, err, handled := ReattachSubbotChild(ctx, st, runtime.SubbotRequest{ParentRunID: "parent", ReattachKey: "invoke"}, nil)
	if !handled || !runtime.IsAmbiguousEffect(err) {
		t.Fatalf("permitted a fresh child: %t, %v", handled, err)
	}
	_, parent, err := store.ObserveRun(ctx, st, "parent")
	if err != nil || parent.SubbotChildren["invoke"] != child.ID {
		t.Fatal("the pending child lost its parent binding")
	}
}

func TestPendingModelEffectReconcileOrphans(t *testing.T) {
	ctx := t.Context()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "orphan"
	if _, err := st.CreateRun(ctx, id, id, nil); err != nil {
		t.Fatal(err)
	}
	backdateRun(t, st, id)
	_, r, err := store.ObserveRun(ctx, st, id)
	if err != nil {
		t.Fatal(err)
	}
	grant := store.RunExecutionAuthority{RunID: id, Epoch: r.ExecutionEpoch}
	if ok, err := st.ArmModelEffectIf(ctx, id, grant, "one"); err != nil || !ok {
		t.Fatalf("arm: %v %v", ok, err)
	}
	svc := &Service{store: st, manager: NewManager(), logger: iterlog.Nop()}
	lock, err := st.LockRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	svc.reconcileOrphans(ctx)
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	_, held, err := store.ObserveRun(ctx, st, id)
	if err != nil || !grant.Matches(held) {
		t.Fatalf("a live owner lost its execution: %v", err)
	}
	svc.reconcileOrphans(ctx)
	_, lost, err := store.ObserveRun(ctx, st, id)
	if err != nil || lost.Status != store.RunStatusFailedResumable || lost.FailureCode != store.FailureAmbiguousEffect ||
		lost.ContinuationState != store.ContinuationFinal || !lost.PendingModelEffects["one"] {
		t.Fatalf("orphan outcome without checkpoint: %v", err)
	}
	events, err := st.LoadEvents(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type == store.EventRunFailed && event.Data["code"] == string(store.FailureAmbiguousEffect) && event.Data["resumable"] == false {
			return
		}
	}
	t.Fatal("missing non-replayable run_failed event")
}

func TestPendingModelEffectStopsPausedChildWait(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	for _, id := range []string{"parent", "child"} {
		if _, err := st.CreateRun(ctx, id, id, nil); err != nil {
			t.Fatal(err)
		}
	}
	req := runtime.SubbotRequest{ParentRunID: "parent", ReattachKey: "invoke"}
	if err := st.SetSubbotChild(ctx, req.ParentRunID, req.ReattachKey, "child"); err != nil {
		t.Fatal(err)
	}
	_, child, err := store.ObserveRun(ctx, st, "child")
	if err != nil {
		t.Fatal(err)
	}
	grant := store.RunExecutionAuthority{RunID: child.ID, Epoch: child.ExecutionEpoch}
	if ok, err := st.ArmModelEffectIf(ctx, child.ID, grant, "sibling"); err != nil || !ok {
		t.Fatalf("arm: %v %v", ok, err)
	}
	_, running, err := store.ObserveRun(ctx, st, child.ID)
	if err != nil || stoppedChildModelEffect(running) != nil {
		t.Fatalf("the running child must be allowed to finish: %v", err)
	}
	if err := st.PauseRun(ctx, child.ID, &store.Checkpoint{NodeID: "gate", InteractionID: "question"}); err != nil {
		t.Fatal(err)
	}
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err, handled := ReattachSubbotChild(wait, st, req, nil); !handled || !runtime.IsAmbiguousEffect(err) {
		t.Fatalf("reattach: handled=%t, err=%v", handled, err)
	}
	if _, err := AwaitSubbotTerminal(wait, st, child.ID, nil); !runtime.IsAmbiguousEffect(err) {
		t.Fatalf("await: %v", err)
	}
	_, parent, err := store.ObserveRun(ctx, st, req.ParentRunID)
	if err != nil || parent.SubbotChildren[req.ReattachKey] != child.ID {
		t.Fatal("lost the binding to the paused child")
	}
}
