package migratetest

import (
	"context"
	"fmt"
	"slices"

	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// BoundRecordsStep is the census-bound fixture step: RecordsStep, whose
// apply the runner holds to its census through ApplyCensused. That apply
// reads the v1 records through the target and refuses with
// migrate.ErrSnapshotMoved, before any write, when they do not fingerprint
// as the bound it is handed — the census's fingerprint, since its census
// sets no Census.Bound. Its census must fingerprint the records
// (FixedFingerprint unset).
type BoundRecordsStep struct {
	RecordsStep
	// BeforeApply, when set, runs once, as the first apply starts: between
	// the runner's census and the step's own read, where a change lands
	// that only the step's own check sees.
	BeforeApply func(ctx context.Context, dst migrate.Target)
	started     bool
}

// ApplyCensused implements the runner's census-bound apply.
func (s *BoundRecordsStep) ApplyCensused(ctx context.Context, dst migrate.Target, expected int64, bound string) (int64, error) {
	if s.BeforeApply != nil && !s.started {
		s.started = true
		s.BeforeApply(ctx, dst)
	}
	vs, err := s.Records.Versions(ctx, dst)
	if err != nil {
		return 0, err
	}
	var ids []string
	for id, v := range vs {
		if v == 1 {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	fp := migrate.NewFingerprint(s.StepID)
	for _, id := range ids {
		fp.Add(id)
	}
	if got := fp.Sum(); got != bound {
		return 0, fmt.Errorf("fixture: the census bound the apply to %s and the records now read %s: nothing is written: %w", bound, got, migrate.ErrSnapshotMoved)
	}
	return s.Apply(ctx, dst, expected)
}
