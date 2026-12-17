package migrate_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// bothBounds is a census-bound step that also applies as of its census's
// cutoff.
type bothBounds struct{ boundStep }

func (*bothBounds) CensusAsOf(context.Context, migrate.Source, time.Time) (migrate.Census, error) {
	return migrate.Census{Fingerprint: "sha256:0", Count: 1}, nil
}
func (*bothBounds) ApplyAsOf(context.Context, migrate.Target, int64, time.Time) (int64, error) {
	return 1, nil
}

// The runner applies an AsOfCensus step through ApplyAsOf alone: a step that
// also holds its apply to the census's fingerprint (ApplyCensused) would
// lose that check, so the registry refuses it — and still takes each bound
// on its own.
func TestTheRegistryRefusesAStepWithBothCensusBounds(t *testing.T) {
	_, err := migrate.NewRegistry(&bothBounds{})
	if err == nil || !strings.Contains(err.Error(), "both AsOfCensus and ApplyCensused") {
		t.Fatalf("a step with both census bounds: %v, want the registry's refusal", err)
	}
	if _, err := migrate.NewRegistry(&boundStep{}); err != nil {
		t.Fatalf("a census-bound step alone: %v", err)
	}
}

// countRefusingApply is a step whose apply finds more records than it was
// authorised for, as an apply that recounts does.
type countRefusingApply struct{ fixedCensus }

func (f *countRefusingApply) Apply(_ context.Context, _ migrate.Target, expected int64) (int64, error) {
	return 0, &migrate.CountMismatchError{StepID: f.ID(), Expected: expected, Live: expected + 1}
}

// A count refusal met inside an apply leaves the entry applying, where the
// runner refuses a census: the refusal names --resume, not --census. One met
// before the claim, on a censused entry, still names --census.
func TestACountRefusalOnAnApplyingEntryNamesTheResume(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	h, err := migrate.OpenFS(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	step := &countRefusingApply{fixedCensus: fixedCensus{c: migrate.Census{Fingerprint: "sha256:x", Count: 1}}}
	reg, err := migrate.NewRegistry(step)
	if err != nil {
		t.Fatal(err)
	}
	r := &migrate.Runner{Registry: reg, Ledger: migrate.NewFSLedger(root), Handles: h, Actor: "a"}
	if _, err := r.Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	_, err = r.Apply(ctx, nil, migrate.ApplyOptions{})
	if !errors.Is(err, migrate.ErrCountMismatch) {
		t.Fatalf("the apply: %v, want a count refusal", err)
	}
	if !strings.Contains(err.Error(), "run --resume") || strings.Contains(err.Error(), "--census") {
		t.Fatalf("the refusal on an applying entry: %q, want --resume named and --census not", err)
	}
	if _, err := r.Census(ctx, nil); err == nil {
		t.Fatal("a census on the applying entry was accepted")
	}
	before := (&migrate.CountMismatchError{StepID: "s", Expected: 1, Live: 2}).Error()
	if !strings.Contains(before, "run --census again") {
		t.Fatalf("a refusal before the claim: %q, want --census named", before)
	}
}
