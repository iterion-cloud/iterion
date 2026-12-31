//go:build iterion_exact

package cloudpublisher

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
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
	woken := w.requireWoken(t, w.wake(p), "parked")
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

// exactMongoBehindALegacyHolder is exactBehindALegacyHolder on a Mongo store.
func exactMongoBehindALegacyHolder(t *testing.T) (parkedLaunchWake, *Publisher) {
	t.Helper()
	f := newExactMongoFixture(t, 1)
	w := parkedLaunchWake{ctx: f.ctx, runs: f.rst, published: f.published, keyID: f.keyID}
	p := f.publisher()
	storetest.SetExactBirthsLedger(t, f.rst, store.ExactBirthsAbsent)
	w.launchHolder(t, p)
	storetest.SetExactBirthsLedger(t, f.rst, store.ExactBirthsApplied)
	_, holder := w.observe(t, "holder")
	requireBornLegacy(t, holder)
	return w, p
}

// TestAnExactParkedLaunchWakesOnceALegacyHolderEndsMongo is
// TestAnExactParkedLaunchWakesOnceALegacyHolderEnds on Mongo.
func TestAnExactParkedLaunchWakesOnceALegacyHolderEndsMongo(t *testing.T) {
	w, p := exactMongoBehindALegacyHolder(t)
	w.parkThenEndHolder(t, p)
	_, parked := w.observe(t, "parked")
	requireBornExact(t, parked)
	requireRetryArmed(t, parked)
	if woken := w.requireWoken(t, w.wake(p), "holder", "parked"); woken.BirthID != parked.BirthID {
		t.Fatalf("the woken run is birth %q, want the parked launch's %q", woken.BirthID, parked.BirthID)
	}
}

// TestAnExactLaunchTakesALostSlotBackFromALegacyHolderMongo is
// TestAnExactLaunchTakesALostSlotBackFromALegacyHolder on Mongo.
func TestAnExactLaunchTakesALostSlotBackFromALegacyHolderMongo(t *testing.T) {
	w, p := exactMongoBehindALegacyHolder(t)
	w.endHolder(t)
	sub, err := w.launchPastALostSlot(t, p)
	requireBornExact(t, w.requireLaunchedPastALostSlot(t, sub, err))
}
