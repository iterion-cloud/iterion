//go:build !linux && !darwin

package store

// On Windows a birth's stage holds gofrs' lock (lockRun): its lock file stays
// open under LockFileEx inside the directory the publication renames.
// Microsoft's FILE_RENAME_INFORMATION reference says a directory cannot be
// renamed while a file inside it has open handles, and names no exception for
// a handle that shares delete, so lockFileShareDelete's handle does not
// qualify the relocation either; lock_share_delete_windows_test.go logs,
// without asserting, what Windows does with each lock held in the stage.
// BeginRunBirth takes lockRun, so births stay refused here. Other
// platforms lack atomic no-replace. Never fall back to the check-then-rename
// helper for a published birth.
func runBirthAtomicPublicationSupported() bool { return false }
