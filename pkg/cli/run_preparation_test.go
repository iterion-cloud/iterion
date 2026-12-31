package cli

import (
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/detecttest"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestRunSetupFailureRetiresOnlyItsOwnBirth(t *testing.T) {
	detecttest.StageClaudeCodeHost(t)
	t.Setenv("ITERION_PROMETHEUS_ADDR", "")
	t.Setenv("ITERION_OTLP_GRPC_ENDPOINT", "")
	t.Setenv("CLAWD_OTLP_GRPC_ENDPOINT", "")
	t.Setenv("ITERION_MCP_HEALTHCHECK", "true")
	t.Setenv("ITERION_SKIP_MCP_HEALTH", "")
	for _, tc := range []struct {
		name       string
		background bool
		existing   bool
	}{
		{name: "terminal"},
		{name: "background", background: true},
		{name: "background pickup", background: true, existing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			path := filepath.Join(dir, "launch.bot")
			writeFile(t, path, `mcp_server broken_probe:
  transport: stdio
  command: "/bin/false"

workflow probe:
  entry: done
  worktree: none
  sandbox: none
  mcp:
    servers: [broken_probe]
`)
			s, err := store.New(filepath.Join(dir, "state"))
			if err != nil {
				t.Fatal(err)
			}
			opts := RunOptions{File: path, StoreDir: s.Root(), Sandbox: "none", Background: tc.background}
			if tc.background {
				opts.RunID = "managed"
			}
			var prior *store.Run
			if tc.existing {
				prior, err = s.CreateRun(t.Context(), opts.RunID, "probe", nil)
				if err != nil {
					t.Fatal(err)
				}
			}
			err = RunRun(t.Context(), opts, &Printer{W: io.Discard, Format: OutputHuman})
			if err == nil || !strings.Contains(err.Error(), "MCP health check") || !strings.Contains(err.Error(), "broken_probe") {
				t.Fatalf("want the original MCP health check error, got %v", err)
			}
			ids, err := s.ListRuns(t.Context())
			if err != nil || len(ids) != 1 {
				t.Fatalf("want exactly one run, got %v (%v)", ids, err)
			}
			run := observeStoreRun(t, s.Root(), ids[0])
			if prior != nil {
				if run.Status != prior.Status || run.CASVersion != prior.CASVersion {
					t.Fatalf("setup retired an existing run, status=%s version=%d", run.Status, run.CASVersion)
				}
				return
			}
			if run.Status != store.RunStatusFailed || !strings.Contains(run.Error, "MCP health check") || strings.Contains(run.Error, "broken_probe") {
				t.Fatalf("want a failed run with a static MCP health check diagnosis, got status=%s error=%q", run.Status, run.Error)
			}
		})
	}
}

// Telemetry starts before the log or executor exists. A malformed address
// fails synchronously without binding a socket.
func TestRunSetupFailureBeforeExecutorConstruction(t *testing.T) {
	detecttest.StageClaudeCodeHost(t)
	t.Setenv("ITERION_PROMETHEUS_ADDR", "missing_port")
	t.Setenv("ITERION_PROMETHEUS_REQUIRED", "true")
	opts, state := backgroundBirthLaunch(t)
	err := RunRun(t.Context(), opts, &Printer{W: io.Discard, Format: OutputJSON})
	if err == nil || !strings.Contains(err.Error(), "prometheus: bind missing_port") {
		t.Fatalf("want the bind failure, got %v", err)
	}
	run := observeStoreRun(t, state, opts.RunID)
	if run.Status != store.RunStatusFailed || !strings.Contains(run.Error, "telemetry") || strings.Contains(run.Error, "missing_port") {
		t.Fatalf("want a failed run with a static telemetry diagnosis, got status=%s error=%q", run.Status, run.Error)
	}
}
