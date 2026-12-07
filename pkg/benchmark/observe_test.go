package benchmark

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// CollectMetrics reads a run through the read door (store.ObserveRunFrom): the
// header observed, bound, the run loaded under that binding, and its events
// read under it. Its witness is storetest.DoorStore: it shows the reads the
// reader makes, and can bear the run again under its ID between the header
// and the load, or between the load and the events read.

// callingSuccessor ends the run borne again under the ID of the measured run
// as cancelled, with two model calls of its own: the successor a reader would
// mix with the header it observed.
func callingSuccessor(t *testing.T, s *store.FilesystemRunStore, successor *store.Run) {
	t.Helper()
	ctx := context.Background()
	if err := s.UpdateRunStatus(ctx, successor.ID, store.RunStatusCancelled, ""); err != nil {
		t.Fatalf("end the successor %s: %v", successor.ID, err)
	}
	for i := 0; i < 2; i++ {
		if _, err := s.AppendEvent(ctx, successor.ID, store.Event{Type: store.EventLLMRequest, NodeID: "successor-node"}); err != nil {
			t.Fatalf("append to the successor %s: %v", successor.ID, err)
		}
	}
}

// metricsRun is a finished run "run-m" with one node that made one model
// call, in its own store.
func metricsRun(t *testing.T) *store.FilesystemRunStore {
	t.Helper()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := s.CreateRun(ctx, "run-m", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, "run-m", store.Event{Type: store.EventNodeFinished, NodeID: "analyze", Data: map[string]any{
		"output": map[string]any{"text": "ok"}, "_tokens": float64(200),
	}}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateRunStatus(ctx, "run-m", store.RunStatusFinished, ""); err != nil {
		t.Fatal(err)
	}
	return s
}

// TestCollectMetricsReadsTheRunUnderTheObservedBinding: the one load the
// reader makes is the door's, under the binding of the header observed
// before it, and the metrics are the run's.
func TestCollectMetricsReadsTheRunUnderTheObservedBinding(t *testing.T) {
	s := storetest.NewDoorStore(t, metricsRun(t), callingSuccessor)
	m, err := CollectMetrics(context.Background(), s, "run-m", "recipe", "")
	if err != nil {
		t.Fatalf("CollectMetrics: %v", err)
	}
	if m.RunID != "run-m" || m.Status != string(store.RunStatusFinished) || m.TotalTokens != 200 {
		t.Fatalf("CollectMetrics = %+v", m)
	}
	if len(s.Loads) != 1 || !s.Loads[0].Bound || s.Loads[0].Err != nil {
		t.Fatalf("the store saw %+v, want one load under the observed binding, answered with the run", s.Loads)
	}
}

// TestCollectMetricsRefusesARunBornAgainBetweenItsHeaderAndLoad: the run is
// born again under its ID after the reader observed its header. The load
// under that binding refuses the successor, and no metric of it is answered.
func TestCollectMetricsRefusesARunBornAgainBetweenItsHeaderAndLoad(t *testing.T) {
	s := storetest.NewDoorStore(t, metricsRun(t), callingSuccessor)
	s.Rebirth = "run-m"
	m, err := CollectMetrics(context.Background(), s, "run-m", "recipe", "")
	if !errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("CollectMetrics over a run born again between its header and its load = (%+v, %v), want ErrRunDataIdentityChanged", m, err)
	}
	if !s.Born() {
		t.Fatal("fixture: the run was never born again")
	}
}

// TestCollectMetricsRefusesTheEventsOfASuccessor: the run is born again
// under its ID after the reader loaded its record. The events are read under
// the binding of the record that was loaded, and the successor's stream is
// refused there: no metric mixes the two.
func TestCollectMetricsRefusesTheEventsOfASuccessor(t *testing.T) {
	s := storetest.NewDoorStore(t, metricsRun(t), callingSuccessor)
	s.RebirthAfterLoad = "run-m"
	m, err := CollectMetrics(context.Background(), s, "run-m", "recipe", "")
	if !errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("CollectMetrics over events of a run born again after its load = (%+v, %v), want ErrRunDataIdentityChanged", m, err)
	}
	if !s.Born() {
		t.Fatal("fixture: the run was never born again")
	}
}
