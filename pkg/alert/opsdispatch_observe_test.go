package alert_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/alert"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/trigger"
)

// doorStore shows the loads the ops dispatcher makes, and can bear the run
// again under its ID between the header it observed and the load.
type doorStore struct {
	*store.FilesystemRunStore
	t       *testing.T
	rebirth bool
	reborn  bool
	loads   []loadSeen
}

// loadSeen is one load the store answered: under the binding of an observed
// header, or bare, and with what.
type loadSeen struct {
	bound bool
	err   error
}

func (s *doorStore) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	h, err := s.FilesystemRunStore.ObserveRunDataHeader(ctx, id)
	if err == nil && s.rebirth && !s.reborn {
		s.reborn = true
		s.bearAgain(id)
	}
	return h, err
}

func (s *doorStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	_, bound := store.RunDataBindingFrom(ctx)
	r, err := s.FilesystemRunStore.LoadRun(ctx, id)
	s.loads = append(s.loads, loadSeen{bound: bound, err: err})
	return r, err
}

// bearAgain removes run id and creates it again under the same ID: failed
// with an error of its own. It is the successor whose failure a reader would
// report as the run's.
func (s *doorStore) bearAgain(id string) {
	s.t.Helper()
	ctx := context.Background()
	if err := s.DeleteRun(ctx, id); err != nil {
		s.t.Fatalf("delete %s: %v", id, err)
	}
	if _, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil {
		s.t.Fatalf("prune the deletion marker of %s: %v", id, err)
	}
	if _, err := s.CreateRun(ctx, id, "wf-successor", nil); err != nil {
		s.t.Fatalf("recreate %s: %v", id, err)
	}
	if err := s.UpdateRunStatus(ctx, id, store.RunStatusFailed, "the successor's own failure"); err != nil {
		s.t.Fatalf("fail the successor %s: %v", id, err)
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
	s := &doorStore{FilesystemRunStore: base, t: t}
	sink := &alerts{}
	d := &alert.OpsDispatcher{Runs: s, Sinks: []alert.Sink{sink}}
	if err := d.Handle(context.Background(), ev); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(sink.seen) != 1 || sink.seen[0].Reason != "the run's own failure" {
		t.Fatalf("the operator was told %+v", sink.seen)
	}
	if len(s.loads) != 1 || !s.loads[0].bound || s.loads[0].err != nil {
		t.Fatalf("the store saw %+v, want one load under the observed binding, answered with the run", s.loads)
	}
}

// TestOpsDispatchAlertsOnNoSuccessor: the run is born again under its ID
// between the header the dispatcher observed and its load. The load under
// that binding refuses the successor, and no alert tells of its failure.
func TestOpsDispatchAlertsOnNoSuccessor(t *testing.T) {
	base, ev := failedRun(t)
	s := &doorStore{FilesystemRunStore: base, t: t, rebirth: true}
	sink := &alerts{}
	d := &alert.OpsDispatcher{Runs: s, Sinks: []alert.Sink{sink}}
	if err := d.Handle(context.Background(), ev); err != nil {
		t.Fatalf("Handle: %v (a run the door refuses is no episode)", err)
	}
	if !s.reborn {
		t.Fatal("fixture: the run was never born again")
	}
	if len(sink.seen) != 0 {
		t.Fatalf("the operator was told %+v about a successor", sink.seen)
	}
	for _, l := range s.loads {
		if l.err == nil {
			t.Fatalf("a load answered a record after the run was born again: %+v", s.loads)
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
	s := &doorStore{FilesystemRunStore: base, t: t}
	s.bearAgain("run-ops")
	sink := &alerts{}
	d := &alert.OpsDispatcher{Runs: s, Sinks: []alert.Sink{sink}}
	if err := d.Handle(own, ev); err != nil {
		t.Fatalf("Handle under the run's own binding: %v (a run the door refuses is no episode)", err)
	}
	if len(sink.seen) != 0 {
		t.Fatalf("the operator was told %+v about a successor", sink.seen)
	}
	for _, l := range s.loads {
		if l.err == nil {
			t.Fatalf("a load answered a record under the binding of the run that was replaced: %+v", s.loads)
		}
	}
}
