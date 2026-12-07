package store

import (
	"context"
	"errors"
	"testing"
)

// contextsOfAnotherRun returns the contexts a reader is handed that belong
// to run other: one bound to it by the door (binding and format), one
// carrying its value format intent alone. Each refuses the door's fresh
// read of any other run, as the fixture check makes sure.
func contextsOfAnotherRun(t *testing.T, s RunStore, other, id string) map[string]context.Context {
	t.Helper()
	bound, _, err := ObserveRun(t.Context(), s, other)
	if err != nil {
		t.Fatal(err)
	}
	format, err := WithRunValueFormat(t.Context(), RunValueFormat{RunID: other, Format: LegacyValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]context.Context{"bound": bound, "format": format}
	for name, ctx := range out {
		if _, _, err := ObserveRun(ctx, s, id); !errors.Is(err, ErrRunDataIdentityChanged) && !errors.Is(err, ErrValueFormatChanged) {
			t.Fatalf("fixture: the door's fresh read of %s under the %s context of %s = %v, want a refusal", id, name, other, err)
		}
	}
	return out
}

// TestObserveRunFromDropsWhatTheContextCarriesForAnotherRun: a reader
// handed the context of another run reads the run it names. The load is
// made under the binding of the header observed for that run, and the
// caller's context is left as it was: still bound to the other run.
func TestObserveRunFromDropsWhatTheContextCarriesForAnotherRun(t *testing.T) {
	t.Parallel()
	fs, _ := observeRunFixture(t, "a", LegacyValueFormat)
	if _, err := fs.CreateRun(t.Context(), "b", "wf", nil); err != nil {
		t.Fatal(err)
	}
	foreign := contextsOfAnotherRun(t, fs, "a", "b")
	s := &interleavedStore{FilesystemRunStore: fs}
	for name, ctx := range foreign {
		bound, run, err := ObserveRunFrom(ctx, s, "b")
		if err != nil {
			t.Fatalf("ObserveRunFrom of b under the %s context of a: %v", name, err)
		}
		if run == nil || run.ID != "b" {
			t.Fatalf("ObserveRunFrom of b under the %s context of a returned %+v", name, run)
		}
		b, ok := RunDataBindingFrom(bound)
		if !ok || b.Header().RunID != "b" {
			t.Fatalf("the context returned for b is bound to %+v (bound %v), want b", b.Header(), ok)
		}
		if format, err := ValueFormatForWrite(bound, "b"); err != nil || format != LegacyValueFormat {
			t.Fatalf("the context returned for b carries format %d for b (%v)", format, err)
		}
		if _, _, err := ObserveRun(ctx, fs, "b"); !errors.Is(err, ErrRunDataIdentityChanged) && !errors.Is(err, ErrValueFormatChanged) {
			t.Fatalf("after the read of b, the caller's context reads b: %v (its binding to a was weakened)", err)
		}
	}
	if len(s.loads) != 2 {
		t.Fatalf("two reads made %d load(s), want 2", len(s.loads))
	}
	for i, load := range s.loads {
		if !load.bound || load.binding.Header().RunID != "b" || load.err != nil {
			t.Fatalf("load %d received binding %+v (bound %v), error %v; want the observed header of b", i, load.binding.Header(), load.bound, load.err)
		}
	}
}

// TestObserveRunFromLoadsTheProjectionItIsAskedFor: the options reach the
// door, a listing projection included.
func TestObserveRunFromLoadsTheProjectionItIsAskedFor(t *testing.T) {
	t.Parallel()
	fs, _ := observeRunFixture(t, "a", LegacyValueFormat)
	if _, err := fs.CreateRun(t.Context(), "b", "wf", nil); err != nil {
		t.Fatal(err)
	}
	foreign := contextsOfAnotherRun(t, fs, "a", "b")["bound"]
	s := &interleavedStore{FilesystemRunStore: fs}
	if _, run, err := ObserveRunFrom(foreign, s, "b", ListingProjection()); err != nil {
		t.Fatal(err)
	} else if !run.SourceOmitted {
		t.Fatalf("ObserveRunFrom(ListingProjection) returned a record that carries its source: %+v", run)
	}
	if len(s.loads) != 1 || !s.loads[0].listing {
		t.Fatalf("the loads = %+v, want one listing load", s.loads)
	}
}

// TestObserveRunFromKeepsWhatTheContextCarriesForTheRunItself: a reader
// handed the context of the run it reads keeps that binding. A successor
// born under the run's ID since the context was bound is refused by the
// observation, which compares that binding with the record: no load of the
// successor is made, and no record of it reaches the reader.
func TestObserveRunFromKeepsWhatTheContextCarriesForTheRunItself(t *testing.T) {
	t.Parallel()
	fs, created := observeRunFixture(t, "a", LegacyValueFormat)
	own, _, err := ObserveRun(t.Context(), fs, "a")
	if err != nil {
		t.Fatal(err)
	}
	if successor := bornAgain(t, fs, "a"); successor == created.BirthID {
		t.Fatalf("fixture: the successor %q is the birth %q", successor, created.BirthID)
	}
	s := &interleavedStore{FilesystemRunStore: fs}
	bound, run, err := ObserveRunFrom(own, s, "a")
	if !errors.Is(err, ErrRunDataIdentityChanged) || bound != nil || run != nil {
		t.Fatalf("ObserveRunFrom of a under its own binding, a successor holding its ID = (%v, %+v, %v), want ErrRunDataIdentityChanged and no run", bound, run, err)
	}
	if len(s.loads) != 0 {
		t.Fatalf("the store saw %+v, want no load: the caller's binding refuses the successor at the observation", s.loads)
	}
}

// TestObserveRunFromReadsWhatObserveRunReadsUnderAnUnboundContext: under a
// context that carries nothing, the two doors are the same read.
func TestObserveRunFromReadsWhatObserveRunReadsUnderAnUnboundContext(t *testing.T) {
	t.Parallel()
	fs, _ := observeRunFixture(t, "a", LegacyValueFormat)
	wantCtx, want, err := ObserveRun(t.Context(), fs, "a")
	if err != nil {
		t.Fatal(err)
	}
	s := &interleavedStore{FilesystemRunStore: fs}
	gotCtx, got, err := ObserveRunFrom(t.Context(), s, "a")
	if err != nil {
		t.Fatalf("ObserveRunFrom: %v", err)
	}
	if got == nil || got.ID != want.ID || got.BirthID != want.BirthID || got.Status != want.Status {
		t.Fatalf("ObserveRunFrom returned %+v, want %+v", got, want)
	}
	a, aOK := RunDataBindingFrom(wantCtx)
	b, bOK := RunDataBindingFrom(gotCtx)
	if !aOK || !bOK || a.Header() != b.Header() {
		t.Fatalf("ObserveRunFrom bound %+v (%v), ObserveRun bound %+v (%v)", b.Header(), bOK, a.Header(), aOK)
	}
	if len(s.loads) != 1 || !s.loads[0].bound || s.loads[0].err != nil {
		t.Fatalf("the store saw %+v, want one load under the observed binding, answered with the run", s.loads)
	}
}

// TestObserveRunFromRefusesWhatTheDoorRefuses: a nil context, an empty ID
// and a cancelled context are the door's own refusals, not a stripped read.
func TestObserveRunFromRefusesWhatTheDoorRefuses(t *testing.T) {
	t.Parallel()
	fs, _ := observeRunFixture(t, "a", LegacyValueFormat)
	s := &interleavedStore{FilesystemRunStore: fs}
	if _, _, err := ObserveRunFrom(nil, s, "a"); !errors.Is(err, ErrRunDataBindingRequired) {
		t.Fatalf("ObserveRunFrom under a nil context = %v, want ErrRunDataBindingRequired", err)
	}
	if _, _, err := ObserveRunFrom(t.Context(), s, ""); !errors.Is(err, ErrInvalidRunDataIdentity) {
		t.Fatalf("ObserveRunFrom of an empty run ID = %v, want ErrInvalidRunDataIdentity", err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := ObserveRunFrom(cancelled, s, "a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("ObserveRunFrom under a cancelled context = %v, want context.Canceled", err)
	}
	if len(s.loads) != 0 {
		t.Fatalf("a refused read made %d load(s)", len(s.loads))
	}
}

// mixedContextOfAnotherRunsFormat returns the context of run a bound by the
// door, carrying a value format intent for run b: what a caller hands a
// reader when it prepared the read of b beside a.
func mixedContextOfAnotherRunsFormat(t *testing.T, s RunStore, id, other string, format ValueFormat) context.Context {
	t.Helper()
	own, _, err := ObserveRun(t.Context(), s, id)
	if err != nil {
		t.Fatal(err)
	}
	mixed, err := WithRunValueFormat(own, RunValueFormat{RunID: other, Format: format})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ObserveRun(mixed, s, id); !errors.Is(err, ErrValueFormatChanged) && !errors.Is(err, ErrRunDataIdentityChanged) {
		t.Fatalf("fixture: the door's fresh read of %s under its own binding and the format intent of %s = %v, want a refusal", id, other, err)
	}
	return mixed
}

// TestObserveRunFromKeepsTheRunsOwnBindingUnderAnotherRunsFormatIntent: ctx
// carries the binding of the run it reads and a value format intent for
// another run. The read is answered: the other run's format intent refuses
// nothing of the run's own read, and the context returned is bound to the run
// read, with its own format.
func TestObserveRunFromKeepsTheRunsOwnBindingUnderAnotherRunsFormatIntent(t *testing.T) {
	t.Parallel()
	fs, _ := observeRunFixture(t, "a", LegacyValueFormat)
	if _, err := fs.CreateRun(t.Context(), "b", "wf", nil); err != nil {
		t.Fatal(err)
	}
	mixed := mixedContextOfAnotherRunsFormat(t, fs, "a", "b", LegacyValueFormat)
	s := &interleavedStore{FilesystemRunStore: fs}
	bound, run, err := ObserveRunFrom(mixed, s, "a")
	if err != nil || run == nil || run.ID != "a" {
		t.Fatalf("ObserveRunFrom of a under its own binding and the format intent of b = (%+v, %v), want the run", run, err)
	}
	if b, ok := RunDataBindingFrom(bound); !ok || b.Header() != observedHeaderOf(run) {
		t.Fatalf("the context returned for a is bound to %+v (bound %v), want the run's header %+v", b.Header(), ok, observedHeaderOf(run))
	}
	if format, err := ValueFormatForWrite(bound, "a"); err != nil || format != LegacyValueFormat {
		t.Fatalf("the context returned for a carries format %d (%v), want a's", format, err)
	}
	if len(s.loads) != 1 || !s.loads[0].bound || s.loads[0].err != nil {
		t.Fatalf("the store saw %+v, want one load under the observed binding, answered with the run", s.loads)
	}
}

// TestObserveRunFromRefusesASuccessorUnderAnotherRunsFormatIntent: under the
// same context, a successor holds the run's ID since the context was bound.
// The binding the context carries for the run is kept, and the observation
// compares it with the record: the successor is refused before any load, as
// it is under the binding alone.
func TestObserveRunFromRefusesASuccessorUnderAnotherRunsFormatIntent(t *testing.T) {
	t.Parallel()
	fs, created := observeRunFixture(t, "a", LegacyValueFormat)
	if _, err := fs.CreateRun(t.Context(), "b", "wf", nil); err != nil {
		t.Fatal(err)
	}
	mixed := mixedContextOfAnotherRunsFormat(t, fs, "a", "b", LegacyValueFormat)
	if successor := bornAgain(t, fs, "a"); successor == created.BirthID {
		t.Fatalf("fixture: the successor %q is the birth %q", successor, created.BirthID)
	}
	s := &interleavedStore{FilesystemRunStore: fs}
	bound, run, err := ObserveRunFrom(mixed, s, "a")
	if !errors.Is(err, ErrRunDataIdentityChanged) || bound != nil || run != nil {
		t.Fatalf("ObserveRunFrom of a under its own binding and another run's format intent, a successor holding a's ID = (%v, %+v, %v), want ErrRunDataIdentityChanged and no run", bound, run, err)
	}
	if len(s.loads) != 0 {
		t.Fatalf("the store saw %+v, want no load: the caller's binding refuses the successor at the observation", s.loads)
	}
}
