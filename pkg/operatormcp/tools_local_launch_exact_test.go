//go:build iterion_exact

package operatormcp

import (
	"context"
	"os"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant and ledger
// state: none calls t.Parallel (storetest.GrantExactBirths).

// An iterion child this build spawns takes the grant in its own process: the
// seams refuse outside a test binary, and a built iterion holds none.
func init() {
	runnerChildExactBirths = func() error {
		if _, err := store.GrantExactBirthsInTest(); err != nil {
			return err
		}
		_, err := store.SetEveryExactBirthsLedgerInTest(store.ExactBirthsApplied)
		return err
	}
}

// TestLocalRunIsBornExactByItsRunner (ADR-181 D3, D5, #4418): on a store
// whose policy births exact, local_run births nothing itself; its detached
// `iterion run --background --run-id` births the run from the launch
// preimage of the engine it runs. The answer is born, the document exists at
// the answer, born Exact × Incarnation, and the finished run is, field by
// field, the record a terminal `iterion run --run-id` of the same flags
// leaves in the same store directory: the child's own preimage. Once the
// runner ended no .pid of it is left: its reaper removes it under the run's
// binding, which an Exact run's metadata requires.
func TestLocalRunIsBornExactByItsRunner(t *testing.T) {
	storetest.RequireIncarnation(t)
	storetest.GrantExactBirths(t)
	storetest.SetEveryExactBirthsLedger(t, store.ExactBirthsApplied)
	f := newLaunchFixture(t)
	useTestBinaryAsRunner(t, runnerChildIterion)
	t.Setenv(runnerChildExactEnv, runnerChildExactApplied)

	a, text, isErr := localRun(context.Background(), t, f.s, map[string]any{"file_path": "launch.bot", "vars": launchVars, "start_timeout": "2m"})
	if isErr || !a.Born {
		t.Fatalf("local_run on a store that births exact: isErr=%v\n%s", isErr, text)
	}
	format, protocol := store.ExactBirths.Binding()
	at := observeLaunched(t, f.storeDir, a.RunID)
	if store.ValueFormat(at.FormatVersion) != format || at.DataProtocol != protocol || at.BirthBudget == nil {
		t.Fatalf("at local_run's answer the run reads format %d × protocol %d, birth budget %+v, want an Exact × Incarnation birth", at.FormatVersion, at.DataProtocol, at.BirthBudget)
	}
	requireRunnerStderrFile(t, f.storeDir, a)
	awaitRunnerEnd(t, f.storeDir, a)
	got := observeLaunched(t, f.storeDir, a.RunID)
	if got.Status != store.RunStatusFinished {
		t.Fatalf("the run reads status %s, want finished", got.Status)
	}

	if err := os.Rename(f.storeDir, f.storeDir+"-mcp"); err != nil {
		t.Fatal(err)
	}
	terminalLaunch(t, f, a.RunID)
	storetest.RequireSameRunRecord(t, observeLaunched(t, f.storeDir, a.RunID), observeLaunched(t, f.storeDir+"-mcp", a.RunID))
}
