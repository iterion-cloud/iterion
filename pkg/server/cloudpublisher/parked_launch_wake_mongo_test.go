package cloudpublisher

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// The wake and cancel scenarios of parked_launch_wake_test.go on the real
// Mongo store, whose births are legacy: a park is the birth's own write, its
// retry armed in it. Skipped without ITERION_TEST_MONGO_URI.

// legacyMongoWake is a wake scenario on a Mongo store whose births are legacy,
// with the capped fixture's key, and its publisher.
func legacyMongoWake(t *testing.T) (parkedLaunchWake, *Publisher) {
	t.Helper()
	st, _ := capacityMongo(t)
	f := newCappedFixture(t, 1)
	w := parkedLaunchWake{ctx: f.ctx, runs: st, published: f.published, keyID: f.keyID}
	return w, cappedKeyPublisher(st, f.keys, f.sealer, f.caps, f.published)
}

// requireRetryArmed fails unless r carries its credential-slot retry, armed.
func requireRetryArmed(t *testing.T, r *store.Run) {
	t.Helper()
	if r.ContinuationState != store.ContinuationRetryArmed || r.RetryState == nil || r.RetryState.RetryAfter == nil || r.RetryState.Reason != store.RetryReasonCredSlot {
		t.Fatalf("run %s: continuation %q, retry %+v: want its credential-slot retry armed", r.ID, r.ContinuationState, r.RetryState)
	}
}

func TestALegacyParkedLaunchWakesOnceItsSlotFreesMongo(t *testing.T) {
	w, p := legacyMongoWake(t)
	w.parkBehindAHolder(t, p)
	_, parked := w.observe(t, "parked")
	if parked.DataProtocol != store.HistoricalRunData {
		t.Fatalf("run parked is born protocol %d, want the legacy protocol 0", parked.DataProtocol)
	}
	requireRetryArmed(t, parked)
	w.requireWoken(t, w.wake(p), "parked")
}

func TestALegacyParkedLaunchIsCancelledMongo(t *testing.T) {
	w, p := legacyMongoWake(t)
	w.parkBehindAHolder(t, p)
	w.cancelParked(t, p)
}

func TestALegacyParkedLaunchWakesOnceItsHolderEndsMongo(t *testing.T) {
	w, p := legacyMongoWake(t)
	w.launchHolder(t, p)
	w.parkThenEndHolder(t, p)
	_, parked := w.observe(t, "parked")
	requireBornLegacy(t, parked)
	w.requireWoken(t, w.wake(p), "holder", "parked")
}

func TestALegacyLaunchTakesALostSlotBackFromAnEndedHolderMongo(t *testing.T) {
	w, p := legacyMongoWake(t)
	w.launchHolder(t, p)
	w.endHolder(t)
	sub, err := w.launchPastALostSlot(t, p)
	requireBornLegacy(t, w.requireLaunchedPastALostSlot(t, sub, err))
}
