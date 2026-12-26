package cli

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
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

// backgroundCancelSource is a bot of one agent node: its executor decides
// how long the node runs.
const backgroundCancelSource = `prompt work_prompt:
  Work.

schema worked:
  ok: bool

agent work:
  model: "test-model"
  output: worked
  user: work_prompt

workflow cancel_probe:
  worktree: none
  sandbox: none
  entry: work
  work -> done
`

// blockingExecutor runs every node until its context ends, and closes
// started once the first node runs.
type blockingExecutor struct {
	started chan struct{}
	once    sync.Once
}

func (e *blockingExecutor) Execute(ctx context.Context, _ ir.Node, _ map[string]any) (map[string]any, error) {
	e.once.Do(func() { close(e.started) })
	<-ctx.Done()
	return nil, ctx.Err()
}

// cancelWhileExecuting runs launch under a context it cancels once the
// launch's node runs on executor, and waits for the launch to end.
func cancelWhileExecuting(t *testing.T, executor *blockingExecutor, launch func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- launch(ctx) }()
	select {
	case <-executor.started:
	case err := <-done:
		t.Fatalf("the launch ended before its node ran: %v", err)
	case <-time.After(time.Minute):
		t.Fatal("the launch's node did not start within a minute")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("the cancelled launch did not end within a minute")
	}
}

// TestCancelledBackgroundRunRemovesTheSpawnersPID (#4418): a managed runner
// whose context ends while its run executes (the SIGTERM local_run_cancel
// sends, a --timeout) still removes, as it ends, the .pid its spawner wrote
// before the birth: the removal runs under the run's binding, past the
// context's cancellation.
func TestCancelledBackgroundRunRemovesTheSpawnersPID(t *testing.T) {
	opts, state := backgroundBirthLaunch(t)
	writeFile(t, opts.File, backgroundCancelSource)
	opts.Vars = nil
	pids := store.AsPIDStore(store.Open(state))
	if err := pids.WritePIDFile("bg", 4242); err != nil {
		t.Fatal(err)
	}
	executor := &blockingExecutor{started: make(chan struct{})}
	opts.Executor = executor
	cancelWhileExecuting(t, executor, func(ctx context.Context) error {
		return RunRun(ctx, opts, &Printer{W: io.Discard, Format: OutputJSON})
	})
	if got := observeStoreRun(t, state, "bg"); got.Status != store.RunStatusCancelled {
		t.Fatalf("the cancelled background run reads status %s, want cancelled", got.Status)
	}
	if pid, err := pids.ReadPIDFile("bg"); err != nil || pid != 0 {
		t.Fatalf("the cancelled background run left its spawner's .pid: pid=%d err=%v", pid, err)
	}
}

// TestCancelledBackgroundResumeRemovesTheSpawnersPID (#4418): a managed
// resume (`iterion resume --background`, spawned by the studio or the
// operator MCP's local_resume) whose context ends while the run executes
// still removes, as it ends, the .pid its spawner wrote: the removal runs
// under the run's binding, past the context's cancellation.
func TestCancelledBackgroundResumeRemovesTheSpawnersPID(t *testing.T) {
	opts, state := backgroundBirthLaunch(t)
	writeFile(t, opts.File, backgroundCancelSource)
	opts.Vars = nil
	opts.Background = false
	first := &blockingExecutor{started: make(chan struct{})}
	opts.Executor = first
	cancelWhileExecuting(t, first, func(ctx context.Context) error {
		return RunRun(ctx, opts, &Printer{W: io.Discard, Format: OutputJSON})
	})
	if got := observeStoreRun(t, state, "bg"); got.Status != store.RunStatusCancelled {
		t.Fatalf("fixture: the cancelled run reads status %s, want cancelled", got.Status)
	}
	pids := store.AsPIDStore(store.Open(state))
	if err := pids.WritePIDFile("bg", 4245); err != nil {
		t.Fatal(err)
	}
	resumed := &blockingExecutor{started: make(chan struct{})}
	cancelWhileExecuting(t, resumed, func(ctx context.Context) error {
		return RunResumeWithFile(ctx, opts.File, ResumeOptions{RunID: "bg", StoreDir: state, Background: true, Executor: resumed}, &Printer{W: io.Discard, Format: OutputJSON})
	})
	if got := observeStoreRun(t, state, "bg"); got.Status != store.RunStatusCancelled {
		t.Fatalf("the cancelled background resume reads status %s, want cancelled", got.Status)
	}
	if pid, err := pids.ReadPIDFile("bg"); err != nil || pid != 0 {
		t.Fatalf("the cancelled background resume left its spawner's .pid: pid=%d err=%v", pid, err)
	}
}
