package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// RunLock represents an exclusive advisory lock on a run directory.
// The lock prevents concurrent processes from modifying the same run.
type RunLock interface {
	// Unlock releases the lock. Must be called when done.
	Unlock() error
}

// ErrFileLockBusy distinguishes contention from a failed lock probe.
// Only contention is evidence that another process holds the lock.
var ErrFileLockBusy = errors.New("is locked by another process")

type runLockProbeKey struct{}

// LockRunForProbe takes the normal run lock for a liveness check on an
// externally supplied ID. The filesystem store must not create a missing
// run directory here. Pass the probe through LockRun so store wrappers and
// distributed lock providers retain their normal exclusion semantics.
// As with LockRun, a free lock alone says nothing about the run record.
func LockRunForProbe(ctx context.Context, s RunStore, runID string) (RunLock, error) {
	return s.LockRun(context.WithValue(ctx, runLockProbeKey{}, true), runID)
}

// LockRun acquires an exclusive file-based lock for the given run.
// On Unix, it uses flock(2) which is automatically released on process crash.
// On Windows, it uses LockFileEx, released the same way.
//
// The lock is advisory: it protects against concurrent iterion processes
// sharing the same store directory. It does not replace the internal
// sync.Mutex which handles intra-process concurrency.
//
// Limitations: does not work over NFS (flock is local-only on Linux).
func (s *FilesystemRunStore) LockRun(ctx context.Context, runID string) (RunLock, error) {
	if err := sanitizePathComponent("run ID", runID); err != nil {
		return nil, err
	}
	dir := s.runDir(runID)
	label := fmt.Sprintf("run %s", runID)
	if ctx != nil && ctx.Value(runLockProbeKey{}) == true {
		// Open directly. A stat followed by MkdirAll could recreate a
		// run removed between the two calls.
		return lockFileInExistingDir(filepath.Join(dir, ".lock"), label)
	}
	return lockRun(dir, label)
}

func lockRun(runDir, label string) (RunLock, error) {
	return lockFile(filepath.Join(runDir, ".lock"), label)
}

func lockFile(path, label string) (RunLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), dirPerm); err != nil {
		return nil, fmt.Errorf("store: mkdir for lock: %w", err)
	}
	return lockFileInExistingDir(path, label)
}

// AcquireFileLock returns an exclusive lock pinned to a specific file
// path. It is the directory-agnostic surface of the same flock /
// LockFileEx primitive that backs LockRun, exposed so consumers outside
// pkg/store (typically the dispatcher's process-level lock on the
// workspace root) can reuse the implementation instead of reinventing
// it cross-platform.
//
// The lock is non-blocking — if another process already holds the
// file, AcquireFileLock returns an error rather than waiting. The OS
// releases the lock automatically when the holding process exits.
func AcquireFileLock(path, label string) (RunLock, error) {
	return lockFile(path, label)
}

// acquireFileLockRetry is the short-critical-section variant of
// AcquireFileLock: instead of failing on contention it retries until
// timeout. Used where the protected section is a few milliseconds
// (an interaction check-and-set) and the correct behaviour under
// contention is to wait for the other writer, not to error.
//
// A lock file whose name the file system refuses (lockNameRefused: too long,
// or a character the platform forbids in a name) is refused again on every
// attempt, so it is not retried: the refusal comes back at once, wrapped as
// ErrInvalidRunID. The run write lock, its one caller, names the file by the
// run ID (acquireRunWriteLock): no run is stored under a name no file holds.
func acquireFileLockRetry(path, label string, timeout time.Duration) (RunLock, error) {
	deadline := time.Now().Add(timeout)
	for {
		l, err := lockFile(path, label)
		if err == nil {
			return l, nil
		}
		if lockNameRefused(err) {
			return nil, fmt.Errorf("store: %s: the file system refuses the lock file's name: %w: %w", label, err, ErrInvalidRunID)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("store: %s: lock contention persisted for %s: %w", label, timeout, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
