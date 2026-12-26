//go:build !windows

package store

import (
	"errors"
	"syscall"
)

// lockNameRefused reports a lock file open the file system refused for the
// file's name itself, which no retry changes: a name longer than the file
// system allows (ENAMETOOLONG), or a byte sequence it does not accept in a
// name (EILSEQ: APFS, and Linux file systems that enforce an encoding).
func lockNameRefused(err error) bool {
	return errors.Is(err, syscall.ENAMETOOLONG) || errors.Is(err, syscall.EILSEQ)
}
