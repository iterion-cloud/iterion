package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// readLockFree reads id through the door with LockFreeObservation and fails
// unless the run is answered well under the write lock's 10 s retry.
func readLockFree(t *testing.T, s RunStore, id string) (*Run, error) {
	t.Helper()
	start := time.Now()
	bound, run, err := ObserveRun(t.Context(), s, id, LockFreeObservation())
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("ObserveRun(%s, LockFreeObservation) answered after %s: the read waited on the run's write lock", id, elapsed)
	}
	if err == nil && (run == nil || run.ID != id || bound == nil) {
		t.Fatalf("ObserveRun(%s, LockFreeObservation) = (%v, %+v), want the run and the context bound to it", id, bound != nil, run)
	}
	return run, err
}

// TestLockFreeObservationTakesNoRunWriteLock: with LockFreeObservation the
// door's header observation takes no run write lock on the filesystem store.
// A writer holding the run's lock and a store this process cannot write both
// answer at once, where the default observation waits up to 10 s, and the
// read of an absent ID leaves no lock file behind.
func TestLockFreeObservationTakesNoRunWriteLock(t *testing.T) {
	t.Parallel()
	t.Run("held by a writer", func(t *testing.T) {
		t.Parallel()
		s, _ := observeRunFixture(t, "a", LegacyValueFormat)
		held, err := s.acquireRunWriteLock("a")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = held.Unlock() }()
		if _, err := readLockFree(t, s, "a"); err != nil {
			t.Fatal(err)
		}
		// The fixture holds the lock the option spares: the default
		// observation does not answer under it.
		answered := make(chan error, 1)
		go func() {
			_, _, err := ObserveRun(context.Background(), s, "a")
			answered <- err
		}()
		select {
		case err := <-answered:
			t.Fatalf("fixture: the default observation answered %v under the lock this test holds", err)
		case <-time.After(1500 * time.Millisecond):
		}
		if err := held.Unlock(); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-answered:
			if err != nil {
				t.Fatalf("the default observation answered %v once the lock was released", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the default observation never answered once the lock was released")
		}
	})
	t.Run("store this process cannot write", func(t *testing.T) {
		t.Parallel()
		if os.Geteuid() == 0 {
			t.Skip("root writes through a read-only mode; the unwritable store needs another user")
		}
		s, root := listingLockFixture(t)
		moveRunWriteLocks(t, root)
		if err := os.Chmod(root, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Chmod(root, 0o755); err != nil {
				t.Errorf("restore the store's mode for its cleanup: %v", err)
			}
		})
		if _, err := readLockFree(t, s, "child-a"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("an absent ID", func(t *testing.T) {
		t.Parallel()
		s, err := New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := readLockFree(t, s, "never-born"); !errors.Is(err, ErrRunNotFound) {
			t.Fatalf("ObserveRun of a run the store never held = %v, want ErrRunNotFound", err)
		}
		if _, err := os.Stat(filepath.Join(s.Root(), ".run-write-locks")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the read left lock files behind it (.run-write-locks: %v), want none", err)
		}
	})
}

// loadCounting counts the record loads the door makes through a filesystem
// store, whose listing observation it keeps.
type loadCounting struct {
	*FilesystemRunStore
	loads int
}

func (s *loadCounting) LoadRun(ctx context.Context, id string) (*Run, error) {
	s.loads++
	return s.FilesystemRunStore.LoadRun(ctx, id)
}

// TestLockFreeObservationAnswersWhatTheDoorAnswers: the refusal classes are
// the door's. An absent run is ErrRunNotFound, a deleted run and a run whose
// deletion marker sits beside its record are ErrRunDeleted. Each is the
// observation's own verdict: no record is loaded for it, not even bare.
func TestLockFreeObservationAnswersWhatTheDoorAnswers(t *testing.T) {
	t.Parallel()
	fs, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &loadCounting{FilesystemRunStore: fs}
	ctx := t.Context()
	for _, id := range []string{"deleted", "deleting"} {
		if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DeleteRun(ctx, "deleted"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.runDir("deleting"), deletionMarkerName), nil, filePerm); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadRun(ctx, "deleting"); err != nil {
		t.Fatalf("fixture: a bare LoadRun of a record beside its deletion marker = %v, want the record", err)
	}
	for _, c := range []struct {
		id   string
		want error
	}{{"absent", ErrRunNotFound}, {"deleted", ErrRunDeleted}, {"deleting", ErrRunDeleted}} {
		loads := s.loads
		run, err := readLockFree(t, s, c.id)
		if !errors.Is(err, c.want) || run != nil {
			t.Errorf("ObserveRun(%s, LockFreeObservation) served a record %v, error %v; want %v", c.id, run != nil, err, c.want)
		}
		if n := s.loads - loads; n != 0 {
			t.Errorf("ObserveRun(%s, LockFreeObservation) loaded the record %d time(s), want none: the observation's %v answers", c.id, n, c.want)
		}
	}
}

// rebornAfterListingHeader bears the run again under its ID right after its
// header was observed without the lock, and counts the observations made
// through the lock.
type rebornAfterListingHeader struct {
	*FilesystemRunStore
	t         *testing.T
	id        string
	successor string
	locked    int
}

func (s *rebornAfterListingHeader) observeRunListingHeader(ctx context.Context, id string) (RunDataHeader, error) {
	h, err := s.FilesystemRunStore.observeRunListingHeader(ctx, id)
	if err == nil && id == s.id {
		s.successor = bornAgain(s.t, s.FilesystemRunStore, id)
	}
	return h, err
}

func (s *rebornAfterListingHeader) ObserveRunDataHeader(ctx context.Context, id string) (RunDataHeader, error) {
	s.locked++
	return s.FilesystemRunStore.ObserveRunDataHeader(ctx, id)
}

// TestLockFreeObservationRefusesASuccessorBornAfterItsHeader: the run is born
// again under its ID between the header observed without the lock and the
// load. The load under the binding refuses the successor and no record of it
// reaches the reader, as through the default observation.
func TestLockFreeObservationRefusesASuccessorBornAfterItsHeader(t *testing.T) {
	t.Parallel()
	fs, created := observeRunFixture(t, "a", LegacyValueFormat)
	s := &rebornAfterListingHeader{FilesystemRunStore: fs, t: t, id: "a"}
	bound, run, err := ObserveRun(t.Context(), s, "a", LockFreeObservation())
	if s.successor == "" {
		t.Fatalf("the header was not observed through the listing observation: no rebirth was made (the door observed through the lock %d time(s))", s.locked)
	}
	if s.successor == created.BirthID {
		t.Fatalf("fixture: the successor %q is the birth %q", s.successor, created.BirthID)
	}
	if !errors.Is(err, ErrRunDataIdentityChanged) || bound != nil || run != nil {
		t.Fatalf("ObserveRun of a born again between its header and its load = (%v, %+v, %v), want ErrRunDataIdentityChanged and no run", bound, run, err)
	}
}

// headerOnlyStore is a store without the listing observation: its header is
// observed through ObserveRunDataHeader alone, which it counts.
type headerOnlyStore struct {
	RunStore
	observed int
}

func (s *headerOnlyStore) ObserveRunDataHeader(ctx context.Context, id string) (RunDataHeader, error) {
	s.observed++
	return ObserveRunDataHeader(ctx, s.RunStore, id)
}

// TestLockFreeObservationOnAStoreWithoutTheListingObservation: a store that
// has no listing observation observes the header as it does without the
// option, and the read is answered.
func TestLockFreeObservationOnAStoreWithoutTheListingObservation(t *testing.T) {
	t.Parallel()
	fs, created := observeRunFixture(t, "a", LegacyValueFormat)
	s := &headerOnlyStore{RunStore: fs}
	run, err := readLockFree(t, s, "a")
	if err != nil {
		t.Fatal(err)
	}
	if run.BirthID != created.BirthID || s.observed != 1 {
		t.Fatalf("the read answered birth %q (want %q) after %d locked observation(s), want 1", run.BirthID, created.BirthID, s.observed)
	}
}
