//go:build !unix && !windows

package sessionpack

import (
	"errors"
	"fmt"
	"os"
	"runtime"
)

// openNoFollow opens the file for reading. This platform offers no open that
// refuses a symlink at the name; linkCount refuses every file here anyway.
func openNoFollow(p string) (*os.File, error) {
	return os.Open(p)
}

// linkCount fails: this platform's file information carries no link count, so
// a session file is never packed on a guess that it has one name.
func linkCount(*os.File, os.FileInfo) (uint64, error) {
	return 0, fmt.Errorf("%w: no file link count on %s", errors.ErrUnsupported, runtime.GOOS)
}
