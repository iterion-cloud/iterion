package runner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

// forgeRepo is a git repository the runner owns, used for the commands that
// present the run's forge token once the run may have written its clone's
// configuration. Such a command runs here instead of in the clone: its
// repository configuration is the one the runner wrote (a fresh temporary
// directory, remote.origin.url the validated repository URL), and its object
// store is the clone's, linked in, so the commits the run made are the ones
// pushed and what a fetch brings back is visible to the clone's own git.
// Nothing the run wrote — .git/config, config.worktree, include files,
// .lfsconfig, hooks — is read by these commands.
type forgeRepo struct {
	dir string
}

// newForgeRepo creates a fresh runner-owned repository for the clone at
// cloneDir. The clone's own object store is shared through a symbolic link;
// the clone's .git and that object store must both be real directories (a
// link there is refused by name rather than followed). The caller closes the
// repository once the gesture is over.
func (r *Runner) newForgeRepo(ctx context.Context, cloneDir, repoURL string) (*forgeRepo, error) {
	if cloneDir == "" {
		return nil, fmt.Errorf("the runner's repository needs the run's clone to share its objects")
	}
	gitDir := filepath.Join(cloneDir, ".git")
	if fi, err := os.Lstat(gitDir); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("the clone's %s is not a directory, so the runner's repository cannot share its objects", gitDir)
	}
	objects := filepath.Join(gitDir, "objects")
	if oi, err := os.Lstat(objects); err != nil || !oi.IsDir() {
		return nil, fmt.Errorf("the clone's %s is not a directory, so the runner's repository cannot share its objects", objects)
	}
	dir, err := os.MkdirTemp("", "iterion-forge-")
	if err != nil {
		return nil, fmt.Errorf("create the runner's repository: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(dir)
		}
	}()
	// No host config file, template or hook reaches this init (newGitCmd):
	// the repository is the runner's own.
	if err := r.runGitEnv(ctx, "", "", nil, "init", "--quiet", dir); err != nil {
		return nil, fmt.Errorf("create the runner's repository: %w", err)
	}
	// git init made an empty objects directory here; the clone's objects
	// take its place through a link.
	if err := os.RemoveAll(filepath.Join(dir, ".git", "objects")); err != nil {
		return nil, fmt.Errorf("create the runner's repository: %w", err)
	}
	if err := os.Symlink(objects, filepath.Join(dir, ".git", "objects")); err != nil {
		return nil, fmt.Errorf("create the runner's repository: %w", err)
	}
	if repoURL != "" {
		if err := r.runGit(ctx, dir, "", "config", "remote.origin.url", repoURL); err != nil {
			return nil, fmt.Errorf("configure the runner's repository: %w", err)
		}
	}
	// git-lfs reads and writes its objects under lfs.storage: the clone's
	// LFS object store, not an empty one beside this repository.
	if err := r.runGit(ctx, dir, "", "config", "lfs.storage", filepath.Join(gitDir, "lfs")); err != nil {
		return nil, fmt.Errorf("configure the runner's repository: %w", err)
	}
	ok = true
	return &forgeRepo{dir: dir}, nil
}

// close removes the runner-owned repository.
func (fr *forgeRepo) close() {
	if fr != nil && fr.dir != "" {
		_ = os.RemoveAll(fr.dir)
	}
}

// runForgeAuthEnv runs one authenticated git command in the runner-owned
// repository, with the same environment every runner git command gets
// (newGitCmd: no host config file, the clone pins, the token header scoped
// to remoteURL's origin). The clone's configuration is not read: the
// repository git opens is fr's.
func (r *Runner) runForgeAuthEnv(ctx context.Context, fr *forgeRepo, tok, remoteURL string, extraEnv []string, args ...string) error {
	_, err := r.runGitCmdIn(ctx, fr.dir, false, tok, tok, remoteURL, extraEnv, args...)
	return err
}

// runForgeAuthOut is runForgeAuthEnv returning the command's combined output
// (ls-remote).
func (r *Runner) runForgeAuthOut(ctx context.Context, fr *forgeRepo, tok, remoteURL string, extraEnv []string, args ...string) (string, error) {
	return r.runGitCmdIn(ctx, fr.dir, false, tok, tok, remoteURL, extraEnv, args...)
}
