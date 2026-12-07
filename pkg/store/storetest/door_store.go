package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// Successor shapes the run a DoorStore bore again under a run's ID: the
// successor a reader would mix with the record it read.
type Successor func(t *testing.T, s *store.FilesystemRunStore, successor *store.Run)

// LoadSeen is one LoadRun a DoorStore answered: under the binding of an
// observed header (Bound), or bare, and with what.
type LoadSeen struct {
	Bound bool
	Err   error
}

// DoorStore is the read door's witness over a filesystem store, for the test
// of a reader that reads a run through store.ObserveRun or store.ObserveRunFrom.
// It records every LoadRun it answers (Loads), and bears the run again under
// its ID, once, at either step of the door's read where a successor could take
// the run's place: right after the header was observed (Rebirth), before the
// load, or right after the record was loaded under an observed binding
// (RebirthAfterLoad), before the reader's next read of the run.
//
// The store is held as a store.RunStore, so the door observes the run's header
// through the witness's own ObserveRunDataHeader: that is where a rebirth is
// made. A rebirth the reader has to cause itself is BearAgain. The witness
// unwraps to nothing: a capability the store exposes beyond store.RunStore
// (its turn checkpoints, its run log) is not reached through it.
type DoorStore struct {
	store.RunStore
	t         *testing.T
	fs        *store.FilesystemRunStore
	successor Successor
	// Rebirth is the run borne again right after its header was observed.
	Rebirth string
	// RebirthAfterLoad is the run borne again right after its record was
	// loaded under an observed binding.
	RebirthAfterLoad string
	reborn           bool
	// Loads is every LoadRun answered, in order.
	Loads []LoadSeen
}

// NewDoorStore returns the witness over st. A rebirth removes the run and
// creates it again under the same ID, then hands the successor to successor
// to shape; nil leaves it as it was born.
func NewDoorStore(t *testing.T, st *store.FilesystemRunStore, successor Successor) *DoorStore {
	t.Helper()
	return &DoorStore{RunStore: st, t: t, fs: st, successor: successor}
}

// ObserveRunDataHeader answers the store's observation of the header, then
// bears the run again under its ID when Rebirth names it and it was not yet.
func (s *DoorStore) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	h, err := s.fs.ObserveRunDataHeader(ctx, id)
	if err == nil && id == s.Rebirth && !s.reborn {
		s.BearAgain(id)
	}
	return h, err
}

// LoadRun answers the store's load, records how it came (bound, or bare), and
// bears the run again under its ID when RebirthAfterLoad names it, the load
// came under an observed binding and the run was not yet borne again.
func (s *DoorStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	_, bound := store.RunDataBindingFrom(ctx)
	r, err := s.fs.LoadRun(ctx, id)
	s.Loads = append(s.Loads, LoadSeen{Bound: bound, Err: err})
	if err == nil && bound && id == s.RebirthAfterLoad && !s.reborn {
		s.BearAgain(id)
	}
	return r, err
}

// Born reports whether the run was borne again.
func (s *DoorStore) Born() bool { return s.reborn }

// BearAgain removes run id and creates it again under the same ID, then shapes
// the successor. It fails the test when the run was already borne again: a
// rebirth is made once, at the step the test named.
func (s *DoorStore) BearAgain(id string) {
	s.t.Helper()
	if s.reborn {
		s.t.Fatalf("fixture: run %s was already borne again", id)
	}
	ctx := context.Background()
	if err := s.fs.DeleteRun(ctx, id); err != nil {
		s.t.Fatalf("delete %s: %v", id, err)
	}
	if _, err := s.fs.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil {
		s.t.Fatalf("prune the deletion marker of %s: %v", id, err)
	}
	successor, err := s.fs.CreateRun(ctx, id, "wf-successor", nil)
	if err != nil {
		s.t.Fatalf("recreate %s: %v", id, err)
	}
	if s.successor != nil {
		s.successor(s.t, s.fs, successor)
	}
	s.reborn = true
}
