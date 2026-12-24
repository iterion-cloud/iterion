package acptest

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/internal/acpbridge"
	"github.com/iterion-cloud/iterion/internal/acprunnertest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
)

// Plant writes ambient files into a provisioned sandbox, the way an
// operator's machine or a cloned repository would hold them. Write runs
// after the harness configuration is installed and before the launch check.
// With AfterCheck it runs after the check, just before the CLI starts: the
// CLI then meets files the check refuses, and a witness observes what the
// CLI's own configuration excludes. Etc, when set, stands for /etc in the
// launch check, which then reads the CLIs' managed directories under it.
type Plant struct {
	Write      func(home, work string) error
	AfterCheck bool
	Etc        string
}

// ScriptedProvision starts each CLI invocation with a fresh home and
// loopback endpoint. Only the scripted upstream and counters are shared.
func ScriptedProvision(t *testing.T, node, adapter, cli string, receipt acp.Receipt, released *atomic.Int32, decide func(acp.ModelInput, int32) string, plants ...Plant) acp.Provision {
	t.Helper()
	if runtime.GOOS == "windows" {
		// acp.Sandbox paths are the Linux guest's; these host directories
		// would be drive paths, which a POSIX guest layout refuses.
		t.Skip("the scripted sandbox runs the CLI pair on a POSIX host")
	}
	var requests atomic.Int32
	return func(_ context.Context, pair acp.Pair, limits acp.Limits) (acp.Sandbox, error) {
		server := httptest.NewUnstartedServer(nil)
		serve := func(_ context.Context, w http.ResponseWriter, request acp.ModelInput) (acp.ModelReply, error) {
			if request.Model != limits.Model || request.MaxTokens <= 0 {
				return acp.ModelReply{}, acp.ErrProtocol
			}
			n := requests.Add(1)
			text := decide(request, n)
			if request.Model == acprunnertest.CodexModel {
				acprunnertest.CodexReply(w, int(n), text)
			} else {
				acprunnertest.ScriptedDecision(w, text)
			}
			return acp.ModelReply{Receipt: receipt, Text: text}, nil
		}
		home, work, temp := t.TempDir(), t.TempDir(), t.TempDir()
		return acp.Sandbox{Node: node, Adapter: adapter, CLI: cli, Home: home, Work: work, Temp: temp, Gateway: "http://" + server.Listener.Addr().String(), Infer: serve,
			Start: func(ctx context.Context, program acp.Program) (io.ReadWriteCloser, error) {
				server.Config.Handler = program.Handler
				server.Start()
				if program.Config != "" {
					dir := filepath.Join(home, ".codex")
					if err := os.Mkdir(dir, 0700); err != nil {
						return nil, err
					}
					if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(program.Config), 0600); err != nil {
						return nil, err
					}
				}
				plant := func(afterCheck bool) error {
					for _, p := range plants {
						if p.Write != nil && p.AfterCheck == afterCheck {
							if err := p.Write(home, work); err != nil {
								return fmt.Errorf("plant ambient files: %w", err)
							}
						}
					}
					return nil
				}
				if err := plant(false); err != nil {
					return nil, err
				}
				// The guest's launch check, at the same point: after the
				// configuration, before the CLI starts, on the program's
				// cwd, which the profile makes the session cwd.
				check := acpbridge.CheckLaunch
				for _, p := range plants {
					if etc := p.Etc; etc != "" {
						check = func(cli string, env []string, cwd string) error {
							return acpbridge.CheckLaunchUnder(etc, cli, env, cwd)
						}
					}
				}
				if err := check(pair.CLI.Name, program.Env, program.Dir); err != nil {
					return nil, err
				}
				if err := plant(true); err != nil {
					return nil, err
				}
				version := exec.CommandContext(ctx, cli, "--version")
				version.Dir, version.Env = program.Dir, program.Env
				v, err := version.Output()
				want := map[string]string{
					"claude": pair.CLI.Version + " (Claude Code)",
					"codex":  "codex-cli " + pair.CLI.Version,
				}[pair.CLI.Name]
				if err != nil || want == "" || strings.TrimSpace(string(v)) != want {
					return nil, fmt.Errorf("unexpected CLI version for %s", pair.CLI.Name)
				}
				return acp.StartStdio(ctx, program.Command)
			},
			Release: func() { server.Close(); released.Add(1) },
		}, nil
	}
}
