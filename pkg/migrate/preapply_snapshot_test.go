package migrate_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// snapshotStep's PreApply answers a snapshot id per call, after every
// racing runner has passed it (a barrier on parties), and its apply fails
// when fail is set.
type snapshotStep struct {
	fixedCensus
	count   atomic.Int64
	ids     atomic.Int64
	parties int
	barrier sync.WaitGroup
	fail    atomic.Bool
}

// runKey names, in a run's context, the snapshot id its PreApply answers.
type runKey struct{}

func (s *snapshotStep) PreApply(ctx context.Context, _ migrate.Target) (string, error) {
	s.ids.Add(1)
	id, _ := ctx.Value(runKey{}).(string)
	if s.parties > 1 {
		s.barrier.Done()
		s.barrier.Wait()
	}
	return id, nil
}

// Census counts count records, under one fingerprint per count.
func (s *snapshotStep) Census(context.Context, migrate.Source) (migrate.Census, error) {
	n := s.count.Load()
	return migrate.Census{Fingerprint: "sha256:count-" + string(rune('0'+n)), Count: n}, nil
}

func (s *snapshotStep) Apply(context.Context, migrate.Target, int64) (int64, error) {
	if s.fail.Load() {
		return 0, errors.New("the apply was interrupted")
	}
	return 0, nil
}

// Two --apply runs racing, each past its own PreApply (each with its own
// snapshot id) before either claims: the claim swap records the id with
// the claim, so the loser records nothing and the recorded id is the
// winner's. A --resume runs PreApply again and keeps the recorded id.
func TestThePreApplySnapshotIsBoundToTheClaim(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	h, err := migrate.OpenFS(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	step := &snapshotStep{fixedCensus: fixedCensus{c: migrate.Census{Fingerprint: "sha256:x", Count: 0}}, parties: 2}
	step.fail.Store(true)
	reg, err := migrate.NewRegistry(step)
	if err != nil {
		t.Fatal(err)
	}
	l := migrate.NewFSLedger(root)
	runner := func() *migrate.Runner { return &migrate.Runner{Registry: reg, Ledger: l, Handles: h, Actor: "a"} }
	if _, err := runner().Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	step.barrier.Add(2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = runner().Apply(context.WithValue(ctx, runKey{}, []string{"snapshot-A", "snapshot-B"}[i]), nil, migrate.ApplyOptions{})
		}()
	}
	wg.Wait()
	conflicts := 0
	for _, err := range errs {
		if errors.Is(err, migrate.ErrLedgerConflict) {
			conflicts++
		}
	}
	if conflicts != 1 {
		t.Fatalf("two racing applies answered %v, want exactly one to lose the claim", errs)
	}
	e, _, err := l.Entry(ctx, step.ID())
	if err != nil || e.Apply == nil {
		t.Fatalf("the entry after the race = %+v (%v)", e, err)
	}
	// The winner is the run whose claim held (its apply ran, and failed:
	// fail is set): the recorded id must be its own.
	winner := "snapshot-A"
	if errors.Is(errs[0], migrate.ErrLedgerConflict) {
		winner = "snapshot-B"
	}
	recorded := e.ClaimSnapshot
	if recorded != winner {
		t.Fatalf("the recorded snapshot is %q, want the claim winner's %q", recorded, winner)
	}
	starts := 0
	for _, ev := range e.History {
		if ev.Kind == migrate.EventApplyStart {
			starts++
		}
	}
	if starts != 1 {
		t.Fatalf("%d apply-starts recorded, want the winner's alone", starts)
	}
	// A resume runs PreApply again (a new id) and keeps the recorded one.
	step.parties = 1
	step.fail.Store(false)
	if _, err := runner().Apply(context.WithValue(ctx, runKey{}, "snapshot-resume"), nil, migrate.ApplyOptions{Resume: true}); err != nil {
		t.Fatal(err)
	}
	if e, _, err = l.Entry(ctx, step.ID()); err != nil || e.ClaimSnapshot != recorded {
		t.Fatalf("after the resume the recorded snapshot is %q (%v), want the claim's %q kept", e.ClaimSnapshot, err, recorded)
	}
	if step.ids.Load() != 3 {
		t.Fatalf("PreApply ran %d times, want 3 (two racing applies, the resume)", step.ids.Load())
	}
	// A re-census finds records again, and a re-apply claims the step anew
	// under another PreApply id: the entry keeps the FIRST claim's id, the
	// new claim's id goes on its apply-start event, and a verify changes
	// nothing of it.
	step.count.Store(1)
	if _, err := runner().Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := runner().Apply(context.WithValue(ctx, runKey{}, "snapshot-second"), nil, migrate.ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := runner().Verify(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if e, _, err = l.Entry(ctx, step.ID()); err != nil || e.ClaimSnapshot != recorded {
		t.Fatalf("after a re-census and a re-apply the recorded snapshot is %q (%v), want the first claim's %q kept", e.ClaimSnapshot, err, recorded)
	}
	var snapshots []string
	for _, ev := range e.History {
		if ev.Kind == migrate.EventApplyStart {
			snapshots = append(snapshots, ev.Snapshot)
		}
	}
	if len(snapshots) != 2 || snapshots[0] != recorded || snapshots[1] != "snapshot-second" {
		t.Fatalf("the apply-start events carry %v, want [%s snapshot-second]", snapshots, recorded)
	}
}
