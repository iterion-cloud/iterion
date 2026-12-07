package asymptote

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// ParseRun reads a run through the read door (store.ObserveRunFrom) and its
// events under the binding that read observed. doorStore shows the loads the
// reader makes, and can bear the run again under its ID right after its
// header was observed (rebirth) or right after its record was loaded under
// an observed binding (rebirthAfterLoad).
type doorStore struct {
	*store.FilesystemRunStore
	t                *testing.T
	rebirth          string
	rebirthAfterLoad string
	reborn           bool
	loads            []loadSeen
}

// loadSeen is one load the store answered: under the binding of an observed
// header, or bare.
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
	if err == nil && bound && id == s.rebirthAfterLoad && !s.reborn {
		s.reborn = true
		s.bearAgain(id)
	}
	return r, err
}

// bearAgain removes run id and creates it again under the same ID, cancelled:
// the successor a reader would mix with the header it observed.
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
	if err := s.UpdateRunStatus(ctx, id, store.RunStatusCancelled, ""); err != nil {
		s.t.Fatalf("end the successor %s: %v", id, err)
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
	s := &doorStore{FilesystemRunStore: rs, t: t}
	series, err := ParseRun(context.Background(), s, runID, ParseOptions{JudgeNodeID: "judge"})
	if err != nil {
		t.Fatalf("ParseRun: %v", err)
	}
	if series.RunID != runID || len(series.Scores) != 1 || series.Scores[0].Score != 1 {
		t.Fatalf("ParseRun = %+v (scores %+v)", series, series.Scores)
	}
	if len(s.loads) != 1 || !s.loads[0].bound || s.loads[0].err != nil {
		t.Fatalf("the store saw %+v, want one load under the observed binding, answered with the run", s.loads)
	}
}

// TestParseRunRefusesARunBornAgainBetweenItsHeaderAndLoad: a run born again
// under its ID after the reader observed its header is refused by the load
// under that binding, and no series of the successor is answered.
func TestParseRunRefusesARunBornAgainBetweenItsHeaderAndLoad(t *testing.T) {
	rs, runID := judgeRun(t)
	s := &doorStore{FilesystemRunStore: rs, t: t, rebirth: runID}
	series, err := ParseRun(context.Background(), s, runID, ParseOptions{JudgeNodeID: "judge"})
	if !errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("ParseRun over a run born again between its header and its load = (%+v, %v), want ErrRunDataIdentityChanged", series, err)
	}
	if !s.reborn {
		t.Fatal("fixture: the run was never born again")
	}
}

// TestParseRunRefusesTheEventsOfASuccessor: the run is born again under its
// ID after the reader loaded its record. The events are read under the
// binding of the record that was loaded, and the successor's stream is
// refused there: no series mixes the two.
func TestParseRunRefusesTheEventsOfASuccessor(t *testing.T) {
	rs, runID := judgeRun(t)
	s := &doorStore{FilesystemRunStore: rs, t: t, rebirthAfterLoad: runID}
	series, err := ParseRun(context.Background(), s, runID, ParseOptions{JudgeNodeID: "judge"})
	if !errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("ParseRun over events of a run born again after its load = (%+v, %v), want ErrRunDataIdentityChanged", series, err)
	}
	if !s.reborn {
		t.Fatal("fixture: the run was never born again")
	}
}
