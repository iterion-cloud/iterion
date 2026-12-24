package acpbridge

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// AmbientSourceError refuses a launch, before the CLI starts, whose
// directories differ from the state iterion prepares for the CLI.
type AmbientSourceError struct {
	Path, Reason string
}

func (e *AmbientSourceError) Error() string {
	return "acp: launch refused: " + e.Reason + ": " + e.Path
}

// managedDirs names each pinned CLI's machine-wide managed directory under
// /etc. Codex applies the configuration, requirements, instructions and
// skills it finds there above the session's settings. Claude Code reads its
// managed policy there; its directory is refused too, without a session
// setting that would disable it.
var managedDirs = map[string]string{"claude": "claude-code", "codex": "codex"}

// CheckLaunch refuses a launch of cli ("claude" or "codex") whose state
// differs from the one the guest prepares, before the CLI starts. env is the
// CLI's complete environment; cwd is the ACP session cwd, which the caller
// makes the process cwd too.
//
// Both CLIs: the CLI's managed directory under /etc is absent or a real,
// empty directory; a symbolic link is refused, whatever its target.
//
// Claude: HOME and the session cwd are empty real directories. Claude Code
// keeps memory, settings and project state under HOME, and project files
// in the cwd.
//
// Codex reads instructions, skills and project configuration from its
// homes, from the session cwd and from the directories above it, some of
// them whatever iterion's configuration says. Its launch is admitted only
// in the state the guest creates: HOME holds the CODEX_HOME directory
// alone, CODEX_HOME holds iterion's config.toml alone, the session cwd is
// empty, and no directory above the cwd, lexically or once symbolic links
// are resolved, holds a .codex, .agents or AGENTS* entry; a directory above
// it that cannot be listed is refused. Entries are read without following
// symbolic links: a link counts as the entry it is named after.
func CheckLaunch(cli string, env []string, cwd string) error {
	return checkLaunch(cli, env, cwd, layout.etc, layout.root)
}

// CheckLaunchUnder is CheckLaunch with the managed directories read under
// etc instead of /etc: a host harness relocates them to witness the check.
func CheckLaunchUnder(etc, cli string, env []string, cwd string) error {
	return checkLaunch(cli, env, cwd, etc, layout.root)
}

// checkLaunch reads the managed directories under etc and walks up from the
// cwd to top, the filesystem root outside tests.
func checkLaunch(cli string, env []string, cwd, etc, top string) error {
	dir, ok := managedDirs[cli]
	if !ok {
		return &AmbientSourceError{Path: cli, Reason: "no launch state is defined for this CLI"}
	}
	if managed := filepath.Join(etc, dir); !absentOrEmptyDir(managed) {
		return &AmbientSourceError{Path: managed, Reason: "managed configuration directory with entries"}
	}
	home := lookup(env, "HOME")
	if cli == "claude" {
		for _, dir := range []string{home, cwd} {
			if err := cleanAbsolute(dir); err != nil {
				return err
			}
			if err := holdsOnly(dir, "", false); err != nil {
				return err
			}
		}
		return nil
	}
	codexHome := lookup(env, "CODEX_HOME")
	for _, dir := range []string{home, codexHome, cwd} {
		if err := cleanAbsolute(dir); err != nil {
			return err
		}
	}
	if filepath.Dir(codexHome) != home {
		return &AmbientSourceError{Path: codexHome, Reason: "CODEX_HOME must be a directory directly under HOME"}
	}
	for _, want := range []struct {
		dir   string
		entry string
		isDir bool
	}{
		{home, filepath.Base(codexHome), true},
		{codexHome, "config.toml", false},
		{cwd, "", false},
	} {
		if err := holdsOnly(want.dir, want.entry, want.isDir); err != nil {
			return err
		}
	}
	resolved, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return &AmbientSourceError{Path: cwd, Reason: "unresolvable session cwd"}
	}
	seen := map[string]bool{}
	for _, start := range []string{cwd, resolved} {
		for dir := filepath.Dir(start); !seen[dir]; dir = filepath.Dir(dir) {
			seen[dir] = true
			entries, err := os.ReadDir(dir)
			if err != nil {
				return &AmbientSourceError{Path: dir, Reason: "unreadable directory above the session cwd"}
			}
			for _, e := range entries {
				if name := e.Name(); name == ".codex" || name == ".agents" || strings.HasPrefix(name, "AGENTS") {
					return &AmbientSourceError{Path: filepath.Join(dir, name), Reason: "instruction source above the session cwd"}
				}
			}
			if dir == top {
				break
			}
		}
	}
	return nil
}

// cleanAbsolute admits a clean absolute path below the root.
func cleanAbsolute(dir string) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == filepath.Dir(dir) {
		return &AmbientSourceError{Path: dir, Reason: "HOME, CODEX_HOME and the session cwd must be clean absolute paths below the root"}
	}
	return nil
}

// holdsOnly admits a real directory, not a symbolic link, whose only entry
// is the named one, of the given kind, or an empty directory when entry is
// empty. It reports the first unexpected or missing entry.
func holdsOnly(dir, entry string, isDir bool) error {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return &AmbientSourceError{Path: dir, Reason: "missing or not a real directory"}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return &AmbientSourceError{Path: dir, Reason: "unreadable directory"}
	}
	found := false
	for _, e := range entries {
		if e.Name() != entry {
			return &AmbientSourceError{Path: filepath.Join(dir, e.Name()), Reason: "unexpected entry in the launch directories"}
		}
		kind := e.Type()
		if (isDir && !kind.IsDir()) || (!isDir && !kind.IsRegular()) {
			return &AmbientSourceError{Path: filepath.Join(dir, e.Name()), Reason: "entry of an unexpected kind in the launch directories"}
		}
		found = true
	}
	if entry != "" && !found {
		return &AmbientSourceError{Path: filepath.Join(dir, entry), Reason: "missing launch entry"}
	}
	return nil
}

// lookup returns the last value of key in env, the one exec gives the child.
func lookup(env []string, key string) string {
	var value string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			value = v
		}
	}
	return value
}

// absentOrEmptyDir admits a missing path or a real, empty directory. Any
// other entry, a symbolic link included, or an unreadable one is refused.
func absentOrEmptyDir(path string) bool {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil || !info.IsDir() {
		return false
	}
	entries, err := os.ReadDir(path)
	return err == nil && len(entries) == 0
}
