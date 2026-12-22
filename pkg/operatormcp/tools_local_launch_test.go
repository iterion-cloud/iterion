package operatormcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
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
// is gone. The runner's files are then released before the test's
// directories go.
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

		if err := os.Rename(f.storeDir, f.storeDir+"-mcp"); err != nil {
			t.Fatal(err)
		}
		terminalLaunch(t, f, a.RunID)
		storetest.RequireSameRunRecord(t, observeLaunched(t, f.storeDir, a.RunID), observeLaunched(t, f.storeDir+"-mcp", a.RunID))
	})

	// exited before its birth: a runner that writes "boom" to its stderr
	// and exits 3 is answered at its exit, long before start_timeout, with
	// an error that carries the exit status and the stderr, and the store
	// holds no run and no .pid of it.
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
// the exit alone.
func TestLocalRunAnswersABirthItsRunnerOutlived(t *testing.T) {
	observe, id := launchObservation(t)

	t.Run("the birth first", func(t *testing.T) {
		exited := make(chan runnerExit, 1)
		exited <- runnerExit{}
		r, err := awaitRunnerBirth(t.Context(), observe, exited, time.Minute)
		if err != nil || r == nil || r.ID != id || r.Status != store.RunStatusFinished {
			t.Fatalf("a run born and finished before the wait: %+v, %v, want it answered born", r, err)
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
		r, err := awaitRunnerBirth(t.Context(), observeAfterExit, exited, time.Minute)
		if err != nil || r == nil || r.ID != id {
			t.Fatalf("a run whose runner's exit is met before its birth: %+v, %v, want it answered born", r, err)
		}
	})
}

// TestLocalRunWaitAnswersEachEvent holds the wait's other answers: an exit
// with no birth is the runner's exit status, with the .pid its reaper could
// not remove, as is an exit pending at the deadline; the deadline with a live runner and no birth is no run and no
// error; an observation that is not the store's pure not-found is returned
// at once, a not-found joined with another cause included; the request's
// context ends the wait with its error.
func TestLocalRunWaitAnswersEachEvent(t *testing.T) {
	unborn := func(context.Context) (*store.Run, error) { return nil, unbornRun("unborn") }

	exited := make(chan runnerExit, 1)
	exited <- runnerExit{err: errors.New("exit status 3")}
	if r, err := awaitRunnerBirth(t.Context(), unborn, exited, time.Minute); r != nil || !errors.Is(err, errRunnerExitedBeforeBirth) || !strings.Contains(err.Error(), "exit status 3") || strings.Contains(err.Error(), ".pid") {
		t.Fatalf("an exit before any birth: %+v, %v, want errRunnerExitedBeforeBirth with the exit status", r, err)
	}
	pidLeft := errors.New("store: pid file: remove: permission denied")
	exited <- runnerExit{err: errors.New("exit status 3"), pid: pidLeft}
	if r, err := awaitRunnerBirth(t.Context(), unborn, exited, time.Minute); r != nil || !errors.Is(err, errRunnerExitedBeforeBirth) || !errors.Is(err, pidLeft) {
		t.Fatalf("an exit whose reaper left the .pid: %+v, %v, want errRunnerExitedBeforeBirth naming the .pid left behind", r, err)
	}

	start := time.Now()
	if r, err := awaitRunnerBirth(t.Context(), unborn, make(chan runnerExit, 1), 150*time.Millisecond); r != nil || err != nil {
		t.Fatalf("the deadline with a live runner: %+v, %v, want no run and no error", r, err)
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
		if r, err := awaitRunnerBirth(t.Context(), unborn, pending, 0); r != nil || !errors.Is(err, errRunnerExitedBeforeBirth) {
			t.Fatalf("round %d: an exit pending at the deadline: %+v, %v, want errRunnerExitedBeforeBirth", round, r, err)
		}
	}

	for name, refusal := range map[string]error{
		"deleted":            fmt.Errorf("store: run x: %w", store.ErrRunDeleted),
		"not found and more": errors.Join(unbornRun("x"), fs.ErrPermission),
	} {
		// The refusal is answered at once: a wait that took it for "not yet"
		// answers no run and no error at its deadline.
		refused := func(context.Context) (*store.Run, error) { return nil, refusal }
		if r, err := awaitRunnerBirth(t.Context(), refused, make(chan runnerExit, 1), 2*time.Second); r != nil || !errors.Is(err, refusal) {
			t.Fatalf("%s: an observation refused with %v: %+v, %v, want the refusal at once", name, refusal, r, err)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if r, err := awaitRunnerBirth(ctx, unborn, make(chan runnerExit, 1), time.Hour); r != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled request: %+v, %v, want context.Canceled", r, err)
	}
}
