package exactbirths_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/steps/exactbirths"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// killedApply censuses a drained store, then kills a helper process inside
// the step's apply, past its acknowledged claim. It checks the ledger
// records the claim and nothing past it, the records untouched, and returns
// the killed entry and the records' snapshot.
func killedApply(t *testing.T, b backend) (*env, migrate.Entry, string) {
	t.Helper()
	e := b.new(t)
	seedDrained(t, e)
	mustCensus(t, e)
	records := e.snapshot(t)
	killInApply(t, b, e)
	killed := mustEntry(t, e)
	if killed.State != migrate.StateApplying || killed.Apply == nil || !killed.Apply.FinishedAt.IsZero() || killed.Apply.ClaimAcknowledgedAt.IsZero() ||
		len(killed.Apply.Capabilities) != 1 || killed.Apply.Capabilities[0] != store.ExactBirthsToken || kinds(killed) != "[census apply-start]" {
		t.Fatalf("ledger after the kill = %s, want the acknowledged claim under the token, unfinished, history [census apply-start]", canon(t, killed))
	}
	if after := e.snapshot(t); after != records {
		t.Fatalf("the killed apply wrote a record:\nbefore %s\n after %s", records, after)
	}
	// The claim is the flip: a binary that does not know the step, and one
	// that knows it without the token, no longer boot on the store.
	assertFloor(t, context.Background(), e, 1)
	return e, killed, records
}

// A kill -9 inside the apply leaves the claim applying. --apply refuses it;
// --resume takes a fresh census and applies under it, held to it by the
// apply's own census: a run born between the resume's census and its apply
// is refused as a moved store, the entry still applying, and the next
// --resume finishes; a further --apply is a recorded no-op.
func TestAKilledApplyResumesUnderAFreshCensus(t *testing.T) {
	eachBackend(t, func(t *testing.T, b backend) {
		e, _, _ := killedApply(t, b)
		if _, err := apply(t, e, withToken, false); !errors.Is(err, migrate.ErrInterrupted) {
			t.Fatalf("apply after the kill: %v, want ErrInterrupted", err)
		}
		late := &hooked{}
		late.inApply = func() {
			late.inApply = nil
			e.writeRun(t, runDoc{id: "r05-late", status: store.RunStatusFinished, updated: at.Add(time.Hour)})
		}
		if _, err := apply(t, e, withToken, true, late); !errors.Is(err, migrate.ErrSnapshotMoved) {
			t.Fatalf("resume over a run born between its census and its apply: %v, want ErrSnapshotMoved", err)
		}
		if got := mustEntry(t, e); got.State != migrate.StateApplying || kinds(got) != "[census apply-start resume apply-failed]" {
			t.Fatalf("entry after the refused resume = %s, want applying, history [census apply-start resume apply-failed]", canon(t, got))
		}
		reps, err := apply(t, e, withToken, true)
		if err != nil || reps[0].Outcome != migrate.OutcomeApplied || reps[0].Count != 0 {
			t.Fatalf("resume: %+v, %v; want applied, nothing changed", reps, err)
		}
		got := mustEntry(t, e)
		if got.State != migrate.StateApplied || got.Verify == nil || got.Verify.Remaining != 0 || got.Apply.FinishedAt.IsZero() ||
			kinds(got) != "[census apply-start resume apply-failed resume apply-done]" {
			t.Fatalf("entry after the resume = %s, want applied, verify 0", canon(t, got))
		}
		if reps, err := apply(t, e, withToken, false); err != nil || reps[0].Outcome != migrate.OutcomeNoop {
			t.Fatalf("apply after the resume: %+v, %v; want a recorded noop", reps, err)
		}
	})
}

// A kill -9 inside the apply, then --abort: the claim is removed, recorded
// beside the ledger with its history, the step is absent again and every
// floor boots; no record moved; a new census and apply take the step anew.
func TestAKilledApplyIsAbortedBackToAbsent(t *testing.T) {
	eachBackend(t, func(t *testing.T, b backend) {
		ctx := context.Background()
		e, killed, records := killedApply(t, b)
		rep, err := newRunner(t, e, withToken).Abort(ctx, exactbirths.StepID)
		if err != nil || rep.Outcome != migrate.OutcomeAborted || rep.State != "" {
			t.Fatalf("abort after the kill: %+v, %v; want aborted", rep, err)
		}
		if _, ok := entry(t, e); ok {
			t.Fatal("the entry survived the abort")
		}
		remover, ok := e.ledger.(migrate.Remover)
		if !ok {
			t.Fatalf("%T removes no entry", e.ledger)
		}
		recs, err := remover.AbortRecords(ctx)
		if err != nil || len(recs) != 1 || recs[0].StepID != exactbirths.StepID || recs[0].Actor != "exactbirths-test" || canon(t, recs[0].Removed) != canon(t, killed) {
			t.Fatalf("abort records = %+v (%v), want one holding the killed claim %s", recs, err, canon(t, killed))
		}
		assertFloor(t, ctx, e, 0)
		if after := e.snapshot(t); after != records {
			t.Fatalf("the abort wrote a record:\nbefore %s\n after %s", records, after)
		}
		mustCensus(t, e)
		if got := mustEntry(t, e); got.Revision != killed.Revision+1 || kinds(got) != "[census]" {
			t.Fatalf("entry after the new census = %s, want revision %d, one past the entry removed, history [census]", canon(t, got), killed.Revision+1)
		}
		if reps, err := apply(t, e, withToken, false); err != nil || reps[0].Outcome != migrate.OutcomeApplied {
			t.Fatalf("apply after the abort: %+v, %v; want applied", reps, err)
		}
	})
}
