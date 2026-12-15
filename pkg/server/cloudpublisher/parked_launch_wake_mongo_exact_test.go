//go:build iterion_exact

package cloudpublisher

import (
	"testing"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// exactMongoWake is a wake scenario on a Mongo store whose birth policy is
// exact, with its capped key, and its publisher.
func exactMongoWake(t *testing.T) (parkedLaunchWake, *Publisher) {
	t.Helper()
	f := newExactMongoFixture(t, 1)
	return parkedLaunchWake{ctx: f.ctx, runs: f.rst, published: f.published, keyID: f.keyID}, f.publisher()
}

// TestAnExactParkedLaunchWakesOnceItsSlotFreesMongo is
// TestAnExactParkedLaunchWakesOnceItsSlotFrees on Mongo, whose park is the
// birth's own insert: the parked launch, born Exact × Incarnation with its
// retry armed, is read, claimed, stamped and published under its binding by
// its automatic resume once the holder's slot is given back.
func TestAnExactParkedLaunchWakesOnceItsSlotFreesMongo(t *testing.T) {
	w, p := exactMongoWake(t)
	w.parkBehindAHolder(t, p)
	_, parked := w.observe(t, "parked")
	requireBornExact(t, parked)
	requireRetryArmed(t, parked)
	woken := w.requireWoken(t, w.wake(p))
	if woken.BirthID != parked.BirthID || woken.DataProtocol != parked.DataProtocol {
		t.Fatalf("the woken run is birth %q protocol %d, want the parked launch's birth %q protocol %d", woken.BirthID, woken.DataProtocol, parked.BirthID, parked.DataProtocol)
	}
}

// TestAnExactParkedLaunchIsCancelledUnderItsBindingMongo is
// TestAnExactParkedLaunchIsCancelledUnderItsBinding on Mongo.
func TestAnExactParkedLaunchIsCancelledUnderItsBindingMongo(t *testing.T) {
	w, p := exactMongoWake(t)
	w.parkBehindAHolder(t, p)
	_, parked := w.observe(t, "parked")
	if cancelled := w.cancelParked(t, p); cancelled.BirthID != parked.BirthID {
		t.Fatalf("the cancelled run is birth %q, want the parked launch's %q", cancelled.BirthID, parked.BirthID)
	}
}
