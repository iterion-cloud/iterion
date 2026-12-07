package usernotify

import (
	"context"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/trigger"
)

// The dispatcher re-reads a run only to fill what its event lacks. That read
// goes through the read door (store.ObserveRunFrom). doorStore shows the
// reads the dispatcher makes: under the binding of a header the door
// observed, or bare; it can bear the run again under its ID right after its
// header was observed.
type doorStore struct {
	*store.FilesystemRunStore
	t       *testing.T
	rebirth string
	reborn  bool
	loads   []loadSeen
}

// loadSeen is one load the store answered.
type loadSeen struct {
	bound bool
	err   error
}

func (s *doorStore) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	h, err := s.FilesystemRunStore.ObserveRunDataHeader(ctx, id)
	if err == nil && id == s.rebirth && !s.reborn {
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

// bearAgain removes run id and creates it again under the same ID, owned by
// another owner: the successor whose owner a notification would address as
// the run's.
func (s *doorStore) bearAgain(id string) {
	s.t.Helper()
	ctx := context.Background()
	if err := s.DeleteRun(ctx, id); err != nil {
		s.t.Fatalf("delete %s: %v", id, err)
	}
	if _, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil {
		s.t.Fatalf("prune the deletion marker of %s: %v", id, err)
	}
	successor, err := s.CreateRun(ctx, id, "wf-successor", nil)
	if err != nil {
		s.t.Fatalf("recreate %s: %v", id, err)
	}
	successor.TenantID, successor.OwnerID, successor.Name = "team-successor", "owner-successor", "Successor"
	if err := s.SaveRun(ctx, successor); err != nil {
		s.t.Fatalf("stamp the successor %s: %v", id, err)
	}
}

// ownedRun is a store holding the finished run "run-gaps", owned by
// "owner-1" in team "team-1".
func ownedRun(t *testing.T) *store.FilesystemRunStore {
	t.Helper()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	r, err := st.CreateRun(ctx, "run-gaps", "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.TenantID = "team-1"
	r.OwnerID = "owner-1"
	r.Name = "Review release"
	if err := st.SaveRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateRunStatus(ctx, r.ID, store.RunStatusFinished, ""); err != nil {
		t.Fatal(err)
	}
	return st
}

// bareEvent is the outcome event of run-gaps as an emitter built it before
// the enrichment existed: no tenant, no owner, no title.
func bareEvent(t *testing.T, st store.RunStore) trigger.Event {
	t.Helper()
	ev := trigger.BuildRunOutcome(context.Background(), st, "run-gaps", nil)
	ev.TenantID = ""
	ev.Subject.Title = ""
	ev.Payload = map[string]any{"run_id": "run-gaps"}
	return ev
}

// dispatcherOver builds the dispatcher over runs, with one capturing sink,
// and returns the sink.
func dispatcherOver(runs store.RunStore) (*Dispatcher, *captureSink) {
	sink := &captureSink{name: "capture"}
	return NewDispatcher(runs, nil, NewMemSentStore(), "https://iterion.example", nil, sink), sink
}

// TestDispatcherReadsTheRunUnderTheObservedBinding: an event built before the
// enrichment (no owner, no tenant, no title) sends the dispatcher back to the
// run. That read goes through the read door: the store sees one load, under
// the binding of the header observed before it, and the notification is
// addressed to the run's owner.
func TestDispatcherReadsTheRunUnderTheObservedBinding(t *testing.T) {
	st := ownedRun(t)
	ctx := context.Background()
	s := &doorStore{FilesystemRunStore: st, t: t}
	d, sink := dispatcherOver(s)

	if err := d.Handle(ctx, bareEvent(t, st)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	n := sink.last(t)
	if len(n.UserIDs) != 1 || n.UserIDs[0] != "owner-1" || n.TenantID != "team-1" || n.Title == "" {
		t.Fatalf("the notification filled from the run = %+v", n)
	}
	if len(s.loads) != 1 || !s.loads[0].bound || s.loads[0].err != nil {
		t.Fatalf("the store saw %+v, want one load under the observed binding, answered with the run", s.loads)
	}
}

// TestDispatcherAddressesNobodyOfASuccessor: the run is born again under
// its ID, with another owner, between the header the dispatcher observed
// and its load. The load under that binding refuses the successor: no
// notification addresses its owner.
func TestDispatcherAddressesNobodyOfASuccessor(t *testing.T) {
	st := ownedRun(t)
	ctx := context.Background()
	s := &doorStore{FilesystemRunStore: st, t: t, rebirth: "run-gaps"}
	d, sink := dispatcherOver(s)

	if err := d.Handle(ctx, bareEvent(t, st)); err != nil {
		t.Fatalf("Handle: %v (a run the door refuses leaves the episode unaddressed)", err)
	}
	if !s.reborn {
		t.Fatal("fixture: the run was never born again")
	}
	if len(sink.seen) != 0 {
		t.Fatalf("the sink was told %+v about a successor", sink.seen)
	}
	if len(s.loads) != 1 || !s.loads[0].bound || s.loads[0].err == nil {
		t.Fatalf("the store saw %+v, want one load under the observed binding, refused", s.loads)
	}
}

// TestDispatcherKeepsTheBindingOfTheRunItReads: the dispatcher is handed
// the context of the run its event names, bound to it, and a successor
// holds the run's ID since. The read keeps that binding: the door refuses
// the successor, and no notification addresses its owner.
func TestDispatcherKeepsTheBindingOfTheRunItReads(t *testing.T) {
	st := ownedRun(t)
	ctx := context.Background()
	own, _, err := store.ObserveRun(ctx, st, "run-gaps")
	if err != nil {
		t.Fatal(err)
	}
	s := &doorStore{FilesystemRunStore: st, t: t}
	s.bearAgain("run-gaps")
	d, sink := dispatcherOver(s)

	if err := d.Handle(own, bareEvent(t, st)); err != nil {
		t.Fatalf("Handle under the run's own binding: %v", err)
	}
	if len(sink.seen) != 0 {
		t.Fatalf("the sink was told %+v about a successor", sink.seen)
	}
	for _, l := range s.loads {
		if l.err == nil {
			t.Fatalf("a load answered a record under the binding of the run that was replaced: %+v", s.loads)
		}
	}
}
