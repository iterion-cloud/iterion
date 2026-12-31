//go:build iterion_exact

package cloudpublisher

import (
	"testing"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// requireWokenBehindAnExactHolder runs the wake of parkThenEndHolder with
// both runs born Exact × Incarnation: the holder ran to its end by status
// writes and never gave its slot back, so the parked launch's automatic
// resume finds the key full of a run a bare read refuses. Its admission's
// reconcile reads the holder through the read door, evicts it, and the parked
// run is published on the incarnation it was born as.
func requireWokenBehindAnExactHolder(t *testing.T, w parkedLaunchWake, p *Publisher) {
	t.Helper()
	w.launchHolder(t, p)
	w.parkThenEndHolder(t, p)
	_, holder := w.observe(t, "holder")
	requireBornExact(t, holder)
	_, parked := w.observe(t, "parked")
	requireBornExact(t, parked)
	if woken := w.requireWoken(t, w.wake(p), "holder", "parked"); woken.BirthID != parked.BirthID {
		t.Fatalf("the woken run is birth %q, want the parked launch's %q", woken.BirthID, parked.BirthID)
	}
}

// TestAnExactParkedLaunchWakesOnceAnExactHolderEnds is
// TestALegacyParkedLaunchWakesOnceItsHolderEnds with both runs born Exact ×
// Incarnation on a filesystem store. Red on the bare holder read of the
// store's reconcile: the wake is refused with the key at its cap.
func TestAnExactParkedLaunchWakesOnceAnExactHolderEnds(t *testing.T) {
	f, s := exactCappedFixture(t, 1)
	requireWokenBehindAnExactHolder(t, parkedLaunchWake{ctx: f.ctx, runs: s, published: f.published, keyID: f.keyID}, exactPublisher(f, s))
}

// TestAnExactParkedLaunchWakesOnceAnExactHolderEndsMongo is
// TestAnExactParkedLaunchWakesOnceAnExactHolderEnds on Mongo, whose park is
// the birth's own insert.
func TestAnExactParkedLaunchWakesOnceAnExactHolderEndsMongo(t *testing.T) {
	w, p := exactMongoWake(t)
	requireWokenBehindAnExactHolder(t, w, p)
}
