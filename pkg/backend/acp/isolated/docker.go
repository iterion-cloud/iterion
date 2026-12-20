package isolated

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/iterion-cloud/iterion/internal/acpbridge"
	"github.com/iterion-cloud/iterion/internal/envtrust"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
)

// Docker is explicitly local. No pull, client profile, remote daemon,
// repository path, shared volume or container log participates in a turn.
type Docker struct {
	Image           string
	MaxRequestBytes int64
	ControlTimeout  time.Duration
}

const daemon = "--host=unix:///var/run/docker.sock"

var (
	imageID     = regexp.MustCompile("^sha256:[0-9a-f]{64}$")
	containerID = regexp.MustCompile("^[0-9a-f]{64}$")
	errDocker   = errors.New("acp: isolated Docker placement unavailable")
)

type localDocker struct {
	Docker
	path string
}

func (d localDocker) control(parent context.Context, home string, args ...string) (string, error) {
	ctx := parent
	if d.ControlTimeout > 0 {
		bounded, cancel := context.WithTimeout(ctx, d.ControlTimeout)
		defer cancel()
		ctx = bounded
	}
	cmd := exec.CommandContext(ctx, d.path, append([]string{daemon}, args...)...)
	cmd.Env = []string{"HOME=" + home, "DOCKER_CONFIG=" + home}
	cmd.Dir = home
	output, err := cmd.Output()
	if err != nil {
		return "", errDocker
	}
	return strings.TrimSpace(string(output)), nil
}

// Provisioner validates the operator-selected local image before pickup.
// A tag or abbreviated ID cannot select the programs a later run starts.
func (d Docker) Provisioner(ctx context.Context) (acp.Provision, error) {
	if !imageID.MatchString(d.Image) || d.MaxRequestBytes < 0 || d.ControlTimeout < 0 {
		return nil, fmt.Errorf("acp: require a full Docker image ID, nonnegative request limit and control timeout")
	}
	path, err := envtrust.LookPath("docker")
	if err != nil || !filepath.IsAbs(path) {
		return nil, errDocker
	}
	local := localDocker{Docker: d, path: path}
	home, err := os.MkdirTemp("", "iterion-acp-check-")
	if err != nil {
		return nil, errDocker
	}
	defer os.RemoveAll(home)
	id, err := local.control(ctx, home, "image", "inspect", "--format", `{{.Id}} {{if index .Config "Volumes"}}mounted{{else}}0{{end}}`, d.Image)
	if err != nil || id != d.Image+" 0" {
		return nil, errors.New("acp: require an installed ACP image by ID with no declared volumes")
	}
	return local.provision, nil
}

func (d localDocker) createArgs() []string {
	return []string{"create", "--pull=never", "--rm", "--interactive", "--init", "--network=none", "--read-only", "--no-healthcheck",
		"--log-driver=none", "--user=65534:65534", "--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--tmpfs=/tmp:rw,noexec,nosuid,nodev,mode=1777", "--workdir=/tmp", "--entrypoint=" + acpbridge.Guest, d.Image}
}

func (d localDocker) provision(ctx context.Context, pair acp.Pair, _ acp.Limits) (acp.Sandbox, error) {
	if err := ctx.Err(); err != nil {
		return acp.Sandbox{}, err
	}
	home, err := os.MkdirTemp("", "iterion-acp-worker-")
	if err != nil {
		return acp.Sandbox{}, errDocker
	}
	// Finish the local create even if the run is cancelled in flight.
	// Obtain the exact ID before releasing or starting this placement.
	cleanup := context.WithoutCancel(ctx)
	id, err := d.control(cleanup, home, d.createArgs()...)
	if err != nil || !containerID.MatchString(id) {
		_ = os.RemoveAll(home)
		return acp.Sandbox{}, errDocker
	}
	release := sync.OnceFunc(func() {
		// --rm handles normal exit. A disconnected attach can leave the
		// process alive, so also retire this exact container explicitly.
		_, _ = d.control(cleanup, home, "rm", "--force", "--volumes", id)
		_ = os.RemoveAll(home)
	})
	if ctx.Err() != nil {
		release()
		return acp.Sandbox{}, ctx.Err()
	}
	return sandbox(pair, d.MaxRequestBytes, func(turn context.Context) (io.ReadWriteCloser, error) {
		return acp.StartStdio(turn, acp.Command{Path: d.path, Dir: home, Env: []string{"HOME=" + home, "DOCKER_CONFIG=" + home},
			Args: []string{daemon, "start", "--attach", "--interactive", id}})
	}, release), nil
}
