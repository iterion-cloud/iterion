//go:build iterion_exact

package cli

import (
	"testing"

	"github.com/iterion-cloud/iterion/internal/subbottest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// TestSubbotChildOfAnExactParentIsBornExact witnesses
// subbottest.ChildOfAnExactParentIsBornExact (ADR-181 D4, Exact P7a) on the
// child `iterion run` (subbotRunnerForCLI) births.
func TestSubbotChildOfAnExactParentIsBornExact(t *testing.T) {
	subbottest.ChildOfAnExactParentIsBornExact(t, cliSubbotLauncher)
}

// TestSubbotChildOfALegacyParentOnAnExactStoreIsRefused witnesses
// subbottest.ChildOfALegacyParentOnAnExactStoreIsRefused (ADR-181 D5b) on the
// child `iterion run` (subbotRunnerForCLI) would birth.
func TestSubbotChildOfALegacyParentOnAnExactStoreIsRefused(t *testing.T) {
	subbottest.ChildOfALegacyParentOnAnExactStoreIsRefused(t, cliSubbotLauncher)
}
