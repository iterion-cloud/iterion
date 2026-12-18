package gitgateway

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	gitlib "github.com/iterion-cloud/iterion/pkg/git"
	"github.com/iterion-cloud/iterion/pkg/internal/proc"
)

// gitDrainBound bounds how long a finished git command's helpers may hold its
// output pipes before Wait gives up on them.
const gitDrainBound = 10 * time.Second

// gitHygiene is the config every git command of the gateway runs under: no
// credential helper (the forge token rides AuthEnv's header, nothing else may
// add or store one), no redirect followed (a 3xx would re-aim the token at
// another origin), and the http(s) transports only.
var gitHygiene = []string{
	"-c", "credential.helper=",
	"-c", "http.followRedirects=false",
	"-c", "protocol.allow=never",
	"-c", "protocol.http.allow=always",
	"-c", "protocol.https.allow=always",
}

// gitResult is a finished git command: its stdout, stderr and exit code
// (-1 when it did not run to an exit).
type gitResult struct {
	stdout, stderr []byte
	exitCode       int
}

// runGit runs one host-side git command of the gateway against the
// gateway's own private repositories. It is built the way the runner builds
// its git subprocesses (newGitCmd): no repository hook, no automatic
// maintenance, the redirection variables of the ambient environment dropped,
// no git config file and no template directory of the host
// (gitlib.NoHostConfigFilesEnv), nothing from the runner user's HOME (a fresh
// empty one per command, gitlib.ScratchHomeEnv), no prompt; the caller's
// GitEnv (the clone guard's proxy) applies; env adds the variables this
// command needs (its object directories). token, when set, rides the environment as a header
// bound to the forge's origin, never argv. A non-zero exit is not an error
// here: the callers read exit codes that answer a question (merge-base).
func (g *Gateway) runGit(ctx context.Context, stdin io.Reader, env []string, token string, args ...string) (gitResult, error) {
	cmd := exec.CommandContext(ctx, "git", gitlib.NoAutoMaintenance(gitlib.NoRunHooks(append(slices.Clone(gitHygiene), args...)...)...)...)
	proc.TerminateGroupOnCancel(cmd)
	proc.SetWaitDelay(cmd, gitDrainBound)
	home, cleanup, err := gitlib.ScratchHomeEnv()
	if err != nil {
		return gitResult{exitCode: -1}, fmt.Errorf("git %s: %w", args[0], err)
	}
	defer cleanup()
	base := gitlib.SanitizeEnv(append(os.Environ(), g.gitEnv...))
	base = append(append(base, home...), gitlib.NoHostConfigFilesEnv()...)
	base = append(base, "LC_ALL=C", "LANG=C")
	base = append(base, env...)
	full, err := gitlib.AuthEnv(base, g.repoURL, token)
	if err != nil {
		return gitResult{exitCode: -1}, fmt.Errorf("git %s: %w", args[0], err)
	}
	cmd.Env = full
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	res := gitResult{stdout: stdout.Bytes(), stderr: stderr.Bytes(), exitCode: -1}
	if cmd.ProcessState != nil {
		res.exitCode = cmd.ProcessState.ExitCode()
	}
	if runErr != nil {
		if _, ok := runErr.(*exec.ExitError); ok && ctx.Err() == nil {
			return res, nil
		}
		return res, fmt.Errorf("git %s: %w (stderr: %s)", args[0], runErr, strings.TrimSpace(stderr.String()))
	}
	return res, nil
}

// mustGit is runGit for a command whose non-zero exit is a failure.
func (g *Gateway) mustGit(ctx context.Context, stdin io.Reader, env []string, token string, args ...string) ([]byte, error) {
	res, err := g.runGit(ctx, stdin, env, token, args...)
	if err != nil {
		return nil, err
	}
	if res.exitCode != 0 {
		return nil, fmt.Errorf("git %s exited %d: %s", args[0], res.exitCode, strings.TrimSpace(string(res.stderr)))
	}
	return res.stdout, nil
}
