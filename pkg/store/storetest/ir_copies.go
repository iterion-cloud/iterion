package storetest

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// IRCopyFixture is an IR copy of run runID whose content id carries the
// digit d in its digest and nonce, referenced at at.
func IRCopyFixture(runID string, d byte, at time.Time) store.IRCopy {
	id := runID + store.IRBlobFamilyInfix + "ir-" + strings.Repeat(string('0'+d%10), 64) + "-" + strings.Repeat(string('a'+d%6), 32)
	return store.IRCopy{ID: id, RunID: runID, StorageKey: "ir/" + id + ".json", ReferencedAt: at}
}

// RunIRCopyLedgerConformance is shared by the in-memory and Mongo twins of
// the IR copy ledger (ADR-186): what a publication records, what a replay
// re-references, and what one reaper claims and forgets.
func RunIRCopyLedgerConformance(t *testing.T, newLedger func(t *testing.T) store.IRCopyLedger) {
	t.Helper()
	ctx := testCtx()
	t0 := time.Now().UTC().Truncate(time.Millisecond).Add(-30 * 24 * time.Hour)
	at := func(h int) time.Time { return t0.Add(time.Duration(h) * time.Hour) }
	ids := func(cs []store.IRCopy) []string {
		out := make([]string, 0, len(cs))
		for _, c := range cs {
			out = append(out, c.ID)
		}
		return out
	}

	t.Run("a content id is recorded once", func(t *testing.T) {
		l := newLedger(t)
		c := IRCopyFixture("run-a", 1, at(0))
		if err := l.RecordIRCopy(ctx, c); err != nil {
			t.Fatalf("record: %v", err)
		}
		if err := l.RecordIRCopy(ctx, c); !errors.Is(err, store.ErrIRCopyExists) {
			t.Fatalf("a second record of %s answered %v, want ErrIRCopyExists", c.ID, err)
		}
		if adopted, err := l.AdoptIRCopy(ctx, c); err != nil || adopted {
			t.Fatalf("adopting a recorded copy = %v, %v; want false, nil", adopted, err)
		}
		fresh := IRCopyFixture("run-a", 2, at(0))
		if adopted, err := l.AdoptIRCopy(ctx, fresh); err != nil || !adopted {
			t.Fatalf("adopting an unrecorded copy = %v, %v; want true, nil", adopted, err)
		}
	})

	t.Run("a due copy is claimed once, with its record intact", func(t *testing.T) {
		l := newLedger(t)
		old, mid, recent := IRCopyFixture("run-b", 1, at(0)), IRCopyFixture("run-b", 2, at(1)), IRCopyFixture("run-c", 3, at(10))
		for _, c := range []store.IRCopy{recent, mid, old} {
			if err := l.RecordIRCopy(ctx, c); err != nil {
				t.Fatal(err)
			}
		}
		claimed, err := l.ClaimDueIRCopies(ctx, at(5), at(5), at(6), 10)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := ids(claimed), []string{old.ID, mid.ID}; fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("claimed %v, want the two due copies oldest first %v", got, want)
		}
		if c := claimed[0]; c.RunID != old.RunID || c.StorageKey != old.StorageKey || !c.ReferencedAt.Equal(old.ReferencedAt) || !c.ReapingAt.Equal(at(6)) {
			t.Fatalf("claimed record %+v, want %+v stamped with its claim at %s", c, old, at(6))
		}
		again, err := l.ClaimDueIRCopies(ctx, at(5), at(5), at(7), 10)
		if err != nil || len(again) != 0 {
			t.Fatalf("a live claim was taken again: %v, %v", ids(again), err)
		}
		stale, err := l.ClaimDueIRCopies(ctx, at(5), at(7), at(8), 1)
		if err != nil || len(stale) != 1 || stale[0].ID != old.ID || !stale[0].ReapingAt.Equal(at(8)) {
			t.Fatalf("a stale claim was not taken over, oldest first and within the limit: %+v, %v", stale, err)
		}
	})

	t.Run("unclaimed due records come before stale claims", func(t *testing.T) {
		l := newLedger(t)
		stuck, fresh := IRCopyFixture("run-g", 1, at(0)), IRCopyFixture("run-h", 2, at(3))
		for _, c := range []store.IRCopy{stuck, fresh} {
			if err := l.RecordIRCopy(ctx, c); err != nil {
				t.Fatal(err)
			}
		}
		if first, err := l.ClaimDueIRCopies(ctx, at(1), at(1), at(2), 1); err != nil || len(first) != 1 || first[0].ID != stuck.ID {
			t.Fatalf("first claim: %v, %v", ids(first), err)
		}
		// stuck's claim is stale now, and it is the oldest due record; the
		// never-claimed fresh one comes first all the same.
		got, err := l.ClaimDueIRCopies(ctx, at(5), at(4), at(6), 1)
		if err != nil || len(got) != 1 || got[0].ID != fresh.ID {
			t.Fatalf("claim after a stale one: %v, %v; want the unclaimed %s before the stale %s", ids(got), err, fresh.ID, stuck.ID)
		}
	})

	t.Run("a reference moves a copy forward, never back, and never past a claim", func(t *testing.T) {
		l := newLedger(t)
		c := IRCopyFixture("run-d", 1, at(0))
		if err := l.RecordIRCopy(ctx, c); err != nil {
			t.Fatal(err)
		}
		if got, err := l.ReferenceIRCopy(ctx, "run-d-bundle-ir-unknown", at(3)); err != nil || got != store.IRCopyUnknown {
			t.Fatalf("an unrecorded copy answered %v, %v; want IRCopyUnknown", got, err)
		}
		if got, err := l.ReferenceIRCopy(ctx, c.ID, at(9)); err != nil || got != store.IRCopyReferenced {
			t.Fatalf("an unclaimed copy answered %v, %v; want IRCopyReferenced", got, err)
		}
		if got, err := l.ReferenceIRCopy(ctx, c.ID, at(2)); err != nil || got != store.IRCopyReferenced {
			t.Fatalf("an older reference answered %v, %v; want IRCopyReferenced", got, err)
		}
		if due, err := l.ClaimDueIRCopies(ctx, at(5), at(5), at(6), 10); err != nil || len(due) != 0 {
			t.Fatalf("a copy re-referenced at %s was claimed as due before %s (an older reference moved it back?): %v, %v", at(9), at(5), ids(due), err)
		}
		due, err := l.ClaimDueIRCopies(ctx, at(10), at(10), at(11), 10)
		if err != nil || len(due) != 1 || !due[0].ReferencedAt.Equal(at(9)) {
			t.Fatalf("claim after the reference: %+v, %v; want the copy referenced at %s", due, err, at(9))
		}
		if got, err := l.ReferenceIRCopy(ctx, c.ID, at(12)); err != nil || got != store.IRCopyClaimed {
			t.Fatalf("a claimed copy answered %v, %v; want IRCopyClaimed", got, err)
		}
		stale, err := l.ClaimDueIRCopies(ctx, at(10), at(20), at(21), 10)
		if err != nil || len(stale) != 1 || !stale[0].ReferencedAt.Equal(at(9)) {
			t.Fatalf("a reference moved a claimed copy: %+v, %v", stale, err)
		}
	})

	t.Run("a claim is forgotten only by its own claimant", func(t *testing.T) {
		l := newLedger(t)
		c := IRCopyFixture("run-e", 1, at(0))
		if err := l.RecordIRCopy(ctx, c); err != nil {
			t.Fatal(err)
		}
		first, err := l.ClaimDueIRCopies(ctx, at(5), at(5), at(6), 10)
		if err != nil || len(first) != 1 {
			t.Fatalf("claim: %v, %v", ids(first), err)
		}
		second, err := l.ClaimDueIRCopies(ctx, at(5), at(7), at(8), 10)
		if err != nil || len(second) != 1 {
			t.Fatalf("stale takeover: %v, %v", ids(second), err)
		}
		if err := l.ForgetIRCopy(ctx, c.ID, first[0].ReapingAt); err != nil {
			t.Fatal(err)
		}
		if got, err := l.ReferenceIRCopy(ctx, c.ID, at(9)); err != nil || got != store.IRCopyClaimed {
			t.Fatalf("the superseded claimant deleted the newer claim's record: %v, %v", got, err)
		}
		if err := l.ForgetIRCopy(ctx, c.ID, second[0].ReapingAt); err != nil {
			t.Fatal(err)
		}
		if got, err := l.ReferenceIRCopy(ctx, c.ID, at(9)); err != nil || got != store.IRCopyUnknown {
			t.Fatalf("the claimant's forget left the record: %v, %v", got, err)
		}
	})

	t.Run("concurrent reapers claim each copy once", func(t *testing.T) {
		l := newLedger(t)
		const n = 24
		for i := 0; i < n; i++ {
			c := IRCopyFixture(fmt.Sprintf("run-f%02d", i), byte(i), at(i%5))
			if err := l.RecordIRCopy(ctx, c); err != nil {
				t.Fatal(err)
			}
		}
		var mu sync.Mutex
		seen := map[string]int{}
		var wg sync.WaitGroup
		errs := make(chan error, 4)
		for r := 0; r < 4; r++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				// n copies, at least one per call: a reaper still claiming
				// after n calls takes live claims again, and stops here
				// instead of spinning.
				for calls := 0; ; calls++ {
					if calls > n {
						errs <- fmt.Errorf("a reaper still claims after %d calls on %d copies: live claims are taken again", calls, n)
						return
					}
					got, err := l.ClaimDueIRCopies(ctx, at(10), at(10), at(11), 3)
					if err != nil {
						errs <- err
						return
					}
					if len(got) == 0 {
						return
					}
					mu.Lock()
					for _, c := range got {
						seen[c.ID]++
					}
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		var twice []string
		for id, k := range seen {
			if k != 1 {
				twice = append(twice, id)
			}
		}
		sort.Strings(twice)
		if len(seen) != n || len(twice) != 0 {
			t.Fatalf("claimed %d distinct copies of %d, claimed more than once: %v", len(seen), n, twice)
		}
	})
}
