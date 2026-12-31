//go:build windows

package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// TestAcquireFileLockRetryDoesNotRetryANameWindowsRefuses: a run ID the
// sanitizer accepts but Windows refuses as a file name — a reserved
// character — names a lock file Windows refuses on every attempt
// (ERROR_INVALID_NAME): the run write lock answers it at once as
// ErrInvalidRunID, never after retrying it for its timeout, and so does a
// read under it.
func TestAcquireFileLockRetryDoesNotRetryANameWindowsRefuses(t *testing.T) {
	for _, id := range []string{"a*b", "a?b", "a<b", "a|b", `a"b`} {
		start := time.Now()
		lock, err := acquireFileLockRetry(filepath.Join(t.TempDir(), id), "a refused name", 5*time.Second)
		if lock != nil {
			_ = lock.Unlock()
			t.Fatalf("a lock file named %q was locked", id)
		}
		if elapsed := time.Since(start); elapsed > invalidIDDeadline {
			t.Fatalf("acquireFileLockRetry on %q answered after %s: %v", id, elapsed, err)
		}
		if !errors.Is(err, ErrInvalidRunID) || !lockNameRefused(err) {
			t.Fatalf("acquireFileLockRetry on %q = %v, want Windows's name refusal wrapped as %v", id, err, ErrInvalidRunID)
		}
		s := tmpStore(t)
		start = time.Now()
		if _, err := s.LoadEventsRange(context.Background(), id, 0, 0, 10); !errors.Is(err, ErrInvalidRunID) || time.Since(start) > invalidIDDeadline {
			t.Fatalf("LoadEventsRange(%q) = %v after %s, want %v at once", id, err, time.Since(start), ErrInvalidRunID)
		}
	}
}
