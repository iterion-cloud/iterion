package mongo

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// turnReads is every read of the turns collection, each asking for the one
// checkpoint run "asked" holds at node "n", loop 0, turn 0.
func turnReads(s *Store) []struct {
	name string
	read func(context.Context) error
} {
	one := func(tc *store.TurnCheckpoint, err error) error {
		if err != nil {
			return err
		}
		if tc == nil || tc.RunID != "asked" || tc.NodeID != "n" {
			return fmt.Errorf("served %+v", tc)
		}
		return nil
	}
	return []struct {
		name string
		read func(context.Context) error
	}{
		{"ListTurns", func(ctx context.Context) error {
			list, err := s.ListTurns(ctx, "asked", "n", 0)
			if err != nil {
				return err
			}
			if len(list) != 1 {
				return fmt.Errorf("listed %d turns", len(list))
			}
			return one(list[0], nil)
		}},
		{"LoadTurn", func(ctx context.Context) error { return one(s.LoadTurn(ctx, "asked", "n", 0, 0)) }},
		{"LatestTurn", func(ctx context.Context) error { return one(s.LatestTurn(ctx, "asked", "n")) }},
		{"LoadTurnAtIndex", func(ctx context.Context) error { return one(s.LoadTurnAtIndex(ctx, "asked", "n", 0)) }},
		{"LoadTurnMessages", func(ctx context.Context) error {
			messages, err := s.LoadTurnMessages(ctx, "asked", "n", 0, 0)
			if err == nil && string(messages) != `[{"role":"user"}]` {
				return fmt.Errorf("served messages %q", messages)
			}
			return err
		}},
	}
}

func writeAskedTurn(t *testing.T, s *Store, ctx context.Context) {
	t.Helper()
	if err := s.WriteTurn(ctx, &store.TurnCheckpoint{RunID: "asked", NodeID: "n", Backend: "claw", Messages: []byte(`[{"role":"user"}]`)}); err != nil {
		t.Fatal(err)
	}
}

// TestTurnReadsCompareTheRunDataBinding holds every read of the turns
// collection to the stream reads' rule: under a context bound to another run
// it refuses with ErrRunDataIdentityChanged, as LoadEvents does; under the
// run's own binding, and under no binding, it serves the run's checkpoint.
func TestTurnReadsCompareTheRunDataBinding(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, true)
	for _, id := range []string{"asked", "other"} {
		if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
			t.Fatal(err)
		}
	}
	writeAskedTurn(t, s, ctx)
	own, _, err := store.ObserveRun(ctx, s, "asked")
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := store.ObserveRun(ctx, s, "other")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadEvents(other, "asked"); !errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("the stream read under another run's binding: %v; want ErrRunDataIdentityChanged", err)
	}
	for _, r := range turnReads(s) {
		if err := r.read(other); !errors.Is(err, store.ErrRunDataIdentityChanged) {
			t.Errorf("%s under another run's binding: %v; want ErrRunDataIdentityChanged", r.name, err)
		}
		if err := r.read(own); err != nil {
			t.Errorf("%s under the run's own binding: %v", r.name, err)
		}
		if err := r.read(ctx); err != nil {
			t.Errorf("%s without a binding: %v", r.name, err)
		}
	}
}

// TestTurnReadsRefuseARunBornAgain: a binding of a run's first incarnation
// does not read the checkpoints of a run born again under the same ID.
func TestTurnReadsRefuseARunBornAgain(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, true)
	if _, err := s.CreateRun(ctx, "asked", "wf", nil); err != nil {
		t.Fatal(err)
	}
	first, _, err := store.ObserveRun(ctx, s, "asked")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRun(ctx, "asked"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("prune %d: %v", n, err)
	}
	if _, err := s.CreateRun(ctx, "asked", "replacement", nil); err != nil {
		t.Fatal(err)
	}
	writeAskedTurn(t, s, ctx)
	for _, r := range turnReads(s) {
		if err := r.read(first); !errors.Is(err, store.ErrRunDataIdentityChanged) {
			t.Errorf("%s under the first incarnation's binding: %v; want ErrRunDataIdentityChanged", r.name, err)
		}
		if err := r.read(ctx); err != nil {
			t.Errorf("%s without a binding: %v", r.name, err)
		}
	}
}
