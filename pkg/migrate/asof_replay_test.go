package migrate_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// recentRecordStep is an AsOfCensus step that is not a StableCohort one, as
// passwordseal is: its census counts the records older than its cutoff, so a
// record written after the census is counted by Verify alone, and its apply
// changes every record it finds whatever their age.
type recentRecordStep struct {
	*guardedStep
	old, recent int64
	cutoff      time.Time
}

func (*recentRecordStep) Requirements() migrate.Requirements {
	return migrate.Requirements{ExplicitOnly: true, FleetGuard: true, Capabilities: []string{recordsCapability}}
}

func (s *recentRecordStep) census() migrate.Census {
	return migrate.Census{Fingerprint: fmt.Sprintf("old=%d", s.old), Count: s.old, Cutoff: s.cutoff}
}

func (s *recentRecordStep) Census(context.Context, migrate.Source) (migrate.Census, error) {
	return s.census(), nil
}

func (s *recentRecordStep) CensusAsOf(context.Context, migrate.Source, time.Time) (migrate.Census, error) {
	return s.census(), nil
}

func (s *recentRecordStep) ApplyAsOf(ctx context.Context, dst migrate.Target, count int64, _ time.Time) (int64, error) {
	if _, err := s.Apply(ctx, dst, count); err != nil {
		return 0, err
	}
	changed := s.old + s.recent
	s.old, s.recent = 0, 0
	return changed, nil
}

func (s *recentRecordStep) Verify(context.Context, migrate.Source) (int64, error) {
	return s.old + s.recent, nil
}

// A replay of an applied AsOfCensus step measures what is left through
// Verify, as a StableCohort step's does: its census counts the records
// older than its cutoff, so a record written since (an unsealed password
// hash a pod of the previous release wrote) is invisible to it. Recording
// that replay as a no-op would say the step holds while Verify counts a
// record to change.
func TestAnAsOfCensusReplayMeasuresWhatIsLeftThroughVerify(t *testing.T) {
	for _, recent := range []int64{0, 1} {
		t.Run(fmt.Sprintf("recent=%d", recent), func(t *testing.T) {
			ctx := t.Context()
			r, g, _ := fleetRun(t)
			s := &recentRecordStep{guardedStep: g, old: 1, cutoff: time.Unix(1000, 0).UTC()}
			reg, err := migrate.NewRegistry(s)
			if err != nil {
				t.Fatal(err)
			}
			r.Registry = reg
			ids := []string{s.ID()}
			if _, err := r.Census(ctx, ids); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Apply(ctx, ids, migrate.ApplyOptions{}); err != nil || s.old != 0 {
				t.Fatalf("the apply left old=%d: %v", s.old, err)
			}
			s.recent = recent
			out, err := r.Apply(ctx, ids, migrate.ApplyOptions{})
			if recent == 0 {
				if err != nil || len(out) != 1 || out[0].Outcome != migrate.OutcomeNoop {
					t.Fatalf("a replay with nothing left = %v, %v, want a no-op", out, err)
				}
				return
			}
			if !errors.Is(err, migrate.ErrDrift) {
				t.Fatalf("a replay with a record written after the census = %v, %v, want ErrDrift (Verify counts %d)", out, err, s.recent)
			}
			// The refusal says: run --census, then --apply. The census
			// still counts no record older than its cutoff; Verify's count
			// puts the step back to censused, and the apply changes the
			// recent record without waiting for it to age.
			census, err := r.Census(ctx, ids)
			if err != nil || len(census) != 1 || census[0].State != migrate.StateCensused {
				t.Fatalf("the census after the refusal = %v, %v, want the step censused while Verify counts %d", census, err, s.recent)
			}
			e, ok, err := r.Ledger.Entry(ctx, s.ID())
			if err != nil || !ok || e.Census == nil || !slices.ContainsFunc(e.Census.Notes, func(n string) bool { return strings.Contains(n, "Verify counts 1 written since") }) {
				t.Fatalf("the ledger's census after the refusal = %+v (ok=%v, err=%v): it does not keep the count Verify found", e.Census, ok, err)
			}
			if _, err := r.Apply(ctx, ids, migrate.ApplyOptions{}); err != nil || s.recent != 0 {
				t.Fatalf("the apply after that census left recent=%d: %v", s.recent, err)
			}
			if _, err := r.Verify(ctx, ids); err != nil {
				t.Fatalf("Verify after the apply: %v", err)
			}
		})
	}
}
