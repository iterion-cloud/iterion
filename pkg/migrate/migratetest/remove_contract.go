package migratetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// removeContract is the compare-and-delete half of LedgerContract
// (migrate.Remover): what every twin's Remove and AbortRecords answer.
func removeContract(t *testing.T, newLedger func(t *testing.T) migrate.Ledger, full func(string) migrate.Entry, censused func(id, fp string) migrate.Entry) {
	ctx := context.Background()
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	remover := func(t *testing.T) (migrate.Ledger, migrate.Remover) {
		t.Helper()
		l := newLedger(t)
		r, ok := l.(migrate.Remover)
		if !ok {
			t.Fatalf("%T removes no entry (migrate.Remover): an abort cannot return a step to absent", l)
		}
		return l, r
	}
	record := func(id, step string, offset time.Duration) migrate.AbortRecord {
		return migrate.AbortRecord{ID: id, StepID: step, At: at.Add(offset), Actor: "aborter " + id}
	}
	// claimed is prev as a claim swaps it: applying, under an apply record.
	claimed := func(prev migrate.Entry) migrate.Entry {
		next := prev.Clone()
		next.State = migrate.StateApplying
		next.Apply = &migrate.ApplyRecord{Fingerprint: prev.CensusFingerprint(), Token: "tok", StartedAt: at, Actor: "apply-actor"}
		next.History = append(next.History, migrate.Event{Kind: migrate.EventApplyStart, At: at, Actor: "apply-actor"})
		return next
	}
	noRecords := func(t *testing.T, r migrate.Remover) {
		t.Helper()
		if recs := abortRecords(t, r); len(recs) != 0 {
			t.Fatalf("a refused removal recorded %d abort(s): %s", len(recs), canonRecords(t, recs))
		}
	}

	t.Run("ARemoveDeletesTheEntryAndRecordsItWhole", func(t *testing.T) {
		l, r := remover(t)
		stored, err := l.Swap(ctx, migrate.Entry{}, full("s1"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l.Swap(ctx, migrate.Entry{}, censused("s2", "fp-2")); err != nil {
			t.Fatal(err)
		}
		got, err := r.Remove(ctx, stored, record("abort-1", "s1", time.Hour))
		if err != nil {
			t.Fatalf("Remove: %v", err)
		}
		want := record("abort-1", "s1", time.Hour)
		want.Removed = stored
		if canonRecord(t, got) != canonRecord(t, want) {
			t.Fatalf("Remove returned\n got %s\nwant %s", canonRecord(t, got), canonRecord(t, want))
		}
		if _, ok := entry(t, l, "s1"); ok {
			t.Fatal("the removed entry still reads back")
		}
		if c, ok := l.(migrate.CommittedReader); ok {
			if _, ok, err := c.CommittedEntry(ctx, "s1"); err != nil || ok {
				t.Fatalf("CommittedEntry of the removed entry = ok %v err %v, want absent", ok, err)
			}
		}
		es, err := l.Entries(ctx)
		if err != nil || len(es) != 1 || es[0].StepID != "s2" {
			t.Fatalf("Entries after the removal = %v (err %v), want s2 alone: an abort record is never an entry", es, err)
		}
		if recs := abortRecords(t, r); canonRecords(t, recs) != canonRecords(t, []migrate.AbortRecord{want}) {
			t.Fatalf("AbortRecords\n got %s\nwant %s", canonRecords(t, recs), canonRecords(t, []migrate.AbortRecord{want}))
		}
		again, err := l.Swap(ctx, migrate.Entry{}, censused("s1", "fp-again"))
		if err != nil || again.Revision != stored.Revision+1 {
			t.Fatalf("a census after the abort: revision %d err %v, want an insert at revision %d, one past the entry removed", again.Revision, err, stored.Revision+1)
		}
	})

	// A step's revisions never repeat across an abort: the census after it
	// inserts one revision past the entry removed, so a runner holding an
	// entry of the removed run — a claim that read it censused, an apply
	// that holds it applying, an abort that read it — matches nothing the
	// new run stores, even at the same state and census fingerprint.
	t.Run("ACensusAfterAnAbortContinuesTheRevisionsSoNoSwapOfTheRemovedRunLands", func(t *testing.T) {
		l, r := remover(t)
		readCensused, err := l.Swap(ctx, migrate.Entry{}, censused("s1", "fp-1"))
		if err != nil {
			t.Fatal(err)
		}
		heldApplying, err := l.Swap(ctx, readCensused, claimed(readCensused))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Remove(ctx, heldApplying, record("abort-1", "s1", 0)); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		recensus, err := l.Swap(ctx, migrate.Entry{}, censused("s1", "fp-1"))
		if err != nil {
			t.Fatalf("the census after the abort: %v", err)
		}
		if _, err := l.Swap(ctx, readCensused, claimed(readCensused)); !errors.Is(err, migrate.ErrLedgerConflict) {
			t.Fatalf("a claim from the removed run's census over the new census: err = %v, want ErrLedgerConflict", err)
		}
		if got := mustEntry(t, l, "s1"); canon(t, got) != canon(t, recensus) {
			t.Fatalf("the stale claim changed the new census:\n got %s\nwant %s", canon(t, got), canon(t, recensus))
		}
		reclaim, err := l.Swap(ctx, recensus, claimed(recensus))
		if err != nil {
			t.Fatal(err)
		}
		for reclaim.Revision < heldApplying.Revision {
			next := reclaim.Clone()
			next.UpdatedAt = next.UpdatedAt.Add(time.Second)
			if reclaim, err = l.Swap(ctx, reclaim, next); err != nil {
				t.Fatal(err)
			}
		}
		done := heldApplying.Clone()
		done.State = migrate.StateApplied
		if _, err := l.Swap(ctx, heldApplying, done); !errors.Is(err, migrate.ErrLedgerConflict) {
			t.Fatalf("the removed run's apply swapping over the new claim: err = %v, want ErrLedgerConflict", err)
		}
		if _, err := r.Remove(ctx, heldApplying, record("stale", "s1", time.Hour)); !errors.Is(err, migrate.ErrLedgerConflict) {
			t.Fatalf("an abort that read the removed run's entry, over the new claim: err = %v, want ErrLedgerConflict", err)
		}
		if got := mustEntry(t, l, "s1"); canon(t, got) != canon(t, reclaim) {
			t.Fatalf("a stale swap or abort changed the new claim:\n got %s\nwant %s", canon(t, got), canon(t, reclaim))
		}
		if recs := abortRecords(t, r); len(recs) != 1 || recs[0].ID != "abort-1" {
			t.Fatalf("abort records = %s, want abort-1 alone", canonRecords(t, recs))
		}
		if recensus.Revision != heldApplying.Revision+1 {
			t.Fatalf("the census after the abort stored revision %d, want %d, one past the entry removed", recensus.Revision, heldApplying.Revision+1)
		}
	})

	// The twin judges the entry it deletes, not the caller's copy: a stored
	// entry that records a finished apply is refused even when prev, at the
	// same revision, state and census fingerprint, does not record one (a
	// hand edit, or a binary that knows no abort, rewrote it).
	t.Run("ARemoveOfAStoredEntryPastAnApplyIsRefusedWhateverTheCallerRead", func(t *testing.T) {
		l, r := remover(t)
		e := censused("s1", "fp-1")
		e.State = migrate.StateApplying
		e.Apply = &migrate.ApplyRecord{Fingerprint: "fp-1", Token: "tok", StartedAt: at, Actor: "apply-actor"}
		e.History = []migrate.Event{
			{Kind: migrate.EventCensus, At: at, Actor: "a"},
			{Kind: migrate.EventApplyStart, At: at, Actor: "apply-actor"},
			{Kind: migrate.EventApplyDone, At: at, Actor: "apply-actor"},
			{Kind: migrate.EventCensus, At: at, Actor: "a"},
			{Kind: migrate.EventApplyStart, At: at, Actor: "apply-actor"},
		}
		stored, err := l.Swap(ctx, migrate.Entry{}, e)
		if err != nil {
			t.Fatal(err)
		}
		if !stored.AppliedOnce() {
			t.Fatalf("setup: the stored entry %s records no finished apply", canon(t, stored))
		}
		read := stored.Clone()
		read.History = read.History[:2]
		if read.AppliedOnce() || migrate.CheckRemove(read, record("forged", "s1", 0)) != nil || !migrate.Matches(stored, read) {
			t.Fatalf("setup: the caller's copy %s must pass CheckRemove and match the stored entry", canon(t, read))
		}
		_, err = r.Remove(ctx, read, record("forged", "s1", 0))
		if !errors.Is(err, migrate.ErrAbortRefused) || errors.Is(err, migrate.ErrLedgerConflict) {
			t.Fatalf("remove of a stored entry whose apply finished: err = %v, want ErrAbortRefused", err)
		}
		if got := mustEntry(t, l, "s1"); canon(t, got) != canon(t, stored) {
			t.Fatalf("a refused removal changed the entry: %s", canon(t, got))
		}
		noRecords(t, r)
	})

	t.Run("ARemoveFromAStaleRevisionConflictsAndRecordsNothing", func(t *testing.T) {
		l, r := remover(t)
		r1, err := l.Swap(ctx, migrate.Entry{}, censused("s1", "fp-1"))
		if err != nil {
			t.Fatal(err)
		}
		next := r1.Clone()
		next.UpdatedAt = at.Add(time.Hour)
		r2, err := l.Swap(ctx, r1, next)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Remove(ctx, r1, record("stale", "s1", 0)); !errors.Is(err, migrate.ErrLedgerConflict) {
			t.Fatalf("remove from revision 1 over revision 2: err = %v, want ErrLedgerConflict", err)
		}
		if got := mustEntry(t, l, "s1"); canon(t, got) != canon(t, r2) {
			t.Fatalf("a refused removal changed the entry: %s", canon(t, got))
		}
		noRecords(t, r)
	})

	t.Run("ARemoveExpectingAnotherStateOrCensusConflicts", func(t *testing.T) {
		l, r := remover(t)
		r1, err := l.Swap(ctx, migrate.Entry{}, censused("s1", "fp-1"))
		if err != nil {
			t.Fatal(err)
		}
		applying := r1.Clone()
		applying.State = migrate.StateApplying
		otherCensus := r1.Clone()
		otherCensus.Census.Fingerprint = "fp-other"
		noCensus := r1.Clone()
		noCensus.Census = nil
		for name, prev := range map[string]migrate.Entry{"state": applying, "census fingerprint": otherCensus, "no census": noCensus} {
			if _, err := r.Remove(ctx, prev, record("other-"+name, "s1", 0)); !errors.Is(err, migrate.ErrLedgerConflict) {
				t.Fatalf("remove expecting another %s: err = %v, want ErrLedgerConflict", name, err)
			}
		}
		if got := mustEntry(t, l, "s1"); canon(t, got) != canon(t, r1) {
			t.Fatalf("a refused removal changed the entry: %s", canon(t, got))
		}
		noRecords(t, r)
	})

	t.Run("ARemoveOfAnAbsentEntryConflicts", func(t *testing.T) {
		_, r := remover(t)
		prev := censused("ghost", "fp-1")
		prev.Revision = 3
		if _, err := r.Remove(ctx, prev, record("ghost", "ghost", 0)); !errors.Is(err, migrate.ErrLedgerConflict) {
			t.Fatalf("remove of an absent entry: err = %v, want ErrLedgerConflict", err)
		}
		noRecords(t, r)
	})

	// An entry that records a finished apply is refused before storage,
	// whatever its state: applied, censused after the apply (the census keeps
	// the finished apply record), or applying again after a re-census (the
	// history keeps the apply-done).
	t.Run("ARemovePastAnApplyIsRefusedBeforeStorage", func(t *testing.T) {
		applied := func(id string) migrate.Entry {
			e := full(id)
			e.State = migrate.StateApplied
			e.Apply.FinishedAt = at
			e.History = append(e.History, migrate.Event{Kind: migrate.EventApplyDone, At: at, Actor: "apply-actor"})
			return e
		}
		censusedAfter := applied("censused-after")
		censusedAfter.State = migrate.StateCensused
		reclaimed := applied("reclaimed")
		reclaimed.State = migrate.StateApplying
		reclaimed.Apply.FinishedAt = time.Time{}
		for _, e := range []migrate.Entry{applied("applied"), censusedAfter, reclaimed} {
			t.Run(e.StepID, func(t *testing.T) {
				l, r := remover(t)
				stored, err := l.Swap(ctx, migrate.Entry{}, e)
				if err != nil {
					t.Fatal(err)
				}
				_, err = r.Remove(ctx, stored, record("past-apply", e.StepID, 0))
				if !errors.Is(err, migrate.ErrAbortRefused) || errors.Is(err, migrate.ErrLedgerConflict) {
					t.Fatalf("remove of an entry whose apply finished (%s): err = %v, want ErrAbortRefused before storage", stored.Recorded(), err)
				}
				if got := mustEntry(t, l, e.StepID); canon(t, got) != canon(t, stored) {
					t.Fatalf("a refused removal changed the entry: %s", canon(t, got))
				}
				noRecords(t, r)
			})
		}
	})

	// A state the runner never writes (a hand edit, a newer binary's) is no
	// censused or applying entry: refused as such, before storage compares
	// it.
	t.Run("ARemoveOfAStateThatIsNeitherCensusedNorApplyingIsRefused", func(t *testing.T) {
		l, r := remover(t)
		stored, err := l.Swap(ctx, migrate.Entry{}, censused("s1", "fp-1"))
		if err != nil {
			t.Fatal(err)
		}
		unknown := stored.Clone()
		unknown.State = "exploded"
		if _, err := r.Remove(ctx, unknown, record("unknown", "s1", 0)); !errors.Is(err, migrate.ErrAbortRefused) || errors.Is(err, migrate.ErrLedgerConflict) {
			t.Fatalf("remove of an entry in state %q: err = %v, want ErrAbortRefused before storage", unknown.State, err)
		}
		if got := mustEntry(t, l, "s1"); canon(t, got) != canon(t, stored) {
			t.Fatalf("a refused removal changed the entry: %s", canon(t, got))
		}
		noRecords(t, r)
	})

	t.Run("AMalformedRemoveIsRefusedBeforeStorage", func(t *testing.T) {
		l, r := remover(t)
		stored, err := l.Swap(ctx, migrate.Entry{}, censused("s1", "fp-1"))
		if err != nil {
			t.Fatal(err)
		}
		absent := stored.Clone()
		absent.Revision = 0
		for name, tc := range map[string]struct {
			prev migrate.Entry
			rec  migrate.AbortRecord
		}{
			"revision zero":       {absent, record("r", "s1", 0)},
			"record without id":   {stored, migrate.AbortRecord{StepID: "s1", At: at, Actor: "a"}},
			"record without time": {stored, migrate.AbortRecord{ID: "r", StepID: "s1", Actor: "a"}},
			"record of another":   {stored, record("r", "s2", 0)},
		} {
			if _, err := r.Remove(ctx, tc.prev, tc.rec); err == nil || errors.Is(err, migrate.ErrLedgerConflict) {
				t.Fatalf("%s: err = %v, want a validation error before storage", name, err)
			}
		}
		if got := mustEntry(t, l, "s1"); canon(t, got) != canon(t, stored) {
			t.Fatalf("a refused removal changed the entry: %s", canon(t, got))
		}
		noRecords(t, r)
	})

	t.Run("EveryAbortOfAStepIsRecordedInTimeOrder", func(t *testing.T) {
		l, r := remover(t)
		var want []migrate.AbortRecord
		for i, offset := range []time.Duration{2 * time.Hour, time.Hour} {
			stored, err := l.Swap(ctx, migrate.Entry{}, censused("s1", fmt.Sprintf("fp-%d", i)))
			if err != nil {
				t.Fatal(err)
			}
			got, err := r.Remove(ctx, stored, record(fmt.Sprintf("abort-%d", i), "s1", offset))
			if err != nil {
				t.Fatalf("abort %d: %v", i, err)
			}
			want = append([]migrate.AbortRecord{got}, want...)
		}
		if recs := abortRecords(t, r); canonRecords(t, recs) != canonRecords(t, want) {
			t.Fatalf("AbortRecords\n got %s\nwant both, earliest first: %s", canonRecords(t, recs), canonRecords(t, want))
		}
	})

	t.Run("ConcurrentRemovesOfOneRevisionHaveOneWinner", func(t *testing.T) {
		l, r := remover(t)
		stored, err := l.Swap(ctx, migrate.Entry{}, censused("s1", "fp-1"))
		if err != nil {
			t.Fatal(err)
		}
		const racers = 8
		var (
			wg      sync.WaitGroup
			mu      sync.Mutex
			winners []migrate.AbortRecord
			other   []error
		)
		for i := range racers {
			wg.Go(func() {
				got, err := r.Remove(ctx, stored, record(fmt.Sprintf("racer-%d", i), "s1", 0))
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					winners = append(winners, got)
				case !errors.Is(err, migrate.ErrLedgerConflict):
					other = append(other, err)
				}
			})
		}
		wg.Wait()
		if len(other) > 0 {
			t.Fatalf("racers failed with errors other than a conflict: %v", other)
		}
		if len(winners) != 1 {
			t.Fatalf("%d racers removed the entry from one revision, want exactly 1", len(winners))
		}
		if recs := abortRecords(t, r); canonRecords(t, recs) != canonRecords(t, winners) {
			t.Fatalf("AbortRecords\n got %s\nwant the winner's alone: %s", canonRecords(t, recs), canonRecords(t, winners))
		}
		if _, ok := entry(t, l, "s1"); ok {
			t.Fatal("the entry survived its removal")
		}
	})
}

func abortRecords(t *testing.T, r migrate.Remover) []migrate.AbortRecord {
	t.Helper()
	recs, err := r.AbortRecords(context.Background())
	if err != nil {
		t.Fatalf("read the abort records: %v", err)
	}
	return recs
}

// canonRecord renders an abort record as canon renders its entry.
func canonRecord(t *testing.T, rec migrate.AbortRecord) string {
	t.Helper()
	b, err := json.Marshal(struct {
		ID, StepID, Actor string
		At                time.Time
		Removed           json.RawMessage
	}{rec.ID, rec.StepID, rec.Actor, rec.At.UTC(), json.RawMessage(canon(t, rec.Removed))})
	if err != nil {
		t.Fatalf("encode abort record: %v", err)
	}
	return string(b)
}

func canonRecords(t *testing.T, recs []migrate.AbortRecord) string {
	t.Helper()
	out := "["
	for i, rec := range recs {
		if i > 0 {
			out += ","
		}
		out += canonRecord(t, rec)
	}
	return out + "]"
}
