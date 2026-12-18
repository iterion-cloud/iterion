package migrate_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// The census counts all accounts older than the cutoff. Apply and Verify
// also cover newer accounts, which may arrive after an earlier apply.
type stableAccountStep struct {
	*guardedStep
	pending     int64
	scans, runs int
}

func (s *stableAccountStep) Census(context.Context, migrate.Source) (migrate.Census, error) {
	s.scans++
	return s.c, nil
}

func (s *stableAccountStep) CensusAsOf(_ context.Context, _ migrate.Source, cutoff time.Time) (migrate.Census, error) {
	if !cutoff.Equal(s.c.Cutoff) {
		return migrate.Census{}, errors.New("replay changed the cutoff")
	}
	return s.c, nil
}

func (s *stableAccountStep) ApplyAsOf(ctx context.Context, dst migrate.Target, count int64, cutoff time.Time) (int64, error) {
	if !cutoff.Equal(s.c.Cutoff) || count != s.c.Count {
		return 0, errors.New("apply changed the cohort")
	}
	if _, err := s.Apply(ctx, dst, count); err != nil {
		return 0, err
	}
	s.runs++
	changed := s.pending
	s.pending = 0
	return changed, nil
}

func (s *stableAccountStep) Verify(context.Context, migrate.Source) (int64, error) {
	return s.pending, nil
}

func TestStableCohortReplay(t *testing.T) {
	for _, scenario := range []string{"older accounts already verified", "new account after census", "new account before fresh census", "older cohort changed"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			r, g, _ := fleetRun(t)
			s := &stableAccountStep{guardedStep: g, pending: 1}
			s.c.Cutoff = time.Unix(1000, 0).UTC()
			if scenario == "new account after census" || scenario == "new account before fresh census" {
				s.c.Count = 0
			}
			reg, err := migrate.NewRegistry(s)
			if err != nil {
				t.Fatal(err)
			}
			r.Registry = reg
			ids := []string{s.ID()}
			census := func() {
				t.Helper()
				if _, err := r.Census(ctx, ids); err != nil {
					t.Fatal(err)
				}
			}
			census()
			if _, err := r.Apply(ctx, ids, migrate.ApplyOptions{}); err != nil || s.pending != 0 || s.runs != 1 {
				t.Fatalf("first apply missed the account: %v", err)
			}
			switch scenario {
			case "new account after census":
				s.pending = 1
			case "new account before fresh census":
				s.pending = 1
				census()
			case "older cohort changed":
				s.c.Fingerprint = "different"
			}
			out, err := r.Apply(ctx, ids, migrate.ApplyOptions{})
			switch scenario {
			case "older accounts already verified":
				if err != nil || len(out) != 1 || out[0].Outcome != migrate.OutcomeNoop || s.scans != 1 || s.runs != 1 {
					t.Fatalf("expected a no-op at the original cutoff: scans=%d runs=%d err=%v", s.scans, s.runs, err)
				}
			case "new account before fresh census":
				if err != nil || s.pending != 0 || s.runs != 2 {
					t.Fatalf("expected a fresh apply: pending=%d runs=%d err=%v", s.pending, s.runs, err)
				}
				if _, err := r.Verify(ctx, ids); err != nil {
					t.Fatal(err)
				}
			default:
				want := migrate.ErrDrift
				if scenario == "older cohort changed" {
					want = migrate.ErrSnapshotMoved
				}
				if !errors.Is(err, want) || s.runs != 1 {
					t.Fatalf("expected %v without another write: runs=%d err=%v", want, s.runs, err)
				}
			}
		})
	}
}
