package storetest

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// LockCountingStore is the filesystem store, counting the header observations
// the read door made through its own ObserveRunDataHeader: the observation
// that takes the run's write lock on this store. A read made with
// store.LockFreeObservation goes through the store's listing observation
// instead and counts none.
type LockCountingStore struct {
	*store.FilesystemRunStore
	// Locked is the number of header observations made through the write
	// lock.
	Locked int
}

// NewLockCountingStore returns the witness over st.
func NewLockCountingStore(st *store.FilesystemRunStore) *LockCountingStore {
	return &LockCountingStore{FilesystemRunStore: st}
}

// ObserveRunDataHeader counts the observation, then answers the store's.
func (s *LockCountingStore) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	s.Locked++
	return s.FilesystemRunStore.ObserveRunDataHeader(ctx, id)
}

// RunWriteLocks returns the names of the run write lock files the store at
// root holds, sorted, and none when the store holds no lock directory.
func RunWriteLocks(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, ".run-write-locks"))
	if err != nil {
		if !os.IsNotExist(err) {
			t.Fatalf("read the run write locks of %s: %v", root, err)
		}
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names
}

// RequireNoRunWriteLocks fails unless the store at root holds no run write
// lock file. On the filesystem store the read door's default observation takes
// the run's write lock and leaves its file under .run-write-locks, even for a
// run the store never held; a read made with store.LockFreeObservation leaves
// none.
func RequireNoRunWriteLocks(t *testing.T, root string) {
	t.Helper()
	if locks := RunWriteLocks(t, root); len(locks) != 0 {
		t.Fatalf("the read left run write lock files behind it (%v), want none", locks)
	}
}

// MakeUnwritable makes every directory and file under root read-only for this
// process (a store on a read-only mount, another user's store), and restores
// the mode each had when t ends. The test skips under root: root writes
// through a read-only mode.
func MakeUnwritable(t *testing.T, root string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root writes through a read-only mode; the unwritable store needs another user")
	}
	type entry struct {
		path string
		mode os.FileMode
	}
	var seen []entry
	restore := func() {
		for _, e := range seen {
			if err := os.Chmod(e.path, e.mode); err != nil {
				t.Errorf("restore the mode of %s: %v", e.path, err)
			}
		}
	}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		seen = append(seen, entry{p, info.Mode().Perm()})
		if d.IsDir() {
			return os.Chmod(p, 0o555)
		}
		return os.Chmod(p, 0o444)
	})
	if err != nil {
		restore()
		t.Fatalf("make %s unwritable: %v", root, err)
	}
	t.Cleanup(restore)
}
