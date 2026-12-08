package mongo

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// runScopedReads is every per-run read of a collection holding a run's
// records by run_id besides the turns (turnReads): the tags, the git metadata
// and the route decisions, each asking for the record seedRunScoped wrote for
// run "asked" under the tag, base commit and decision named by mark.
func runScopedReads(s *Store, mark string) []struct {
	name string
	read func(context.Context) error
} {
	return []struct {
		name string
		read func(context.Context) error
	}{
		{"GetRunTags", func(ctx context.Context) error {
			tags, err := s.GetRunTags(ctx, "asked")
			if err == nil && !slices.Equal(tags, []string{mark}) {
				return fmt.Errorf("served tags %v", tags)
			}
			return err
		}},
		{"LoadRunGitMeta", func(ctx context.Context) error {
			meta, err := s.LoadRunGitMeta(ctx, "asked")
			if err == nil && (meta == nil || meta.BaseCommit != mark) {
				return fmt.Errorf("served git meta %+v", meta)
			}
			return err
		}},
		{"ListRouteDecisions", func(ctx context.Context) error {
			decisions, err := s.ListRouteDecisions(ctx, "asked")
			if err == nil && (len(decisions) != 1 || decisions[0].Decision != mark) {
				return fmt.Errorf("served decisions %+v", decisions)
			}
			return err
		}},
	}
}

// seedRunScoped writes for run "asked" a tag, a git metadata snapshot and a
// route decision, each named by mark.
func seedRunScoped(t *testing.T, s *Store, ctx context.Context, mark string) {
	t.Helper()
	if err := s.SetRunTags(ctx, "asked", []string{mark}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveRunGitMeta(ctx, "asked", &store.RunGitMeta{BaseCommit: mark}); err != nil {
		t.Fatal(err)
	}
	if ok, _, err := s.ClaimRouteDecision(ctx, store.RouteDecision{RunID: "asked", Decision: mark}, time.Time{}); err != nil || !ok {
		t.Fatalf("claim route decision: %v %v", ok, err)
	}
}

// TestRunScopedReadsCompareTheRunDataBinding holds the tags, git metadata and
// route decision reads to the stream reads' rule: under a context bound to
// another run they refuse with ErrRunDataIdentityChanged, as LoadEvents does;
// under the run's own binding, and under no binding, they serve the run's
// records.
func TestRunScopedReadsCompareTheRunDataBinding(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, true)
	for _, id := range []string{"asked", "other"} {
		if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
			t.Fatal(err)
		}
	}
	seedRunScoped(t, s, ctx, "secret")
	own, _, err := store.ObserveRun(ctx, s, "asked")
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := store.ObserveRun(ctx, s, "other")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range runScopedReads(s, "secret") {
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

// TestRunScopedReadsRefuseARunBornAgain: a binding of a run's first
// incarnation does not read the tags, git metadata or route decisions of a
// run born again under the same ID.
func TestRunScopedReadsRefuseARunBornAgain(t *testing.T) {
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
	seedRunScoped(t, s, ctx, "reborn")
	for _, r := range runScopedReads(s, "reborn") {
		if err := r.read(first); !errors.Is(err, store.ErrRunDataIdentityChanged) {
			t.Errorf("%s under the first incarnation's binding: %v; want ErrRunDataIdentityChanged", r.name, err)
		}
		if err := r.read(ctx); err != nil {
			t.Errorf("%s without a binding: %v", r.name, err)
		}
	}
}
