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

	"github.com/iterion-cloud/iterion/internal/acprunnertest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
)

// ScriptedProvision starts each CLI invocation with a fresh home and
// loopback endpoint. Only the scripted upstream and counters are shared.
func ScriptedProvision(t *testing.T, node, adapter, cli string, receipt acp.Receipt, released *atomic.Int32, decide func(acp.ModelInput, int32) string) acp.Provision {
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
				version := exec.CommandContext(ctx, cli, "--version")
				version.Dir, version.Env = work, program.Env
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
