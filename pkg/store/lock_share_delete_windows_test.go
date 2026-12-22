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

// A stage whose lock file is held through the share-delete opener renames to
// its final name, and the lock follows the handle across the rename: on the
// final name, gofrs' lockFile, the stream reader and the opener itself are
// refused while it is held, and all three succeed once it is released.
func TestLockFileShareDelete_HoldsItsLockAcrossARenameOfItsDirectory(t *testing.T) {
	base := t.TempDir()
	stage, final := filepath.Join(base, "stage"), filepath.Join(base, "final")
	held, err := lockFileShareDelete(filepath.Join(stage, ".lock"), "stage")
	if err != nil {
		t.Fatalf("lockFileShareDelete on a fresh stage = %v, want the lock", err)
	}
	defer held.Unlock()
	if err := renameNoReplace(stage, final); err != nil {
		t.Fatalf("renameNoReplace(stage, final) with the stage's lock held = %v, want nil", err)
	}
	lockPath := filepath.Join(final, ".lock")

	// The held handle shares delete: an open for DELETE, the access a rename
	// or a removal of the file asks for, is granted while the lock is held.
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

	if l, err := lockFile(lockPath, "final"); err == nil {
		_ = l.Unlock()
		t.Errorf("lockFile on the renamed lock file while it is held = nil, want refused")
	} else if !strings.Contains(err.Error(), lockedByAnotherProcess) {
		t.Errorf("lockFile on the renamed lock file while it is held = %v, want %q", err, lockedByAnotherProcess)
	}
	if l, outcome, err := tryStreamReadLock(lockPath, "final"); outcome != streamReadLockBusy {
		if l != nil {
			_ = l.Unlock()
		}
		t.Errorf("tryStreamReadLock on the renamed lock file while it is held = (outcome %d, %v), want busy (%d)", outcome, err, streamReadLockBusy)
	}
	if l, err := lockFileShareDelete(lockPath, "final"); err == nil {
		_ = l.Unlock()
		t.Errorf("lockFileShareDelete on the renamed lock file while it is held = nil, want refused")
	} else if !strings.Contains(err.Error(), lockedByAnotherProcess) {
		t.Errorf("lockFileShareDelete on the renamed lock file while it is held = %v, want %q", err, lockedByAnotherProcess)
	}

	if err := held.Unlock(); err != nil {
		t.Fatalf("Unlock = %v, want nil", err)
	}

	if l, err := lockFile(lockPath, "final"); err != nil {
		t.Errorf("lockFile on the released lock file = %v, want the lock", err)
	} else if err := l.Unlock(); err != nil {
		t.Errorf("lockFile's Unlock = %v, want nil", err)
	}
	if l, outcome, err := tryStreamReadLock(lockPath, "final"); outcome != streamReadLockOwned {
		t.Errorf("tryStreamReadLock on the released lock file = (outcome %d, %v), want owned (%d)", outcome, err, streamReadLockOwned)
	} else if err := l.Unlock(); err != nil {
		t.Errorf("the stream read lock's Unlock = %v, want nil", err)
	}
	if l, err := lockFileShareDelete(lockPath, "final"); err != nil {
		t.Errorf("lockFileShareDelete on the released lock file = %v, want the lock", err)
	} else if err := l.Unlock(); err != nil {
		t.Errorf("lockFileShareDelete's Unlock = %v, want nil", err)
	}

	if err := held.Unlock(); err != nil {
		t.Errorf("a second Unlock = %v, want nil", err)
	}
}

// Two facts the stage relocation of a run birth depends on, logged and not
// asserted: whether a stage holding the gofrs lock (lockRun, as BeginRunBirth
// holds it) can be renamed, and whether a lock file held through the
// share-delete opener can be removed. `go test -v -run
// TestLockFileShareDelete_ObservesTheStageRelocationFacts ./pkg/store/` on
// Windows prints them.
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
