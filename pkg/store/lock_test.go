package store

import (
	"context"
	"errors"
	"os"
	"testing"
)

func TestLockRunForProbe(t *testing.T) {
	s := tmpStore(t)
	wrapped := struct{ RunStore }{s}
	ctx := t.Context()
	if lock, err := LockRunForProbe(ctx, wrapped, "foreign"); err == nil {
		_ = lock.Unlock()
		t.Fatal("probe locked a missing run directory")
	}
	if _, err := os.Stat(s.runDir("foreign")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("probe left a run shell: %v", err)
	}
	if _, err := LockRunForProbe(ctx, wrapped, "../invalid"); !errors.Is(err, ErrInvalidRunID) {
		t.Fatalf("want invalid ID, got %v", err)
	}

	// A run created without a lock must still be probeable.
	if _, err := s.CreateRun(ctx, "known", "wf", nil); err != nil {
		t.Fatal(err)
	}
	probe, err := LockRunForProbe(ctx, wrapped, "known")
	if err != nil {
		t.Fatal(err)
	}
	if other, err := s.LockRun(ctx, "known"); err == nil {
		_ = other.Unlock()
		t.Error("probe did not exclude a regular lock")
	}
	if err := probe.Unlock(); err != nil {
		t.Fatal(err)
	}

	// Birth still needs to lock an ID before its record exists.
	owner, err := s.LockRun(ctx, "new")
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Unlock()
	if other, err := LockRunForProbe(ctx, wrapped, "new"); err == nil {
		_ = other.Unlock()
		t.Fatal("probe acquired a held lock")
	}
}

func TestLockAndUnlock(t *testing.T) {
	s := tmpStore(t)
	s.CreateRun(context.Background(), "run-lock", "wf", nil)

	lock, err := s.LockRun(context.Background(), "run-lock")
	if err != nil {
		t.Fatalf("LockRun: %v", err)
	}

	if err := lock.Unlock(); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
}

func TestLockBlocksConcurrent(t *testing.T) {
	s := tmpStore(t)
	s.CreateRun(context.Background(), "run-block", "wf", nil)

	// Acquire the first lock.
	lock1, err := s.LockRun(context.Background(), "run-block")
	if err != nil {
		t.Fatalf("LockRun 1: %v", err)
	}
	defer lock1.Unlock()

	// Second lock attempt should fail (non-blocking on Unix, exclusive on Windows).
	_, err = s.LockRun(context.Background(), "run-block")
	if err == nil {
		t.Fatal("expected error for concurrent lock, got nil")
	}
}

func TestLockReleasedAfterUnlock(t *testing.T) {
	s := tmpStore(t)
	s.CreateRun(context.Background(), "run-relock", "wf", nil)

	// Acquire and release.
	lock1, err := s.LockRun(context.Background(), "run-relock")
	if err != nil {
		t.Fatalf("LockRun 1: %v", err)
	}
	if err := lock1.Unlock(); err != nil {
		t.Fatalf("Unlock 1: %v", err)
	}

	// Should be able to re-acquire.
	lock2, err := s.LockRun(context.Background(), "run-relock")
	if err != nil {
		t.Fatalf("LockRun 2 after unlock: %v", err)
	}
	defer lock2.Unlock()
}

func TestLockRejectsPathTraversal(t *testing.T) {
	s := tmpStore(t)
	_, err := s.LockRun(context.Background(), "../../../etc")
	if err == nil {
		t.Fatal("expected error for path traversal")
	}
}
