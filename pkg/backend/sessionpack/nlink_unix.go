//go:build unix

package sessionpack

import (
	"fmt"
	"os"
	"syscall"
)

// openNoFollow opens the file for reading without following a symlink at its
// name (ELOOP instead). O_NONBLOCK keeps a FIFO swapped in under the name
// from blocking the open; it changes nothing for a regular file.
func openNoFollow(p string) (*os.File, error) {
	return os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

// linkCount is how many names the open file has: the Nlink of info, the
// fstat of f.
func linkCount(f *os.File, info os.FileInfo) (uint64, error) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("the stat of %s carries %T, not a syscall.Stat_t", f.Name(), info.Sys())
	}
	return uint64(st.Nlink), nil //nolint:unconvert // Nlink is uint16 on darwin, uint32 on linux/arm64, uint64 on linux/amd64
}
