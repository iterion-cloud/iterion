//go:build iterion_exact

package dispatcher

import (
	"testing"

	"github.com/iterion-cloud/iterion/internal/subbottest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// TestSubbotChildOfAnExactParentIsBornExact witnesses
// subbottest.ChildOfAnExactParentIsBornExact (ADR-181 D4, Exact P7a) on the
// child the dispatcher births through its heartbeat store
// (subbotRunnerForDispatch).
func TestSubbotChildOfAnExactParentIsBornExact(t *testing.T) {
	subbottest.ChildOfAnExactParentIsBornExact(t, heartbeatSubbotLauncher)
}

// TestSubbotChildOfALegacyParentOnAnExactStoreIsRefused witnesses
// subbottest.ChildOfALegacyParentOnAnExactStoreIsRefused (ADR-181 D5b) on the
// child the dispatcher would birth through its heartbeat store
// (subbotRunnerForDispatch).
func TestSubbotChildOfALegacyParentOnAnExactStoreIsRefused(t *testing.T) {
	subbottest.ChildOfALegacyParentOnAnExactStoreIsRefused(t, heartbeatSubbotLauncher)
}
