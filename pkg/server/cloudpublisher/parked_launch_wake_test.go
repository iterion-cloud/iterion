package cloudpublisher

import (
	"context"
	"errors"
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
// (store.FailRunAtLaunchIf) and gives its slot back.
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

// requireWoken fails unless the parked run was resumed: queued, and its queue
// message the one publication of the scenario.
func (w parkedLaunchWake) requireWoken(t *testing.T, wakeErr error) *store.Run {
	t.Helper()
	if wakeErr != nil {
		t.Fatalf("the automatic resume of the parked launch once its key's slot freed: %v, want it queued", wakeErr)
	}
	_, r := w.observe(t, "parked")
	if r.Status != store.RunStatusQueued {
		t.Fatalf("run parked reads %s/%s (%s) after its automatic resume, want queued", r.Status, r.FailureCode, r.Error)
	}
	if got := w.published.ids(); len(got) != 1 || got[0] != "parked" {
		t.Fatalf("published %v, want the parked run's resume alone", got)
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
	w.requireWoken(t, w.wake(p))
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
