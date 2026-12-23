//go:build iterion_exact

package operatormcp

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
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

// exactBornRun births run id Exact × Incarnation, running, on the store at
// dir, through the store's birth port with the exact-births grant taken and
// every ledger read applied, and returns the store and the run's binding.
func exactBornRun(t *testing.T, dir, id string) (*store.FilesystemRunStore, context.Context) {
	t.Helper()
	storetest.RequireIncarnation(t)
	storetest.GrantExactBirths(t)
	storetest.SetEveryExactBirthsLedger(t, store.ExactBirthsApplied)
	st, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	born, err := store.PrepareRunInvocation(t.Context(), st, store.NewRunInvocation{Spec: store.RunCreateSpec{ID: id, WorkflowName: "birth_probe"}})
	if err != nil {
		t.Fatal(err)
	}
	if born.Run.DataProtocol != store.IncarnationRunData || born.Run.Status != store.RunStatusRunning {
		t.Fatalf("fixture: run %s is born protocol %d, status %s, want a running Exact × Incarnation birth", id, born.Run.DataProtocol, born.Run.Status)
	}
	if err := st.WritePIDFile(id, 1); err == nil || !strings.Contains(err.Error(), "binding") {
		t.Fatalf("fixture: an unbound .pid write on the Exact run %s = %v, want refused for its binding", id, err)
	}
	return st, born.Context
}

// deadPID is the pid of a process that has ended: this test binary run as a
// runner child in mode boom, waited for.
func deadPID(t *testing.T) int {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), runnerChildEnv+"="+runnerChildBoom)
	_ = cmd.Run()
	if cmd.ProcessState == nil {
		t.Fatal("the boom child never ran")
	}
	return cmd.ProcessState.Pid()
}

// TestLocalRunCancelRepairsAStaleExactRun (#4418): local_run births Exact ×
// Incarnation runs on a store that births exact, and local_run_cancel's
// repair of one whose runner died without a terminal status (its run lock
// free, its .pid recording a dead process) removes the stale .pid under the
// run's binding, which the run's metadata requires of every writer, then
// marks the run failed_resumable.
func TestLocalRunCancelRepairsAStaleExactRun(t *testing.T) {
	s := newTestServer(t)
	st, bound := exactBornRun(t, s.StoreDir, "stale")
	dead := deadPID(t)
	if err := st.WritePIDFileContext(bound, "stale", dead); err != nil {
		t.Fatal(err)
	}
	text, isErr := call(t, s, "local_run_cancel", `{"run_id":"stale"}`)
	if isErr || !strings.Contains(text, string(store.RunStatusFailedResumable)) {
		t.Fatalf("local_run_cancel of an Exact run whose runner died: isErr=%v, want it repaired\n%s", isErr, text)
	}
	if got := observeLaunched(t, s.StoreDir, "stale"); got.Status != store.RunStatusFailedResumable {
		t.Fatalf("the repaired Exact run reads status %s, want failed_resumable", got.Status)
	}
	if pid, err := st.ReadPIDFile("stale"); err != nil || pid != 0 {
		t.Fatalf("the repaired Exact run keeps its stale .pid %d (%v)", pid, err)
	}
}

// TestRunnerPIDOfABornExactRunIsWrittenUnderItsBinding (#4418): local_run's
// spawner writes the .pid of a run its runner already birthed under the
// run's binding, which an Exact run's metadata requires; a runner that
// births the run between the spawner's read and its orphan write is met by a
// second read, and the .pid is written under the binding of the run born.
func TestRunnerPIDOfABornExactRunIsWrittenUnderItsBinding(t *testing.T) {
	st, _ := exactBornRun(t, t.TempDir(), "born")
	if err := writeSpawnedRunnerPID(st, runnerSpec{Command: runnerCommandRun, RunID: "born"}, 51); err != nil {
		t.Fatalf("writing the .pid of a local_run runner whose Exact run is born: %v", err)
	}
	if pid, err := st.ReadPIDFile("born"); err != nil || pid != 51 {
		t.Fatalf("the born Exact run's .pid reads %d (%v), want 51", pid, err)
	}

	// The first read predates the birth: the run reads not found, the
	// orphan write then meets the born Exact run's metadata.
	reads := 0
	readBeforeTheBirth := func() (context.Context, error) {
		reads++
		if reads == 1 {
			return nil, fmt.Errorf("store: observe run born: %w: %w", store.ErrRunNotFound, os.ErrNotExist)
		}
		return observeRunBinding(st, "born")()
	}
	if err := writeRunnerPID(st, "born", 52, readBeforeTheBirth); err != nil {
		t.Fatalf("writing the .pid of a run born between the read and the write: %v", err)
	}
	if pid, err := st.ReadPIDFile("born"); err != nil || pid != 52 || reads != 2 {
		t.Fatalf("the .pid of a run born between the read and the write reads %d (%v) after %d reads, want 52 after two", pid, err, reads)
	}
}
