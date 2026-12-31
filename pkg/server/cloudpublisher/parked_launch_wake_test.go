package cloudpublisher

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A launch parked on its credential's cap promises to resume by itself once a
// slot frees: the retry sweeper's automatic resume (SubmitResume, Automatic)
// keeps that promise. These tests drive it on a run born by either arm of the
// launch: a legacy run (protocol 0), read and written as it always was, and
// an Exact × Incarnation run (protocol 1), which a bare read refuses
// (parked_launch_wake_exact_test.go, parked_launch_wake_mongo_exact_test.go).

// parkedLaunchWake is a wake scenario on one store: its runs are read through
// store.ObserveRun, the read both protocols serve.
type parkedLaunchWake struct {
	ctx       context.Context
	runs      store.RunStore
	published *publishedRuns
	keyID     string
}

// errHolderPublish is the holder's failed publication.
var errHolderPublish = errors.New("the holder's queue message was refused")

// spec is a launch on the scenario's capped key.
func (w parkedLaunchWake) spec() runview.LaunchSpec {
	return launchSpec(map[string]string{"anthropic": w.keyID})
}

// observe reads run id through store.ObserveRun and returns it with the
// context bound to it.
func (w parkedLaunchWake) observe(t *testing.T, id string) (context.Context, *store.Run) {
	t.Helper()
	bound, r, err := store.ObserveRun(w.ctx, w.runs, id)
	if err != nil {
		t.Fatalf("ObserveRun %s: %v", id, err)
	}
	return bound, r
}

// parkBehindAHolder parks a launch behind a holder of the key's one slot, then
// frees the slot: the holder's launch is persisted queued, a second launch
// arrives while the holder is publishing and the full key parks it, then the
// holder's publication fails and its rollback ends the holder
// (store.FailRunAtLaunchIfAttempt) and gives its slot back.
func (w parkedLaunchWake) parkBehindAHolder(t *testing.T, p *Publisher) {
	t.Helper()
	var parked runview.LaunchSubmission
	var parkedErr error
	p.publishRun = func(ctx context.Context, m *queue.RunMessage) error {
		if m.RunID != "holder" {
			return w.published.publish(ctx, m)
		}
		parked, parkedErr = p.SubmitLaunch(w.ctx, "parked", w.spec(), cappedWorkflow(), &runview.CompiledSource{Hash: "hash"})
		return errHolderPublish
	}
	defer func() { p.publishRun = w.published.publish }()
	if _, err := p.SubmitLaunch(w.ctx, "holder", w.spec(), cappedWorkflow(), &runview.CompiledSource{Hash: "hash"}); !errors.Is(err, errHolderPublish) {
		t.Fatalf("the holder's launch: %v, want its publication's refusal", err)
	}
	if parkedErr != nil || parked.Status != store.RunStatusFailedResumable || parked.FailureCode != store.FailureCredSlotWait {
		t.Fatalf("the launch on the full key: %+v, %v: want failed_resumable/%s", parked, parkedErr, store.FailureCredSlotWait)
	}
	if _, holder := w.observe(t, "holder"); holder.Status != store.RunStatusFailed || holder.FailureCode != store.FailureLaunchFailed {
		t.Fatalf("the holder reads %s/%s after its failed publication, want failed/%s", holder.Status, holder.FailureCode, store.FailureLaunchFailed)
	}
}

// wake is the retry sweeper's resume of the parked run: automatic, on the
// parked run's own program, from a context bound to no run.
func (w parkedLaunchWake) wake(p *Publisher) error {
	return p.SubmitResume(w.ctx, runview.ResumeSpec{RunID: "parked", Automatic: true, FilePath: "wf.bot", Source: "workflow wf:\n  start -> done\n"}, cappedWorkflow(), &runview.CompiledSource{Hash: "hash"})
}

// requireWoken fails unless the parked run was resumed: queued, and the
// scenario's publications exactly published, in order, the parked run's
// resume last.
func (w parkedLaunchWake) requireWoken(t *testing.T, wakeErr error, published ...string) *store.Run {
	t.Helper()
	if wakeErr != nil {
		t.Fatalf("the automatic resume of the parked launch once its key's slot freed: %v, want it queued", wakeErr)
	}
	_, r := w.observe(t, "parked")
	if r.Status != store.RunStatusQueued {
		t.Fatalf("run parked reads %s/%s (%s) after its automatic resume, want queued", r.Status, r.FailureCode, r.Error)
	}
	if got := w.published.ids(); !slices.Equal(got, published) {
		t.Fatalf("published %v, want %v", got, published)
	}
	return r
}

// launchHolder launches the holder of the key's one slot: queued and
// published.
func (w parkedLaunchWake) launchHolder(t *testing.T, p *Publisher) {
	t.Helper()
	if sub, err := p.SubmitLaunch(w.ctx, "holder", w.spec(), cappedWorkflow(), &runview.CompiledSource{Hash: "hash"}); err != nil || sub.Status != store.RunStatusQueued {
		t.Fatalf("the holder's launch: %+v, %v: want queued", sub, err)
	}
}

// endHolder runs the holder to its end by status writes (queued → running →
// finished), each under the binding store.ObserveRun returns. None of them
// gives its slot back: only the reconcile of an admission on the full key,
// which reads the holder's ended document, evicts it
// (store.CredSlotHolderStale).
func (w parkedLaunchWake) endHolder(t *testing.T) {
	t.Helper()
	for _, step := range []struct{ from, to store.RunStatus }{
		{store.RunStatusQueued, store.RunStatusRunning},
		{store.RunStatusRunning, store.RunStatusFinished},
	} {
		bound, _ := w.observe(t, "holder")
		if ok, err := w.runs.UpdateRunStatusIf(bound, "holder", step.to, "", []store.RunStatus{step.from}); err != nil || !ok {
			t.Fatalf("move the holder %s → %s: ok=%v err=%v", step.from, step.to, ok, err)
		}
	}
}

// parkThenEndHolder parks a launch on the key the holder fills
// (launchHolder), then ends the holder (endHolder): the parked run's wake
// finds the key full of an ended run, which its admission's reconcile evicts.
func (w parkedLaunchWake) parkThenEndHolder(t *testing.T, p *Publisher) {
	t.Helper()
	sub, err := p.SubmitLaunch(w.ctx, "parked", w.spec(), cappedWorkflow(), &runview.CompiledSource{Hash: "hash"})
	if err != nil || sub.Status != store.RunStatusFailedResumable || sub.FailureCode != store.FailureCredSlotWait {
		t.Fatalf("the launch on the full key: %+v, %v: want failed_resumable/%s", sub, err, store.FailureCredSlotWait)
	}
	w.endHolder(t)
}

// launchPastALostSlot launches run launched on the key whose one slot the
// ended holder fills (launchHolder, endHolder): its admission evicts the
// holder and takes the slot. Then, under a launch persistence guard, before
// the launch's write, the slot passes back to the holder: launched's entry is
// given back, as the reconcile of another admission evicts an entry whose run
// document is still missing past store.CredSlotGrace, and the holder is
// admitted again. The launch's re-assertion before publishing
// (reassertLaunchSlots) finds its slot lost and asks for one again, on a key
// full of an ended run.
func (w parkedLaunchWake) launchPastALostSlot(t *testing.T, p *Publisher) (runview.LaunchSubmission, error) {
	t.Helper()
	ledger := store.AsCredSlotStore(w.runs)
	if ledger == nil {
		t.Fatal("the scenario's store hosts no credential-slot ledger")
	}
	guarded := store.WithLaunchPersistenceGuard(w.ctx, func(gctx context.Context, write func(context.Context) error) error {
		adm, err := ledger.ReserveCredSlot(w.ctx, cappedFP, "launched", 1)
		if err != nil || !adm.Granted {
			t.Fatalf("read launched's entry by admitting it again: %+v, %v: want it granted", adm, err)
		}
		if err := ledger.ReleaseCredSlot(w.ctx, cappedFP, "launched", adm.At); err != nil {
			t.Fatalf("take launched's slot: %v", err)
		}
		if adm, err := ledger.ReserveCredSlot(w.ctx, cappedFP, "holder", 1); err != nil || !adm.Granted {
			t.Fatalf("admit the ended holder to the freed slot: %+v, %v: want it granted", adm, err)
		}
		return write(gctx)
	})
	return p.SubmitLaunch(guarded, "launched", w.spec(), cappedWorkflow(), &runview.CompiledSource{Hash: "hash"})
}

// requireLaunchedPastALostSlot fails unless launched took the slot again from
// the ended holder (launchPastALostSlot): queued and published after the
// holder, never parked.
func (w parkedLaunchWake) requireLaunchedPastALostSlot(t *testing.T, sub runview.LaunchSubmission, err error) *store.Run {
	t.Helper()
	if err != nil || sub.Status != store.RunStatusQueued {
		t.Fatalf("a launch whose slot was lost before publishing, on a key full of an ended run: %+v, %v: want it queued", sub, err)
	}
	_, r := w.observe(t, "launched")
	if r.Status != store.RunStatusQueued {
		t.Fatalf("run launched reads %s/%s (%s), want queued", r.Status, r.FailureCode, r.Error)
	}
	if got, want := w.published.ids(), []string{"holder", "launched"}; !slices.Equal(got, want) {
		t.Fatalf("published %v, want %v", got, want)
	}
	return r
}

// cancelParked cancels the parked run as an automation does: unchecked, from
// a context bound to no run and carrying no tenant
// (runview.Service.CancelWithReason), and requires it cancelled.
func (w parkedLaunchWake) cancelParked(t *testing.T, p *Publisher) *store.Run {
	t.Helper()
	if err := p.CancelRunWithReason(context.Background(), "parked", store.RunEndReasonOperator); err != nil {
		t.Fatalf("cancel the parked launch: %v", err)
	}
	_, r := w.observe(t, "parked")
	if r.Status != store.RunStatusCancelled || r.FailureCode != store.FailureCancelled {
		t.Fatalf("run parked reads %s/%s after its cancel, want cancelled/%s", r.Status, r.FailureCode, store.FailureCancelled)
	}
	return r
}

// TestALegacyParkedLaunchWakesOnceItsSlotFrees: on a store whose births are
// legacy, a launch parked behind a holder resumes automatically once the
// holder's slot is given back: the run is queued and published.
func TestALegacyParkedLaunchWakesOnceItsSlotFrees(t *testing.T) {
	f := newCappedFixture(t, 1)
	w := parkedLaunchWake{ctx: f.ctx, runs: f.spy, published: f.published, keyID: f.keyID}
	p := f.publisher()
	w.parkBehindAHolder(t, p)
	if _, r := w.observe(t, "parked"); r.DataProtocol != store.HistoricalRunData {
		t.Fatalf("run parked is born protocol %d, want the legacy protocol 0", r.DataProtocol)
	}
	w.requireWoken(t, w.wake(p), "parked")
}

// TestALegacyParkedLaunchIsCancelled: an unchecked cancel of a legacy parked
// launch flips it cancelled.
func TestALegacyParkedLaunchIsCancelled(t *testing.T) {
	f := newCappedFixture(t, 1)
	w := parkedLaunchWake{ctx: f.ctx, runs: f.spy, published: f.published, keyID: f.keyID}
	p := f.publisher()
	w.parkBehindAHolder(t, p)
	w.cancelParked(t, p)
}

// requireBornLegacy fails unless r is born legacy: protocol 0.
func requireBornLegacy(t *testing.T, r *store.Run) {
	t.Helper()
	if r.DataProtocol != store.HistoricalRunData {
		t.Fatalf("run %s is born protocol %d, want the legacy protocol 0", r.ID, r.DataProtocol)
	}
}

// TestALegacyParkedLaunchWakesOnceItsHolderEnds: on a store whose births are
// legacy, a launch parked behind a holder that then runs to its end resumes
// automatically: its resume's admission evicts the ended holder and takes the
// slot.
func TestALegacyParkedLaunchWakesOnceItsHolderEnds(t *testing.T) {
	f := newCappedFixture(t, 1)
	w := parkedLaunchWake{ctx: f.ctx, runs: f.spy, published: f.published, keyID: f.keyID}
	p := f.publisher()
	w.launchHolder(t, p)
	w.parkThenEndHolder(t, p)
	_, parked := w.observe(t, "parked")
	requireBornLegacy(t, parked)
	w.requireWoken(t, w.wake(p), "holder", "parked")
}

// TestALegacyLaunchTakesALostSlotBackFromAnEndedHolder: on a store whose
// births are legacy, a launch whose slot was lost before publishing, on a key
// full of an ended run, takes the slot again (its re-assertion's reservation
// evicts the ended holder) and is published.
func TestALegacyLaunchTakesALostSlotBackFromAnEndedHolder(t *testing.T) {
	f := newCappedFixture(t, 1)
	w := parkedLaunchWake{ctx: f.ctx, runs: f.spy, published: f.published, keyID: f.keyID}
	p := f.publisher()
	w.launchHolder(t, p)
	w.endHolder(t)
	sub, err := w.launchPastALostSlot(t, p)
	requireBornLegacy(t, w.requireLaunchedPastALostSlot(t, sub, err))
}
