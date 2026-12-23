//go:build windows

package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/gofrs/flock"
	"golang.org/x/sys/windows"
)

// fileLock is an exclusive LockFileEx lock on an open handle — the Windows
// counterpart of lock_unix.go's flock: Windows releases it when the handle
// closes or the process dies, and two handles conflict even within one
// process, as two flock descriptions do.
//
// It replaces a pid-in-a-file lock (O_CREATE|O_EXCL, reclaimed when the pid
// it named was dead), which broke under contention inside one process: a
// contender reading the file between its creation and its pid write took it
// for corrupt and deleted it, so both held the lock; and Unlock's remove
// fails while a contender has the file open for reading, leaving a lock
// that names a live pid (ours) and that nothing reclaims until restart.
type fileLock struct {
	fl *flock.Flock
}

func (l *fileLock) Unlock() error {
	return l.fl.Unlock()
}

// lockRun acquires an exclusive lock on <runDir>/.lock.
// The OS releases it if the process crashes.
func lockRun(runDir, label string) (RunLock, error) {
	if err := os.MkdirAll(runDir, dirPerm); err != nil {
		return nil, fmt.Errorf("store: mkdir for lock: %w", err)
	}
	return lockFile(filepath.Join(runDir, ".lock"), label)
}

// lockFile is the shared primitive used by lockRun and the exported
// AcquireFileLock. It locks an exact path (caller is responsible for
// ensuring the parent directory exists).
func lockFile(path, label string) (RunLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), dirPerm); err != nil {
		return nil, fmt.Errorf("store: mkdir for lock: %w", err)
	}
	fl := flock.New(path, flock.SetPermissions(filePerm))
	ok, err := fl.TryLock()
	if err != nil {
		return nil, fmt.Errorf("store: open lock file for %s: %w", label, err)
	}
	if !ok {
		return nil, fmt.Errorf("store: %s is locked by another process", label)
	}
	return &fileLock{fl: fl}, nil
}

// lockFileHeld reports a removal refused by a handle open on the file: gofrs
// opens the lock file without FILE_SHARE_DELETE, both to hold it and to try
// it, so deleting it while any such handle is open fails with a sharing
// violation.
func lockFileHeld(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}

// shareDeleteLock is the lock lockFileShareDelete takes: LockFileEx on the
// writers' byte range of a handle that shares delete.
type shareDeleteLock struct {
	mu    sync.Mutex
	h     windows.Handle
	label string
}

// Unlock releases the byte range and closes the handle, joining both errors;
// the handle is closed even when the release fails, and closing it releases
// the range too. Once unlocked, Unlock returns nil, as gofrs' Unlock does.
func (l *shareDeleteLock) Unlock() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.h == windows.InvalidHandle {
		return nil
	}
	unlockErr := windows.UnlockFileEx(l.h, 0, streamWriterLockLength, 0, &windows.Overlapped{Offset: streamWriterLockOffset})
	if unlockErr != nil {
		unlockErr = fmt.Errorf("store: unlock %s: %w", l.label, unlockErr)
	}
	closeErr := windows.CloseHandle(l.h)
	if closeErr != nil {
		closeErr = fmt.Errorf("store: close lock file for %s: %w", l.label, closeErr)
	}
	l.h = windows.InvalidHandle
	return errors.Join(unlockErr, closeErr)
}

// lockFileShareDelete takes lockFile's exclusive lock, through a handle that
// shares read, write and delete. gofrs opens the lock file with os.OpenFile,
// which never shares delete: while it holds the file, no other open may ask
// for the delete access that renaming or removing the file needs. This
// opener's handle grants that access to the lock file itself
// (lock_share_delete_windows_test.go). It does not make the directory holding
// the lock file renamable: Microsoft's FILE_RENAME_INFORMATION reference says
// a directory cannot be renamed while a file inside it has open handles, and
// names no exception for a handle that shares delete. It locks the writers'
// byte range (streamWriterLockOffset/Length, gofrs' own), so it conflicts with
// lockFile, with tryStreamReadLock and with itself. It creates the file and
// its parent when missing and never removes either.
//
// No store path takes this lock. A removal racing it is not refused with the
// sharing violation lockFileHeld recognizes for a held gofrs lock, so a caller
// that deletes lock files must account for that before taking it.
func lockFileShareDelete(path, label string) (RunLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), dirPerm); err != nil {
		return nil, fmt.Errorf("store: mkdir for lock: %w", err)
	}
	name, err := windows.UTF16PtrFromString(extendedLengthPath(path))
	if err != nil {
		return nil, fmt.Errorf("store: open lock file for %s: %w", label, &os.PathError{Op: "open", Path: path, Err: err})
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, fmt.Errorf("store: open lock file for %s: %w", label, &os.PathError{Op: "open", Path: path, Err: err})
	}
	err = windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, streamWriterLockLength, 0, &windows.Overlapped{Offset: streamWriterLockOffset})
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_IO_PENDING) {
		return nil, errors.Join(fmt.Errorf("store: %s is locked by another process", label), windows.CloseHandle(h))
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("store: lock %s: %w", label, err), windows.CloseHandle(h))
	}
	return &shareDeleteLock{h: h, label: label}, nil
}
