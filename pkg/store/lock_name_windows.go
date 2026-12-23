//go:build windows

package store

import (
	"errors"

	"golang.org/x/sys/windows"
)

// lockNameRefused reports a lock file open Windows refused for the file's
// name itself, which no retry changes: a character a Windows name may not
// hold (ERROR_INVALID_NAME: `*`, `?`, `<`, `>`, `|`, `"`, `:`), or a name
// longer than the file system allows (ERROR_FILENAME_EXCED_RANGE). Go maps
// neither to os.ErrNotExist nor to syscall.ENAMETOOLONG.
func lockNameRefused(err error) bool {
	return errors.Is(err, windows.ERROR_INVALID_NAME) || errors.Is(err, windows.ERROR_FILENAME_EXCED_RANGE)
}
