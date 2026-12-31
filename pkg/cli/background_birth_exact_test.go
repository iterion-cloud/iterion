//go:build iterion_exact

package cli

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The tests of this file hold the process-wide exact-births grant and ledger
// state: none calls t.Parallel (storetest.GrantExactBirths).

// The Exact receipt is bound on a detached context if cancellation
// arrives during publication. The launch still ended by cancellation.
func TestBackgroundBirthCancelledAfterInsert(t *testing.T) {
	exactEverywhere(t)
	opts, state := backgroundBirthLaunch(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = store.WithLaunchPersistenceGuard(ctx, func(c context.Context, write func(context.Context) error) error {
		err := write(c)
		if err == nil {
			cancel()
		}
		return err
	})
	err := RunRun(ctx, opts, &Printer{W: io.Discard, Format: OutputJSON})
	r := observeStoreRun(t, state, opts.RunID)
	requireExactBirth(t, r)
	if !errors.Is(err, runtime.ErrRunCancelled) || r.Status != store.RunStatusCancelled {
		t.Fatalf("cancelled after birth: status %s, error %v", r.Status, err)
	}
}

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

// requireExactBirth fails the test unless r is born Exact × Incarnation.
func requireExactBirth(t *testing.T, r *store.Run) {
	t.Helper()
	format, protocol := store.ExactBirths.Binding()
	if store.ValueFormat(r.FormatVersion) != format || r.DataProtocol != protocol {
		t.Fatalf("run %s reads format %d × protocol %d, want an Exact × Incarnation birth", r.ID, r.FormatVersion, r.DataProtocol)
	}
}

// TestBackgroundRunRemovesTheSpawnersPIDOfAnExactRun (#4418): the .pid a
// managed runner's spawner wrote before the birth (the operator MCP's
// local_run) goes as the runner ends: the runner removes it under the
// binding of the run it birthed, which an Exact × Incarnation run's metadata
// requires of every writer.
func TestBackgroundRunRemovesTheSpawnersPIDOfAnExactRun(t *testing.T) {
	exactEverywhere(t)
	opts, state := backgroundBirthLaunch(t)
	pids := store.AsPIDStore(store.Open(state))
	if err := pids.WritePIDFile("bg", 4242); err != nil {
		t.Fatal(err)
	}
	cliBirthRun(t, opts)
	r := observeStoreRun(t, state, "bg")
	requireExactBirth(t, r)
	if r.Status != store.RunStatusFinished {
		t.Fatalf("the background run reads status %s, want finished", r.Status)
	}
	if pid, err := pids.ReadPIDFile("bg"); err != nil || pid != 0 {
		t.Fatalf("the background run of an Exact run left its spawner's .pid: pid=%d err=%v", pid, err)
	}
}

// TestManagedRunnerPIDRemovalHoldsTheRunsBinding (#4418): the .pid removal
// both managed runners share (removeManagedRunnerPID: `iterion run
// --background`, `iterion resume --background`) removes an Exact ×
// Incarnation run's .pid under the binding its context carries, which the
// run's metadata requires of every writer, past that context's
// cancellation.
func TestManagedRunnerPIDRemovalHoldsTheRunsBinding(t *testing.T) {
	exactEverywhere(t)
	opts, state := backgroundBirthLaunch(t)
	cliBirthRun(t, opts)
	st, err := store.New(state)
	if err != nil {
		t.Fatal(err)
	}
	bound, r, err := store.ObserveRunFrom(t.Context(), st, "bg")
	if err != nil {
		t.Fatal(err)
	}
	requireExactBirth(t, r)
	if err := st.WritePIDFileContext(bound, "bg", 4243); err != nil {
		t.Fatal(err)
	}
	if err := st.RemovePIDFile("bg"); err == nil {
		t.Fatal("fixture: an unbound removal of the Exact run's .pid succeeded, want it refused for the run's binding")
	}
	cancelled, cancel := context.WithCancel(bound)
	cancel()
	if err := removeManagedRunnerPID(cancelled, st, "bg"); err != nil {
		t.Fatalf("removing the Exact run's .pid under its cancelled binding: %v", err)
	}
	if pid, err := st.ReadPIDFile("bg"); err != nil || pid != 0 {
		t.Fatalf("the Exact run's .pid reads %d (%v), want removed", pid, err)
	}
}
