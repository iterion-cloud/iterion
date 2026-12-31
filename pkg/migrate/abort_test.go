package migrate_test

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/migrate/migratetest"
)

func TestFSAbortContract(t *testing.T) {
	migratetest.AbortContract(t, migratetest.FSBackend{})
}

func TestFSKillMidApplyThenAbort(t *testing.T) {
	migratetest.KillThenAbort(t, migratetest.FSBackend{}, "TestFSAbortHelperProcess")
}

// TestFSAbortHelperProcess is the child TestFSKillMidApplyThenAbort re-runs;
// it skips in a normal run.
func TestFSAbortHelperProcess(t *testing.T) {
	migratetest.AbortHelperProcess(t, migratetest.FSBackend{})
}
