//go:build iterion_exact && (linux || darwin)

package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (grantExactBirths).

// exactParentChild births "parent" Exact × Incarnation on a store whose
// policy births exact, reserves its child "child" under the child's Exact
// format, and returns the parent's prepared context: what a sub-bot launcher
// hands the child's birth (ADR-181 D4).
func exactParentChild(t *testing.T) (*FilesystemRunStore, PreparedRunInvocation, RunBirthReservation) {
	t.Helper()
	grantExactBirths(t)
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	setExactBirthsLedger(t, s, ExactBirthsApplied)
	p, err := FreezeRunLaunch(t.Context(), &Run{ID: "parent", WorkflowName: "wf"})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := PrepareRunInvocation(t.Context(), s, LaunchBirthInvocation{Preimage: p})
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := s.BeginRunBirth(mustBindFormat(t, parent.Context, "child", ExactValueFormat), "child")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reservation.Unlock() })
	return s, parent, reservation
}

func mustBindFormat(t *testing.T, ctx context.Context, id string, format ValueFormat) context.Context {
	t.Helper()
	bound, err := WithRunValueFormat(ctx, RunValueFormat{RunID: id, Format: format})
	if err != nil {
		t.Fatal(err)
	}
	return bound
}

// TestReservedLaunchBirthOfAnExactParentIsExact: the reserved child of an
// Exact × Incarnation parent is born Exact × Incarnation (ADR-181 D4), its
// binding derived by the store from the parent the preimage observed, never
// set by its launcher. Its prepared context carries the child's data
// binding, birth identity included, and none of the parent's: the child's
// writes reach the child's birth, and the same write under the parent's
// context is refused.
func TestReservedLaunchBirthOfAnExactParentIsExact(t *testing.T) {
	s, parent, reservation := exactParentChild(t)
	launch, err := FreezeRunLaunch(parent.Context, &Run{ID: "child", ParentRunID: "parent", WorkflowName: "child-wf", Status: RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareRunInvocation(parent.Context, s, LaunchBirthInvocation{Preimage: launch, Reservation: reservation})
	if err != nil {
		t.Fatalf("the reserved child of an Exact parent: %v", err)
	}
	format, protocol := ExactBirths.Binding()
	if ValueFormat(prepared.Run.FormatVersion) != format || prepared.Run.DataProtocol != protocol || prepared.Run.ParentRunID != "parent" {
		t.Fatalf("the child is born format %d × protocol %d of parent %q, want Exact × Incarnation of parent", prepared.Run.FormatVersion, prepared.Run.DataProtocol, prepared.Run.ParentRunID)
	}
	data, bound := RunDataBindingFrom(prepared.Context)
	if !bound || data.Header() != (RunDataHeader{RunID: "child", Format: format, Protocol: protocol, BirthID: prepared.Run.BirthID}) {
		t.Fatalf("the child's prepared context binds %+v (%v), want the child's own birth", data.Header(), bound)
	}
	if _, err := s.AppendEvent(prepared.Context, "child", Event{Type: EventRunStarted}); err != nil {
		t.Fatalf("the child's write under its prepared context: %v", err)
	}
	if _, err := s.AppendEvent(parent.Context, "child", Event{Type: EventRunStarted}); err == nil {
		t.Fatal("the child's write under its parent's context was accepted")
	}
}

// TestReservedLaunchBirthOfALegacyParentOnAnExactStoreIsRefused (ADR-181
// D5b): on a store whose policy births exact, the child of a legacy parent
// would share a binding the store no longer births. It is refused, typed
// (ErrBirthRefused), and nothing is published.
func TestReservedLaunchBirthOfALegacyParentOnAnExactStoreIsRefused(t *testing.T) {
	grantExactBirths(t)
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent, err := s.CreateRun(t.Context(), "parent", "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	setExactBirthsLedger(t, s, ExactBirthsApplied)
	ctx, err := BindRunValueFormat(t.Context(), parent)
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := s.BeginRunBirth(mustBindFormat(t, ctx, "child", LegacyValueFormat), "child")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reservation.Unlock() }()
	launch, err := FreezeRunLaunch(ctx, &Run{ID: "child", ParentRunID: "parent", Status: RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareRunInvocation(ctx, s, LaunchBirthInvocation{Preimage: launch, Reservation: reservation})
	if !errors.Is(err, ErrBirthRefused) || prepared.OwnedBirth {
		t.Fatalf("the child of a legacy parent on an exact store: %+v, %v, want ErrBirthRefused, owned by no one", prepared, err)
	}
	if _, err := os.Stat(filepath.Join(s.Root(), "runs", "child")); !os.IsNotExist(err) {
		t.Fatalf("the refused child left a run directory: %v", err)
	}
}

// cancelAfterPublish is a reservation whose preimage publication cancels its
// caller once the child is published.
type cancelAfterPublish struct {
	RunBirthReservation
	cancel context.CancelFunc
}

func (c cancelAfterPublish) PublishLaunch(ctx context.Context, p *RunLaunchPreimage) (*Run, error) {
	r, err := c.RunBirthReservation.(RunLaunchReservation).PublishLaunch(ctx, p)
	c.cancel()
	return r, err
}

// TestReservedExactBirthCancelledPastItsPublicationStaysOwned: a reserved
// Exact × Incarnation child whose context is cancelled once it is published
// is still its caller's, as a legacy reserved birth is: the prepared
// invocation owns it, beside a pure publication cancellation, and its context
// carries the child's data binding, detached from the cancellation, for the
// caller to retire it. A data binding is refused on a cancelled context, so
// without that the published child would be owned by no one.
func TestReservedExactBirthCancelledPastItsPublicationStaysOwned(t *testing.T) {
	s, parent, reservation := exactParentChild(t)
	ctx, cancel := context.WithCancel(parent.Context)
	defer cancel()
	launch, err := FreezeRunLaunch(ctx, &Run{ID: "child", ParentRunID: "parent", WorkflowName: "child-wf", Status: RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareRunInvocation(ctx, s, LaunchBirthInvocation{Preimage: launch, Reservation: cancelAfterPublish{reservation, cancel}})
	if !IsRunBirthPublicationCancellation(err, context.Canceled) || !prepared.OwnedBirth || prepared.Context == nil {
		t.Fatalf("invocation %+v error %v, want the owned child beside a pure publication cancellation", prepared, err)
	}
	format, protocol := ExactBirths.Binding()
	data, bound := RunDataBindingFrom(prepared.Context)
	if !bound || data.Header() != (RunDataHeader{RunID: "child", Format: format, Protocol: protocol, BirthID: prepared.Run.BirthID}) || prepared.Context.Err() != nil {
		t.Fatalf("the cancelled child's context binds %+v (%v), err %v; want the child's own birth, live for its retirement", data.Header(), bound, prepared.Context.Err())
	}
}

// TestExactLaunchBirthCancelledPastItsInsertStaysOwned is the same promise
// for a launch birth without a reservation (store.PersistLaunchBirth): an
// Exact × Incarnation birth inserted while its context is being cancelled
// is owned, its context bound to it, the cancellation beside it.
func TestExactLaunchBirthCancelledPastItsInsertStaysOwned(t *testing.T) {
	grantExactBirths(t)
	fsStore, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	setExactBirthsLedger(t, fsStore, ExactBirthsApplied)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p, err := FreezeRunLaunch(ctx, &Run{ID: "cancelled", WorkflowName: "wf"})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareRunInvocation(ctx, &cancelAfterInsert{FilesystemRunStore: fsStore, cancel: cancel}, LaunchBirthInvocation{Preimage: p})
	if !errors.Is(err, context.Canceled) || !prepared.OwnedBirth || prepared.Context == nil {
		t.Fatalf("invocation %+v error %v, want the owned Exact birth beside the cancellation", prepared, err)
	}
	if data, bound := RunDataBindingFrom(prepared.Context); !bound || data.Header().RunID != "cancelled" || data.Header().Protocol != IncarnationRunData {
		t.Fatalf("the cancelled birth's context binds %+v (%v), want the born run's data binding", data.Header(), bound)
	}
}
