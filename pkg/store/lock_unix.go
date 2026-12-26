//go:build !windows

package store

import (
	"fmt"
	"os"
	"syscall"
)

type flockLock struct {
	f *os.File
}

func (l *flockLock) Unlock() error {
	if err := syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN); err != nil {
		l.f.Close()
		return fmt.Errorf("store: flock unlock: %w", err)
	}
	return l.f.Close()
}

func lockFileInExistingDir(path, label string) (RunLock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, filePerm)
	if err != nil {
		return nil, fmt.Errorf("store: open lock file for %s: %w", label, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if err == syscall.EWOULDBLOCK {
			return nil, fmt.Errorf("store: %s %w", label, ErrFileLockBusy)
		}
		return nil, fmt.Errorf("store: lock %s: %w", label, err)
	}
	return &flockLock{f: f}, nil
}

// lockFileHeld is false on Unix: a held flock file unlinks like any other.
func lockFileHeld(error) bool { return false }
