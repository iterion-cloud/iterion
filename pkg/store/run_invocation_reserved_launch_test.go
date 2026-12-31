//go:build linux || darwin

package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// reservedChild births the parent "parent" legacy on a fresh store, then
// reserves its child "child" (BeginRunBirth, under the child's legacy
// format) and freezes the child's launch under ctx, which carries the
// parent's binding. The reservation is unlocked when the test ends.
func reservedChild(t *testing.T, launch Run) (*FilesystemRunStore, context.Context, RunBirthReservation, *RunLaunchPreimage) {
	t.Helper()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent, err := s.CreateRun(t.Context(), "parent", "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := BindRunValueFormat(t.Context(), parent)
	if err != nil {
		t.Fatal(err)
	}
	reserve, err := WithRunValueFormat(ctx, RunValueFormat{RunID: "child", Format: LegacyValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := s.BeginRunBirth(reserve, "child")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reservation.Unlock() })
	launch.ID, launch.ParentRunID = "child", "parent"
	p, err := FreezeRunLaunch(ctx, &launch)
	if err != nil {
		t.Fatal(err)
	}
	return s, ctx, reservation, p
}

// TestReservedLaunchBirthPublishesThePreimageUnderItsReservation: a launch
// birth under a reservation (LaunchBirthInvocation.Reservation) publishes the
// child's whole launch preimage in its one publication (ADR-181 D3): the
// facts its launcher stated, the parent link, the parent's trust and binding
// (D4). It is owned as a reserved birth is, its prepared context bound to the
// child alone, and the reservation is spent.
func TestReservedLaunchBirthPublishesThePreimageUnderItsReservation(t *testing.T) {
	t.Parallel()
	s, ctx, reservation, p := reservedChild(t, Run{WorkflowName: "child-wf", FilePath: "bots/child.bot", Name: "child-run", Status: RunStatusRunning, Inputs: map[string]any{"x": "y"}})
	prepared, err := PrepareRunInvocation(ctx, s, LaunchBirthInvocation{Preimage: p, Reservation: reservation})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadRun(prepared.Context, "child")
	if err != nil {
		t.Fatal(err)
	}
	if got.ParentRunID != "parent" || got.FilePath != "bots/child.bot" || got.Name != "child-run" || got.Status != RunStatusRunning || got.Inputs["x"] != "y" || ValueFormat(got.FormatVersion) != LegacyValueFormat || got.DataProtocol != HistoricalRunData || got.CASVersion != 1 {
		t.Fatalf("the published child reads %+v, want the preimage's launch, legacy, in one write", got)
	}
	if binding, _, owned := prepared.OriginalBirth(); !prepared.OwnedBirth || !owned || binding != (RunValueFormat{RunID: "child", Format: LegacyValueFormat}) {
		t.Fatalf("the birth is owned %v, original %+v %v, want an owned legacy child", prepared.OwnedBirth, binding, owned)
	}
	if _, err := reservation.Publish(ctx, RunCreateSpec{ID: "child", Format: LegacyValueFormat}); !errors.Is(err, ErrRunBirthState) {
		t.Fatalf("a second publication of the reservation: %v, want ErrRunBirthState", err)
	}
}

// TestReservedLaunchBirthBindsTheChildNotItsParent is the choke point the
// child's writes cross (ADR-181 D4): its launcher's context carries the
// parent's binding, its data binding included, and the prepared context of
// the child carries the child's alone. A write of the child under it reaches
// the child; under the parent's binding the same write is refused.
func TestReservedLaunchBirthBindsTheChildNotItsParent(t *testing.T) {
	t.Parallel()
	s, ctx, reservation, p := reservedChild(t, Run{WorkflowName: "child-wf", Status: RunStatusRunning})
	parentBinding, err := CaptureRunDataBinding(RunDataHeader{RunID: "parent", Format: LegacyValueFormat, Protocol: HistoricalRunData})
	if err != nil {
		t.Fatal(err)
	}
	parentCtx, err := WithRunDataBinding(ctx, parentBinding)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareRunInvocation(parentCtx, s, LaunchBirthInvocation{Preimage: p, Reservation: reservation})
	if err != nil {
		t.Fatal(err)
	}
	if b, bound := RunDataBindingFrom(prepared.Context); bound {
		t.Fatalf("the child's prepared context carries the data binding of run %s, want none for a legacy child", b.Header().RunID)
	}
	if err := RequireRunValueFormat(prepared.Context, "child"); err != nil {
		t.Fatalf("the child's prepared context is not bound to the child: %v", err)
	}
	if _, err := s.AppendEvent(prepared.Context, "child", Event{Type: EventRunStarted}); err != nil {
		t.Fatalf("the child's write under its prepared context: %v", err)
	}
	if _, err := s.AppendEvent(parentCtx, "child", Event{Type: EventRunStarted}); !errors.Is(err, ErrRunDataIdentityChanged) && !errors.Is(err, ErrValueFormatChanged) {
		t.Fatalf("the child's write under its parent's binding: %v, want it refused", err)
	}
}

// TestReservedLaunchBirthRefusesAnotherFormatThanItsReservation: a
// reservation publishes only the format it was reserved for. A child whose
// parent is in another format inherits that format (ADR-181 D4), so its
// preimage is refused before anything is read or staged
// (CheckReservedLaunch), and the reservation is spent.
func TestReservedLaunchBirthRefusesAnotherFormatThanItsReservation(t *testing.T) {
	t.Parallel()
	s, ctx, reservation, _ := reservedChild(t, Run{})
	exactParent, err := WithRunValueFormat(ctx, RunValueFormat{RunID: "parent", Format: ExactValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	p, err := FreezeRunLaunch(exactParent, &Run{ID: "child", ParentRunID: "parent", Status: RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareRunInvocation(ctx, s, LaunchBirthInvocation{Preimage: p, Reservation: reservation})
	if !errors.Is(err, ErrValueFormatChanged) || prepared.OwnedBirth {
		t.Fatalf("a child inheriting another format than its reservation's: %+v, %v, want refused, owned by no one", prepared, err)
	}
	if _, err := os.Stat(filepath.Join(s.Root(), "runs", "child")); !os.IsNotExist(err) {
		t.Fatalf("the refused child left a run directory: %v", err)
	}
}

// publishOnlyReservation hides the preimage publication of the reservation it
// wraps (RunLaunchReservation): a reservation that publishes creation specs
// only.
type publishOnlyReservation struct{ RunBirthReservation }

// TestReservedLaunchBirthWithoutAPreimagePublisherPublishesItsCreationSpec:
// a reservation that publishes no preimage publishes the preimage's creation
// spec, its birth status included, in the historical format, as a
// ReservedRunInvocation does; the engine's legacy start stamps the rest.
func TestReservedLaunchBirthWithoutAPreimagePublisherPublishesItsCreationSpec(t *testing.T) {
	t.Parallel()
	s, ctx, reservation, p := reservedChild(t, Run{WorkflowName: "child-wf", FilePath: "bots/child.bot", Status: RunStatusRunning, Inputs: map[string]any{"x": "y"}})
	prepared, err := PrepareRunInvocation(ctx, s, LaunchBirthInvocation{Preimage: p, Reservation: publishOnlyReservation{reservation}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadRun(prepared.Context, "child")
	if err != nil {
		t.Fatal(err)
	}
	if got.ParentRunID != "parent" || got.WorkflowName != "child-wf" || got.FilePath != "" || got.Status != RunStatusRunning || got.Inputs["x"] != "y" || ValueFormat(got.FormatVersion) != LegacyValueFormat {
		t.Fatalf("the published child reads %+v, want its creation spec, legacy, without the launch's file path", got)
	}
}
