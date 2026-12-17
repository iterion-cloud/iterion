//go:build iterion_exact

package operatormcp

import (
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// TestLocalRunRefusesAStoreThatBirthsExact (ADR-181 D3, D5b): local_run
// cannot birth the launch preimage of the detached `iterion run
// --background` that executes it, whose engine options this server does not
// build. It births its doc with the explicit legacy binding, so the store
// that births exact refuses it under its own lock, before any effect:
// ErrLocalRunNotBornExact, wrapping the store's
// store.ErrExplicitBindingRefused, and no run is born. The other refusals of
// the creation boundary are the store's own: a censused or applying ledger
// refuses the birth with store.ErrBirthRefused, never relabelled as the
// local run's. The same store, its ledger absent, births the doc legacy.
func TestLocalRunRefusesAStoreThatBirthsExact(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	storetest.GrantExactBirths(t)
	inputs := map[string]any{"target": "prod"}
	storetest.SetExactBirthsLedger(t, st, store.ExactBirthsApplied)
	err = birthLocalRun(t.Context(), st, "refused", "main", inputs)
	if !errors.Is(err, ErrLocalRunNotBornExact) || !errors.Is(err, store.ErrExplicitBindingRefused) || !errors.Is(err, store.ErrBirthRefused) {
		t.Fatalf("local_run on a store that births exact: %v, want ErrLocalRunNotBornExact wrapping the store's explicit-binding refusal", err)
	}
	for _, state := range []store.ExactBirthsLedgerState{store.ExactBirthsCensused, store.ExactBirthsApplying} {
		storetest.SetExactBirthsLedger(t, st, state)
		err := birthLocalRun(t.Context(), st, "refused-"+state.String(), "main", inputs)
		if !errors.Is(err, store.ErrBirthRefused) || errors.Is(err, ErrLocalRunNotBornExact) {
			t.Fatalf("local_run on a %s ledger: %v, want the store's ErrBirthRefused, not ErrLocalRunNotBornExact", state, err)
		}
	}
	if ids, err := st.ListRuns(t.Context()); err != nil || len(ids) != 0 {
		t.Fatalf("the store holds runs %v (%v), want none", ids, err)
	}
	storetest.SetExactBirthsLedger(t, st, store.ExactBirthsAbsent)
	if err := birthLocalRun(t.Context(), st, "legacy", "main", inputs); err != nil {
		t.Fatalf("local_run on a store whose ledger is absent: %v", err)
	}
	header, err := st.ObserveRunDataHeader(t.Context(), "legacy")
	if err != nil || header.Format != store.LegacyValueFormat || header.Protocol != store.HistoricalRunData {
		t.Fatalf("the local_run doc is %+v, %v; want format 1 × protocol 0", header, err)
	}
}
