//go:build iterion_exact

package runner

import (
	"errors"
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// TestSubbotChildOfAnExactParentIsBornExact (ADR-181 D4, Exact P7a): on a
// store whose policy births exact, the child the cloud runner
// (subbotRunnerFor) births for an Exact × Incarnation parent is born Exact ×
// Incarnation from its launch preimage, its binding derived by the store
// from its parent, and runs to its end: its start finds the birth equal to
// its stamp, and its writes reach its own birth, never its parent's.
func TestSubbotChildOfAnExactParentIsBornExact(t *testing.T) {
	storetest.RequireIncarnation(t)
	storetest.GrantExactBirths(t)
	st, run, dir := reviewParentAdapter(t)
	storetest.SetExactBirthsLedger(t, st, store.ExactBirthsApplied)
	launch, err := store.FreezeRunLaunch(t.Context(), &store.Run{ID: "parent", WorkflowName: "parent"})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := store.PrepareRunInvocation(t.Context(), st, store.LaunchBirthInvocation{Preimage: launch})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := run(parent.Context, subbotBirthRequest(dir)); err != nil {
		t.Fatalf("the child of an Exact parent: %v", err)
	}
	child := onlyChildOf(t, t.Context(), st)
	_, got, err := store.ObserveRun(t.Context(), st, child)
	if err != nil {
		t.Fatal(err)
	}
	format, protocol := store.ExactBirths.Binding()
	if store.ValueFormat(got.FormatVersion) != format || got.DataProtocol != protocol || got.ParentRunID != "parent" || got.Status != store.RunStatusFinished || got.BirthBudget == nil {
		t.Fatalf("the child reads format %d × protocol %d, parent %q, status %s, birth budget %+v; want a finished Exact × Incarnation child of parent", got.FormatVersion, got.DataProtocol, got.ParentRunID, got.Status, got.BirthBudget)
	}
}

// TestSubbotChildOfALegacyParentOnAnExactStoreIsRefused (ADR-181 D5b): on a
// store whose policy births exact, the child the cloud runner
// (subbotRunnerFor) would birth for a legacy parent is refused, typed
// (runview.ErrSubbotLineageRefused), before any effect: no child run is
// born.
func TestSubbotChildOfALegacyParentOnAnExactStoreIsRefused(t *testing.T) {
	storetest.GrantExactBirths(t)
	st, run, dir := reviewParentAdapter(t)
	if _, err := store.CreateRunWithValueFormat(t.Context(), st, store.RunCreateSpec{ID: "parent", WorkflowName: "parent", Format: store.LegacyValueFormat}); err != nil {
		t.Fatal(err)
	}
	storetest.SetExactBirthsLedger(t, st, store.ExactBirthsApplied)
	ctx, err := store.WithRunValueFormat(t.Context(), store.RunValueFormat{RunID: "parent", Format: store.LegacyValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := run(ctx, subbotBirthRequest(dir)); !errors.Is(err, runview.ErrSubbotLineageRefused) || !errors.Is(err, store.ErrBirthRefused) {
		t.Fatalf("the child of a legacy parent on an exact store: %v, want ErrSubbotLineageRefused", err)
	}
	if ids, err := st.ListRuns(t.Context()); err != nil || !slices.Equal(ids, []string{"parent"}) {
		t.Fatalf("the store holds runs %v (%v), want the parent alone", ids, err)
	}
}

// TestSubbotChildOfACloudBornExactParentWritesItsOwnBirth is the probe of
// the P8d lead (#4400): a cloud-born Exact × Incarnation run's delivery
// carries its store binding and its picked-run binding (bindPickedDelivery),
// and the runner's in-process sub-bot child derives its value context from
// that delivery. The child is born from its own launch preimage, and every
// write of it, through its engine and the runner's own readers, reaches its
// birth, never the parent's: it runs to its end, Exact × Incarnation.
func TestSubbotChildOfACloudBornExactParentWritesItsOwnBirth(t *testing.T) {
	storetest.RequireIncarnation(t)
	storetest.GrantExactBirths(t)
	st, run, dir := reviewParentAdapter(t)
	storetest.SetExactBirthsLedger(t, st, store.ExactBirthsApplied)
	launch, err := store.FreezeRunLaunch(t.Context(), &store.Run{ID: "parent", WorkflowName: "parent"})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := store.PrepareRunInvocation(t.Context(), st, store.LaunchBirthInvocation{Preimage: launch})
	if err != nil {
		t.Fatal(err)
	}
	picked, ok := store.RunDataBindingFrom(parent.Context)
	if !ok {
		t.Fatal("the Exact parent's prepared context carries no data binding")
	}
	delivery := withPickedRun(parent.Context, picked)
	if _, err := run(delivery, subbotBirthRequest(dir)); err != nil {
		t.Fatalf("the child of a cloud-born Exact parent: %v", err)
	}
	child := onlyChildOf(t, t.Context(), st)
	_, got, err := store.ObserveRun(t.Context(), st, child)
	if err != nil {
		t.Fatal(err)
	}
	format, protocol := store.ExactBirths.Binding()
	if store.ValueFormat(got.FormatVersion) != format || got.DataProtocol != protocol || got.ParentRunID != "parent" || got.Status != store.RunStatusFinished {
		t.Fatalf("the child reads format %d × protocol %d, parent %q, status %s; want a finished Exact × Incarnation child of parent", got.FormatVersion, got.DataProtocol, got.ParentRunID, got.Status)
	}
}
