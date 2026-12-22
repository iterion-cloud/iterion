//go:build !linux && !darwin

package store

// On Windows a birth's stage holds gofrs' lock (lockRun): its lock file stays
// open under LockFileEx through an os.OpenFile handle that does not share
// delete, so the stage relocation is not qualified. The lock a stage could
// hold across that rename is lockFileShareDelete's, whose handle shares
// delete: lock_share_delete_windows_test.go witnesses a stage holding it
// renamed by renameNoReplace, its LockFileEx range kept on the final name.
// BeginRunBirth takes lockRun, so births stay refused here. Other
// platforms lack atomic no-replace. Never fall back to the check-then-rename
// helper for a published birth.
func runBirthAtomicPublicationSupported() bool { return false }
