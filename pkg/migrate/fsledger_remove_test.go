package migrate

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// A ledger write that fails after Remove wrote the abort record never takes
// the record back, whether it failed before its rename (the ledger still
// holds the entry) or after it (the directory sync: the entry is gone), and
// its error says which the ledger reads. The record is what a census after
// the abort inserts past, and what the next abort of a standing entry
// follows.
func TestFSRemoveKeepsTheAbortRecordWhenTheLedgerWriteFails(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		renamed bool
		says    string
	}{
		{name: "before its rename", says: "still holds"},
		{name: "after its rename", renamed: true, says: "no longer holds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := NewFSLedger(t.TempDir())
			stored, err := l.Swap(ctx, Entry{}, Entry{StepID: "s1", State: StateCensused, Census: &CensusRecord{Fingerprint: "fp-1"}})
			if err != nil {
				t.Fatal(err)
			}
			injected := errors.New("injected: the ledger write fails")
			l.writeFile = func(path string, data []byte, perm os.FileMode) error {
				if path != l.path {
					return store.WriteFileAtomic(path, data, perm)
				}
				if tc.renamed {
					if err := store.WriteFileAtomic(path, data, perm); err != nil {
						return err
					}
				}
				return injected
			}
			at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
			_, err = l.Remove(ctx, stored, AbortRecord{ID: "abort-1", StepID: "s1", At: at, Actor: "test"})
			l.writeFile = store.WriteFileAtomic
			if !errors.Is(err, injected) || !strings.Contains(err.Error(), tc.says) || !strings.Contains(err.Error(), "abort-1") {
				t.Fatalf("Remove over a failing ledger write: %v, want the write's error saying the ledger %s the entry and naming the record", err, tc.says)
			}
			recs, err := l.AbortRecords(ctx)
			if err != nil || len(recs) != 1 || recs[0].ID != "abort-1" || recs[0].Removed.Revision != stored.Revision {
				t.Fatalf("abort records after the failed write = %+v (%v), want abort-1 holding revision %d: a written record is never taken back", recs, err, stored.Revision)
			}
			cur, present, err := l.Entry(ctx, "s1")
			if err != nil || present == tc.renamed {
				t.Fatalf("entry present after the failed write = %v (%v), want %v", present, err, !tc.renamed)
			}
			if present {
				if _, err := l.Remove(ctx, cur, AbortRecord{ID: "abort-2", StepID: "s1", At: at.Add(time.Hour), Actor: "test"}); err != nil {
					t.Fatalf("the next abort of the standing entry: %v", err)
				}
				if recs, err := l.AbortRecords(ctx); err != nil || len(recs) != 2 {
					t.Fatalf("abort records after the next abort = %+v (%v), want both", recs, err)
				}
			}
			again, err := l.Swap(ctx, Entry{}, Entry{StepID: "s1", State: StateCensused, Census: &CensusRecord{Fingerprint: "fp-1"}})
			if err != nil || again.Revision != stored.Revision+1 {
				t.Fatalf("a census after the abort: revision %d (%v), want %d, one past the revision the record keeps", again.Revision, err, stored.Revision+1)
			}
		})
	}
}
