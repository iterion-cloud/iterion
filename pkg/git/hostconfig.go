package git

import "os"

// NoHostConfigEnv is the environment that keeps a git subprocess off every
// git config this host supplies: no global or system config file
// (GIT_CONFIG_GLOBAL and GIT_CONFIG_SYSTEM point at the null device,
// GIT_CONFIG_NOSYSTEM is set), no config handed through the process
// environment (GIT_CONFIG_COUNT=0 ends the GIT_CONFIG_KEY_n/VALUE_n list,
// GIT_CONFIG_PARAMETERS is empty), and no template directory: an empty
// GIT_TEMPLATE_DIR makes `git init` and `git clone` copy no template, so
// neither a `config` nor a hook of the host's templates (GIT_TEMPLATE_DIR,
// init.templateDir or the system default) lands in a repository they create.
// A repository's own config and the command's `-c` options still apply, and
// a caller's own GIT_CONFIG_COUNT list appended after these entries is read
// from index 0. Appended after the inherited environment, these entries win.
func NoHostConfigEnv() []string {
	return []string{
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_SYSTEM=" + os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_COUNT=0",
		"GIT_CONFIG_PARAMETERS=",
		"GIT_TEMPLATE_DIR=",
	}
}
