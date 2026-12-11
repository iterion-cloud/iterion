package runner

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// writeThroughRun fakes a copy-based sandbox driver (kubernetes): it
// implements both refresher interfaces and records what was pushed —
// including the stdin payload WriteFileExec streams.
type writeThroughRun struct {
	sandbox.Run
	workspaceFiles map[string][]byte // relPath → value (RefreshWorkspaceFile)
	secretFiles    map[string][]byte // name → value (RefreshSecretFile)
	execStdin      [][]byte          // payloads streamed to Exec (WriteFileExec)
	execPaths      []string          // $1 of each Exec invocation
}

func newWriteThroughRun() *writeThroughRun {
	return &writeThroughRun{
		workspaceFiles: map[string][]byte{},
		secretFiles:    map[string][]byte{},
	}
}

func (f *writeThroughRun) Driver() string { return "fake-k8s" }

func (f *writeThroughRun) RefreshWorkspaceFile(_ context.Context, relPath string, value []byte) error {
	f.workspaceFiles[relPath] = append([]byte(nil), value...)
	return nil
}

func (f *writeThroughRun) RefreshSecretFile(_ context.Context, name string, value []byte) error {
	f.secretFiles[name] = append([]byte(nil), value...)
	return nil
}

func (f *writeThroughRun) Exec(_ context.Context, cmd []string, opts sandbox.ExecOpts) (sandbox.ExecResult, error) {
	var b []byte
	if opts.Stdin != nil {
		b, _ = io.ReadAll(opts.Stdin)
		f.execStdin = append(f.execStdin, b)
	}
	// The writer's shape, `sh -c <script> sh <path> <size>`: a container that
	// stored the whole of its stdin says so the way the writer does.
	if len(cmd) == 6 && cmd[0] == "sh" && cmd[1] == "-c" {
		f.execPaths = append(f.execPaths, cmd[4])
		return sandbox.ExecResult{Stdout: []byte(fmt.Sprintf("iterion-written %d\n", len(b)))}, nil
	}
	if len(cmd) > 0 {
		f.execPaths = append(f.execPaths, cmd[len(cmd)-1])
	}
	return sandbox.ExecResult{}, nil
}

// TestRefreshGitCredentialsOnce_FeedsTheHoldersAndWritesNothing pins where a
// rotated clone credential goes: into the two in-memory holders — the one the
// host-side git reads (hostGitToken) and the run's git gateway's — and
// nowhere else. A copy-based sandbox registered for the run receives no
// write, and the host clone gains no credential file: the token never enters
// the workspace the agent holds.
func TestRefreshGitCredentialsOnce_FeedsTheHoldersAndWritesNothing(t *testing.T) {
	sealer, err := secrets.NewAESGCMSealerFromBase64("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	if err != nil {
		t.Fatal(err)
	}
	mem := secrets.NewMemoryGenericSecretStore()
	id := secrets.NewGenericSecretID()
	sealed, err := secrets.SealGenericSecret(sealer, id, []byte("token-v2"))
	if err != nil {
		t.Fatal(err)
	}
	tctx := store.WithTenant(context.Background(), "team-1")
	if err := mem.Create(tctx, secrets.GenericSecret{ID: id, TenantID: "team-1", ScopeTeamID: "team-1", Name: "forge_token", SealedSecret: sealed}); err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: Config{
		Logger:         iterlog.New(iterlog.LevelError, os.Stderr),
		Sealer:         sealer,
		GenericSecrets: mem,
	}}
	fake := newWriteThroughRun()
	r.registerSandboxRun("run-1", fake)
	defer r.unregisterSandboxRun("run-1")

	host, gateway := newGitTokenHolder("token-v1"), newGitTokenHolder("token-v1")
	last := ""
	r.refreshGitCredentialsOnce(context.Background(), "team-1", id, &last, nil, host, gateway, nil, "forge_token")
	if got, _ := host.token(); got != "token-v2" {
		t.Errorf("the host-side holder reads %q after the rotation, want token-v2", got)
	}
	if got := hostGitToken(withHostGitToken(context.Background(), host)); got != "token-v2" {
		t.Errorf("hostGitToken reads %q after the rotation, want token-v2", got)
	}
	if got, _ := gateway.token(); got != "token-v2" {
		t.Errorf("the gateway's holder reads %q after the rotation, want token-v2", got)
	}
	if last != "token-v2" {
		t.Errorf("last = %q, want token-v2", last)
	}
	if len(fake.workspaceFiles) != 0 || len(fake.execStdin) != 0 || len(fake.execPaths) != 0 {
		t.Errorf("the rotation wrote into the sandbox: files %v, exec stdin %d, exec paths %v", fake.workspaceFiles, len(fake.execStdin), fake.execPaths)
	}
	// A run with no gateway (nil holder) still feeds the host side.
	host2 := newGitTokenHolder("token-v1")
	last = ""
	r.refreshGitCredentialsOnce(context.Background(), "team-1", id, &last, nil, host2, nil, nil, "forge_token")
	if got, _ := host2.token(); got != "token-v2" {
		t.Errorf("with no gateway, the host-side holder reads %q, want token-v2", got)
	}
}

// TestPropagateForfaitToSandbox proves a refreshed forfait credentials
// file reaches BOTH in-sandbox locations: the ADR-070 secret mount
// (RefreshSecretFile) and the writable seeded CLAUDE_CONFIG_DIR copy
// (streamed over stdin, never argv).
func TestPropagateForfaitToSandbox(t *testing.T) {
	var logBuf bytes.Buffer
	r := &Runner{cfg: Config{Logger: iterlog.New(iterlog.LevelInfo, &logBuf)}}
	fake := newWriteThroughRun()
	r.registerSandboxRun("run-1", fake)
	defer r.unregisterSandboxRun("run-1")

	path := filepath.Join(t.TempDir(), ".credentials.json")
	payload := `{"claudeAiOauth":{"accessToken":"sk-ant-oat-FRESH"}}`
	if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}

	r.propagateForfaitToSandbox("run-1", path)

	if got := string(fake.secretFiles[secrets.ClaudeCodeOAuthSecretName]); got != payload {
		t.Errorf("secret-mount refresh = %q, want the refreshed payload", got)
	}
	if len(fake.execStdin) != 1 || string(fake.execStdin[0]) != payload {
		t.Fatalf("config-copy write-through stdin = %v, want exactly one payload", fake.execStdin)
	}
	if len(fake.execPaths) != 1 || fake.execPaths[0] != secrets.ClaudeCodeSandboxCredentialsPath {
		t.Errorf("config-copy target = %v, want %q", fake.execPaths, secrets.ClaudeCodeSandboxCredentialsPath)
	}
	if strings.Contains(logBuf.String(), "sk-ant-oat-FRESH") {
		t.Error("token bytes leaked into the log")
	}

	// No registered sandbox / non-refresher driver: silent no-ops.
	r.propagateForfaitToSandbox("run-absent", path)
	r.registerSandboxRun("run-2", fakeSandboxRun{})
	defer r.unregisterSandboxRun("run-2")
	r.propagateForfaitToSandbox("run-2", path)
}
