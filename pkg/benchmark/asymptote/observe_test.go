package asymptote

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// ParseRun reads a run through the read door (store.ObserveRunFrom) and its
// events under the binding that read observed. Its witness is
// storetest.DoorStore: it shows the loads the reader makes, and can bear the
// run again under its ID between the header and the load, or between the load
// and the events read.

// cancelledSuccessor ends the run borne again under the ID of the judged run
// as cancelled: the successor a reader would mix with the header it observed.
func cancelledSuccessor(t *testing.T, s *store.FilesystemRunStore, successor *store.Run) {
	t.Helper()
	if err := s.UpdateRunStatus(context.Background(), successor.ID, store.RunStatusCancelled, ""); err != nil {
		t.Fatalf("end the successor %s: %v", successor.ID, err)
	}
}

// judgeRun is a finished run whose judge approved once, in its own store.
func judgeRun(t *testing.T) (*store.FilesystemRunStore, string) {
	t.Helper()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s, seedRun(t, s, "judge", "", []any{true})
}

// TestParseRunReadsTheRunUnderTheObservedBinding: the one load the reader
// makes is the door's, and the series is the run's.
func TestParseRunReadsTheRunUnderTheObservedBinding(t *testing.T) {
	rs, runID := judgeRun(t)
	s := storetest.NewDoorStore(t, rs, cancelledSuccessor)
	series, err := ParseRun(context.Background(), s, runID, ParseOptions{JudgeNodeID: "judge"})
	if err != nil {
		t.Fatalf("ParseRun: %v", err)
	}
	if series.RunID != runID || len(series.Scores) != 1 || series.Scores[0].Score != 1 {
		t.Fatalf("ParseRun = %+v (scores %+v)", series, series.Scores)
	}
	if len(s.Loads) != 1 || !s.Loads[0].Bound || s.Loads[0].Err != nil {
		t.Fatalf("the store saw %+v, want one load under the observed binding, answered with the run", s.Loads)
	}
}

// TestParseRunRefusesARunBornAgainBetweenItsHeaderAndLoad: a run born again
// under its ID after the reader observed its header is refused by the load
// under that binding, and no series of the successor is answered.
func TestParseRunRefusesARunBornAgainBetweenItsHeaderAndLoad(t *testing.T) {
	rs, runID := judgeRun(t)
	s := storetest.NewDoorStore(t, rs, cancelledSuccessor)
	s.Rebirth = runID
	series, err := ParseRun(context.Background(), s, runID, ParseOptions{JudgeNodeID: "judge"})
	if !errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("ParseRun over a run born again between its header and its load = (%+v, %v), want ErrRunDataIdentityChanged", series, err)
	}
	if !s.Born() {
		t.Fatal("fixture: the run was never born again")
	}
}

// TestParseRunRefusesTheEventsOfASuccessor: the run is born again under its
// ID after the reader loaded its record. The events are read under the
// binding of the record that was loaded, and the successor's stream is
// refused there: no series mixes the two.
func TestParseRunRefusesTheEventsOfASuccessor(t *testing.T) {
	rs, runID := judgeRun(t)
	s := storetest.NewDoorStore(t, rs, cancelledSuccessor)
	s.RebirthAfterLoad = runID
	series, err := ParseRun(context.Background(), s, runID, ParseOptions{JudgeNodeID: "judge"})
	if !errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("ParseRun over events of a run born again after its load = (%+v, %v), want ErrRunDataIdentityChanged", series, err)
	}
	if !s.Born() {
		t.Fatal("fixture: the run was never born again")
	}
}
