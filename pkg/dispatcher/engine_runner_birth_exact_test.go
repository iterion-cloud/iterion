//go:build iterion_exact

package dispatcher

import (
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant and ledger
// state: none calls t.Parallel (storetest.GrantExactBirths).

// TestDispatchFreshRunIsBornExact is the iterion_exact half of the
// dispatcher's move to the launch preimage port (ADR-181 D3, Exact P6): on a
// store whose policy births exact, a fresh dispatch births its run Exact ×
// Incarnation from the preimage of the engine it runs, whose start finds the
// birth equal to its stamp, and the run finishes. A birth through the
// creation spec (store.NewLegacyRunInvocation) states the legacy binding,
// which this store refuses.
func TestDispatchFreshRunIsBornExact(t *testing.T) {
	storetest.RequireIncarnation(t)
	storetest.GrantExactBirths(t)
	storetest.SetEveryExactBirthsLedger(t, store.ExactBirthsApplied)
	r := newDispatchBirthRunner(t)
	state := filepath.Join(t.TempDir(), "state")
	if err := r.Dispatch(t.Context(), dispatchBirthSpec(state, t.TempDir())); err != nil {
		t.Fatalf("Dispatch under an exact policy: %v", err)
	}
	got := observeDispatchRun(t, state, "run")
	format, protocol := store.ExactBirths.Binding()
	if store.ValueFormat(got.FormatVersion) != format || got.DataProtocol != protocol || got.BirthBudget == nil || got.Status != store.RunStatusFinished {
		t.Fatalf("the dispatched run reads format %d × protocol %d, birth budget %+v, status %s, want a finished Exact × Incarnation birth", got.FormatVersion, got.DataProtocol, got.BirthBudget, got.Status)
	}
}
