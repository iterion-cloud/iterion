package runner

import (
	"context"
	"errors"
	"testing"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// failOnceParkStore refuses the first capacity park with a store error, as a
// write concern timeout would, and takes the next ones.
type failOnceParkStore struct {
	*parkingStore
	calls int
}

func (s *failOnceParkStore) Unwrap() store.RunStore { return s.parkingStore }

func (s *failOnceParkStore) ParkRunOnCapacity(ctx context.Context, runID string, p store.CapacityPark) (bool, int, error) {
	s.calls++
	if s.calls == 1 {
		return false, 0, errors.New("mongo: write concern timeout")
	}
	return s.parkingStore.ParkRunOnCapacity(ctx, runID, p)
}

// A delivery parked after the engine — its claim found the ledger
// unavailable on the last delivery — gives back the place it re-asserted at
// pickup: a parked run waits for an admission. Red when the park after the
// engine keeps it.
func TestCapacityAfterEngine_AParkAfterTheClaimGivesItsPlacesBack(t *testing.T) {
	f := newGuardFixture(t, "cap-giveback-claim", store.FailureInterrupted, store.ContinuationRedeliveryPending)
	g, out, proceed := f.pickup(t, 8)
	if !proceed {
		t.Fatalf("pickup: %+v, want the delivery to proceed to its claim", out)
	}
	run := f.load(t)
	soon := time.Now().Add(capacityClaimMargin / 2)
	run.ContinuationUntil = &soon
	err := g.claimGuard(context.Background(), run)
	if !errors.Is(err, store.ErrCapacityLedgerUnavailable) {
		t.Fatalf("claim guard: %v, want the ledger unavailable (a hold inside the margin)", err)
	}
	if _, handled := g.afterEngine(context.Background(), err, &fakeDelivery{delivered: 8}, nil); !handled {
		t.Fatal("afterEngine did not take the guard's error")
	}
	after := f.load(t)
	if after.ContinuationState != store.ContinuationRetryArmed {
		t.Fatalf("run %s/%s continuation %q, want parked retry_armed", after.Status, after.FailureCode, after.ContinuationState)
	}
	if re, err := store.AsCredSlotStore(f.fs).ReassertCredSlot(idCtx(), capFP, f.msg.RunID, f.token); err != nil || re.Held {
		t.Fatalf("the parked run still holds its place on %s (%+v, %v), want it given back", capFP, re, err)
	}
}

// A place lost at the claim parks the run after the engine, which gives back
// the other places the delivery re-asserted at pickup. Red when the claim's
// loss forgets them, or when the park after the engine keeps them.
func TestCapacityAfterEngine_APlaceLostAtTheClaimGivesTheOthersBack(t *testing.T) {
	const fpB = "fp-second"
	f := newGuardFixture(t, "cap-giveback-lost", store.FailureInterrupted, store.ContinuationRedeliveryPending)
	ledger := store.AsCredSlotStore(f.fs)
	admB, err := ledger.ReserveCredSlot(idCtx(), fpB, f.msg.RunID, 1)
	if err != nil || !admB.Granted {
		t.Fatalf("reserve %s: %+v %v", fpB, admB, err)
	}
	f.msg.Capacity.Holds = append(f.msg.Capacity.Holds, store.CapacityHold{Subject: fpB, Token: admB.At})
	g, out, proceed := f.pickup(t, 2)
	if !proceed {
		t.Fatalf("pickup: %+v, want the delivery to proceed to its claim", out)
	}
	_, _, held := g.ownedTransit()
	if len(held) != 2 {
		t.Fatalf("held %+v, want both places re-asserted at pickup", held)
	}
	if err := ledger.ReleaseCredSlot(idCtx(), capFP, f.msg.RunID, held[0].At); err != nil {
		t.Fatalf("take the first place away: %v", err)
	}
	cerr := g.claimGuard(context.Background(), f.load(t))
	if !errors.Is(cerr, store.ErrCapacityPlaceLost) {
		t.Fatalf("claim guard: %v, want the first place lost", cerr)
	}
	if _, handled := g.afterEngine(context.Background(), cerr, &fakeDelivery{delivered: 2}, nil); !handled {
		t.Fatal("afterEngine did not take the guard's error")
	}
	after := f.load(t)
	if after.ContinuationState != store.ContinuationRetryArmed {
		t.Fatalf("run %s/%s continuation %q, want parked retry_armed", after.Status, after.FailureCode, after.ContinuationState)
	}
	if re, err := ledger.ReassertCredSlot(idCtx(), fpB, f.msg.RunID, admB.At); err != nil || re.Held {
		t.Fatalf("the parked run still holds %s (%+v, %v), want it given back", fpB, re, err)
	}
}

// A delivery parked on an unheld subject whose park the store refused is
// re-offered with the places it re-asserted: the next delivery re-asserts
// them and asks the ledger again, and resumes once nobody is on the subject.
// Red when the places are given back before a park that is then re-offered:
// the next delivery parks on a place nobody took.
func TestCapacityPickup_ARefusedUnheldParkKeepsItsPlacesForTheRedelivery(t *testing.T) {
	const capped = "fp-capped-after-the-admission"
	f := newGuardFixture(t, "cap-giveback-refused", store.FailureInterrupted, "")
	ctx := idCtx()
	ledger := store.AsCredSlotStore(f.fs)
	adm, err := ledger.ReserveCredSlot(ctx, capped, "another-run", 1)
	if err != nil || !adm.Granted {
		t.Fatalf("another run takes the capped key: %+v %v", adm, err)
	}
	if err := f.fs.SetRunCredStamp(ctx, f.msg.RunID, store.RunCredStamp{Fingerprints: []string{capFP, capped}, CapacityStamped: true}); err != nil {
		t.Fatalf("SetRunCredStamp: %v", err)
	}
	if _, err := f.fs.UpdateRunOutcome(ctx, f.msg.RunID, store.RunStatusFailedResumable, "",
		store.RunOutcomeMeta{Continuation: store.ContinuationRedeliveryPending, ContinuationUntil: time.Now().Add(-time.Second)},
		[]store.RunStatus{store.RunStatusFailedResumable}); err != nil {
		t.Fatalf("park the run: %v", err)
	}
	f.r.cfg.Store = &failOnceParkStore{parkingStore: f.park}
	g1, out1, proceed1 := f.r.capacityAtPickup(context.Background(), f.msg, f.load(t), 2, iterlog.Nop())
	if proceed1 || out1.action != actionNakDelayed {
		t.Fatalf("delivery 2: proceed %v, %+v; want it re-offered after the refused park", proceed1, out1)
	}
	if g1 != nil {
		g1.endUnlessRedelivered(context.Background(), true)
	}
	if re, err := ledger.ReassertCredSlot(ctx, capFP, f.msg.RunID, f.token); err != nil || !re.Held {
		t.Fatalf("after the re-offer the place on %s is held %v (%v), want it kept for the redelivery", capFP, re.Held, err)
	}
	if err := ledger.ReleaseCredSlot(ctx, capped, "another-run", adm.At); err != nil {
		t.Fatalf("the other run leaves: %v", err)
	}
	_, out2, proceed2 := f.r.capacityAtPickup(context.Background(), f.msg, f.load(t), 3, iterlog.Nop())
	if !proceed2 {
		t.Fatalf("delivery 3, nobody left on %s: %+v; want it to resume on its re-asserted place", capped, out2)
	}
}
