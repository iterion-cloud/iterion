//go:build iterion_exact

package store

import (
	"context"
	"errors"
	"testing"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (GrantExactBirthsInTest).

// exactCredSlotScenario is a filesystem store whose births are Exact, with one
// Exact holder admitted to the single slot of fp, running and stamped with it,
// and an Exact run, late, born queued and unstamped, whose own admission asks
// for the slot from the context its birth bound to it: the ask of an Exact
// parked launch's resume. A bare read refuses both runs.
type exactCredSlotScenario struct {
	s       *FilesystemRunStore
	askFrom context.Context
}

const exactCredSlotFP = "fp-capped"

func newExactCredSlotScenario(t *testing.T) exactCredSlotScenario {
	t.Helper()
	requireIncarnation(t)
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	grantExactBirths(t)
	setExactBirthsLedger(t, s, ExactBirthsApplied)
	ctx := context.Background()
	if _, err := PrepareRunInvocation(ctx, s, NewRunInvocation{Spec: RunCreateSpec{ID: "holder", WorkflowName: "wf"}}); err != nil {
		t.Fatalf("birth the holder: %v", err)
	}
	bound, holder, err := ObserveRun(ctx, s, "holder")
	if err != nil {
		t.Fatalf("read the holder: %v", err)
	}
	holder.Status = RunStatusRunning
	holder.CredFingerprints = []string{exactCredSlotFP}
	if err := s.SaveRun(bound, holder); err != nil {
		t.Fatalf("stamp the holder: %v", err)
	}
	if adm, err := s.ReserveCredSlot(ctx, exactCredSlotFP, "holder", 1); err != nil || !adm.Granted {
		t.Fatalf("admit the holder: %+v, %v", adm, err)
	}
	late, err := PrepareRunInvocation(ctx, s, NewRunInvocation{Spec: RunCreateSpec{ID: "late", WorkflowName: "wf"}})
	if err != nil {
		t.Fatalf("birth late: %v", err)
	}
	for _, id := range []string{"holder", "late"} {
		if _, err := s.LoadRun(ctx, id); !errors.Is(err, ErrRunDataBindingRequired) {
			t.Fatalf("fixture: a bare read of the Exact run %s = %v, want ErrRunDataBindingRequired", id, err)
		}
	}
	return exactCredSlotScenario{s: s, askFrom: late.Context}
}

// endHolder runs the holder to its end by status writes under its binding:
// nothing gives its slot back.
func (sc exactCredSlotScenario) endHolder(t *testing.T) {
	t.Helper()
	bound, _, err := ObserveRun(context.Background(), sc.s, "holder")
	if err != nil {
		t.Fatalf("read the holder: %v", err)
	}
	if ok, err := sc.s.UpdateRunStatusIf(bound, "holder", RunStatusFinished, "", []RunStatus{RunStatusRunning}); err != nil || !ok {
		t.Fatalf("end the holder: ok=%v err=%v", ok, err)
	}
}

// askLate is late's admission to the slot, asked from late's own binding.
func (sc exactCredSlotScenario) askLate(t *testing.T) CredSlotAdmission {
	t.Helper()
	adm, err := sc.s.ReserveCredSlot(sc.askFrom, exactCredSlotFP, "late", 1)
	if err != nil {
		t.Fatalf("ReserveCredSlot(late): %v", err)
	}
	return adm
}

// TestCredSlotReconcileEvictsAnEndedExactHolder: an Exact holder that ended by
// a status write, its slot never given back, is evicted by the reconcile of
// the next admission on the full key, asked from the binding of another Exact
// run: the reconcile reads the holder through the door, without the asker's
// binding. Red on the bare read (refused, the holder kept) and on a read under
// the asker's binding.
func TestCredSlotReconcileEvictsAnEndedExactHolder(t *testing.T) {
	sc := newExactCredSlotScenario(t)
	sc.endHolder(t)
	if adm := sc.askLate(t); !adm.Granted || adm.Held != 1 {
		t.Fatalf("an admission on a key whose one slot an ended Exact holder fills: %+v, want granted with the holder evicted", adm)
	}
}

// TestCredSlotReconcileKeepsALiveExactHolder: an Exact holder still running,
// its entry past the grace, keeps its slot: read through the door, it spends
// the key. Red when a refused bare read evicts like a missing run.
func TestCredSlotReconcileKeepsALiveExactHolder(t *testing.T) {
	sc := newExactCredSlotScenario(t)
	ageCredSlotHolder(t, sc.s, exactCredSlotFP, "holder")
	if adm := sc.askLate(t); adm.Granted || adm.Held != 1 {
		t.Fatalf("an admission on a key whose one slot a running Exact holder fills: %+v, want refused with the holder kept", adm)
	}
}
