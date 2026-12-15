//go:build iterion_exact

package cli

import (
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dryrun"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"github.com/iterion-cloud/iterion/pkg/valuecodec"
)

// The tests of this file hold the process-wide exact-births grant and ledger
// state: none calls t.Parallel (storetest.GrantExactBirths).

// exactEverywhere grants exact births and makes every store this test opens
// read the exact-births step applied: the stores a launcher opens itself.
func exactEverywhere(t *testing.T) {
	t.Helper()
	storetest.RequireIncarnation(t)
	storetest.GrantExactBirths(t)
	storetest.SetEveryExactBirthsLedger(t, store.ExactBirthsApplied)
}

// TestCLIFreshRunIsBornExact is the iterion_exact half of the CLI's move to
// the launch preimage port (ADR-181 D3, Exact P6): on a store whose policy
// births exact, a fresh `iterion run` births its run Exact × Incarnation from
// the preimage of the engine it runs, whose start finds the birth equal to
// its stamp, and the run finishes. A birth through the creation spec
// (store.NewLegacyRunInvocation) states the legacy binding, which this store
// refuses.
func TestCLIFreshRunIsBornExact(t *testing.T) {
	exactEverywhere(t)
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "launch.bot")
	writeFile(t, path, cliBirthSource)
	state := filepath.Join(dir, "state")
	cliBirthRun(t, RunOptions{File: path, RunID: "run", StoreDir: state, NoInteractive: true, Sandbox: "none", Vars: map[string]string{"target": "prod", "count": "3"}})
	r := observeStoreRun(t, state, "run")
	format, protocol := store.ExactBirths.Binding()
	if store.ValueFormat(r.FormatVersion) != format || r.DataProtocol != protocol || r.BirthBudget == nil || r.Status != store.RunStatusFinished {
		t.Fatalf("the fresh run reads format %d × protocol %d, birth budget %+v, status %s, want a finished Exact × Incarnation birth", r.FormatVersion, r.DataProtocol, r.BirthBudget, r.Status)
	}
}

// TestDryRunPassIsBornExact is the iterion_exact witness of the dry run's
// move to the launch preimage port (`iterion validate --exec`, ADR-181 D5c):
// each pass births its run on its disposable store under that store's birth
// policy, Exact × Incarnation here, from its own engine's preimage, and runs
// to its end. A pass born through the creation spec states the legacy
// binding, which the store refuses, and the pass ends in error.
func TestDryRunPassIsBornExact(t *testing.T) {
	exactEverywhere(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "launch.bot")
	writeFile(t, path, cliBirthSource)
	wf, _, _, err := runview.CompileWorkflowPath(path, "", store.RunTrustDefault)
	if err != nil {
		t.Fatal(err)
	}
	report, err := dryrun.Run(t.Context(), wf, dryrun.Options{Path: path})
	if err != nil {
		t.Fatalf("dryrun.Run: %v", err)
	}
	if len(report.Passes) == 0 {
		t.Fatal("the dry run made no pass")
	}
	for _, pass := range report.Passes {
		if pass.Status != string(store.RunStatusFinished) || pass.Failure != "" {
			t.Fatalf("pass (bias %v) reads status %q failure %q, want finished", pass.Bias, pass.Status, pass.Failure)
		}
	}
}

// TestCLIExactBirthRefusesAVarThatIsNoUTF8: on a store whose policy births
// exact, a fresh `iterion run` whose --var holds a byte that starts no UTF-8
// sequence is refused at its birth's seal, typed (store.ErrRunLaunchPreimage,
// the codec's ErrUnsupportedValue), and births nothing: an Exact run records
// its inputs exactly, and argv bytes that are no text have no exact value. A
// legacy store births the same launch (TestCLIFreshRunReadsAVarAsItsLegacyRecord).
func TestCLIExactBirthRefusesAVarThatIsNoUTF8(t *testing.T) {
	exactEverywhere(t)
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "launch.bot")
	writeFile(t, path, cliBirthSource)
	state := filepath.Join(dir, "state")
	err := RunRun(t.Context(), RunOptions{File: path, RunID: "run", StoreDir: state, NoInteractive: true, Sandbox: "none", Executor: &contextLaunchCloser{}, Vars: map[string]string{"target": "caf\xe9"}}, &Printer{W: io.Discard, Format: OutputJSON})
	if !errors.Is(err, store.ErrRunLaunchPreimage) || !errors.Is(err, valuecodec.ErrUnsupportedValue) {
		t.Fatalf("RunRun of a --var that is no UTF-8 on an exact store = %v, want refused at the seal, typed", err)
	}
	if _, _, err := store.ObserveRun(t.Context(), store.Open(state), "run"); !errors.Is(err, store.ErrRunNotFound) {
		t.Fatalf("the refused exact birth left a run: %v", err)
	}
}
