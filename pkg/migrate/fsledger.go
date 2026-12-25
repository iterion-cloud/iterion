package migrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// FSLedgerFile is the ledger's file name under a filesystem store root.
const FSLedgerFile = "schema_migrations.json"

// FSAbortsFile is the file of the ledger's abort records (AbortRecord),
// beside the ledger file: a file of its own, so a binary that rewrites the
// ledger without knowing aborts never drops one, and no ledger reader counts
// one as an entry.
const FSAbortsFile = "schema_migration_aborts.json"

// fsLedgerFormat is the on-disk format this binary writes and reads.
const fsLedgerFormat = 1

// fsLedgerLockWait bounds the wait for the cross-process lock. A swap
// holds it for one read and one atomic write.
const fsLedgerLockWait = 10 * time.Second

// FSLedger is the filesystem twin of the ledger: one JSON file under the
// store root, its abort records in a second one beside it (FSAbortsFile).
// Every swap re-reads the file under the cross-process lock and replaces it
// by an atomic rename, so a reader sees the whole old file or the whole new
// one and a killed writer leaves the old one.
type FSLedger struct {
	path   string
	aborts string
	mu     sync.Mutex
}

var (
	_ Ledger          = (*FSLedger)(nil)
	_ Remover         = (*FSLedger)(nil)
	_ ExclusiveLedger = (*FSLedger)(nil)
	_ CommittedReader = (*FSLedger)(nil)
)

// NewFSLedger returns the ledger of the store rooted at root.
func NewFSLedger(root string) *FSLedger {
	return &FSLedger{path: filepath.Join(root, FSLedgerFile), aborts: filepath.Join(root, FSAbortsFile)}
}

// Path is the ledger file's path.
func (l *FSLedger) Path() string { return l.path }

type fsLedgerDoc struct {
	Format  int     `json:"format"`
	Entries []Entry `json:"entries"`
}

// Entries implements Ledger. It reads without the lock: writes are atomic
// renames, so the file read is always a whole one.
func (l *FSLedger) Entries(_ context.Context) ([]Entry, error) {
	doc, err := l.read()
	if err != nil {
		return nil, err
	}
	return doc.Entries, nil
}

// Entry implements Ledger.
func (l *FSLedger) Entry(_ context.Context, stepID string) (Entry, bool, error) {
	doc, err := l.read()
	if err != nil {
		return Entry{}, false, err
	}
	for _, e := range doc.Entries {
		if e.StepID == stepID {
			return e, true, nil
		}
	}
	return Entry{}, false, nil
}

// CommittedEntry implements CommittedReader: the file is the only copy of
// the ledger, so what Entry reads is committed.
func (l *FSLedger) CommittedEntry(ctx context.Context, stepID string) (Entry, bool, error) {
	return l.Entry(ctx, stepID)
}

// Swap implements Ledger.
func (l *FSLedger) Swap(ctx context.Context, prev, next Entry) (Entry, error) {
	if err := CheckSwap(prev, next); err != nil {
		return Entry{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	lock, err := l.lock(ctx)
	if err != nil {
		return Entry{}, err
	}
	defer func() { _ = lock.Unlock() }()
	return l.swapLocked(prev, next)
}

// swapLocked is Swap's compare-and-swap, its caller holding the lock.
func (l *FSLedger) swapLocked(prev, next Entry) (Entry, error) {
	doc, err := l.read()
	if err != nil {
		return Entry{}, err
	}
	i := slices.IndexFunc(doc.Entries, func(e Entry) bool { return e.StepID == next.StepID })
	switch {
	case prev.Revision == 0 && i >= 0:
		return Entry{}, fmt.Errorf("%w: %s already recorded at revision %d", ErrLedgerConflict, next.StepID, doc.Entries[i].Revision)
	case prev.Revision > 0 && i < 0:
		return Entry{}, fmt.Errorf("%w: %s is no longer recorded", ErrLedgerConflict, next.StepID)
	case prev.Revision > 0 && !Matches(doc.Entries[i], prev):
		s := doc.Entries[i]
		return Entry{}, fmt.Errorf("%w: %s is at revision %d state %s, expected revision %d state %s",
			ErrLedgerConflict, next.StepID, s.Revision, s.State, prev.Revision, prev.State)
	}
	stored := next.Clone()
	stored.Revision = prev.Revision + 1
	if stored.ClaimsFirstApply() && prev.FirstApplyAt().IsZero() {
		stored.History[len(stored.History)-1].At = time.Now().UTC().Truncate(time.Millisecond)
	}
	if i >= 0 {
		// An observer can install this time without moving the runner's
		// revision. Always preserve that value from the locked file.
		if a := doc.Entries[i].Activation; a != nil {
			stored.Activation = &Activation{At: a.At}
			if a.At.IsZero() && stored.Apply != nil && !stored.Apply.ClaimAcknowledgedAt.IsZero() {
				stored.Activation.At = time.Now().UTC().Truncate(time.Millisecond)
			}
		}
		doc.Entries[i] = stored
	} else {
		doc.Entries = append(doc.Entries, stored)
	}
	slices.SortFunc(doc.Entries, func(a, b Entry) int { return strings.Compare(a.StepID, b.StepID) })
	if err := l.write(doc); err != nil {
		return Entry{}, err
	}
	return stored.Clone(), nil
}

// Remove implements Remover. Under the cross-process lock it re-reads the
// file and refuses an entry that is not prev; it then writes rec, with the
// entry it removes, to the abort file (FSAbortsFile), and only then the
// ledger without the entry, each by an atomic rename. A ledger write that
// fails restores the abort file. A process killed between the two renames
// leaves a record of an abort whose entry still stands, which the next abort
// of that entry follows with its own record: an entry is never removed
// without its record.
func (l *FSLedger) Remove(ctx context.Context, prev Entry, rec AbortRecord) (AbortRecord, error) {
	if err := CheckRemove(prev, rec); err != nil {
		return AbortRecord{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	lock, err := l.lock(ctx)
	if err != nil {
		return AbortRecord{}, err
	}
	defer func() { _ = lock.Unlock() }()

	doc, err := l.read()
	if err != nil {
		return AbortRecord{}, err
	}
	i := slices.IndexFunc(doc.Entries, func(e Entry) bool { return e.StepID == prev.StepID })
	switch {
	case i < 0:
		return AbortRecord{}, fmt.Errorf("%w: %s is no longer recorded", ErrLedgerConflict, prev.StepID)
	case !Matches(doc.Entries[i], prev):
		s := doc.Entries[i]
		return AbortRecord{}, fmt.Errorf("%w: %s is at revision %d state %s, expected revision %d state %s",
			ErrLedgerConflict, prev.StepID, s.Revision, s.State, prev.Revision, prev.State)
	}
	aborts, err := l.readAborts()
	if err != nil {
		return AbortRecord{}, err
	}
	rec.Removed = doc.Entries[i].Clone()
	recorded := fsAbortsDoc{Aborts: append(slices.Clone(aborts.Aborts), rec)}
	if err := l.writeAborts(recorded); err != nil {
		return AbortRecord{}, err
	}
	doc.Entries = slices.Delete(doc.Entries, i, i+1)
	if err := l.write(doc); err != nil {
		if rerr := l.writeAborts(aborts); rerr != nil {
			return AbortRecord{}, errors.Join(err, fmt.Errorf("migrate: ledger %s: restoring %s failed, so it records abort %s of an entry that still stands: %w", l.path, l.aborts, rec.ID, rerr))
		}
		return AbortRecord{}, err
	}
	return rec, nil
}

// AbortRecords implements Remover. It reads without the lock: writes are
// atomic renames.
func (l *FSLedger) AbortRecords(context.Context) ([]AbortRecord, error) {
	doc, err := l.readAborts()
	if err != nil {
		return nil, err
	}
	out := slices.Clone(doc.Aborts)
	slices.SortStableFunc(out, func(a, b AbortRecord) int {
		if c := a.At.Compare(b.At); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

// Exclusive implements ExclusiveLedger: fn runs holding the ledger's
// cross-process lock, taken once; held reads the ledger and swaps it without
// taking the lock again. Every other swap of the ledger, from this process or
// another, waits for fn to return (fsLedgerLockWait at most), and so does a
// reader that takes the lock to read under it.
func (l *FSLedger) Exclusive(ctx context.Context, fn func(held Ledger) error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	lock, err := l.lock(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	held := &heldFSLedger{l: l}
	defer held.ended.Store(true)
	return fn(held)
}

// heldFSLedger is the view of an FSLedger inside its Exclusive section.
type heldFSLedger struct {
	l     *FSLedger
	ended atomic.Bool
}

func (h *heldFSLedger) Entries(ctx context.Context) ([]Entry, error) { return h.l.Entries(ctx) }

func (h *heldFSLedger) Entry(ctx context.Context, stepID string) (Entry, bool, error) {
	return h.l.Entry(ctx, stepID)
}

// CommittedEntry implements CommittedReader, as FSLedger does.
func (h *heldFSLedger) CommittedEntry(ctx context.Context, stepID string) (Entry, bool, error) {
	return h.l.Entry(ctx, stepID)
}

func (h *heldFSLedger) Swap(_ context.Context, prev, next Entry) (Entry, error) {
	if h.ended.Load() {
		return Entry{}, fmt.Errorf("migrate: ledger %s: swap of %s through a section that has ended", h.l.path, next.StepID)
	}
	if err := CheckSwap(prev, next); err != nil {
		return Entry{}, err
	}
	return h.l.swapLocked(prev, next)
}

// ObserveActivation fixes the activation on the file clock. The file is
// the committed copy and a racing acknowledgement holds the same lock.
func (l *FSLedger) ObserveActivation(ctx context.Context, e Entry) (time.Time, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	lock, err := l.lock(ctx)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = lock.Unlock() }()
	doc, err := l.read()
	if err != nil {
		return time.Time{}, err
	}
	for _, current := range doc.Entries {
		if current.StepID != e.StepID || current.Activation == nil || current.Apply == nil ||
			e.FirstApplyAt().IsZero() || !e.FirstApplyAt().Equal(current.FirstApplyAt()) {
			continue
		}
		if current.Activation.At.IsZero() {
			current.Activation.At = time.Now().UTC().Truncate(time.Millisecond)
			if err := l.write(doc); err != nil {
				return time.Time{}, err
			}
		}
		return current.Activation.At, nil
	}
	return time.Time{}, fmt.Errorf("%w: no matching activation claim for %s", ErrLedgerConflict, e.StepID)
}

func (l *FSLedger) write(doc fsLedgerDoc) error {
	doc.Format = fsLedgerFormat
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("migrate: encode ledger %s: %w", l.path, err)
	}
	if err := store.WriteFileAtomic(l.path, append(b, '\n'), 0o600); err != nil {
		return fmt.Errorf("migrate: write ledger %s: %w", l.path, err)
	}
	return nil
}

func (l *FSLedger) read() (fsLedgerDoc, error) {
	b, err := os.ReadFile(l.path)
	if errors.Is(err, fs.ErrNotExist) {
		return fsLedgerDoc{Format: fsLedgerFormat}, nil
	}
	if err != nil {
		return fsLedgerDoc{}, fmt.Errorf("migrate: read ledger %s: %w", l.path, err)
	}
	var doc fsLedgerDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		return fsLedgerDoc{}, fmt.Errorf("migrate: decode ledger %s: %w", l.path, err)
	}
	if doc.Format != fsLedgerFormat {
		return fsLedgerDoc{}, fmt.Errorf("migrate: ledger %s is format %d, this binary reads format %d", l.path, doc.Format, fsLedgerFormat)
	}
	return doc, nil
}

// fsAbortsDoc is the abort file's content: its records in the order written.
type fsAbortsDoc struct {
	Format int           `json:"format"`
	Aborts []AbortRecord `json:"aborts"`
}

func (l *FSLedger) writeAborts(doc fsAbortsDoc) error {
	doc.Format = fsLedgerFormat
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("migrate: encode abort records %s: %w", l.aborts, err)
	}
	if err := store.WriteFileAtomic(l.aborts, append(b, '\n'), 0o600); err != nil {
		return fmt.Errorf("migrate: write abort records %s: %w", l.aborts, err)
	}
	return nil
}

func (l *FSLedger) readAborts() (fsAbortsDoc, error) {
	b, err := os.ReadFile(l.aborts)
	if errors.Is(err, fs.ErrNotExist) {
		return fsAbortsDoc{Format: fsLedgerFormat}, nil
	}
	if err != nil {
		return fsAbortsDoc{}, fmt.Errorf("migrate: read abort records %s: %w", l.aborts, err)
	}
	var doc fsAbortsDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		return fsAbortsDoc{}, fmt.Errorf("migrate: decode abort records %s: %w", l.aborts, err)
	}
	if doc.Format != fsLedgerFormat {
		return fsAbortsDoc{}, fmt.Errorf("migrate: abort records %s are format %d, this binary reads format %d", l.aborts, doc.Format, fsLedgerFormat)
	}
	return doc, nil
}

func (l *FSLedger) lock(ctx context.Context) (store.RunLock, error) {
	deadline := time.Now().Add(fsLedgerLockWait)
	for {
		lk, err := store.AcquireFileLock(l.path+".lock", "migration ledger")
		if err == nil {
			return lk, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("migrate: ledger %s: lock still held after %s: %w", l.path, fsLedgerLockWait, err)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("migrate: ledger %s: waiting for the lock: %w", l.path, ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}
