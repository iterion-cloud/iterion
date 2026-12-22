//go:build iterion_exact

package cli

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// The tests of this file hold the process-wide exact-births grant and ledger
// state: none calls t.Parallel (storetest.GrantExactBirths).

// TestBackgroundRunIsBornExact (#4418, ADR-181 D5): on a store whose policy
// births exact, a managed runner (`iterion run --background`, the operator
// MCP's local_run) whose --run-id names no document births the run
// Exact × Incarnation from the preimage of the engine it runs, whose start
// finds the birth equal to its stamp, and the run finishes.
func TestBackgroundRunIsBornExact(t *testing.T) {
	exactEverywhere(t)
	opts, state := backgroundBirthLaunch(t)
	cliBirthRun(t, opts)
	r := observeStoreRun(t, state, "bg")
	format, protocol := store.ExactBirths.Binding()
	if store.ValueFormat(r.FormatVersion) != format || r.DataProtocol != protocol || r.BirthBudget == nil || r.Status != store.RunStatusFinished {
		t.Fatalf("the background run reads format %d × protocol %d, birth budget %+v, status %s, want a finished Exact × Incarnation birth", r.FormatVersion, r.DataProtocol, r.BirthBudget, r.Status)
	}
}
