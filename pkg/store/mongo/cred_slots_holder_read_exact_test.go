//go:build iterion_exact

package mongo

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

const exactCredSlotFP = "fp-capped"

// exactCredSlotMongo is a Mongo store whose births are Exact, with one Exact
// holder admitted to the single slot of exactCredSlotFP, running and stamped
// with it, and an Exact run, late, born queued and unstamped, whose own
// admission asks for the slot from the context its birth bound to it: the ask
// of an Exact parked launch's resume. A bare read refuses both runs. It
// returns the store and late's bound context.
func exactCredSlotMongo(t *testing.T) (*Store, context.Context) {
	t.Helper()
	storetest.RequireIncarnation(t)
	s, ctx := valueFormatMongo(t, true)
	storetest.GrantExactBirths(t)
	storetest.SetExactBirthsLedger(t, s, store.ExactBirthsApplied)
	holder, err := store.PrepareRunInvocation(ctx, s, store.NewRunInvocation{Spec: store.RunCreateSpec{ID: "holder", WorkflowName: "wf"}})
	if err != nil {
		t.Fatalf("birth the holder: %v", err)
	}
	if err := s.SetRunCredStamp(holder.Context, "holder", store.RunCredStamp{Fingerprints: []string{exactCredSlotFP}}); err != nil {
		t.Fatalf("stamp the holder: %v", err)
	}
	if ok, err := s.UpdateRunStatusIf(holder.Context, "holder", store.RunStatusRunning, "", []store.RunStatus{store.RunStatusQueued}); err != nil || !ok {
		t.Fatalf("run the holder: ok=%v err=%v", ok, err)
	}
	if adm, err := s.ReserveCredSlot(ctx, exactCredSlotFP, "holder", 1); err != nil || !adm.Granted {
		t.Fatalf("admit the holder: %+v, %v", adm, err)
	}
	late, err := store.PrepareRunInvocation(ctx, s, store.NewRunInvocation{Spec: store.RunCreateSpec{ID: "late", WorkflowName: "wf"}})
	if err != nil {
		t.Fatalf("birth late: %v", err)
	}
	for _, id := range []string{"holder", "late"} {
		if _, err := s.LoadRun(ctx, id); !errors.Is(err, store.ErrRunDataBindingRequired) {
			t.Fatalf("fixture: a bare read of the Exact run %s = %v, want ErrRunDataBindingRequired", id, err)
		}
	}
	return s, late.Context
}

// askLate is late's admission to the slot, asked from late's own binding.
func askLate(t *testing.T, s *Store, askFrom context.Context) store.CredSlotAdmission {
	t.Helper()
	adm, err := s.ReserveCredSlot(askFrom, exactCredSlotFP, "late", 1)
	if err != nil {
		t.Fatalf("ReserveCredSlot(late): %v", err)
	}
	return adm
}

// TestCredSlots_AnEndedExactHolderIsEvicted: an Exact holder that ended by a
// status write, its slot never given back, is evicted by the reconcile of the
// next admission on the full key: the reconcile reads the holder through the
// door's discipline, team-blind and without the asker's binding. Red on the
// bare read (refused, the holder kept).
func TestCredSlots_AnEndedExactHolderIsEvicted(t *testing.T) {
	s, askFrom := exactCredSlotMongo(t)
	bound, _, err := store.ObserveRun(store.WithoutRunDataBinding(askFrom), s, "holder")
	if err != nil {
		t.Fatalf("read the holder: %v", err)
	}
	if ok, err := s.UpdateRunStatusIf(bound, "holder", store.RunStatusFinished, "", []store.RunStatus{store.RunStatusRunning}); err != nil || !ok {
		t.Fatalf("end the holder: ok=%v err=%v", ok, err)
	}
	if adm := askLate(t, s, askFrom); !adm.Granted || adm.Held != 1 {
		t.Fatalf("an admission on a key whose one slot an ended Exact holder fills: %+v, want granted with the holder evicted", adm)
	}
}

// TestCredSlots_ALiveExactHolderKeepsItsSlot: an Exact holder still running,
// its entry past the grace, keeps its slot: read through the door's
// discipline, it spends the key. Red when a refused bare read evicts like a
// missing run.
func TestCredSlots_ALiveExactHolderKeepsItsSlot(t *testing.T) {
	s, askFrom := exactCredSlotMongo(t)
	ageMongoCredSlotHolder(t, s, exactCredSlotFP, "holder")
	if adm := askLate(t, s, askFrom); adm.Granted || adm.Held != 1 {
		t.Fatalf("an admission on a key whose one slot a running Exact holder fills: %+v, want refused with the holder kept", adm)
	}
}
