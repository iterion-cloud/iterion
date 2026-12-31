//go:build iterion_exact

package runner

import (
	"testing"

	"github.com/iterion-cloud/iterion/internal/subbottest"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// TestSubbotChildOfAnExactParentIsBornExact witnesses
// subbottest.ChildOfAnExactParentIsBornExact (ADR-181 D4, Exact P7a) on the
// child the cloud runner (subbotRunnerFor) births.
func TestSubbotChildOfAnExactParentIsBornExact(t *testing.T) {
	subbottest.ChildOfAnExactParentIsBornExact(t, runnerSubbotLauncher)
}

// TestSubbotChildOfALegacyParentOnAnExactStoreIsRefused witnesses
// subbottest.ChildOfALegacyParentOnAnExactStoreIsRefused (ADR-181 D5b) on the
// child the cloud runner (subbotRunnerFor) would birth.
func TestSubbotChildOfALegacyParentOnAnExactStoreIsRefused(t *testing.T) {
	subbottest.ChildOfALegacyParentOnAnExactStoreIsRefused(t, runnerSubbotLauncher)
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
	if _, err := run(delivery, subbottest.BirthRequest(dir)); err != nil {
		t.Fatalf("the child of a cloud-born Exact parent: %v", err)
	}
	child := subbottest.OnlyChildOf(t, t.Context(), st)
	_, got, err := store.ObserveRun(t.Context(), st, child)
	if err != nil {
		t.Fatal(err)
	}
	format, protocol := store.ExactBirths.Binding()
	if store.ValueFormat(got.FormatVersion) != format || got.DataProtocol != protocol || got.ParentRunID != "parent" || got.Status != store.RunStatusFinished {
		t.Fatalf("the child reads format %d × protocol %d, parent %q, status %s; want a finished Exact × Incarnation child of parent", got.FormatVersion, got.DataProtocol, got.ParentRunID, got.Status)
	}
}
