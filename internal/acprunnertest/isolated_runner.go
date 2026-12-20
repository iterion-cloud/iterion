// Package acprunnertest hosts the networkless Docker runner for ACP tests.
package acprunnertest

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/envtrust"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
)

// NewIsolatedRunner exposes a single read-only fixture to __claw-runner.
// Only the launcher has the CLI pair and its loopback model. The real
// runner in the container can reach neither.
func NewIsolatedRunner(t *testing.T, binary, name, content string) sandbox.Run {
	t.Helper()
	if binary == "" {
		t.Skip("supply a static iterion binary for the isolated runner proof")
	}
	info, err := os.Stat(binary)
	if err != nil || !filepath.IsAbs(binary) || !info.Mode().IsRegular() || info.Mode()&0o001 == 0 {
		t.Fatal("expected an absolute path to a binary executable by the container user")
	}
	if !filepath.IsLocal(name) || name == "." || name != filepath.Base(name) || strings.ContainsAny(name, ",\"") {
		t.Fatal("expected a single workspace file name")
	}
	file := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	// The file is mounted individually and must be readable by uid 65534.
	if err := os.Chmod(file, 0o444); err != nil {
		t.Fatal(err)
	}
	return isolatedRunner{binary: binary, file: file, dockerHome: t.TempDir()}
}

type isolatedRunner struct {
	binary, file, dockerHome string
}

func (isolatedRunner) Driver() string { return "acp-isolated-docker" }
func (s isolatedRunner) Command(ctx context.Context, argv []string, _ sandbox.ExecOpts) *exec.Cmd {
	// This is a one-process sandbox. Docker removes the entire container
	// at exit, so the launcher's subsequent session sweep has no target.
	if n := len(argv); n < 2 || argv[n-2] != "iterion" || argv[n-1] != "__claw-runner" {
		return &exec.Cmd{Err: errors.New("no persistent runner container")}
	}
	const target = "/usr/local/bin/iterion"
	docker, err := envtrust.LookPath("docker")
	if err != nil {
		return &exec.Cmd{Err: err}
	}
	cmd := exec.CommandContext(ctx, docker, "--host=unix:///var/run/docker.sock", "run",
		"--rm", "--pull=never", "--network=none", "--read-only", "-i", "--user=65534:65534",
		"--cap-drop=ALL", "--security-opt=no-new-privileges", "--tmpfs=/tmp:rw,noexec,nosuid,nodev",
		"--mount", "type=bind,src="+s.binary+",dst="+target+",readonly",
		"--mount", "type=bind,src="+s.file+",dst=/workspace/"+filepath.Base(s.file)+",readonly",
		"--workdir=/workspace", "--env=HOME=/tmp", "--entrypoint="+target, "alpine:latest", "__claw-runner")
	// An empty Docker configuration prevents automatic forwarding of
	// client-side proxy settings. No launcher environment crosses.
	cmd.Env = []string{"HOME=" + s.dockerHome, "DOCKER_CONFIG=" + s.dockerHome}
	return cmd
}
func (isolatedRunner) Exec(context.Context, []string, sandbox.ExecOpts) (sandbox.ExecResult, error) {
	return sandbox.ExecResult{}, errors.New("no secondary command in the isolated runner")
}
func (isolatedRunner) Cleanup(context.Context) error { return nil }
