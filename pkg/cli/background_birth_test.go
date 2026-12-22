package cli

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// backgroundBirthLaunch writes cliBirthSource and returns a managed runner's
// launch of it (--background) under --run-id bg, into the store at state.
func backgroundBirthLaunch(t *testing.T) (opts RunOptions, state string) {
	t.Helper()
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "launch.bot")
	writeFile(t, path, cliBirthSource)
	state = filepath.Join(dir, "state")
	return RunOptions{File: path, RunID: "bg", StoreDir: state, NoInteractive: true, Sandbox: "none", Background: true, Vars: map[string]string{"target": "prod", "count": "3"}}, state
}

// TestBackgroundRunBirthsARunIDThatNamesNoDocument (#4418, decision B1): a
// managed runner (`iterion run --background`, the operator MCP's local_run)
// whose --run-id names no document births the run, as a fresh `iterion run
// --run-id` does, and runs it to its end. On a store whose policy births
// legacy, the finished run is, field by field, the record the same launch
// without --background leaves in the same store directory, so the store's
// identity the execution context records is one.
func TestBackgroundRunBirthsARunIDThatNamesNoDocument(t *testing.T) {
	opts, state := backgroundBirthLaunch(t)
	cliBirthRun(t, opts)
	got := observeStoreRun(t, state, "bg")
	if got.Status != store.RunStatusFinished || got.FormatVersion != int(store.LegacyValueFormat) || got.BirthBudget != nil {
		t.Fatalf("the background run reads status %s format %d birth budget %+v, want a finished legacy run", got.Status, got.FormatVersion, got.BirthBudget)
	}
	background := filepath.Join(filepath.Dir(state), "background")
	if err := os.Rename(state, background); err != nil {
		t.Fatal(err)
	}

	opts.Background = false
	cliBirthRun(t, opts)
	storetest.RequireSameRunRecord(t, observeStoreRun(t, state, "bg"), observeStoreRun(t, background, "bg"))
}

// TestBackgroundRunClaimsThePreCreatedDocument: a detached launcher that
// pre-created the run's document (the studio) hands it to its managed
// runner, which claims it and births no second run: the document keeps its
// birth instant and the provenance its launcher stored, and the run finishes.
func TestBackgroundRunClaimsThePreCreatedDocument(t *testing.T) {
	opts, state := backgroundBirthLaunch(t)
	st, err := store.New(state)
	if err != nil {
		t.Fatal(err)
	}
	created, err := st.CreateRun(t.Context(), "bg", "birth_probe", map[string]any{"target": "prod", "count": "3"})
	if err != nil {
		t.Fatal(err)
	}
	created.Source = &store.RunSource{Kind: store.RunSourceKindSchedule, ScheduleID: "nightly"}
	if err := st.SaveRun(t.Context(), created); err != nil {
		t.Fatal(err)
	}

	cliBirthRun(t, opts)
	got := observeStoreRun(t, state, "bg")
	if got.Status != store.RunStatusFinished || !got.CreatedAt.Equal(created.CreatedAt) || got.Source == nil || got.Source.ScheduleID != "nightly" {
		t.Fatalf("the claimed run reads status %s, created %s (pre-created %s), source %+v; want the pre-created document finished", got.Status, got.CreatedAt, created.CreatedAt, got.Source)
	}
}

// TestBackgroundRunBirthsNoRunADeletionRemoved: a managed runner handed the
// ID of a document deleted before it read it (a studio run deleted between
// its pre-create and its runner's start) births no run of that ID: the
// deletion's tombstone refuses it (cliRunTrust reads the deletion as an
// error, not an absence, and the birth's own write refuses the tombstone),
// no record is written beside the tombstone, and the store reads the run
// deleted.
func TestBackgroundRunBirthsNoRunADeletionRemoved(t *testing.T) {
	opts, state := backgroundBirthLaunch(t)
	st, err := store.New(state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRun(t.Context(), "bg", "birth_probe", nil); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteRun(t.Context(), "bg"); err != nil {
		t.Fatal(err)
	}

	opts.Executor = &contextLaunchCloser{}
	err = RunRun(t.Context(), opts, &Printer{W: io.Discard, Format: OutputJSON})
	if !errors.Is(err, store.ErrRunDeleted) {
		t.Fatalf("a background run of a deleted run's ID = %v, want refused by its tombstone (store.ErrRunDeleted)", err)
	}
	if _, _, err := store.ObserveRun(t.Context(), store.Open(state), "bg"); !errors.Is(err, store.ErrRunDeleted) {
		t.Fatalf("the deleted run reads %v, want store.ErrRunDeleted", err)
	}
	if _, err := os.Stat(filepath.Join(state, "runs", "bg", "run.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the refused background run wrote a record beside the deleted run's tombstone: %v", err)
	}
}
