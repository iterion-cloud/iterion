package discovery

import (
	"context"
	"errors"
	"testing"
	"time"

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

// rebornAfterEvents is the profiled run's filesystem store: once the events
// were read under the binding of the record that was read, it bears the run
// again under its ID, with a turn checkpoint of its own. The store is held as
// the filesystem store, so the reader finds its turn checkpoints there.
type rebornAfterEvents struct {
	*store.FilesystemRunStore
	t      *testing.T
	reborn bool
}

func (s *rebornAfterEvents) LoadEvents(ctx context.Context, id string) ([]*store.Event, error) {
	events, err := s.FilesystemRunStore.LoadEvents(ctx, id)
	if _, bound := store.RunDataBindingFrom(ctx); err == nil && bound && !s.reborn {
		s.reborn = true
		s.bearTokenedSuccessor(id)
	}
	return events, err
}

// bearTokenedSuccessor removes run id and creates it again under the same ID,
// with one turn checkpoint carrying usage of its own: the spend a profile
// would count as the run's.
func (s *rebornAfterEvents) bearTokenedSuccessor(id string) {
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
	if err := store.AsTurnStore(s.FilesystemRunStore).WriteTurn(ctx, &store.TurnCheckpoint{
		RunID: id, NodeID: "analyze", Backend: "claude_code",
		Usage: store.TurnUsage{InputTokens: 777, OutputTokens: 77},
	}); err != nil {
		s.t.Fatalf("write the successor's turn: %v", err)
	}
}

// TestParseRunRefusesTheCheckpointsOfASuccessor: the run is born again under
// its ID after its events were read under the binding of the record that was
// read. The turn checkpoints are read under that binding too: the successor's
// are refused there, and the profile is refused, not answered with a token
// count known to be none.
func TestParseRunRefusesTheCheckpointsOfASuccessor(t *testing.T) {
	rs, runID := tooledRun(t)
	s := &rebornAfterEvents{FilesystemRunStore: rs, t: t}
	prof, err := ParseRun(context.Background(), s, runID)
	if !errors.Is(err, store.ErrRunDataIdentityChanged) || prof != nil {
		t.Fatalf("ParseRun over the checkpoints of a run born again after its events were read = (%+v, %v), want ErrRunDataIdentityChanged and no profile", prof, err)
	}
	if !s.reborn {
		t.Fatal("fixture: the run was never born again")
	}
}
