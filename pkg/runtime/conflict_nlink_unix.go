//go:build unix

package runtime

import (
	"os"
	"syscall"
)

// hardLinked reports whether the file info describes a file with more than
// one name.
func hardLinked(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink > 1
}
