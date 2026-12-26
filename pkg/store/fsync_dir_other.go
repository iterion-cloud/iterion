//go:build !windows

package store

import (
	"errors"
	"os"
	"syscall"
)

// fsyncDir opens dir and calls Sync on the descriptor so the directory
// entry update from the most recent rename/create reaches the platter.
// A file system that cannot sync a directory (EINVAL, ENOTSUP) makes it a
// best-effort no-op.
func fsyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		if errors.Is(syncErr, syscall.EINVAL) || errors.Is(syncErr, syscall.ENOTSUP) {
			return closeErr
		}
		return syncErr
	}
	return closeErr
}

// syncOpenDirStrict syncs the directory f holds open. Unlike fsyncDir it
// returns every failure, EINVAL and ENOTSUP included: its callers acknowledge
// durability and must not acknowledge one they did not get. Windows needs a
// second handle for the same sync (fsync_dir_windows.go).
func syncOpenDirStrict(f *os.File) error {
	return f.Sync()
}
