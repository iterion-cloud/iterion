package alert_test

import (
	"context"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/alert"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"github.com/iterion-cloud/iterion/pkg/trigger"
)

// The ops dispatcher reads a run through the read door (store.ObserveRunFrom).
// Its witness is storetest.DoorStore: it shows the loads the dispatcher makes,
// and bears the run again under its ID between the header it observed and the
// load.

// failedSuccessor is the run borne again under the ID of the failed run: failed
// too, with an error of its own. It is the successor whose failure a reader
// would report as the run's.
func failedSuccessor(t *testing.T, s *store.FilesystemRunStore, successor *store.Run) {
	t.Helper()
	ctx := context.Background()
	if err := s.UpdateRunStatus(ctx, successor.ID, store.RunStatusFailed, "the successor's own failure"); err != nil {
		t.Fatalf("fail the successor %s: %v", successor.ID, err)
	}
}

// failedRun is a failed run "run-ops" and its run.failed outcome event, in
// their own store.
func failedRun(t *testing.T) (*store.FilesystemRunStore, trigger.Event) {
	t.Helper()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := s.CreateRun(ctx, "run-ops", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateRunStatus(ctx, "run-ops", store.RunStatusFailed, "the run's own failure"); err != nil {
		t.Fatal(err)
	}
	return s, trigger.BuildRunOutcome(ctx, s, "run-ops", nil)
}

// alerts is a sink that keeps what it is told.
type alerts struct {
	mu   sync.Mutex
	seen []alert.Alert
}

func (a *alerts) Notify(_ context.Context, n alert.Alert) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seen = append(a.seen, n)
}

// TestOpsDispatchClassifiesTheRunUnderTheObservedBinding: the one load the
// dispatcher makes is the door's, and the alert is the run's.
func TestOpsDispatchClassifiesTheRunUnderTheObservedBinding(t *testing.T) {
	base, ev := failedRun(t)
	s := storetest.NewDoorStore(t, base, failedSuccessor)
	sink := &alerts{}
	d := &alert.OpsDispatcher{Runs: s, Sinks: []alert.Sink{sink}}
	if err := d.Handle(context.Background(), ev); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(sink.seen) != 1 || sink.seen[0].Reason != "the run's own failure" {
		t.Fatalf("the operator was told %+v", sink.seen)
	}
	if len(s.Loads) != 1 || !s.Loads[0].Bound || s.Loads[0].Err != nil {
		t.Fatalf("the store saw %+v, want one load under the observed binding, answered with the run", s.Loads)
	}
}

// TestOpsDispatchAlertsOnNoSuccessor: the run is born again under its ID
// between the header the dispatcher observed and its load. The load under
// that binding refuses the successor, and no alert tells of its failure.
func TestOpsDispatchAlertsOnNoSuccessor(t *testing.T) {
	base, ev := failedRun(t)
	s := storetest.NewDoorStore(t, base, failedSuccessor)
	s.Rebirth = "run-ops"
	sink := &alerts{}
	d := &alert.OpsDispatcher{Runs: s, Sinks: []alert.Sink{sink}}
	if err := d.Handle(context.Background(), ev); err != nil {
		t.Fatalf("Handle: %v (a run the door refuses is no episode)", err)
	}
	if !s.Born() {
		t.Fatal("fixture: the run was never born again")
	}
	if len(sink.seen) != 0 {
		t.Fatalf("the operator was told %+v about a successor", sink.seen)
	}
	for _, l := range s.Loads {
		if l.Err == nil {
			t.Fatalf("a load answered a record after the run was born again: %+v", s.Loads)
		}
	}
}

// TestOpsDispatchAlertsOnNoSuccessorUnderTheRunsOwnBinding: the dispatcher
// is handled the event under the context of the run it names, bound to it,
// and a successor holds the run's ID since. The read keeps that binding: the
// door refuses the successor, and the operator is told nothing of it.
func TestOpsDispatchAlertsOnNoSuccessorUnderTheRunsOwnBinding(t *testing.T) {
	base, ev := failedRun(t)
	ctx := context.Background()
	own, _, err := store.ObserveRun(ctx, base, "run-ops")
	if err != nil {
		t.Fatal(err)
	}
	s := storetest.NewDoorStore(t, base, failedSuccessor)
	s.BearAgain("run-ops")
	sink := &alerts{}
	d := &alert.OpsDispatcher{Runs: s, Sinks: []alert.Sink{sink}}
	if err := d.Handle(own, ev); err != nil {
		t.Fatalf("Handle under the run's own binding: %v (a run the door refuses is no episode)", err)
	}
	if len(sink.seen) != 0 {
		t.Fatalf("the operator was told %+v about a successor", sink.seen)
	}
	for _, l := range s.Loads {
		if l.Err == nil {
			t.Fatalf("a load answered a record under the binding of the run that was replaced: %+v", s.Loads)
		}
	}
}
