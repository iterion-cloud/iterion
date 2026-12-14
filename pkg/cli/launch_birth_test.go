package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// cliBirthSource is a bot of one compute node and two declared vars: it runs
// to its end with no backend.
const cliBirthSource = `vars:
  target: string = "main"
  count: int = 1

schema checked:
  ok: bool

compute check:
  output: checked
  expr:
    ok: "true"

workflow birth_probe:
  worktree: none
  sandbox: none
  entry: check
  check -> done
`

// cliBirthRun runs opts to its end and reads the run back from the store at
// dir through the read door.
func cliBirthRun(t *testing.T, opts RunOptions) {
	t.Helper()
	opts.Executor = &contextLaunchCloser{}
	if err := RunRun(t.Context(), opts, &Printer{W: io.Discard, Format: OutputJSON}); err != nil {
		t.Fatalf("RunRun(%s): %v", opts.RunID, err)
	}
}

// observeStoreRun reads run id from the filesystem store at dir through the
// read door.
func observeStoreRun(t *testing.T, dir, id string) *store.Run {
	t.Helper()
	_, r, err := store.ObserveRun(context.Background(), store.Open(dir), id)
	if err != nil {
		t.Fatalf("ObserveRun(%s, %s): %v", dir, id, err)
	}
	return r
}

// TestCLIFreshRunKeepsTheLegacyRecord is the default build's half of the
// CLI's move to the launch preimage port (ADR-181 D3, Exact P6): a fresh
// `iterion run` births its run from the preimage of the engine it runs, and
// on a store whose policy births legacy the finished run is the record
// today's path gives, field by field. Today's path is the creation spec's
// legacy birth (store.NewLegacyRunInvocation), then the same launch picking
// the run up by --run-id, which stamps and saves. Both runs live in the same
// store directory in turn, so the store's identity the execution context
// records is one.
func TestCLIFreshRunKeepsTheLegacyRecord(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "launch.bot")
	writeFile(t, path, cliBirthSource)
	state := filepath.Join(dir, "state")
	opts := RunOptions{File: path, RunID: "run", StoreDir: state, NoInteractive: true, Sandbox: "none", Vars: map[string]string{"target": "prod", "count": "3"}}

	cliBirthRun(t, opts)
	fresh := filepath.Join(dir, "fresh")
	if err := os.Rename(state, fresh); err != nil {
		t.Fatal(err)
	}

	st, err := store.New(state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PrepareRunInvocation(t.Context(), st, store.NewLegacyRunInvocation{Spec: store.RunCreateSpec{ID: "run", WorkflowName: "birth_probe", Inputs: map[string]any{"target": "prod", "count": 3}}}); err != nil {
		t.Fatalf("the creation spec's legacy birth: %v", err)
	}
	cliBirthRun(t, opts)

	got := observeStoreRun(t, fresh, "run")
	if got.Status != store.RunStatusFinished || got.FormatVersion != int(store.LegacyValueFormat) || got.BirthBudget != nil {
		t.Fatalf("the fresh run reads status %s format %d birth budget %+v, want a finished legacy run", got.Status, got.FormatVersion, got.BirthBudget)
	}
	storetest.RequireSameRunRecord(t, observeStoreRun(t, state, "run"), got)
}

// TestCLIFreshRunReadsAVarAsItsLegacyRecord: a --var whose value holds bytes
// that start no UTF-8 sequence is launched, never refused by the launch
// preimage's exact codec, and the fresh run's record is today's: one U+FFFD
// per such byte, as the legacy birth's JSON record stored it.
func TestCLIFreshRunReadsAVarAsItsLegacyRecord(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "launch.bot")
	writeFile(t, path, cliBirthSource)
	state := filepath.Join(dir, "state")
	opts := RunOptions{File: path, RunID: "run", StoreDir: state, NoInteractive: true, Sandbox: "none", Vars: map[string]string{"target": "caf\xe9\xe9"}}

	cliBirthRun(t, opts)
	fresh := filepath.Join(dir, "fresh")
	if err := os.Rename(state, fresh); err != nil {
		t.Fatal(err)
	}

	st, err := store.New(state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PrepareRunInvocation(t.Context(), st, store.NewLegacyRunInvocation{Spec: store.RunCreateSpec{ID: "run", WorkflowName: "birth_probe", Inputs: map[string]any{"target": "caf\xe9\xe9"}}}); err != nil {
		t.Fatalf("the creation spec's legacy birth: %v", err)
	}
	cliBirthRun(t, opts)

	got := observeStoreRun(t, fresh, "run")
	if got.Status != store.RunStatusFinished || got.Inputs["target"] != "caf\uFFFD\uFFFD" {
		t.Fatalf("the fresh run reads status %s and target %q, want a finished run whose target reads one U+FFFD per invalid byte", got.Status, got.Inputs["target"])
	}
	storetest.RequireSameRunRecord(t, observeStoreRun(t, state, "run"), got)
}
