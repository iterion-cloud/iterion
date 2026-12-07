package usernotify

import (
	"context"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"github.com/iterion-cloud/iterion/pkg/trigger"
)

// The dispatcher re-reads a run only to fill what its event lacks. That read
// goes through the read door (store.ObserveRunFrom). Its witness is
// storetest.DoorStore: it shows the reads the dispatcher makes, and bears the
// run again under its ID between the header it observed and its load.

// ownedSuccessor stamps the run borne again under the ID of the owned run with
// another owner: the successor whose owner a notification would address as the
// run's.
func ownedSuccessor(t *testing.T, s *store.FilesystemRunStore, successor *store.Run) {
	t.Helper()
	ctx := context.Background()
	successor.TenantID, successor.OwnerID, successor.Name = "team-successor", "owner-successor", "Successor"
	if err := s.SaveRun(ctx, successor); err != nil {
		t.Fatalf("stamp the successor %s: %v", successor.ID, err)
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
	s := storetest.NewDoorStore(t, st, ownedSuccessor)
	d, sink := dispatcherOver(s)

	if err := d.Handle(ctx, bareEvent(t, st)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	n := sink.last(t)
	if len(n.UserIDs) != 1 || n.UserIDs[0] != "owner-1" || n.TenantID != "team-1" || n.Title == "" {
		t.Fatalf("the notification filled from the run = %+v", n)
	}
	if len(s.Loads) != 1 || !s.Loads[0].Bound || s.Loads[0].Err != nil {
		t.Fatalf("the store saw %+v, want one load under the observed binding, answered with the run", s.Loads)
	}
}

// TestDispatcherAddressesNobodyOfASuccessor: the run is born again under
// its ID, with another owner, between the header the dispatcher observed
// and its load. The load under that binding refuses the successor: no
// notification addresses its owner.
func TestDispatcherAddressesNobodyOfASuccessor(t *testing.T) {
	st := ownedRun(t)
	ctx := context.Background()
	s := storetest.NewDoorStore(t, st, ownedSuccessor)
	s.Rebirth = "run-gaps"
	d, sink := dispatcherOver(s)

	if err := d.Handle(ctx, bareEvent(t, st)); err != nil {
		t.Fatalf("Handle: %v (a run the door refuses leaves the episode unaddressed)", err)
	}
	if !s.Born() {
		t.Fatal("fixture: the run was never born again")
	}
	if len(sink.seen) != 0 {
		t.Fatalf("the sink was told %+v about a successor", sink.seen)
	}
	if len(s.Loads) != 1 || !s.Loads[0].Bound || s.Loads[0].Err == nil {
		t.Fatalf("the store saw %+v, want one load under the observed binding, refused", s.Loads)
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
	s := storetest.NewDoorStore(t, st, ownedSuccessor)
	s.BearAgain("run-gaps")
	d, sink := dispatcherOver(s)

	if err := d.Handle(own, bareEvent(t, st)); err != nil {
		t.Fatalf("Handle under the run's own binding: %v", err)
	}
	if len(sink.seen) != 0 {
		t.Fatalf("the sink was told %+v about a successor", sink.seen)
	}
	for _, l := range s.Loads {
		if l.Err == nil {
			t.Fatalf("a load answered a record under the binding of the run that was replaced: %+v", s.Loads)
		}
	}
}

// previewWitness is the door's witness over a store, also showing whether the
// interaction the dispatcher previews was read under a binding.
type previewWitness struct {
	*storetest.DoorStore
	interactionBound bool
	interactionReads int
}

func (w *previewWitness) LoadInteraction(ctx context.Context, runID, interactionID string) (*store.Interaction, error) {
	_, w.interactionBound = store.RunDataBindingFrom(ctx)
	w.interactionReads++
	return w.RunStore.LoadInteraction(ctx, runID, interactionID)
}

// previewedRun is a store holding the run "run-preview", owned by "owner-1"
// in team "team-1", paused on the interaction "q1" whose instructions read
// REVIEW THE SEAL BEFORE IT SHIPS.
func previewedRun(t *testing.T) *store.FilesystemRunStore {
	t.Helper()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	r, err := st.CreateRun(ctx, "run-preview", "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.TenantID, r.OwnerID, r.Name = "team-1", "owner-1", "Review release"
	if err := st.SaveRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := st.WriteInteraction(ctx, &store.Interaction{
		ID: "q1", RunID: "run-preview", NodeID: "seal_experience",
		Questions: map[string]any{"instructions": "REVIEW THE SEAL BEFORE IT SHIPS"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PauseRun(ctx, "run-preview", &store.Checkpoint{NodeID: "seal_experience", InteractionID: "q1"}); err != nil {
		t.Fatal(err)
	}
	return st
}

// previewEvent is the run.paused outcome of run-preview as its emitter built
// it: it carries the tenant, the owner and the title, so the run is re-read
// for nothing but the interaction the notification previews.
func previewEvent() trigger.Event {
	return trigger.Event{
		Source: trigger.SourceRun, Kind: trigger.KindRunPaused, TenantID: "team-1",
		Subject: trigger.Subject{Type: "run", ID: "run-preview", Title: "Review release"},
		Payload: map[string]any{"run_id": "run-preview", "interaction_id": "q1", "node_id": "seal_experience", "owner_id": "owner-1"},
	}
}

// TestDispatcherReadsTheInteractionUnderTheBindingOfTheRunItReads: a
// human-input notification previews the interaction under the context the
// read door returned for the run. The run is read through the door, once,
// under the binding of the header observed before it; the interaction is read
// under a binding, never bare.
func TestDispatcherReadsTheInteractionUnderTheBindingOfTheRunItReads(t *testing.T) {
	w := &previewWitness{DoorStore: storetest.NewDoorStore(t, previewedRun(t), nil)}
	d, sink := dispatcherOver(w)

	if err := d.Handle(context.Background(), previewEvent()); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	n := sink.last(t)
	if n.Body != "REVIEW THE SEAL BEFORE IT SHIPS" {
		t.Fatalf("the human-input notification previews %q, want the run's instructions", n.Body)
	}
	if len(w.Loads) != 1 || !w.Loads[0].Bound || w.Loads[0].Err != nil {
		t.Fatalf("the store saw %+v, want one load under the observed binding: the run is read through the door for the interaction it previews", w.Loads)
	}
	if w.interactionReads != 1 || !w.interactionBound {
		t.Fatalf("the interaction was read %d time(s), under a binding %v; want once, under the binding of the run that was read", w.interactionReads, w.interactionBound)
	}
}

// TestDispatcherPreviewsNoSuccessor: the run is born again under its ID,
// with another owner, between the header the dispatcher observed and its
// load. The load under that binding refuses the successor, and nothing of it
// is previewed: its interaction is read under no context.
func TestDispatcherPreviewsNoSuccessor(t *testing.T) {
	w := &previewWitness{DoorStore: storetest.NewDoorStore(t, previewedRun(t), nil)}
	w.Rebirth = "run-preview"
	d, sink := dispatcherOver(w)

	if err := d.Handle(context.Background(), previewEvent()); err != nil {
		t.Fatalf("Handle: %v (a run the door refuses leaves the episode unaddressed)", err)
	}
	if !w.Born() {
		t.Fatal("fixture: the run was never born again")
	}
	if w.interactionReads != 0 {
		t.Fatalf("the interaction was read %d time(s) though the door refused the run: the successor's instructions would be previewed as the run's", w.interactionReads)
	}
	for _, n := range sink.seen {
		if n.Body == "REVIEW THE SEAL BEFORE IT SHIPS" {
			t.Fatalf("a notification previewed the instructions of a run the door refused: %+v", sink.seen)
		}
	}
}
