//go:build windows

package store

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// fsyncDir flushes a directory's entries to disk on Windows.
//
// os.Open returns a read-only handle, and FlushFileBuffers refuses one with
// ERROR_ACCESS_DENIED. Every atomic write then failed after its rename had
// already published the file. FlushFileBuffers needs FILE_WRITE_DATA or
// FILE_APPEND_DATA; on a directory these are the rights to add a file and to
// add a subdirectory. fsyncDir asks for FILE_WRITE_DATA, which an atomic file
// write has just exercised in that directory, and FILE_FLAG_BACKUP_SEMANTICS
// opens a directory without any privilege. GENERIC_WRITE would also ask for
// attribute and subdirectory rights a create-only ACL withholds. A caller
// that only renamed a subdirectory into dir exercised the other right: a
// directory whose ACL grants add-subdirectory alone (a system drive's root
// for a standard user) refuses this open. A file system that cannot
// flush a directory (ERROR_INVALID_FUNCTION, ERROR_NOT_SUPPORTED) makes it a
// best-effort no-op, as EINVAL/ENOTSUP do on the other platforms.
func fsyncDir(dir string) error {
	name, err := windows.UTF16PtrFromString(extendedLengthPath(dir))
	if err != nil {
		return &os.PathError{Op: "open", Path: dir, Err: err}
	}
	h, err := windows.CreateFile(name, windows.FILE_WRITE_DATA,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: dir, Err: err}
	}
	syncErr := windows.FlushFileBuffers(h)
	closeErr := windows.CloseHandle(h)
	if syncErr != nil {
		if errors.Is(syncErr, windows.ERROR_INVALID_FUNCTION) || errors.Is(syncErr, windows.ERROR_NOT_SUPPORTED) {
			return closeErr
		}
		return &os.PathError{Op: "sync", Path: dir, Err: syncErr}
	}
	return closeErr
}

// syncOpenDirStrict flushes the directory f holds open, through a second
// handle on that same directory which carries FILE_WRITE_DATA.
//
// f comes from os.Root (Open(".")), which opens a directory for reading only
// (its write modes add FILE_NON_DIRECTORY_FILE), and FlushFileBuffers refuses
// a read-only handle with ERROR_ACCESS_DENIED. Reopening f by its name would
// break the retained-root contract (openIncarnationDataRoot: never reopen
// Name()): once the directory is renamed away and replaced under its old
// name, the replacement would receive the flush. The second handle is opened
// relative to f's own handle with an empty name, the way os.Root opens ".":
// it is the directory f holds, wherever that directory now lives. It asks for
// fsyncDir's right, FILE_WRITE_DATA, never GENERIC_WRITE, so a directory whose
// ACL grants add-subdirectory alone refuses it as it refuses fsyncDir. Unlike
// fsyncDir it is strict: a file system that cannot flush a directory
// (ERROR_INVALID_FUNCTION, ERROR_NOT_SUPPORTED) fails the sync, because its
// callers acknowledge durability and must not acknowledge one they did not
// get.
func syncOpenDirStrict(f *os.File) error {
	h, err := reopenDirForSync(f)
	if err != nil {
		return &os.PathError{Op: "reopen", Path: f.Name(), Err: err}
	}
	syncErr := windows.FlushFileBuffers(h)
	if syncErr != nil {
		syncErr = &os.PathError{Op: "sync", Path: f.Name(), Err: syncErr}
	}
	closeErr := windows.CloseHandle(h)
	if closeErr != nil {
		closeErr = &os.PathError{Op: "close", Path: f.Name(), Err: closeErr}
	}
	return errors.Join(syncErr, closeErr)
}

// objectAttributesLength is the size of OBJECT_ATTRIBUTES, which NtCreateFile
// requires in its Length field: six pointer-sized words in the Windows ABI,
// Length and Attributes each padded to a word. Spelling it from the word size
// keeps unsafe out of this file; fsync_dir_windows_test.go fails to compile
// on any GOARCH where it differs from unsafe.Sizeof.
const objectAttributesLength = 6 * (4 << (^uintptr(0) >> 63))

// reopenDirForSync opens a second handle, with FILE_WRITE_DATA, on the
// directory f holds: NtCreateFile with f's handle as RootDirectory and an empty
// ObjectName. The handle shares read, write and delete, as os.Root's do, so it
// never makes a concurrent open, rename or removal fail, and it is not
// inherited by child processes. The caller closes it.
func reopenDirForSync(f *os.File) (windows.Handle, error) {
	name, err := windows.NewNTUnicodeString("")
	if err != nil {
		return windows.InvalidHandle, err
	}
	conn, err := f.SyscallConn()
	if err != nil {
		return windows.InvalidHandle, err
	}
	h := windows.InvalidHandle
	var openErr error
	if err = conn.Control(func(fd uintptr) {
		attrs := windows.OBJECT_ATTRIBUTES{Length: objectAttributesLength, RootDirectory: windows.Handle(fd), ObjectName: name}
		openErr = windows.NtCreateFile(&h, windows.FILE_WRITE_DATA|windows.SYNCHRONIZE, &attrs,
			&windows.IO_STATUS_BLOCK{}, nil, 0,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			windows.FILE_OPEN, windows.FILE_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	}); err != nil {
		return windows.InvalidHandle, err
	}
	// An NTSTATUS maps to its Win32 error, as the os package maps its own
	// NtCreateFile failures, so errors.Is matches ERROR_ACCESS_DENIED and the
	// other errors a CreateFile caller expects.
	var status windows.NTStatus
	if errors.As(openErr, &status) {
		return windows.InvalidHandle, status.Errno()
	}
	if openErr != nil {
		return windows.InvalidHandle, openErr
	}
	return h, nil
}

// extendedLengthPath gives CreateFile the \\?\ form of a path too long for
// MAX_PATH, as the os package does for its own calls: without it a host
// that has not enabled long paths would refuse to sync a directory the os
// package has just written into. windowsLongPath holds the rule.
func extendedLengthPath(p string) string {
	return windowsLongPath(p, filepath.Abs)
}
