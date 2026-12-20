package isolated

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/acpbridge"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
)

func TestDockerPlacementContract(t *testing.T) {
	t.Parallel()
	id := "sha256:" + strings.Repeat("a", 64)
	for _, cfg := range []Docker{{}, {Image: "repo:latest"}, {Image: "repo@" + id}, {Image: id[:20]}, {Image: id, ControlTimeout: -1}, {Image: id, MaxRequestBytes: -1}} {
		if _, err := cfg.Provisioner(t.Context()); err == nil {
			t.Fatal("invalid placement admitted")
		}
	}
	d := localDocker{Docker: Docker{Image: id}}
	args := d.createArgs()
	for _, required := range []string{"--pull=never", "--rm", "--network=none", "--read-only", "--no-healthcheck", "--log-driver=none", "--user=65534:65534", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--tmpfs=/tmp:rw,noexec,nosuid,nodev,mode=1777", "--entrypoint=" + acpbridge.Guest} {
		if !slices.Contains(args, required) {
			t.Errorf("missing %s", required)
		}
	}
	if args[len(args)-1] != id {
		t.Fatal("image not selected by ID")
	}
	for _, arg := range args {
		for _, prefix := range []string{"--env", "--mount", "--volume", "--privileged", "--cap-add", "--device", "--pid", "--ipc", "--publish", "--add-host", "-v", "-e"} {
			if strings.HasPrefix(arg, prefix) {
				t.Fatalf("unexpected option %s", prefix)
			}
		}
	}
}

func TestReleaseAfterCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX sh")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "docker")
	id := strings.Repeat("b", 64)
	// Only known fixture values enter the trace, never a command environment.
	code := `#!/bin/sh
set -eu
[ "$1" = "` + daemon + `" ] && [ "$HOME" = "$PWD" ] && [ "$DOCKER_CONFIG" = "$PWD" ] || exit 1
case "$2" in
 create) printf '%s\n' '` + id + `' ;;
 rm)
  [ "$3" = --force ] && [ "$4" = --volumes ] && [ "$5" = "` + id + `" ] || exit 1
  printf x >> "$0.released"
  ;;
 *) exit 1 ;;
esac
`
	if err := os.WriteFile(script, []byte(code), 0700); err != nil {
		t.Fatal(err)
	}
	d := localDocker{Docker: Docker{Image: "sha256:" + strings.Repeat("a", 64)}, path: script}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, err := d.provision(ctx, acp.Pair{}, acp.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	s.Release()
	s.Release()
	if _, err := d.provision(ctx, acp.Pair{}, acp.Limits{}); !errors.Is(err, context.Canceled) {
		t.Fatal("started a cancelled placement")
	}
	if data, err := os.ReadFile(script + ".released"); err != nil || string(data) != "x" {
		t.Fatal("release lost or duplicated")
	}
}

func TestGuestProgramRequiresPinnedPaths(t *testing.T) {
	t.Parallel()
	pair := acp.Pair{CLI: acp.Implementation{Name: "claude"}}
	s := sandbox(pair, 0, func(context.Context) (io.ReadWriteCloser, error) {
		t.Fatal("started an invalid guest")
		return nil, nil
	}, func() {})
	if s.MaxRequestBytes != 16<<20 || s.Home != acpbridge.Home || s.Gateway != "http://"+acpbridge.Address {
		t.Fatal("unexpected guest contract")
	}
	if _, err := s.Start(t.Context(), acp.Program{Command: acp.Command{Path: "/other", Dir: s.Work, Args: []string{s.Adapter}}}); !errors.Is(err, acp.ErrUnsupported) {
		t.Fatal("changed program admitted")
	}
}
