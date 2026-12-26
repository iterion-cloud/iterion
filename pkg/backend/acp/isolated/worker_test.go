package isolated

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/internal/acpbridge"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/modelroute"
)

// The Codex adapter reads its config from CODEX_HOME, where the guest
// writes config.toml (acpbridge.Home/.codex). Both sides are the Linux
// guest's paths, so the value is a POSIX join on any host.
func TestCodexHomeIsTheGuestConfigDir(t *testing.T) {
	var env []string
	provision := func(_ context.Context, pair acp.Pair, _ acp.Limits) (acp.Sandbox, error) {
		s := sandbox(pair, 0, func(context.Context) (io.ReadWriteCloser, error) { return nil, errors.New("unused") }, func() {})
		s.Infer = func(context.Context, http.ResponseWriter, acp.ModelInput) (acp.ModelReply, error) {
			return acp.ModelReply{}, nil
		}
		s.Start = func(_ context.Context, p acp.Program) (io.ReadWriteCloser, error) {
			env = p.Env
			return nil, errors.New("captured")
		}
		return s, nil
	}
	_, err := acp.CodexProvider(provision).Open(t.Context(), acp.Limits{Model: modelroute.ACPCodexModel})
	if want := "CODEX_HOME=" + acpbridge.Home + "/.codex"; !slices.Contains(env, want) {
		t.Fatalf("launch env %q lacks %q (open: %v)", env, want, err)
	}
}
