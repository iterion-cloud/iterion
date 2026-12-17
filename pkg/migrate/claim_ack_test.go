package migrate_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// failingApply is a step whose apply fails: the entry stays applying.
type failingApply struct {
	fixedCensus
	applied atomic.Int64
}

func (f *failingApply) Apply(context.Context, migrate.Target, int64) (int64, error) {
	f.applied.Add(1)
	return 0, errors.New("the apply was interrupted")
}

// swapCounter refuses its swap number failAt (1-based), as a ledger whose
// majority stops answering would.
type swapCounter struct {
	*migrate.FSLedger
	n, failAt atomic.Int64
}

func (l *swapCounter) Swap(ctx context.Context, prev, next migrate.Entry) (migrate.Entry, error) {
	if l.n.Add(1) == l.failAt.Load() {
		return migrate.Entry{}, migrate.ErrLedgerUnacknowledged
	}
	return l.FSLedger.Swap(ctx, prev, next)
}

// The runner marks a claim acknowledged (ApplyRecord.ClaimAcknowledgedAt)
// by a swap right after the claim's swap returned, before the step changes
// anything — on --apply and on --resume — so an interrupted apply's entry
// says its claim held; a mark that cannot be recorded stops the apply with
// nothing changed.
func TestTheRunnerMarksAClaimAcknowledgedBeforeApplying(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	h, err := migrate.OpenFS(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	step := &failingApply{fixedCensus: fixedCensus{c: migrate.Census{Fingerprint: "sha256:x", Count: 1}}}
	reg, err := migrate.NewRegistry(step)
	if err != nil {
		t.Fatal(err)
	}
	l := &swapCounter{FSLedger: migrate.NewFSLedger(root)}
	r := &migrate.Runner{Registry: reg, Ledger: l, Handles: h, Actor: "a"}
	if _, err := r.Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); err == nil {
		t.Fatal("the failing apply succeeded")
	}
	e, _, err := l.Entry(ctx, step.ID())
	if err != nil || e.State != migrate.StateApplying || e.Apply == nil || e.Apply.ClaimAcknowledgedAt.IsZero() {
		t.Fatalf("the interrupted apply's entry = %+v (%v), want applying with its claim acknowledged", e, err)
	}
	// A resume takes a new token and marks it acknowledged again: an
	// entry whose resume's swap was refused would keep the old token.
	token := e.Apply.Token
	if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{Resume: true}); err == nil {
		t.Fatal("the failing resume succeeded")
	}
	if e, _, err = l.Entry(ctx, step.ID()); err != nil || e.Apply.Token == token || e.Apply.ClaimAcknowledgedAt.IsZero() {
		t.Fatalf("after the resume: %+v (%v), want a new token, acknowledged", e.Apply, err)
	}
	// The resume's acknowledgement refused: nothing changes, the error says so.
	applied := step.applied.Load()
	l.failAt.Store(l.n.Load() + 2)
	_, err = r.Apply(ctx, nil, migrate.ApplyOptions{Resume: true})
	if !errors.Is(err, migrate.ErrLedgerUnacknowledged) || step.applied.Load() != applied {
		t.Fatalf("a resume whose acknowledgement was refused: %v, applies %d -> %d; want the refusal and no apply", err, applied, step.applied.Load())
	}
}

// An apply whose end the ledger did not acknowledge (a majority lost after
// the records were migrated) says so, and that --resume records it — not
// that another runner resumed the step.
func TestAnUnacknowledgedApplyEndIsNamed(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	h, err := migrate.OpenFS(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	reg, err := migrate.NewRegistry(&fixedCensus{c: migrate.Census{Fingerprint: "sha256:x", Count: 0}})
	if err != nil {
		t.Fatal(err)
	}
	l := &swapCounter{FSLedger: migrate.NewFSLedger(root)}
	r := &migrate.Runner{Registry: reg, Ledger: l, Handles: h, Actor: "a"}
	if _, err := r.Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	// The census was swap 1; the claim, its acknowledgement and the end follow.
	l.failAt.Store(4)
	_, err = r.Apply(ctx, nil, migrate.ApplyOptions{})
	if !errors.Is(err, migrate.ErrLedgerUnacknowledged) || !strings.Contains(err.Error(), "the ledger record of the apply's end was not acknowledged") || strings.Contains(err.Error(), "another runner") {
		t.Fatalf("an apply whose end was not acknowledged: %v, want it named as such", err)
	}
}
