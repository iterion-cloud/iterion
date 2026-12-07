package benchmark

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// CollectMetrics reads a run through the read door (store.ObserveRunFrom): the
// header observed, bound, the run loaded under that binding, and its events
// read under it. doorStore is a filesystem store that shows the reads the
// reader makes, and can bear the run again under its ID between the header
// and the load.
type doorStore struct {
	*store.FilesystemRunStore
	t *testing.T
	// rebirth bears id again right after its header was observed;
	// rebirthAfterLoad right after its record was loaded under an observed
	// binding.
	rebirth          string
	rebirthAfterLoad string
	reborn           bool
	loads            []loadSeen
}

// loadSeen is one load the store answered: under the binding of an observed
// header, or bare, and with what.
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

// bearAgain removes run id and creates it again under the same ID: cancelled,
// with two model calls of its own. It is the successor a reader would mix
// with the header it observed.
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
	for i := 0; i < 2; i++ {
		if _, err := s.AppendEvent(ctx, id, store.Event{Type: store.EventLLMRequest, NodeID: "successor-node"}); err != nil {
			s.t.Fatalf("append to the successor %s: %v", id, err)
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
	s := &doorStore{FilesystemRunStore: metricsRun(t), t: t}
	m, err := CollectMetrics(context.Background(), s, "run-m", "recipe", "")
	if err != nil {
		t.Fatalf("CollectMetrics: %v", err)
	}
	if m.RunID != "run-m" || m.Status != string(store.RunStatusFinished) || m.TotalTokens != 200 {
		t.Fatalf("CollectMetrics = %+v", m)
	}
	if len(s.loads) != 1 || !s.loads[0].bound || s.loads[0].err != nil {
		t.Fatalf("the store saw %+v, want one load under the observed binding, answered with the run", s.loads)
	}
}

// TestCollectMetricsRefusesARunBornAgainBetweenItsHeaderAndLoad: the run is
// born again under its ID after the reader observed its header. The load
// under that binding refuses the successor, and no metric of it is answered.
func TestCollectMetricsRefusesARunBornAgainBetweenItsHeaderAndLoad(t *testing.T) {
	s := &doorStore{FilesystemRunStore: metricsRun(t), t: t, rebirth: "run-m"}
	m, err := CollectMetrics(context.Background(), s, "run-m", "recipe", "")
	if !errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("CollectMetrics over a run born again between its header and its load = (%+v, %v), want ErrRunDataIdentityChanged", m, err)
	}
	if !s.reborn {
		t.Fatal("fixture: the run was never born again")
	}
}

// TestCollectMetricsRefusesTheEventsOfASuccessor: the run is born again
// under its ID after the reader loaded its record. The events are read under
// the binding of the record that was loaded, and the successor's stream is
// refused there: no metric mixes the two.
func TestCollectMetricsRefusesTheEventsOfASuccessor(t *testing.T) {
	s := &doorStore{FilesystemRunStore: metricsRun(t), t: t, rebirthAfterLoad: "run-m"}
	m, err := CollectMetrics(context.Background(), s, "run-m", "recipe", "")
	if !errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("CollectMetrics over events of a run born again after its load = (%+v, %v), want ErrRunDataIdentityChanged", m, err)
	}
	if !s.reborn {
		t.Fatal("fixture: the run was never born again")
	}
}
