package discovery

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// ParseRun reads a run through the read door (store.ObserveRunFrom) and its
// events and turn checkpoints under the binding that read observed.
// doorStore shows the loads the reader makes, and can bear the run again
// under its ID right after its header was observed (rebirth) or right after
// its record was loaded under an observed binding (rebirthAfterLoad).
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

// bearAgain removes run id and creates it again under its ID, with a tool
// call of its own: the successor whose events a reader would mix with the
// record it loaded.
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
	if _, err := s.AppendEvent(ctx, id, store.Event{Type: store.EventToolStarted, RunID: id, NodeID: "successor-node"}); err != nil {
		s.t.Fatalf("append to the successor %s: %v", id, err)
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
	s := &doorStore{FilesystemRunStore: rs, t: t}
	prof, err := ParseRun(context.Background(), s, runID)
	if err != nil {
		t.Fatalf("ParseRun: %v", err)
	}
	if prof.RunID != runID || len(prof.Nodes) != 1 {
		t.Fatalf("ParseRun = %+v, want the run's node", prof)
	}
	if len(s.loads) != 1 || !s.loads[0].bound || s.loads[0].err != nil {
		t.Fatalf("the store saw %+v, want one load under the observed binding, answered with the run", s.loads)
	}
}

// TestParseRunRefusesARunBornAgainBetweenItsHeaderAndLoad: a run born again
// under its ID after the reader observed its header is refused by the load
// under that binding, and no profile of the successor is answered.
func TestParseRunRefusesARunBornAgainBetweenItsHeaderAndLoad(t *testing.T) {
	rs, runID := tooledRun(t)
	s := &doorStore{FilesystemRunStore: rs, t: t, rebirth: runID}
	prof, err := ParseRun(context.Background(), s, runID)
	if !errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("ParseRun over a run born again between its header and its load = (%+v, %v), want ErrRunDataIdentityChanged", prof, err)
	}
	if !s.reborn {
		t.Fatal("fixture: the run was never born again")
	}
}

// TestParseRunRefusesTheEventsOfASuccessor: the run is born again under its
// ID after the reader loaded its record. The events are read under the
// binding of the record that was loaded, and the successor's stream is
// refused there: no profile mixes the two.
func TestParseRunRefusesTheEventsOfASuccessor(t *testing.T) {
	rs, runID := tooledRun(t)
	s := &doorStore{FilesystemRunStore: rs, t: t, rebirthAfterLoad: runID}
	prof, err := ParseRun(context.Background(), s, runID)
	if !errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("ParseRun over events of a run born again after its load = (%+v, %v), want ErrRunDataIdentityChanged", prof, err)
	}
	if !s.reborn {
		t.Fatal("fixture: the run was never born again")
	}
}
