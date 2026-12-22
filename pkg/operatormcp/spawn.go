package operatormcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"

	"github.com/iterion-cloud/iterion/internal/envtrust"
	"github.com/iterion-cloud/iterion/pkg/internal/proc"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// errProcessNotFound is returned by pidAlive when the probed PID no
// longer exists.
var errProcessNotFound = errors.New("operatormcp: process not found")

// runnerCommand identifies which CLI subcommand a detached runner
// invokes (the operatormcp counterpart of runview's detachedSpec).
type runnerCommand string

const (
	runnerCommandRun    runnerCommand = "run"
	runnerCommandResume runnerCommand = "resume"
)

// runnerSpec describes one detached `iterion run|resume --background`
// invocation.
type runnerSpec struct {
	Command  runnerCommand
	RunID    string
	FilePath string
	StoreDir string

	// Launch only.
	Vars                map[string]string
	Timeout             string
	MergeInto           string
	BranchName          string
	MaxCostUSD          float64
	MaxTokens           int
	MaxDuration         string
	MaxIterations       int
	MaxParallelBranches int

	// Resume only.
	Answers map[string]string
	Force   bool
	// AcceptScratchLoss forwards --accept-scratch-loss: the consent Force
	// never gives.
	AcceptScratchLoss bool
}

// buildRunnerArgs assembles the CLI argv for a runner spec. Map-valued
// flags are emitted in sorted key order so the argv is deterministic.
func buildRunnerArgs(spec runnerSpec) ([]string, error) {
	var args []string
	switch spec.Command {
	case runnerCommandRun:
		args = append(args, "run", spec.FilePath, "--background", "--run-id", spec.RunID, "--no-interactive")
		for _, k := range sortedKeys(spec.Vars) {
			args = append(args, "--var", k+"="+spec.Vars[k])
		}
		if spec.Timeout != "" {
			args = append(args, "--timeout", spec.Timeout)
		}
		if spec.MergeInto != "" {
			args = append(args, "--merge-into", spec.MergeInto)
		}
		if spec.BranchName != "" {
			args = append(args, "--branch-name", spec.BranchName)
		}
		if spec.MaxCostUSD > 0 {
			args = append(args, "--max-cost-usd", strconv.FormatFloat(spec.MaxCostUSD, 'f', -1, 64))
		}
		if spec.MaxTokens > 0 {
			args = append(args, "--max-tokens", strconv.Itoa(spec.MaxTokens))
		}
		if spec.MaxDuration != "" {
			args = append(args, "--max-duration", spec.MaxDuration)
		}
		if spec.MaxIterations > 0 {
			args = append(args, "--max-iterations", strconv.Itoa(spec.MaxIterations))
		}
		if spec.MaxParallelBranches > 0 {
			args = append(args, "--max-parallel-branches", strconv.Itoa(spec.MaxParallelBranches))
		}
	case runnerCommandResume:
		args = append(args, "resume", "--background", "--no-interactive", "--run-id", spec.RunID, "--file", spec.FilePath)
		if spec.Force {
			args = append(args, "--force")
		}
		if spec.AcceptScratchLoss {
			args = append(args, "--accept-scratch-loss")
		}
		for _, k := range sortedKeys(spec.Answers) {
			args = append(args, "--answer", k+"="+spec.Answers[k])
		}
	default:
		return nil, fmt.Errorf("operatormcp: unknown runner command %q", spec.Command)
	}
	if spec.StoreDir != "" {
		args = append(args, "--store-dir", spec.StoreDir)
	}
	return args, nil
}

// runnerBinary resolves the iterion CLI binary to spawn. Same
// resolution as runview's detached mode: a stable installed binary
// first (LocateIterionBinary skips volatile go-run build paths), PATH
// as the last resort.
//
// envtrust.LookPath, not exec.LookPath, on that last resort: which
// iterion binary the detached runner spawns is an authority question,
// and a PATH a project .env planted must not answer it (#2876, the
// class #2809 closed site by site).
func runnerBinary() (string, error) {
	if p := proc.LocateIterionBinary(); p != "" {
		return p, nil
	}
	return envtrust.LookPath("iterion")
}

// runnerStderrDir is the store-root directory local_run keeps its runners'
// stderr files in: dotted like the store's own .run-births, so no reader of
// runs/ meets it, and outside runs/<id>/, which before the birth exists only
// as the directory of the runner's .pid.
const runnerStderrDir = ".operatormcp-runners"

// openRunnerStderr creates the file the detached runner of run runID writes
// its stderr to, <storeRoot>/.operatormcp-runners/<runID>.stderr: created
// exclusively, readable and writable by the operator alone (0600, in a 0700
// directory that is a real directory, never a link). The server never
// removes it: it holds what the runner said before the birth, and for the
// runner's whole life what it writes to stderr after it (its log lines, the
// copy run.log holds, and any crash). It returns the open file and its path.
func openRunnerStderr(storeRoot, runID string) (*os.File, string, error) {
	if err := store.SanitizePathComponent("run ID", runID); err != nil {
		return nil, "", err
	}
	dir := filepath.Join(storeRoot, runnerStderrDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, "", fmt.Errorf("create the runners' stderr directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, "", fmt.Errorf("read the runners' stderr directory: %w", err)
	}
	if !info.IsDir() {
		return nil, "", fmt.Errorf("the runners' stderr directory %s is a %s, not a directory", dir, info.Mode().Type())
	}
	if info.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, "", fmt.Errorf("restrict the runners' stderr directory to its owner: %w", err)
		}
	}
	path := filepath.Join(dir, runID+".stderr")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, "", fmt.Errorf("create the runner's stderr file: %w", err)
	}
	return f, path, nil
}

// runnerExit is how a detached runner's process ended, as its reaper saw
// it. err is cmd.Wait's: nil on a zero exit status, an *exec.ExitError for a
// non-zero status or a signal, any other error for a wait that failed. pid is
// why the reaper left the runner's .pid behind, nil when it removed it or had
// none to remove.
type runnerExit struct {
	err error
	pid error
}

// String names the exit the way an *exec.ExitError does ("exit status 3",
// "signal: killed").
func (e runnerExit) String() string {
	if e.err == nil {
		return "exit status 0"
	}
	return e.err.Error()
}

// spawnDetachedRunner starts the runner subprocess in its own session
// (so it survives this MCP server's exit), writes the run's .pid file,
// and reaps the child in the background. Returns the runner PID, the
// channel its reaper delivers the runner's exit on (buffered: the reaper
// never waits for a reader), plus a non-empty warning when the runner
// started but .pid bookkeeping failed — the run is healthy in that case,
// only cancel/liveness tracking is degraded, so it must NOT be reported as
// a failed start.
//
// stderr, when non-nil, is the file the runner writes its stderr to; the
// runner holds its own handle, so the caller closes stderr once this
// returns. It is a file, never a pipe this server would drain: the runner
// outlives this server, and a pipe would break under it when the server
// exits. A nil stderr discards it.
func spawnDetachedRunner(st *store.FilesystemRunStore, spec runnerSpec, stderr *os.File) (pid int, exited <-chan runnerExit, warn string, err error) {
	bin, err := runnerBinary()
	if err != nil {
		return 0, nil, "", fmt.Errorf("locate iterion binary: %w", err)
	}
	args, err := buildRunnerArgs(spec)
	if err != nil {
		return 0, nil, "", err
	}
	cmd := exec.Command(bin, args...)
	// Observability is events.jsonl + run.log, not the runner's stdout —
	// and stdin and stdout MUST stay closed: an inherited stdout would let
	// the runner corrupt this server's JSON-RPC stream.
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	if stderr != nil {
		cmd.Stderr = stderr
	}
	cmd.SysProcAttr = detachedSysProcAttr()
	if err := cmd.Start(); err != nil {
		return 0, nil, "", err
	}
	pid = cmd.Process.Pid
	done := make(chan runnerExit, 1)

	// Spawner-side .pid write, mirroring the studio server: the
	// --background runner only removes the file on exit, it never
	// writes it.
	if pidS := store.AsPIDStore(st); pidS != nil {
		if werr := pidS.WritePIDFile(spec.RunID, pid); werr != nil {
			go reapRunner(cmd, nil, spec.RunID, done)
			return pid, done, fmt.Sprintf("runner started (pid %d) but writing its .pid failed: %v — cancel/liveness tracking is degraded for this run", pid, werr), nil
		}
		go reapRunner(cmd, st, spec.RunID, done)
		return pid, done, "", nil
	}
	go reapRunner(cmd, nil, spec.RunID, done)
	return pid, done, "", nil
}

// reapRunner waits on the child so it never lingers as a zombie while
// this MCP server lives, removes the .pid it wrote for the child from st
// (nil when it wrote none) in case the runner ended before its own deferred
// cleanup ran or that cleanup failed, and only then delivers the child's exit
// on exited: a reader told of the exit finds no .pid of this child left, or
// is told why (runnerExit.pid). The removal is compare-and-delete
// (removeRunnerPID). exited must have room for the one exit it is sent.
func reapRunner(cmd *exec.Cmd, st store.RunStore, runID string, exited chan<- runnerExit) {
	err := cmd.Wait()
	var pidErr error
	if st != nil {
		pidErr = removeRunnerPID(st, runID, cmd.Process.Pid)
	}
	exited <- runnerExit{err: err, pid: pidErr}
}

// removeRunnerPID removes run runID's .pid from st if it still records pid:
// only the .pid of THIS child may go, so a runner that lost a spawn race (its
// sibling overwrote .pid and is still executing) cannot strip the survivor's
// liveness record on its way out. A born run's .pid is removed under the
// binding of the run read through the read door, compared and removed under
// one metadata lock (store.ContextPIDStore): an Exact run's metadata refuses
// an unbound writer. While no run of that ID exists (a runner that ended
// before the birth), the .pid is an orphan sidecar and the unbound PIDStore
// removes it.
func removeRunnerPID(st store.RunStore, runID string, pid int) error {
	bound, _, err := store.ObserveRunFrom(context.Background(), st, runID, store.LockFreeObservation())
	switch {
	case err == nil:
		pids := store.AsContextPIDStore(st)
		if pids == nil {
			return fmt.Errorf("store %T keeps no .pid under a run's binding", st)
		}
		_, err := pids.RemovePIDFileIfContext(bound, runID, pid)
		return err
	case runNotBorn(err):
		pids := store.AsPIDStore(st)
		if pids == nil {
			return fmt.Errorf("store %T keeps no .pid", st)
		}
		recorded, err := pids.ReadPIDFile(runID)
		if err != nil || recorded != pid {
			return err
		}
		return pids.RemovePIDFile(runID)
	default:
		return err
	}
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
