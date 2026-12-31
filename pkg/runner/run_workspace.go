package runner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/forge"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// workspaceKind is whose directory a run executes in.
type workspaceKind int

const (
	// cloneWorkspace is the clone of the run's repository, made for the
	// delivery and removed with it.
	cloneWorkspace workspaceKind = iota
	// ownWorkspace is an empty directory, made for the delivery and removed
	// with it.
	ownWorkspace
	// parentWorkspace is the one the document of a resumed subbot names: its
	// parent's, which the run neither makes nor removes.
	parentWorkspace
)

// workspaceKindOf reads the message and, for a resumed run, its document. A
// subbot's document carries no repository: the directory it names says where
// its parent works. A clone counts even when it is not on this pod, because
// the subbot needs its files. An empty directory does not: the subbot then
// gets one of its own. A fork of a run without a repository also names its
// parent's directory, and does not work there.
func (r *Runner) workspaceKindOf(msg *queue.RunMessage, run *store.Run) workspaceKind {
	switch {
	case strings.TrimSpace(msg.RepoURL) != "":
		return cloneWorkspace
	case run == nil:
		return ownWorkspace
	case r.inClone(run.WorkDir):
		return parentWorkspace
	}
	owner := r.madeFor("workspaces", run.WorkDir)
	if owner != "" && owner != run.ID && run.ParentRunID != "" && run.ForkedFrom == "" && isDir(run.WorkDir) {
		return parentWorkspace
	}
	return ownWorkspace
}

// madeFor names the run that dir, or a directory above it, was made for under
// `<runner workdir>/<sub>`. It is empty for any other directory.
func (r *Runner) madeFor(sub, dir string) string {
	rel, err := filepath.Rel(filepath.Join(r.cfg.WorkDir, sub), dir)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return ""
	}
	owner, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
	return owner
}

func (r *Runner) inClone(dir string) bool { return r.madeFor("repos", dir) != "" }

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func (r *Runner) ownWorkspaceDir(runID string) string {
	return filepath.Join(r.cfg.WorkDir, "workspaces", runID)
}

// prepareWorkspace returns the directory a run executes in, created unless it
// is its parent's, with the baseline its commits are measured against when an
// earlier attempt banked one.
//
// When the parent's clone is not on this pod, the engine still goes to the
// directory the document names, where a tool fails on it. What is set up
// before the engine, such as the MCP servers, is rooted in an empty directory
// of the run's own: never in the runner's base directory, which holds the
// workspaces of every run.
func (r *Runner) prepareWorkspace(ctx context.Context, msg *queue.RunMessage, run *store.Run, kind workspaceKind) (dir, baseline string, err error) {
	switch kind {
	case parentWorkspace:
		if isDir(run.WorkDir) {
			return run.WorkDir, "", nil
		}
		dir, err = r.prepareRunWorkspace(msg.RunID)
		return dir, "", err
	case ownWorkspace:
		if dir, err = r.prepareRunWorkspace(msg.RunID); err != nil {
			return "", "", err
		}
		if reason := r.reExecutionReason(ctx, msg); reason != "" {
			r.recordWorkspaceReset(ctx, msg, reason)
		}
		return dir, "", nil
	}
	cloneStart := time.Now()
	dir, baseline, err = r.prepareRepoWorkspace(ctx, msg)
	// Observed on BOTH outcomes (a clone that limps 10 minutes into an
	// auth failure is exactly what the histogram exists to show), with
	// the same nil guard every other Metrics site carries.
	if r.cfg.Metrics != nil {
		r.cfg.Metrics.WorkspaceCloneDuration.Observe(time.Since(cloneStart).Seconds())
	}
	return dir, baseline, err
}

// prepareRunWorkspace empties what an earlier attempt of the run left on this
// pod: a directory that cannot be emptied refuses the run.
func (r *Runner) prepareRunWorkspace(runID string) (string, error) {
	dir := r.ownWorkspaceDir(runID)
	if err := removeRunTree(dir); err != nil {
		return "", fmt.Errorf("empty the run's directory: %w", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create the run's directory: %w", err)
	}
	if r.runWorkspaceSeam != nil {
		r.runWorkspaceSeam(dir, true)
	}
	return dir, nil
}

// removeWorkspace removes the directory made for this run, never its parent's.
func (r *Runner) removeWorkspace(runID, dir string, kind workspaceKind) {
	own := dir == r.ownWorkspaceDir(runID)
	if kind == parentWorkspace && !own {
		return
	}
	if own && r.runWorkspaceSeam != nil {
		r.runWorkspaceSeam(dir, false)
	}
	if err := removeRunTree(dir); err != nil {
		r.cfg.Logger.Warn("runner: run %s: its workspace %s stays on this pod: %v", runID, dir, err)
	}
}

// removeRunTree removes a directory whose content is the run's own, read-only
// directories included: a run that locks one (a Go module cache, `chmod -w`)
// would otherwise leave its files on the pod and have every later attempt
// refused there. It follows no symbolic link.
func removeRunTree(dir string) error {
	err := os.RemoveAll(dir)
	if err == nil {
		return nil
	}
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if d != nil && d.IsDir() {
			_ = os.Chmod(path, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

// projectDir names the project of a run, the same for each run of it, so that
// a bot finds in one run the memory it kept in another: where the repository
// is hosted (forge.HostedPath), or the runner's base directory for a run
// without one. A subbot is in the project of the run whose clone it works in,
// which its directory shows: the one it is given, or the one its document
// names when the clone is not on this pod. The URL is read from the message or
// the run's document, never from the clone, which its agents write. Once that
// document is gone the project is not named, and the subbot's own directories
// stand for it.
func (r *Runner) projectDir(ctx context.Context, logger *iterlog.Logger, msg *queue.RunMessage, resumed *store.Run, workDir string) (string, error) {
	if strings.TrimSpace(msg.RepoURL) != "" {
		return forge.HostedPath(msg.RepoURL), nil
	}
	cloned := r.madeFor("repos", workDir)
	if cloned == "" && resumed != nil {
		cloned = r.madeFor("repos", resumed.WorkDir)
	}
	if cloned == "" {
		return r.cfg.WorkDir, nil
	}
	run, err := readRun(ctx, r.cfg.Store, cloned)
	if errors.Is(err, store.ErrRunNotFound) || errors.Is(err, store.ErrRunDeleted) {
		logger.Warn("runner: run %s: its repository is not known, the document of run %s being gone: its memory is not that of the repository", msg.RunID, cloned)
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the repository of run %s: %w", cloned, err)
	}
	return forge.HostedPath(run.RepoURL), nil
}

// subbotProjectDir is the directory of the bot file a subbot runs, or of the
// bundle this pod resolved for it when the file is not here. It is empty when
// neither is known.
func subbotProjectDir(run *store.Run, bundleDir string) string {
	if dir := filepath.Dir(run.FilePath); filepath.IsAbs(dir) && isDir(dir) {
		return dir
	}
	return bundleDir
}

// runStateDir is where a run keeps, on this pod, what is neither its workspace
// nor in the store: the vault of its privacy tools, the state of its CLI
// agents and of plan mode, the tokens and tool schemas of its MCP servers. No
// other run uses it. A runner without a work directory has none to give.
func (r *Runner) runStateDir(runID string) string {
	if r.cfg.WorkDir == "" {
		return ""
	}
	return filepath.Join(r.cfg.WorkDir, "state", runID)
}

// removeRunState removes the state of a run that is over, and what its subbots
// left here before they ended on another pod. One that a resume or a rewind can
// continue keeps it: when it comes back to this pod, its privacy tools still
// restore what they masked before.
func (r *Runner) removeRunState(ctx context.Context, runID string) {
	dir := r.runStateDir(runID)
	if !isDir(dir) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	run, err := readRun(ctx, r.cfg.Store, runID)
	if err == nil && !run.Status.IsFinalSuccess() && (!run.Status.IsFinalFailure() || runview.IsRewindableRun(run)) {
		return
	}
	var subbots []string
	if err == nil {
		subbots, err = r.cfg.Store.ListChildRuns(ctx, runID)
	}
	if err == nil {
		err = removeRunTree(dir)
	}
	if err != nil {
		r.cfg.Logger.Warn("runner: run %s: its state %s stays on this pod: %v", runID, dir, err)
	}
	for _, id := range subbots {
		r.removeRunState(ctx, id)
	}
}
