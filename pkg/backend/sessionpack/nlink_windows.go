package sessionpack

import (
	"os"

	"golang.org/x/sys/windows"
)

// openNoFollow opens the file for reading without following a reparse point
// at its name: a symlink or junction opens as itself, which the caller's
// regular-file check then refuses. os.OpenFile hands the O_FILE_FLAG_* bits
// to CreateFile and keeps its long-path handling.
func openNoFollow(p string) (*os.File, error) {
	return os.OpenFile(p, os.O_RDONLY|windows.O_FILE_FLAG_OPEN_REPARSE_POINT|windows.O_FILE_FLAG_BACKUP_SEMANTICS, 0)
}

// linkCount is how many names the open file has: NumberOfLinks of the
// handle's file information. No os.FileInfo carries a link count on Windows,
// so info goes unread.
func linkCount(f *os.File, _ os.FileInfo) (uint64, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return 0, err
	}
	return uint64(info.NumberOfLinks), nil
}
