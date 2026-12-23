package operatormcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/cli"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// launchBirthSource is a bot of one compute node and two declared vars: it
// runs to its end with no backend (the shape of pkg/cli's cliBirthSource).
const launchBirthSource = `vars:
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

// launchVars are the vars every local_run of these tests passes.
var launchVars = map[string]string{"target": "prod", "count": "3"}

// launchFixture is a local_run server on a fresh store, its working
// directory holding launchBirthSource as launch.bot.
type launchFixture struct {
	s        *Server
	dir      string
	storeDir string
	bot      string
}

// newLaunchFixture builds a launchFixture in a scratch HOME, TMPDIR and
// working directory of the test's own: the runner local_run spawns inherits
// them, and the engine it runs roots its work at its working directory.
func newLaunchFixture(t *testing.T) launchFixture {
	t.Helper()
	isolateHome(t)
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
	dir := t.TempDir()
	t.Chdir(dir)
	bot := filepath.Join(dir, "launch.bot")
	if err := os.WriteFile(bot, []byte(launchBirthSource), 0o644); err != nil {
		t.Fatal(err)
	}
	storeDir := filepath.Join(dir, "state")
	return launchFixture{s: &Server{StoreDir: storeDir, WorkDir: dir}, dir: dir, storeDir: storeDir, bot: bot}
}

// useTestBinaryAsRunner makes this test binary the iterion local_run
// spawns, acting as the runner in mode (runnerChild): ITERION_BIN names it,
// and runnerBinary must resolve it, so neither a sibling nor an installed
// iterion stands in for it.
func useTestBinaryAsRunner(t *testing.T, mode string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("locate this test binary: %v", err)
	}
	t.Setenv("ITERION_BIN", exe)
	t.Setenv(runnerChildEnv, mode)
	if bin, err := runnerBinary(); err != nil || bin != exe {
		t.Fatalf("runnerBinary resolves %q (%v), want this test binary %s: local_run would spawn another iterion", bin, err, exe)
	}
}

// localRunAnswer is local_run's answer as a client decodes it.
type localRunAnswer struct {
	RunID        string `json:"run_id"`
	Workflow     string `json:"workflow"`
	Status       string `json:"status"`
	Born         bool   `json:"born"`
	RunnerPID    int    `json:"runner_pid"`
	RunnerStderr string `json:"runner_stderr"`
	StoreDir     string `json:"store_dir"`
	Detached     bool   `json:"detached"`
	Warning      string `json:"warning"`
}

// localRun calls local_run with args under ctx and decodes an answer that is
// no error.
func localRun(ctx context.Context, t *testing.T, s *Server, args map[string]any) (localRunAnswer, string, bool) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(ctx, "local_run", raw)
	if err != nil {
		t.Fatalf("Call(local_run): %v", err)
	}
	if len(res.Content) != 1 {
		t.Fatalf("Call(local_run): want one content block, got %+v", res)
	}
	text := res.Content[0].Text
	var answer localRunAnswer
	if !res.IsError {
		if err := json.Unmarshal([]byte(text), &answer); err != nil {
			t.Fatalf("decode local_run's answer: %v\n%s", err, text)
		}
	}
	return answer, text, res.IsError
}

// awaitRunnerEnd waits until the runner local_run answered a about ended:
// its .pid is gone (a born runner removes it as it ends, the reaper once it
// reaped the runner) and, where this platform probes processes, the process
// is gone, its files released. Windows probes none (pidAlive reports every
// process gone there): a born runner removes its .pid before it releases its
// run's lock and closes run.log, and it holds its stderr file until it exits,
// so a step that needs the runner's files closed waits for them itself
// (renameReleasedStore).
func awaitRunnerEnd(t *testing.T, storeDir string, a localRunAnswer) {
	t.Helper()
	pidS := store.AsPIDStore(store.Open(storeDir))
	if pidS == nil {
		t.Fatal("the filesystem store keeps no .pid")
	}
	deadline := time.Now().Add(time.Minute)
	for {
		recorded, err := pidS.ReadPIDFile(a.RunID)
		if err != nil {
			t.Fatalf("read run %s's .pid: %v", a.RunID, err)
		}
		if recorded == 0 && errors.Is(pidAlive(a.RunnerPID), errProcessNotFound) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the runner of run %s (pid %d) has not ended: .pid records %d; its stderr ends with:\n%s", a.RunID, a.RunnerPID, recorded, runnerStderrTail(a.RunnerStderr))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// renameReleasedStore renames the store directory from to to once the runner
// of run a, which awaitRunnerEnd waited for, closed its files under from.
// Windows refuses to rename a directory while a handle is open on a file
// beneath it, and there awaitRunnerEnd returns as soon as the .pid is gone,
// possibly before the runner exits: the rename is retried on Windows until it
// succeeds or a minute passes. Elsewhere the runner is gone once
// awaitRunnerEnd returns, and a failed rename fails the test at once.
func renameReleasedStore(t *testing.T, from, to string, a localRunAnswer) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		err := os.Rename(from, to)
		if err == nil {
			return
		}
		if goruntime.GOOS != "windows" || time.Now().After(deadline) {
			t.Fatalf("rename the store %s to %s once the runner of run %s (pid %d) ended: %v; its stderr ends with:\n%s", from, to, a.RunID, a.RunnerPID, err, runnerStderrTail(a.RunnerStderr))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// requireRunnerStderrFile holds local_run's runner_stderr to its contract:
// the file sits in the store's .operatormcp-runners directory, outside runs/,
// named after the run, and only its owner reads it where the platform has
// permission bits.
func requireRunnerStderrFile(t *testing.T, storeDir string, a localRunAnswer) {
	t.Helper()
	st, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(st.Root(), runnerStderrDir, a.RunID+".stderr")
	if a.RunnerStderr != want {
		t.Fatalf("runner_stderr is %q, want %q", a.RunnerStderr, want)
	}
	rel, err := filepath.Rel(st.Root(), a.RunnerStderr)
	if err != nil || strings.HasPrefix(rel, "runs"+string(filepath.Separator)) || strings.HasPrefix(rel, "..") {
		t.Fatalf("runner_stderr %s is not a store-root file outside runs/ (%q, %v)", a.RunnerStderr, rel, err)
	}
	info, err := os.Stat(a.RunnerStderr)
	if err != nil {
		t.Fatalf("runner_stderr: %v", err)
	}
	if goruntime.GOOS != "windows" {
		dir, err := os.Stat(filepath.Dir(a.RunnerStderr))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 || dir.Mode().Perm() != 0o700 {
			t.Fatalf("runner_stderr is %v in a %v directory, want 0600 in 0700", info.Mode().Perm(), dir.Mode().Perm())
		}
	}
}

// observeLaunched reads run id of the store at dir through the read door.
func observeLaunched(t *testing.T, dir, id string) *store.Run {
	t.Helper()
	_, r, err := store.ObserveRun(context.Background(), store.Open(dir), id)
	if err != nil {
		t.Fatalf("ObserveRun(%s, %s): %v", dir, id, err)
	}
	return r
}

// terminalLaunch runs, in this process, the launch local_run handed run
// runID's runner: the argv buildRunnerArgs gives for it, mapped as the
// runner child maps it, without --background: a terminal `iterion run
// --run-id` of the same flags.
func terminalLaunch(t *testing.T, f launchFixture, runID string) {
	t.Helper()
	argv, err := buildRunnerArgs(runnerSpec{Command: runnerCommandRun, RunID: runID, FilePath: f.bot, StoreDir: f.storeDir, Vars: launchVars})
	if err != nil {
		t.Fatal(err)
	}
	opts, err := runnerChildOptions(argv)
	if err != nil {
		t.Fatal(err)
	}
	opts.Background = false
	if err := cli.RunRun(context.Background(), opts, &cli.Printer{W: &strings.Builder{}, Format: cli.OutputJSON}); err != nil {
		t.Fatalf("the terminal launch of run %s: %v", runID, err)
	}
}

// TestLocalRunWaitsForItsRunner drives local_run with this test binary as its
// runner, through each of the three events its wait answers (ADR-181 D5,
// #4418): the runner births the run itself, and the server births nothing.
func TestLocalRunWaitsForItsRunner(t *testing.T) {
	// born: on a store that births legacy, the run local_run answers born
	// exists at the answer, and finished it is, field by field, the record
	// a terminal `iterion run --run-id` of the same flags leaves in the same
	// store directory, so the store's identity the execution context
	// records is one.
	t.Run("born", func(t *testing.T) {
		f := newLaunchFixture(t)
		useTestBinaryAsRunner(t, runnerChildIterion)
		a, text, isErr := localRun(context.Background(), t, f.s, map[string]any{"file_path": "launch.bot", "vars": launchVars, "start_timeout": "2m"})
		if isErr || !a.Born || a.RunID == "" || a.Workflow != "birth_probe" {
			t.Fatalf("local_run of a bot its runner births: isErr=%v\n%s", isErr, text)
		}
		// The document exists at the answer, and the status answered is
		// the run's own: a terminal one never moves after it.
		at := observeLaunched(t, f.storeDir, a.RunID)
		if answered := store.RunStatus(a.Status); a.Status == "" || a.Status == localRunStarting || (answered.IsTerminal() && at.Status != answered) {
			t.Fatalf("local_run answered status %q; the run reads %s", a.Status, at.Status)
		}
		requireRunnerStderrFile(t, f.storeDir, a)
		awaitRunnerEnd(t, f.storeDir, a)
		got := observeLaunched(t, f.storeDir, a.RunID)
		if got.Status != store.RunStatusFinished || got.FormatVersion != int(store.LegacyValueFormat) || got.BirthBudget != nil {
			t.Fatalf("the run reads status %s format %d birth budget %+v, want a finished legacy run", got.Status, got.FormatVersion, got.BirthBudget)
		}

		renameReleasedStore(t, f.storeDir, f.storeDir+"-mcp", a)
		terminalLaunch(t, f, a.RunID)
		storetest.RequireSameRunRecord(t, observeLaunched(t, f.storeDir, a.RunID), observeLaunched(t, f.storeDir+"-mcp", a.RunID))
	})

	// exited before its birth: a runner that writes "boom" to its stderr
	// and exits 3 is answered at its exit, long before start_timeout, with
	// an error that carries the exit status and the stderr, and the store
	// holds no run, no .pid and no run directory of it: a directory with no
	// document would be a dangling run to the store's readers.
	t.Run("exited before its birth", func(t *testing.T) {
		f := newLaunchFixture(t)
		useTestBinaryAsRunner(t, runnerChildBoom)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, text, isErr := localRun(ctx, t, f.s, map[string]any{"file_path": "launch.bot", "start_timeout": "10m"})
		if !isErr || !strings.Contains(text, errRunnerExitedBeforeBirth.Error()) || !strings.Contains(text, "exit status 3") || !strings.Contains(text, "boom") {
			t.Fatalf("local_run whose runner exits 3 before any birth: isErr=%v, want its exit status and its stderr\n%s", isErr, text)
		}
		if !strings.Contains(text, filepath.Join(runnerStderrDir, "")) {
			t.Fatalf("the error names no runner stderr file:\n%s", text)
		}
		st, err := store.New(f.storeDir)
		if err != nil {
			t.Fatal(err)
		}
		ids, err := st.ListRuns(context.Background())
		if err != nil || len(ids) != 0 {
			t.Fatalf("the store holds runs %v (%v), want none", ids, err)
		}
		entries, err := os.ReadDir(filepath.Join(st.Root(), runnerStderrDir))
		if err != nil || len(entries) != 1 {
			t.Fatalf("the runners' stderr directory holds %v (%v), want one file", entries, err)
		}
		runID := strings.TrimSuffix(entries[0].Name(), ".stderr")
		if _, _, err := store.ObserveRun(context.Background(), st, runID); !errors.Is(err, store.ErrRunNotFound) {
			t.Fatalf("run %s of a runner that exited unborn: %v, want not found", runID, err)
		}
		if pid, err := store.AsPIDStore(st).ReadPIDFile(runID); err != nil || pid != 0 {
			t.Fatalf("run %s keeps a .pid %d (%v) after its runner was reaped", runID, pid, err)
		}
		if _, err := os.Lstat(filepath.Join(st.Root(), "runs", runID)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("run %s of a runner that exited unborn keeps its run directory (%v)", runID, err)
		}
	})

	// start_timeout: a runner that births nothing and stays alive is
	// answered at start_timeout with status "starting", a warning, and the
	// runner's stderr file, outside runs/; the store holds no run yet.
	t.Run("start_timeout", func(t *testing.T) {
		f := newLaunchFixture(t)
		useTestBinaryAsRunner(t, runnerChildBlock)
		release := filepath.Join(t.TempDir(), "release")
		t.Setenv(runnerChildReleaseEnv, release)
		var a localRunAnswer
		t.Cleanup(func() {
			if err := os.WriteFile(release, nil, 0o600); err != nil {
				t.Errorf("release the blocked runner: %v", err)
			}
			if a.RunID != "" {
				awaitRunnerEnd(t, f.storeDir, a)
			}
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var text string
		var isErr bool
		a, text, isErr = localRun(ctx, t, f.s, map[string]any{"file_path": "launch.bot", "start_timeout": "200ms"})
		if isErr || a.Born || a.Status != localRunStarting || a.RunnerPID <= 0 {
			t.Fatalf("local_run whose runner is still starting at start_timeout: isErr=%v\n%s", isErr, text)
		}
		if !strings.Contains(a.Warning, "start_timeout (200ms)") || !strings.Contains(a.Warning, a.RunnerStderr) {
			t.Fatalf("the starting answer warns %q, want start_timeout and the runner's stderr named", a.Warning)
		}
		requireRunnerStderrFile(t, f.storeDir, a)
		if _, _, err := store.ObserveRun(context.Background(), store.Open(f.storeDir), a.RunID); !errors.Is(err, store.ErrRunNotFound) {
			t.Fatalf("run %s of a runner still starting: %v, want not found", a.RunID, err)
		}
	})
}

// TestLocalRunRefusesAStartTimeoutBeforeAnyEffect: start_timeout is a Go
// duration, 0 included, with no upper bound; a negative or unparsable one
// is refused before the pre-flight, so nothing is spawned and nothing is
// written. The schema states the default the handler applies.
func TestLocalRunRefusesAStartTimeoutBeforeAnyEffect(t *testing.T) {
	for raw, want := range map[string]time.Duration{"": defaultLocalRunStartTimeout, "0s": 0, "200ms": 200 * time.Millisecond, "8760h": 8760 * time.Hour} {
		if got, err := localRunStartTimeout(raw); err != nil || got != want {
			t.Fatalf("start_timeout %q reads %v (%v), want %v", raw, got, err, want)
		}
	}
	f := newLaunchFixture(t)
	useTestBinaryAsRunner(t, runnerChildBoom)
	for _, raw := range []string{"-1s", "soon", "10"} {
		_, text, isErr := localRun(context.Background(), t, f.s, map[string]any{"file_path": "launch.bot", "start_timeout": raw})
		if !isErr || !strings.Contains(text, "start_timeout") {
			t.Fatalf("start_timeout %q: isErr=%v, want it refused\n%s", raw, isErr, text)
		}
	}
	if _, err := os.Stat(f.storeDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a refused start_timeout left the store %s behind: %v", f.storeDir, err)
	}
	for _, tool := range f.s.Tools() {
		if tool.Name == "local_run" && !strings.Contains(string(tool.InputSchema), fmt.Sprintf("default %s", defaultLocalRunStartTimeout)) {
			t.Fatalf("local_run's schema does not state the default start_timeout %s:\n%s", defaultLocalRunStartTimeout, tool.InputSchema)
		}
	}
}

// TestRunnerChildMapsTheRunnerArgv pins the test-side map of the runner
// child: every flag buildRunnerArgs emits for a run reaches the field
// `iterion run` sets from it (cmd/iterion/run.go), --auto-merge keeps the
// CLI's default, and a flag buildRunnerArgs does not emit is refused.
func TestRunnerChildMapsTheRunnerArgv(t *testing.T) {
	argv, err := buildRunnerArgs(runnerSpec{
		Command: runnerCommandRun, RunID: "rid", FilePath: "/w/main.bot", StoreDir: "/s/.iterion",
		Vars: map[string]string{"a": "1", "b": "x=y"}, Timeout: "30m", MergeInto: "none", BranchName: "iterion/run/x",
		MaxCostUSD: 1.5, MaxTokens: 1000, MaxDuration: "1h", MaxIterations: 3, MaxParallelBranches: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	opts, err := runnerChildOptions(argv)
	if err != nil {
		t.Fatal(err)
	}
	want := cli.RunOptions{
		File: "/w/main.bot", RunID: "rid", StoreDir: "/s/.iterion", Background: true, NoInteractive: true, AutoMerge: true,
		Vars: map[string]string{"a": "1", "b": "x=y"}, Timeout: 30 * time.Minute, MergeInto: "none", BranchName: "iterion/run/x",
		Budget: cli.BudgetOverrides{MaxCostUSD: 1.5, MaxTokens: 1000, MaxDuration: "1h", MaxIterations: 3, MaxParallelBranches: 2},
	}
	if got, wantS := fmt.Sprintf("%+v", opts), fmt.Sprintf("%+v", want); got != wantS {
		t.Fatalf("the runner child maps argv %q to\n %s\nwant\n %s", argv, got, wantS)
	}
	if _, err := runnerChildOptions(append(argv, "--preset", "p")); err == nil {
		t.Fatal("the runner child accepted a flag buildRunnerArgs does not emit")
	}
}

// launchObservation is the run the store reads once born, for the wait's
// tests: a real document, read through the read door.
func launchObservation(t *testing.T) (observe func(context.Context) (*store.Run, error), id string) {
	t.Helper()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := st.CreateRun(t.Context(), "born", "birth_probe", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateRunStatus(t.Context(), r.ID, store.RunStatusFinished, ""); err != nil {
		t.Fatal(err)
	}
	return observeLaunchedRun(st, r.ID), r.ID
}

// unbornRun is the store's answer while no run of the ID exists.
func unbornRun(id string) error {
	return fmt.Errorf("store: observe run %s: %w: %w", id, store.ErrRunNotFound, fs.ErrNotExist)
}

// TestLocalRunAnswersABirthItsRunnerOutlived: a runner can birth a small run
// and end before local_run's wait reads the store. Whichever the wait meets
// first, the birth or the exit, the run is answered born: read before the
// exit, or read once more once the exit is taken, never answered unborn on
// the exit alone; and the exit, already received, travels with the birth.
func TestLocalRunAnswersABirthItsRunnerOutlived(t *testing.T) {
	observe, id := launchObservation(t)

	t.Run("the birth first", func(t *testing.T) {
		exited := make(chan runnerExit, 1)
		exited <- runnerExit{err: errors.New("exit status 1")}
		outcome, err := awaitRunnerBirth(t.Context(), observe, exited, time.Minute)
		if r := outcome.run; err != nil || r == nil || r.ID != id || r.Status != store.RunStatusFinished {
			t.Fatalf("a run born and finished before the wait: %+v, %v, want it answered born", outcome, err)
		}
		if outcome.exit == nil || outcome.exit.String() != "exit status 1" {
			t.Fatalf("the exit pending at the birth's observation: %+v, want it with the birth", outcome.exit)
		}
	})

	t.Run("the exit first", func(t *testing.T) {
		exited := make(chan runnerExit, 1)
		exited <- runnerExit{}
		// The store reads the run only once the wait took the exit: the
		// exit is delivered before the born observation.
		observeAfterExit := func(ctx context.Context) (*store.Run, error) {
			if len(exited) > 0 {
				return nil, unbornRun(id)
			}
			return observe(ctx)
		}
		outcome, err := awaitRunnerBirth(t.Context(), observeAfterExit, exited, time.Minute)
		if err != nil || outcome.run == nil || outcome.run.ID != id || outcome.exit == nil {
			t.Fatalf("a run whose runner's exit is met before its birth: %+v, %v, want it answered born, with the exit", outcome, err)
		}
	})
}

// TestLocalRunWaitAnswersEachEvent holds the wait's other answers: an exit
// with no birth is the runner's exit status, with the cleanup its reaper
// could not finish, as is an exit pending at the deadline; the deadline with
// a live runner and no birth is no run and no error; an observation that is
// not the store's pure not-found is returned at once, a not-found joined
// with another cause included; the request's context ends the wait with its
// error.
func TestLocalRunWaitAnswersEachEvent(t *testing.T) {
	unborn := func(context.Context) (*store.Run, error) { return nil, unbornRun("unborn") }

	exited := make(chan runnerExit, 1)
	exited <- runnerExit{err: errors.New("exit status 3")}
	if outcome, err := awaitRunnerBirth(t.Context(), unborn, exited, time.Minute); outcome.run != nil || !errors.Is(err, errRunnerExitedBeforeBirth) || !strings.Contains(err.Error(), "exit status 3") || strings.Contains(err.Error(), "cleanup") {
		t.Fatalf("an exit before any birth: %+v, %v, want errRunnerExitedBeforeBirth with the exit status", outcome, err)
	}
	pidLeft := errors.New("store: pid file: remove: permission denied")
	exited <- runnerExit{err: errors.New("exit status 3"), cleanup: pidLeft}
	if outcome, err := awaitRunnerBirth(t.Context(), unborn, exited, time.Minute); outcome.run != nil || !errors.Is(err, errRunnerExitedBeforeBirth) || !errors.Is(err, pidLeft) {
		t.Fatalf("an exit whose reaper left the .pid: %+v, %v, want errRunnerExitedBeforeBirth naming the cleanup that failed", outcome, err)
	}

	start := time.Now()
	if outcome, err := awaitRunnerBirth(t.Context(), unborn, make(chan runnerExit, 1), 150*time.Millisecond); outcome.run != nil || outcome.exit != nil || err != nil {
		t.Fatalf("the deadline with a live runner: %+v, %v, want no run and no error", outcome, err)
	}
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
		t.Fatalf("the deadline answered after %s, before its 150ms", elapsed)
	}

	// An exit pending when the deadline passes is the answer, never
	// "starting": the exit and the deadline both ready, the wait takes
	// either first, and each is answered as the exit. Every round leaves
	// the choice to the select again, so the deadline's own reading of a
	// pending exit is met.
	for round := range 32 {
		pending := make(chan runnerExit, 1)
		pending <- runnerExit{err: errors.New("signal: killed")}
		if outcome, err := awaitRunnerBirth(t.Context(), unborn, pending, 0); outcome.run != nil || !errors.Is(err, errRunnerExitedBeforeBirth) {
			t.Fatalf("round %d: an exit pending at the deadline: %+v, %v, want errRunnerExitedBeforeBirth", round, outcome, err)
		}
	}

	for name, refusal := range map[string]error{
		"deleted":            fmt.Errorf("store: run x: %w", store.ErrRunDeleted),
		"not found and more": errors.Join(unbornRun("x"), fs.ErrPermission),
	} {
		// The refusal is answered at once: a wait that took it for "not yet"
		// answers no run and no error at its deadline.
		refused := func(context.Context) (*store.Run, error) { return nil, refusal }
		if outcome, err := awaitRunnerBirth(t.Context(), refused, make(chan runnerExit, 1), 2*time.Second); outcome.run != nil || !errors.Is(err, refusal) {
			t.Fatalf("%s: an observation refused with %v: %+v, %v, want the refusal at once", name, refusal, outcome, err)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if outcome, err := awaitRunnerBirth(ctx, unborn, make(chan runnerExit, 1), time.Hour); outcome.run != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled request: %+v, %v, want context.Canceled", outcome, err)
	}
}

// boomExit runs this test binary as a runner child in mode boom and returns
// how it ended, as a reaper sees it: exit status 3.
func boomExit(t *testing.T) runnerExit {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), runnerChildEnv+"="+runnerChildBoom)
	exit := runnerExit{err: cmd.Run()}
	if exit.String() != "exit status 3" {
		t.Fatalf("the boom child ended with %s, want exit status 3", exit)
	}
	return exit
}

// TestLocalRunWarnsOfARunnerThatEndedAfterTheBirth: local_run's answer about
// a runner whose exit reached its wait with the birth is born, with a
// warning when the runner ended with a non-zero status (no process executes
// the run any more, whatever status it reads) or its reaper could not remove
// its .pid, beside what the spawn warned of; a zero exit status with the
// .pid removed, or a live runner, warns of nothing; an unborn run is warned
// of as starting, never as ended.
func TestLocalRunWarnsOfARunnerThatEndedAfterTheBirth(t *testing.T) {
	runner := launchedRunner{runID: "born", pid: 77, stderrPath: "/store/.operatormcp-runners/born.stderr"}
	run := &store.Run{ID: "born", Status: store.RunStatusRunning}
	failed := boomExit(t)
	answer := launchAnswer(runner, launchOutcome{run: run, exit: &failed}, time.Minute, []string{"the spawn's warning"})
	warning, _ := answer["warning"].(string)
	if answer["born"] != true || answer["status"] != string(store.RunStatusRunning) {
		t.Fatalf("the answer about a born run whose runner ended: %v, want born with the run's status", answer)
	}
	for _, want := range []string{"the spawn's warning", "pid 77", "exit status 3", runner.stderrPath, "no process executes the run"} {
		if !strings.Contains(warning, want) {
			t.Fatalf("a runner that ended with exit status 3 after the birth warns %q, want %q in it", warning, want)
		}
	}
	pidLeft := runnerExit{cleanup: errors.New("store: pid file: remove: permission denied")}
	if warning, _ := launchAnswer(runner, launchOutcome{run: run, exit: &pidLeft}, time.Minute, nil)["warning"].(string); !strings.Contains(warning, "permission denied") || strings.Contains(warning, "no process executes") {
		t.Fatalf("a reaper that left the .pid of a born run, its runner ended 0, warns %q, want the cleanup that failed alone", warning)
	}
	for name, outcome := range map[string]launchOutcome{
		"a zero exit status": {run: run, exit: &runnerExit{}},
		"a live runner":      {run: run},
	} {
		if answer := launchAnswer(runner, outcome, time.Minute, nil); answer["born"] != true || answer["warning"] != nil {
			t.Fatalf("%s: the answer %v, want born and no warning", name, answer)
		}
	}
	unborn := launchAnswer(runner, launchOutcome{exit: &failed}, time.Minute, nil)
	if warning, _ := unborn["warning"].(string); unborn["born"] != false || unborn["status"] != localRunStarting || !strings.Contains(warning, "start_timeout (1m0s)") || strings.Contains(warning, "no process executes") {
		t.Fatalf("the answer about an unborn run: %v, want starting, warned of start_timeout alone", unborn)
	}
}

// TestRunnerReaperRemovesTheEmptyRunDirectoryOfAnUnbornRun: the reaper of a
// runner that ended before the birth removes the orphan .pid of that runner
// and the run directory the orphan write created, which no document names.
// A directory something else wrote into stays, as does the .pid of another
// runner, and a missing directory is no error.
func TestRunnerReaperRemovesTheEmptyRunDirectoryOfAnUnbornRun(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pids := store.AsPIDStore(st)
	dir := func(id string) string { return filepath.Join(st.Root(), "runs", id) }

	if err := pids.WritePIDFile("alone", 41); err != nil {
		t.Fatal(err)
	}
	if err := removeRunnerPID(st, "alone", 41); err != nil {
		t.Fatalf("reaping the unborn run's only runner: %v", err)
	}
	if _, err := os.Lstat(dir("alone")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the reaper left the empty run directory of an unborn run: %v", err)
	}

	if err := pids.WritePIDFile("shared", 41); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir("shared"), "other")
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := removeRunnerPID(st, "shared", 41); err != nil {
		t.Fatalf("reaping a runner whose run directory holds another file: %v", err)
	}
	if pid, err := pids.ReadPIDFile("shared"); err != nil || pid != 0 {
		t.Fatalf("the runner's .pid reads %d (%v), want removed", pid, err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("the reaper removed a file it did not write: %v", err)
	}

	if err := pids.WritePIDFile("sibling", 42); err != nil {
		t.Fatal(err)
	}
	if err := removeRunnerPID(st, "sibling", 41); err != nil {
		t.Fatalf("reaping a runner whose sibling's .pid is recorded: %v", err)
	}
	if pid, err := pids.ReadPIDFile("sibling"); err != nil || pid != 42 {
		t.Fatalf("the sibling's .pid reads %d (%v), want 42 kept", pid, err)
	}

	if err := removeRunnerPID(st, "never", 41); err != nil {
		t.Fatalf("reaping a runner that wrote no .pid and no directory: %v", err)
	}

	// The directory goes only as the run directory it is: a run ID of more
	// than one path component is refused, and so is a link, which stays,
	// its target untouched.
	if err := removeUnbornRunDir(pids, filepath.Join("..", "escape")); err == nil {
		t.Fatal("the reaper accepted a run ID of more than one path component")
	}
	if goruntime.GOOS != "windows" {
		target := t.TempDir()
		if err := os.MkdirAll(filepath.Join(st.Root(), "runs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, dir("linked")); err != nil {
			t.Fatal(err)
		}
		if err := removeUnbornRunDir(pids, "linked"); err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("the reaper of a run directory that is a link: %v, want it refused", err)
		}
		if info, err := os.Lstat(dir("linked")); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("the link the reaper refused reads %v (%v), want it kept", info, err)
		}
		if _, err := os.Stat(target); err != nil {
			t.Fatalf("the link's target: %v, want it kept", err)
		}
	}
}

// TestRunnerPIDBeforeTheBirthIsAnOrphanSidecar: while no run of the ID
// exists, the spawner writes the runner's .pid as an orphan sidecar, which
// the runner's reaper later removes.
func TestRunnerPIDBeforeTheBirthIsAnOrphanSidecar(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := writeRunnerPID(st, "unborn", 43, observeRunBinding(st, "unborn")); err != nil {
		t.Fatalf("writing the .pid of an unborn run: %v", err)
	}
	if pid, err := store.AsPIDStore(st).ReadPIDFile("unborn"); err != nil || pid != 43 {
		t.Fatalf("the unborn run's .pid reads %d (%v), want 43", pid, err)
	}
}
