package store

import (
	"context"
	"errors"
	"io/fs"
	"testing"
)

// TestLaunchBirthInvocationOwnsItsLegacyBirth: on a store whose policy births
// legacy, a launch preimage's birth (LaunchBirthInvocation) is owned as a
// NewLegacyRunInvocation's is: OwnedBirth, the original birth snapshot of the
// receipt, and a context bound to the born run's legacy format alone, with no
// data binding. A second birth of the same ID is refused, owned by no one,
// and leaves the first run untouched.
func TestLaunchBirthInvocationOwnsItsLegacyBirth(t *testing.T) {
	t.Parallel()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	birth := func(value string) (PreparedRunInvocation, error) {
		p, err := FreezeRunLaunch(ctx, &Run{ID: "launched", WorkflowName: "wf", Inputs: map[string]any{"value": value}})
		if err != nil {
			t.Fatal(err)
		}
		return PrepareRunInvocation(ctx, s, LaunchBirthInvocation{Preimage: p})
	}
	prepared, err := birth("first")
	if err != nil {
		t.Fatal(err)
	}
	binding, expected, owned := prepared.OriginalBirth()
	if !prepared.OwnedBirth || !owned || binding != (RunValueFormat{RunID: "launched", Format: LegacyValueFormat}) || expected.Epoch != prepared.Run.ExecutionEpoch || expected.Version != 1 || expected.Status != RunStatusRunning {
		t.Fatalf("birth owned %v, original %+v %+v %v, want an owned legacy birth of its receipt", prepared.OwnedBirth, binding, expected, owned)
	}
	if id, ok := prepared.OriginalBirthID(); !ok || id != prepared.Run.BirthID {
		t.Fatalf("original birth ID %q %v, want the receipt's %q", id, ok, prepared.Run.BirthID)
	}
	if err := RequireRunValueFormat(prepared.Context, "launched"); err != nil {
		t.Fatalf("the prepared context is not bound to the born run: %v", err)
	}
	if _, bound := RunDataBindingFrom(prepared.Context); bound {
		t.Fatal("the prepared context of a legacy birth carries a data binding, which a NewLegacyRunInvocation's does not")
	}
	duplicate, err := birth("overwritten")
	if !errors.Is(err, fs.ErrExist) || duplicate.OwnedBirth || duplicate.Context != nil {
		t.Fatalf("a second birth of the ID = %+v, %v, want refused and owned by no one", duplicate, err)
	}
	if r, err := s.LoadRun(ctx, "launched"); err != nil || r.Inputs["value"] != "first" {
		t.Fatalf("the second birth changed the run: %+v %v", r, err)
	}
}

// cancelAfterInsert is a launch creator whose birth's Insert cancels its
// caller once the birth is inserted.
type cancelAfterInsert struct {
	*FilesystemRunStore
	cancel context.CancelFunc
}

func (s *cancelAfterInsert) SealRunLaunch(ctx context.Context, p *RunLaunchPreimage) (RunLaunchBirth, error) {
	birth, err := s.FilesystemRunStore.SealRunLaunch(ctx, p)
	if err != nil {
		return nil, err
	}
	return &cancellingBirth{RunLaunchBirth: birth, cancel: s.cancel}, nil
}

type cancellingBirth struct {
	RunLaunchBirth
	cancel context.CancelFunc
}

func (b *cancellingBirth) Insert(ctx context.Context) error {
	if err := b.RunLaunchBirth.Insert(ctx); err != nil {
		return err
	}
	b.cancel()
	return nil
}

func (b *cancellingBirth) receipt() (*Run, error) { return b.RunLaunchBirth.receipt() }

// TestLaunchBirthInvocationRetainsABirthCancelledAfterItsInsert: a birth
// inserted while its context is being cancelled is still the caller's, as a
// NewLegacyRunInvocation's is: the prepared invocation owns it, its context
// is bound to it, and the cancellation is returned beside it, so the caller
// retires the birth it made.
func TestLaunchBirthInvocationRetainsABirthCancelledAfterItsInsert(t *testing.T) {
	t.Parallel()
	fsStore, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &cancelAfterInsert{FilesystemRunStore: fsStore, cancel: cancel}
	p, err := FreezeRunLaunch(ctx, &Run{ID: "cancelled", WorkflowName: "wf"})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareRunInvocation(ctx, s, LaunchBirthInvocation{Preimage: p})
	if !errors.Is(err, context.Canceled) || !prepared.OwnedBirth || prepared.Context == nil {
		t.Fatalf("invocation %+v error %v, want the owned birth beside the cancellation", prepared, err)
	}
	if err := RequireRunValueFormat(context.WithoutCancel(prepared.Context), "cancelled"); err != nil {
		t.Fatal(err)
	}
	if _, err := fsStore.LoadRun(t.Context(), "cancelled"); err != nil {
		t.Fatalf("the cancelled birth is not on the store: %v", err)
	}
}

// launchCreatorHidden is a store that births no launch preimage: it is a
// RunStore and nothing else.
type launchCreatorHidden struct{ RunStore }

// TestLaunchBirthInvocationOnAStoreThatBirthsNoPreimage: a store that is no
// RunLaunchCreator births the preimage's creation spec, legacy, as a
// NewLegacyRunInvocation does on it, owned by the caller. A preimage holding
// an admission output has no creation spec, and is refused before any
// write.
func TestLaunchBirthInvocationOnAStoreThatBirthsNoPreimage(t *testing.T) {
	t.Parallel()
	fsStore, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := launchCreatorHidden{fsStore}
	ctx := t.Context()
	p, err := FreezeRunLaunch(ctx, &Run{ID: "spec-born", WorkflowName: "wf", FilePath: "/bots/wf.bot", Name: "named", Inputs: map[string]any{"value": "kept"}})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareRunInvocation(ctx, s, LaunchBirthInvocation{Preimage: p})
	if err != nil || !prepared.OwnedBirth {
		t.Fatalf("the creation spec's birth = %+v, %v, want an owned birth", prepared, err)
	}
	r, err := fsStore.LoadRun(ctx, "spec-born")
	if err != nil || r.WorkflowName != "wf" || r.Inputs["value"] != "kept" || r.FilePath != "" || r.Name == "named" || r.FormatVersion != int(LegacyValueFormat) {
		t.Fatalf("the run reads %+v (%v), want the creation spec alone, legacy", r, err)
	}
	admitted, err := FreezeRunLaunch(ctx, &Run{ID: "admitted", WorkflowName: "wf"})
	if err != nil {
		t.Fatal(err)
	}
	if err := admitted.Admit(ctx, RunLaunchAdmission{PinnedProviders: []string{"anthropic"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareRunInvocation(ctx, s, LaunchBirthInvocation{Preimage: admitted}); !errors.Is(err, ErrRunLaunchPreimage) {
		t.Fatalf("an admitted preimage on a store that births no preimage = %v, want ErrRunLaunchPreimage", err)
	}
	if _, err := fsStore.LoadRun(ctx, "admitted"); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("the refused birth wrote: %v", err)
	}
}
