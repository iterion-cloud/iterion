package cloudpublisher

import (
	"context"
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A park needs no request once its launch committed it: a launch its
// credential's cap parks, whose request is cancelled between the commit and
// the rest of the launch, stays parked with its retry armed, on either arm of
// the launch (park_past_cancel_exact_test.go for the Exact one).

// parkPastCancel launches holder on the key's one slot, then parked under a
// launch persistence guard that commits the launch's write and cancels the
// request before it returns: the launch goes on past its commit under a
// cancelled request. It returns the parked launch's submission and error.
func (w parkedLaunchWake) parkPastCancel(t *testing.T, p *Publisher) (runview.LaunchSubmission, error) {
	t.Helper()
	spec := func() runview.LaunchSpec { return launchSpec(map[string]string{"anthropic": w.keyID}) }
	if sub, err := p.SubmitLaunch(w.ctx, "holder", spec(), cappedWorkflow(), &runview.CompiledSource{Hash: "hash"}); err != nil || sub.Status != store.RunStatusQueued {
		t.Fatalf("the holder's launch: %+v, %v: want queued", sub, err)
	}
	request, cancel := context.WithCancel(w.ctx)
	defer cancel()
	guarded := store.WithLaunchPersistenceGuard(request, func(gctx context.Context, write func(context.Context) error) error {
		if err := write(gctx); err != nil {
			return err
		}
		cancel()
		return nil
	})
	return p.SubmitLaunch(guarded, "parked", spec(), cappedWorkflow(), &runview.CompiledSource{Hash: "hash"})
}

// requireParkedPastCancel fails unless the parked launch kept its park: no
// error, the submission and the row failed_resumable on CRED_SLOT_WAIT, the
// run unpublished. Its armed retry is the store's own to assert.
func (w parkedLaunchWake) requireParkedPastCancel(t *testing.T, sub runview.LaunchSubmission, err error) *store.Run {
	t.Helper()
	if err != nil {
		t.Fatalf("a parked launch whose request is cancelled past its commit: %v, want it parked", err)
	}
	if sub.Status != store.RunStatusFailedResumable || sub.FailureCode != store.FailureCredSlotWait {
		t.Fatalf("the submission says %s/%s, want failed_resumable/%s", sub.Status, sub.FailureCode, store.FailureCredSlotWait)
	}
	_, r := w.observe(t, "parked")
	if r.Status != store.RunStatusFailedResumable || r.FailureCode != store.FailureCredSlotWait {
		t.Fatalf("run parked reads %s/%s (%s), want failed_resumable/%s", r.Status, r.FailureCode, r.Error, store.FailureCredSlotWait)
	}
	if slices.Contains(w.published.ids(), "parked") {
		t.Fatal("run parked was published")
	}
	return r
}

// TestALegacyParkKeepsItsRetryPastACancelledRequest: on a store whose births
// are legacy, the park is persisted with the launch's commit, and the retry
// is armed after it, whatever the request does in between.
func TestALegacyParkKeepsItsRetryPastACancelledRequest(t *testing.T) {
	f := newCappedFixture(t, 1)
	w := parkedLaunchWake{ctx: f.ctx, runs: f.spy, published: f.published, keyID: f.keyID}
	sub, err := w.parkPastCancel(t, f.publisher())
	w.requireParkedPastCancel(t, sub, err)
	if armed, ok := f.spy.armedFor("parked"); !ok || armed.reason != store.RetryReasonCredSlot {
		t.Fatalf("run parked has its retry armed %+v (%v), want the credential-slot retry", armed, ok)
	}
}

// TestALegacyParkKeepsItsRetryPastACancelledRequestMongo is
// TestALegacyParkKeepsItsRetryPastACancelledRequest on Mongo, whose park and
// retry are the launch's one write. Skipped without ITERION_TEST_MONGO_URI.
func TestALegacyParkKeepsItsRetryPastACancelledRequestMongo(t *testing.T) {
	w, p := legacyMongoWake(t)
	sub, err := w.parkPastCancel(t, p)
	requireRetryArmed(t, w.requireParkedPastCancel(t, sub, err))
}
