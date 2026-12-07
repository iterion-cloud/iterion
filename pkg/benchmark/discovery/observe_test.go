package discovery

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// ParseRun reads a run through the read door (store.ObserveRunFrom) and its
// events and turn checkpoints under the binding that read observed. Its
// witness is storetest.DoorStore: it shows the loads the reader makes, and
// can bear the run again under its ID between the header and the load, or
// between the load and the events read.

// toolingSuccessor gives the run borne again under the ID of the profiled run
// a tool call of its own: the successor whose events a reader would mix with
// the record it loaded.
func toolingSuccessor(t *testing.T, s *store.FilesystemRunStore, successor *store.Run) {
	t.Helper()
	ev := store.Event{Type: store.EventToolStarted, RunID: successor.ID, NodeID: "successor-node"}
	if _, err := s.AppendEvent(context.Background(), successor.ID, ev); err != nil {
		t.Fatalf("append to the successor %s: %v", successor.ID, err)
	}
}

// tooledRun is a run that made one shell call on its node, in its own store.
func tooledRun(t *testing.T) (*store.FilesystemRunStore, string) {
	t.Helper()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runID := newRun(t, s)
	toolCall(t, s, runID, "analyze", "toolu-1", "shell:analyze", "ls")
	return s, runID
}

// TestParseRunReadsTheRunUnderTheObservedBinding: the one load the reader
// makes is the door's, and the profile is the run's.
func TestParseRunReadsTheRunUnderTheObservedBinding(t *testing.T) {
	rs, runID := tooledRun(t)
	s := storetest.NewDoorStore(t, rs, toolingSuccessor)
	prof, err := ParseRun(context.Background(), s, runID)
	if err != nil {
		t.Fatalf("ParseRun: %v", err)
	}
	if prof.RunID != runID || len(prof.Nodes) != 1 {
		t.Fatalf("ParseRun = %+v, want the run's node", prof)
	}
	if len(s.Loads) != 1 || !s.Loads[0].Bound || s.Loads[0].Err != nil {
		t.Fatalf("the store saw %+v, want one load under the observed binding, answered with the run", s.Loads)
	}
}

// TestParseRunRefusesARunBornAgainBetweenItsHeaderAndLoad: a run born again
// under its ID after the reader observed its header is refused by the load
// under that binding, and no profile of the successor is answered.
func TestParseRunRefusesARunBornAgainBetweenItsHeaderAndLoad(t *testing.T) {
	rs, runID := tooledRun(t)
	s := storetest.NewDoorStore(t, rs, toolingSuccessor)
	s.Rebirth = runID
	prof, err := ParseRun(context.Background(), s, runID)
	if !errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("ParseRun over a run born again between its header and its load = (%+v, %v), want ErrRunDataIdentityChanged", prof, err)
	}
	if !s.Born() {
		t.Fatal("fixture: the run was never born again")
	}
}

// TestParseRunRefusesTheEventsOfASuccessor: the run is born again under its
// ID after the reader loaded its record. The events are read under the
// binding of the record that was loaded, and the successor's stream is
// refused there: no profile mixes the two.
func TestParseRunRefusesTheEventsOfASuccessor(t *testing.T) {
	rs, runID := tooledRun(t)
	s := storetest.NewDoorStore(t, rs, toolingSuccessor)
	s.RebirthAfterLoad = runID
	prof, err := ParseRun(context.Background(), s, runID)
	if !errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("ParseRun over events of a run born again after its load = (%+v, %v), want ErrRunDataIdentityChanged", prof, err)
	}
	if !s.Born() {
		t.Fatal("fixture: the run was never born again")
	}
}
