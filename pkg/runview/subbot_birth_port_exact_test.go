//go:build iterion_exact

package runview

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/subbottest"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// TestSubbotChildOfAnExactParentIsBornExact witnesses
// subbottest.ChildOfAnExactParentIsBornExact (ADR-181 D4, Exact P7a) on the
// child the runview service births.
func TestSubbotChildOfAnExactParentIsBornExact(t *testing.T) {
	subbottest.ChildOfAnExactParentIsBornExact(t, runviewSubbotLauncher)
}

// TestSubbotChildOfALegacyParentOnAnExactStoreIsRefused witnesses
// subbottest.ChildOfALegacyParentOnAnExactStoreIsRefused (ADR-181 D5b) on the
// child the runview service would birth.
func TestSubbotChildOfALegacyParentOnAnExactStoreIsRefused(t *testing.T) {
	subbottest.ChildOfALegacyParentOnAnExactStoreIsRefused(t, runviewSubbotLauncher)
}

// exactSubbotParent births root run "parent" Exact × Incarnation on a store
// whose policy births exact, as a launcher births it: the prepared context
// carries its format and its data binding.
func exactSubbotParent(t *testing.T) (store.RunStore, store.PreparedRunInvocation) {
	t.Helper()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	storetest.SetExactBirthsLedger(t, st, store.ExactBirthsApplied)
	launch, err := store.FreezeRunLaunch(t.Context(), &store.Run{ID: "parent", WorkflowName: "parent"})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := store.PrepareRunInvocation(t.Context(), st, store.LaunchBirthInvocation{Preimage: launch})
	if err != nil {
		t.Fatal(err)
	}
	return st, parent
}

// TestSubbotSeamRefusesAnExactParentWithoutItsDataBinding (ADR-181 D4): the
// context of an Exact × Incarnation parent that carries its format and no
// data binding leaves the protocol its child would share unknown, so the
// child seam refuses it as a missing binding (store.ErrRunDataBindingRequired),
// never as the lineage refusal that tells the operator to relaunch the
// parent, and as a refused birth (store.ErrBirthRefused), never a
// value-format refusal, which the parent's engine does not record as its
// failure; before any effect: no lease is taken, no child is born.
func TestSubbotSeamRefusesAnExactParentWithoutItsDataBinding(t *testing.T) {
	storetest.RequireIncarnation(t)
	storetest.GrantExactBirths(t)
	st, parent := exactSubbotParent(t)
	ctx, err := store.WithRunValueFormat(store.WithoutRunDataBinding(t.Context()), store.RunValueFormat{RunID: "parent", Format: store.ValueFormat(parent.Run.FormatVersion)})
	if err != nil {
		t.Fatal(err)
	}
	missingBinding := func(err error) bool {
		return errors.Is(err, store.ErrRunDataBindingRequired) && errors.Is(err, store.ErrBirthRefused) && !errors.Is(err, ErrSubbotLineageRefused) && !store.IsValueFormatRefusal(err)
	}
	if _, err := CheckSubbotBirthInvocation(ctx, st, "parent"); !missingBinding(err) {
		t.Fatalf("the seam on an Exact parent's format-only context: %v, want a refused birth for a missing run data binding, no lineage or value-format refusal", err)
	}
	if lease, err := AcquireSubbotLease(ctx, st, "parent", "child", SubbotLeaseOptions{}); !missingBinding(err) {
		if lease != nil {
			_ = lease.Release()
		}
		t.Fatalf("the lease on an Exact parent's format-only context: %v, want a refused birth for a missing run data binding, no lineage or value-format refusal", err)
	}
	if ids, err := st.ListRuns(t.Context()); err != nil || !slices.Equal(ids, []string{"parent"}) {
		t.Fatalf("the store holds runs %v (%v), want the parent alone", ids, err)
	}
}

// TestSubbotParkContextReadsAnExactChild (ADR-181 D4): the context a parent
// parks on (SubbotParkContext) is bound to its Exact × Incarnation child's
// own birth, its data binding included, so AwaitSubbotTerminal reads the
// child through it once the lease is released and returns the child's own
// end, not a run data identity refusal.
func TestSubbotParkContextReadsAnExactChild(t *testing.T) {
	storetest.RequireIncarnation(t)
	storetest.GrantExactBirths(t)
	st, parent := exactSubbotParent(t)
	lease, err := AcquireSubbotLease(parent.Context, st, "parent", "child", SubbotLeaseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Release() }()
	p, err := lease.PrepareInvocation(lease.Context, st, subbotTestLaunch(t, lease.Context, "child", "parent", "child", store.RunStatusRunning, nil))
	if err != nil {
		t.Fatal(err)
	}
	park, err := SubbotParkContext(parent.Context, p)
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	// The child ends on its own binding, observed apart from the park.
	childCtx, _, err := store.ObserveRun(t.Context(), st, "child")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FailRunAtLaunch(childCtx, st, "child", "the child's own end"); err != nil {
		t.Fatal(err)
	}
	wait, cancel := context.WithTimeout(park, time.Minute)
	defer cancel()
	_, err = AwaitSubbotTerminal(wait, st, "child", nil)
	var ended *runtime.RuntimeError
	if !errors.As(err, &ended) || errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("the parent parked on its Exact child: %v, want the child's own end", err)
	}
}
