//go:build windows

package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// lockedByAnotherProcess is the refusal lockFile and lockFileShareDelete
// return for a lock someone else holds.
const lockedByAnotherProcess = "is locked by another process"

// The share-delete opener takes the writers' lock through a handle that
// shares delete: while it is held, an open of the lock file for DELETE is
// granted, and gofrs' lockFile, the stream reader and the opener itself are
// refused on the same path; once it is released all three succeed, and a
// second Unlock returns nil.
func TestLockFileShareDelete_ConflictsWithEveryWriterAndSharesDelete(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "run", ".lock")
	held, err := lockFileShareDelete(lockPath, "run")
	if err != nil {
		t.Fatalf("lockFileShareDelete on a fresh directory = %v, want the lock", err)
	}
	defer held.Unlock()

	// An open for DELETE, the access a rename or a removal of the file asks
	// for, is granted only by a held handle that shares delete.
	name, err := windows.UTF16PtrFromString(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	deleter, err := windows.CreateFile(name, windows.DELETE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Errorf("open the held lock file for DELETE = %v, want a handle", err)
	} else if err := windows.CloseHandle(deleter); err != nil {
		t.Fatal(err)
	}

	if l, err := lockFile(lockPath, "run"); err == nil {
		_ = l.Unlock()
		t.Errorf("lockFile on the held lock file = nil, want refused")
	} else if !strings.Contains(err.Error(), lockedByAnotherProcess) {
		t.Errorf("lockFile on the held lock file = %v, want %q", err, lockedByAnotherProcess)
	}
	if l, outcome, err := tryStreamReadLock(lockPath, "run"); outcome != streamReadLockBusy {
		if l != nil {
			_ = l.Unlock()
		}
		t.Errorf("tryStreamReadLock on the held lock file = (outcome %d, %v), want busy (%d)", outcome, err, streamReadLockBusy)
	}
	if l, err := lockFileShareDelete(lockPath, "run"); err == nil {
		_ = l.Unlock()
		t.Errorf("lockFileShareDelete on the held lock file = nil, want refused")
	} else if !strings.Contains(err.Error(), lockedByAnotherProcess) {
		t.Errorf("lockFileShareDelete on the held lock file = %v, want %q", err, lockedByAnotherProcess)
	}

	if err := held.Unlock(); err != nil {
		t.Fatalf("Unlock = %v, want nil", err)
	}

	if l, err := lockFile(lockPath, "run"); err != nil {
		t.Errorf("lockFile on the released lock file = %v, want the lock", err)
	} else if err := l.Unlock(); err != nil {
		t.Errorf("lockFile's Unlock = %v, want nil", err)
	}
	if l, outcome, err := tryStreamReadLock(lockPath, "run"); outcome != streamReadLockOwned {
		t.Errorf("tryStreamReadLock on the released lock file = (outcome %d, %v), want owned (%d)", outcome, err, streamReadLockOwned)
	} else if err := l.Unlock(); err != nil {
		t.Errorf("the stream read lock's Unlock = %v, want nil", err)
	}
	if l, err := lockFileShareDelete(lockPath, "run"); err != nil {
		t.Errorf("lockFileShareDelete on the released lock file = %v, want the lock", err)
	} else if err := l.Unlock(); err != nil {
		t.Errorf("lockFileShareDelete's Unlock = %v, want nil", err)
	}

	if err := held.Unlock(); err != nil {
		t.Errorf("a second Unlock = %v, want nil", err)
	}
}

// Facts the stage relocation of a run birth depends on, logged and not
// asserted: whether a stage holding the gofrs lock (lockRun, as BeginRunBirth
// holds it) can be renamed, whether a stage holding a lock file through the
// share-delete opener can be renamed and its lock then refuses lockFile on the
// final name, and whether a lock file held through the opener can be removed.
// Microsoft's FILE_RENAME_INFORMATION reference says a directory cannot be
// renamed while a file inside it has open handles, and names no exception for
// a handle that shares delete. `go test -v -run
// TestLockFileShareDelete_ObservesTheStageRelocationFacts ./pkg/store/` on
// Windows prints what the platform does.
func TestLockFileShareDelete_ObservesTheStageRelocationFacts(t *testing.T) {
	base := t.TempDir()
	t.Run("rename of a stage holding the gofrs lock", func(t *testing.T) {
		stage, final := filepath.Join(base, "gofrs-stage"), filepath.Join(base, "gofrs-final")
		held, err := lockRun(stage, "gofrs stage")
		if err != nil {
			t.Fatal(err)
		}
		renameErr := renameNoReplace(stage, final)
		t.Logf("OBSERVATION renameNoReplace of a stage holding the gofrs lock: %v", renameErr)
		if err := held.Unlock(); err != nil {
			t.Fatalf("gofrs Unlock = %v, want nil", err)
		}
	})
	t.Run("rename of a stage holding the share-delete lock", func(t *testing.T) {
		stage, final := filepath.Join(base, "opener-stage"), filepath.Join(base, "opener-final")
		held, err := lockFileShareDelete(filepath.Join(stage, ".lock"), "opener stage")
		if err != nil {
			t.Fatal(err)
		}
		renameErr := renameNoReplace(stage, final)
		t.Logf("OBSERVATION renameNoReplace of a stage holding the share-delete lock: %v", renameErr)
		if renameErr == nil {
			l, lockErr := lockFile(filepath.Join(final, ".lock"), "opener final")
			t.Logf("OBSERVATION lockFile on the renamed lock file while the share-delete lock is held: %v", lockErr)
			if lockErr == nil {
				if err := l.Unlock(); err != nil {
					t.Fatalf("gofrs Unlock = %v, want nil", err)
				}
			}
		}
		if err := held.Unlock(); err != nil {
			t.Fatalf("share-delete Unlock = %v, want nil", err)
		}
	})
	t.Run("removal of a lock file held through the opener", func(t *testing.T) {
		path := filepath.Join(base, "removal", ".lock")
		held, err := lockFileShareDelete(path, "removal")
		if err != nil {
			t.Fatal(err)
		}
		removeErr := os.Remove(path)
		_, statErr := os.Lstat(path)
		unlockErr := held.Unlock()
		t.Logf("OBSERVATION os.Remove of a lock file held through the share-delete opener: %v; Lstat afterwards: %v; Unlock: %v", removeErr, statErr, unlockErr)
	})
}
