package git

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/iterion-cloud/iterion/internal/envtrust"
)

// NoHostConfigFilesEnv is the environment that keeps a git subprocess off
// every git config FILE this host supplies: no global or system config file
// (GIT_CONFIG_GLOBAL and GIT_CONFIG_SYSTEM point at the null device, which
// also covers $XDG_CONFIG_HOME/git/config, and GIT_CONFIG_NOSYSTEM is set),
// and no template directory: an empty GIT_TEMPLATE_DIR makes `git init` and
// `git clone` copy no template, so neither a `config` nor a hook of the
// host's templates (GIT_TEMPLATE_DIR, init.templateDir or the system
// default) lands in a repository they create. The config the process
// environment hands git (GIT_CONFIG_COUNT with GIT_CONFIG_KEY_n /
// GIT_CONFIG_VALUE_n, GIT_CONFIG_PARAMETERS) still applies, as do the
// repository's own config and the command's `-c` options. Appended after the
// inherited environment, these entries win.
func NoHostConfigFilesEnv() []string {
	return []string{
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_SYSTEM=" + os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TEMPLATE_DIR=",
	}
}

// NoHostConfigEnv is the environment that keeps a git subprocess off every
// git config this host supplies: the config files and templates
// (NoHostConfigFilesEnv), and the config handed through the process
// environment (GIT_CONFIG_COUNT=0 ends the GIT_CONFIG_KEY_n/VALUE_n list,
// GIT_CONFIG_PARAMETERS is empty). A repository's own config and the
// command's `-c` options still apply, and a caller's own GIT_CONFIG_COUNT list
// appended after these entries is read from index 0. Appended after the
// inherited environment, these entries win.
func NoHostConfigEnv() []string {
	return append(NoHostConfigFilesEnv(),
		"GIT_CONFIG_COUNT=0",
		"GIT_CONFIG_PARAMETERS=",
	)
}

// lfsFilterConfig is the filter configuration `git lfs install` writes
// (git-lfs 3.4.1, `git lfs install --skip-repo` into an empty HOME):
// TestLFSFilterConfig_IsWhatGitLFSInstallWrites holds the two together.
var lfsFilterConfig = []ConfigEntry{
	{"filter.lfs.required", "true"},
	{"filter.lfs.clean", "git-lfs clean -- %f"},
	{"filter.lfs.smudge", "git-lfs smudge -- %f"},
	{"filter.lfs.process", "git-lfs filter-process"},
}

// LFSFilterConfig returns the Git LFS filter configuration when git-lfs is
// on PATH, and nothing otherwise. A git command that reads no host config
// file (NoHostConfigFilesEnv) loses the filter `git lfs install` wrote into
// the global or system config; handing it this configuration keeps Git LFS
// paths smudged on checkout and cleaned on add, with the git-lfs binary the
// host provides. The lookup goes through envtrust (LookPath): a PATH a
// project's `.env` planted names no program.
func LFSFilterConfig() []ConfigEntry {
	if _, err := envtrust.LookPath("git-lfs"); err != nil {
		return nil
	}
	return append([]ConfigEntry(nil), lfsFilterConfig...)
}

// ScratchHomeEnv creates an empty directory and returns the environment
// that makes it a git subprocess's HOME (and XDG_CONFIG_HOME under it),
// with no terminal prompt and GIT_ASKPASS and SSH_ASKPASS set empty, which
// git reads as "no askpass program" without falling back to core.askPass.
// Nothing under the host user's home directory — a .netrc, a config file
// a git helper reads from HOME — reaches the command. cleanup removes the
// directory; call it once the command has ended.
func ScratchHomeEnv() (env []string, cleanup func(), err error) {
	home, err := os.MkdirTemp("", "iterion-git-home-")
	if err != nil {
		return nil, nil, fmt.Errorf("git: create an empty HOME for git: %w", err)
	}
	return []string{
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=",
		"SSH_ASKPASS=",
	}, func() { _ = os.RemoveAll(home) }, nil
}

// HostIsolation is how git commands run under a registered root keep off
// the host's git config: Env is appended to the inherited environment, then
// Config as git config carried in the environment (AppendConfigEnv).
type HostIsolation struct {
	Env    []string
	Config []ConfigEntry
}

// isolatedRoots holds the roots registered by IsolateRoot, cleaned, each
// with its HostIsolation.
var isolatedRoots sync.Map

// IsolateRoot makes every git command iterion runs in root (`-C root`, a
// working directory under it) take iso: the server registers the clone of a
// repository someone else controls (NoHostConfigEnv), the runner the clones
// of its runs (NoHostConfigFilesEnv and the Git LFS filters). A registration
// lasts for the process's life, the directory removed or not: a removal
// racing a new clone at the same root never leaves that clone's commands on
// the host's config. The deepest registered root a directory lies under
// decides.
func IsolateRoot(root string, iso HostIsolation) {
	if root != "" {
		isolatedRoots.Store(absClean(root), iso)
	}
}

// absClean is path made absolute against the working directory and
// cleaned, so a root registered relative and a directory named absolute
// (or the other way round) compare; a path Abs cannot resolve stays as
// cleaned.
func absClean(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return filepath.Clean(path)
}

// HostIsolationEnv returns env with the isolation of the deepest registered
// root dir lies under (IsolateRoot) appended, and env unchanged when dir lies
// under none. Its one error is AppendConfigEnv's: a GIT_CONFIG_COUNT in env
// that is not a non-negative integer.
func HostIsolationEnv(dir string, env []string) ([]string, error) {
	if dir == "" {
		return env, nil
	}
	for d := absClean(dir); ; {
		if v, ok := isolatedRoots.Load(d); ok {
			iso := v.(HostIsolation)
			out := append(append(make([]string, 0, len(env)+len(iso.Env)), env...), iso.Env...)
			return AppendConfigEnv(out, iso.Config...)
		}
		parent := filepath.Dir(d)
		if parent == d {
			return env, nil
		}
		d = parent
	}
}
