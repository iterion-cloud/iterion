// Package exactbirths is the exact-births step of the v8 epoch (ADR-181 D6,
// P15): the last step `iterion migrate epoch` applies, named explicitly. Its
// census is the witness of the drain, on a fingerprinted snapshot: no live
// run a cut strands but a cancelled one, no premature exact document (format
// 2 or protocol 1, a deleted run's included), no filesystem records missing
// their run document, no protocol-1 run data, and on Mongo no message on
// a run or dead-letter stream and no object under a root
// of the bucket only an exact run writes (blob.ExactRoots); the runner holds
// the step to an empty fleet registry (Requirements.FleetEmpty). Its apply
// writes no record: it takes the census again, refuses a store that moved
// since the census it applies under, and the claim the ledger records under
// store.ExactBirthsToken is the flip. Its entry is removed by an abort while
// it is censused or applying (migrate.Abortable).
//
// The epoch registers the step in the iterion_exact qualification build
// alone (store.ExactQualificationBuild): a release build neither knows nor
// runs it, so the boot floor of such a build refuses a store where it is
// applied, as it refuses any step it does not know.
package exactbirths

import (
	"context"
	"errors"
	"fmt"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// StepID is the step's ledger key and CLI name.
const StepID = "exact-births"

// Step is the exact-births step. It is stateless: the store, the queue and
// the bucket arrive through migrate.Source and migrate.Target.
type Step struct{}

var (
	_ migrate.Step      = Step{}
	_ migrate.Abortable = Step{}
)

// ID implements migrate.Step.
func (Step) ID() string { return StepID }

// Summary implements migrate.Step.
func (Step) Summary() string {
	return "census of a drained store, then the ledger records exact births (the flip; ADR-181 D6)"
}

// Requirements implements migrate.Step: the token the apply records and the
// boot floor holds every binary to, an empty fleet registry at the census
// and every claim, the queue's streams and the bucket's exact roots read at
// the census, and an explicit --step: no unnamed run takes the flip.
func (Step) Requirements() migrate.Requirements {
	return migrate.Requirements{
		Capabilities: []string{store.ExactBirthsToken},
		FleetEmpty:   true,
		QueueDrain:   true,
		BucketScan:   true,
		ExplicitOnly: true,
	}
}

// ApplyWritesOnlyTheLedger implements migrate.Abortable: the apply writes no
// record, so removing a censused or applying entry returns the store to
// where it stood before the census.
func (Step) ApplyWritesOnlyTheLedger() {}

// Census implements migrate.Step. It refuses a store that is not drained
// with a *NotDrainedError naming every offender (errors.Is ErrNotDrained),
// and otherwise answers a count of 0 and the fingerprint of the snapshot:
// the number of run documents, the latest updated_at among them, and, on
// Mongo, each run and dead-letter stream's last sequence and the bucket
// listed with what it holds under each exact root (or that none is
// configured).
func (Step) Census(ctx context.Context, src migrate.Source) (migrate.Census, error) {
	s, err := survey(ctx, src)
	if err != nil {
		return migrate.Census{}, err
	}
	if len(s.offenders) > 0 {
		return migrate.Census{}, &NotDrainedError{Offenders: s.offenders}
	}
	return migrate.Census{Fingerprint: s.fingerprint, Notes: s.notes}, nil
}

// ApplyCensused is the apply the runner calls: it takes the census again
// through the read-only source the target carries and compares its
// fingerprint with bound, the census the apply runs under (the recorded one
// on an --apply, the resume's own on a --resume). A store that moved, or no
// longer drained (a bucket that holds an object since, or another bucket
// bound, included), is refused with migrate.ErrSnapshotMoved before anything
// is decided; nothing is written either way, and the claim the runner
// recorded before this call is the flip.
func (Step) ApplyCensused(ctx context.Context, dst migrate.Target, expected int64, bound string) (int64, error) {
	if expected != 0 {
		return 0, &migrate.CountMismatchError{StepID: StepID, Expected: expected, Live: 0}
	}
	if dst.Source.Backend == "" {
		return 0, fmt.Errorf("exactbirths: the apply received no read-only source to take its census again on (migrate.Target.Source)")
	}
	live, err := Step{}.Census(ctx, dst.Source)
	if errors.Is(err, ErrNotDrained) {
		return 0, fmt.Errorf("%w: the apply's census refuses the store: %w", migrate.ErrSnapshotMoved, err)
	}
	if err != nil {
		return 0, fmt.Errorf("exactbirths: the apply's census: %w", err)
	}
	if live.Fingerprint != bound {
		return 0, fmt.Errorf("%w: the apply's census reads %s, the census it applies under read %s", migrate.ErrSnapshotMoved, live.Fingerprint, bound)
	}
	return 0, nil
}

// Apply implements migrate.Step and refuses: the runner applies the step
// through ApplyCensused, whose census of the store, held to the census the
// apply runs under, Apply would skip.
func (Step) Apply(context.Context, migrate.Target, int64) (int64, error) {
	return 0, errors.New("exactbirths: the step applies through ApplyCensused alone, which takes the census again and holds it to the census the apply runs under")
}

// Verify implements migrate.Step: the step changes no record, so none is
// ever left.
func (Step) Verify(context.Context, migrate.Source) (int64, error) { return 0, nil }
