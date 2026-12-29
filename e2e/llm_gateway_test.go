package e2e

// A workflow on claw through iterion's own LLM gateway, with the real binary:
// what iterion does with each answer the gateway gives it, and what the budgets
// count for it. The provider behind the gateway is internal/fakeprovider: no
// model, no money, no network.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/fakeprovider"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const (
	gatewayModel       = "team/glm-test"
	gatewayProviderKey = "fake-provider-key"
	gatewayVerdict     = "read it"
	gatewayNote        = "the note of the workspace"
)

// gatewayBot is one claw agent with two file tools and a typed answer. sandbox
// is the workflow's own sandbox block, or "sandbox: none".
func gatewayBot(sandbox string) string {
	return `dsl: 2

schema verdict:
  said: string

prompt task:
  Read the file you are told about, then answer.

agent work:
  backend: "claw"
  model: "openai_compatible/` + gatewayModel + `"
  output: verdict
  user: task
  tools: [read_file, write_file]
  tool_max_steps: 12
  session: fresh

workflow llm_gateway:
  worktree: none
  ` + sandbox + `
  entry: work

  budget:
    max_duration: "3m"

  work -> done
`
}

// gatewayRun is one workspace, its store and the environment iterion runs in.
type gatewayRun struct {
	t         *testing.T
	provider  *fakeprovider.Server
	gateway   *llmGateway
	workspace string
	storeDir  string
	id        string
	env       []string
}

func newGatewayRun(t *testing.T, provider *fakeprovider.Server, sandbox string, rewrite func(baseURL string) string) *gatewayRun {
	t.Helper()
	r := newGatewayRunOn(t, fakeTarget(provider), sandbox, rewrite)
	r.provider = provider
	return r
}

func newGatewayRunOn(t *testing.T, target gatewayTarget, sandbox string, rewrite func(baseURL string) string) *gatewayRun {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping binary-spawning e2e in short mode")
	}
	gateway := startLLMGateway(t, target)
	baseURL := gateway.url
	if rewrite != nil {
		baseURL = rewrite(baseURL)
	}
	r := &gatewayRun{t: t, gateway: gateway, workspace: t.TempDir(), storeDir: filepath.Join(t.TempDir(), "store"), id: fmt.Sprintf("llm-gateway-%x", time.Now().UnixNano())}
	refuseAncestorDotEnv(t, filepath.Join(r.workspace, "x"))
	if err := os.WriteFile(filepath.Join(r.workspace, "gateway.bot"), []byte(gatewayBot(sandbox)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.workspace, "note.txt"), []byte(gatewayNote), 0o600); err != nil {
		t.Fatal(err)
	}
	// The whole environment, never the host's: no other provider can answer.
	// The window is declared so that only the provider's refusal makes claw
	// compact, not its own estimate.
	r.env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"ITERION_HOME=" + t.TempDir(),
		"TMPDIR=" + os.Getenv("TMPDIR"),
		"OPENAI_COMPATIBLE_BASE_URL=" + baseURL,
		"OPENAI_COMPATIBLE_API_KEY=" + gateway.key,
		`OPENAI_COMPATIBLE_MODELS={"` + gatewayModel + `":{"context_window":1000000,"max_output_tokens":4096,"input_usd_per_mtok":0.1,"output_usd_per_mtok":0.3}}`,
		"ITERION_LLM_ENDPOINT_ALLOW_PRIVATE=1",
		"ITERION_FORBID_SUBSCRIPTION_OAUTH=1",
		"ITERION_FORFAIT_CAP_PCT=0",
		"ITERION_MODEL_SPECS=off",
		"CLAW_DISABLE_LIVE_REGISTRY=1",
	}
	return r
}

// iterion runs one command in the workspace and returns its output and whether
// it succeeded.
func (r *gatewayRun) iterion(args ...string) (string, bool) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.t.Context(), 4*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, iterionBinary(r.t), append(args, "--run-id", r.id, "--store-dir", r.storeDir)...)
	cmd.Dir, cmd.Env = r.workspace, r.env
	out, err := cmd.CombinedOutput()
	if _, exited := errors.AsType[*exec.ExitError](err); err != nil && (!exited || ctx.Err() != nil) {
		r.t.Fatalf("iterion %v: %v\n%s", args, err, out)
	}
	return string(out), err == nil
}

// state reads the run back from its store.
func (r *gatewayRun) state() (*store.Run, []*store.Event) {
	r.t.Helper()
	s, err := store.New(r.storeDir)
	if err != nil {
		r.t.Fatal(err)
	}
	run, err := s.LoadRun(context.Background(), r.id)
	if err != nil {
		r.t.Fatal(err)
	}
	events, err := s.LoadEvents(context.Background(), r.id)
	if err != nil {
		r.t.Fatal(err)
	}
	return run, events
}

// requireFinished fails unless the run ended with the provider's answer.
func (r *gatewayRun) requireFinished(out string) []*store.Event {
	r.t.Helper()
	run, events := r.state()
	if run.Status != store.RunStatusFinished {
		r.t.Fatalf("run = %s (%s: %s), want finished\n%s", run.Status, run.FailureCode, run.Error, out)
	}
	for _, e := range slices.Backward(events) {
		if e.Type == store.EventNodeFinished && e.NodeID == "work" {
			output, _ := e.Data["output"].(map[string]any)
			if output["said"] != gatewayVerdict {
				r.t.Fatalf("output = %v, want the provider's answer", output)
			}
			return events
		}
	}
	r.t.Fatal("the node never finished")
	return nil
}

func gatewayEvents(events []*store.Event, kind store.EventType) []*store.Event {
	return slices.DeleteFunc(slices.Clone(events), func(e *store.Event) bool { return e.Type != kind })
}

// toolResults are the contents of the tool messages of a call.
func toolResults(t *testing.T, call fakeprovider.Call) []string {
	t.Helper()
	var results []string
	for _, raw := range call.Messages {
		var m struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		if m.Role == "tool" {
			results = append(results, fmt.Sprint(m.Content))
		}
	}
	return results
}

func readFile(id, path string) fakeprovider.Reply {
	return fakeprovider.ToolCall(id, "read_file", map[string]string{"path": path})
}

// theVerdict is the end of a run: the model stops calling tools, then gives
// its typed answer.
func theVerdict() []fakeprovider.Reply {
	return []fakeprovider.Reply{
		fakeprovider.Text("Done reading."),
		fakeprovider.ToolCall("verdict", "structured_output", map[string]string{"said": gatewayVerdict}),
	}
}

// aWholeRun reads the note, then ends.
func aWholeRun() []fakeprovider.Reply {
	return append([]fakeprovider.Reply{readFile("c1", "note.txt")}, theVerdict()...)
}

func newGatewayProvider(t *testing.T, script ...fakeprovider.Reply) *fakeprovider.Server {
	return fakeprovider.New(t, fakeprovider.Options{Key: gatewayProviderKey, Strict: true}, script...)
}

func TestGatewayRunWithAToolCallFinishes(t *testing.T) {
	t.Parallel()
	provider := newGatewayProvider(t, aWholeRun()...)
	r := newGatewayRun(t, provider, "sandbox: none", nil)
	out, _ := r.iterion("run", "gateway.bot")
	events := r.requireFinished(out)
	requireNoteRead(t, provider)
	requireBilledTokens(t, provider, events)
	r.gateway.requireCharged(provider)
	r.gateway.requireOwnKeyOnly(provider)
}

// The same run in a docker container: claw runs inside it, and reaches the
// provider by a name that only the container has, through the sandbox's
// network proxy. It uses an image already on the machine and pulls nothing.
func TestGatewayRunInADockerSandboxFinishes(t *testing.T) {
	t.Parallel()
	image := localSandboxImage(t)
	requireHostReachable(t, image)
	provider := newGatewayProvider(t, aWholeRun()...)
	r := newGatewayRun(t, provider, `sandbox:
    image: "`+image+`"
    host_state: none
    network:
      mode: allowlist
      rules: ["host.docker.internal"]`,
		func(baseURL string) string { return strings.Replace(baseURL, "127.0.0.1", "host.docker.internal", 1) })
	if host := os.Getenv("DOCKER_HOST"); host != "" {
		r.env = append(r.env, "DOCKER_HOST="+host)
	}
	out, _ := r.iterion("run", "gateway.bot")
	events := r.requireFinished(out)
	if len(gatewayEvents(events, store.EventSandboxClawRoutedViaRunner)) == 0 {
		t.Errorf("claw did not run in the container\n%s", out)
	}
	requireNoteRead(t, provider)
	requireBilledTokens(t, provider, events)
	r.gateway.requireCharged(provider)
	r.gateway.requireOwnKeyOnly(provider)
}

// localSandboxImage is an alpine image the machine already holds, or skips.
func localSandboxImage(t *testing.T) string {
	t.Helper()
	if err := exec.Command("docker", "version").Run(); err != nil {
		t.Skipf("no docker daemon: %v", err)
	}
	for _, image := range []string{"alpine:3", "alpine:latest"} {
		if exec.Command("docker", "image", "inspect", image).Run() == nil {
			return image
		}
	}
	t.Skip("no alpine image on this machine (docker pull alpine:3)")
	return ""
}

// requireHostReachable skips where a container cannot open a connection to this
// process, as in a network namespace of its own: the sandbox's proxy, which
// listens the same way, would be out of reach too.
func requireHostReachable(t *testing.T, image string) {
	t.Helper()
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	out, err := exec.Command("docker", "run", "--rm", "--add-host", "host.docker.internal:host-gateway", image,
		"nc", "-z", "-w", "5", "host.docker.internal", port).CombinedOutput()
	if err != nil {
		t.Skipf("a container cannot reach this process: %v %s", err, out)
	}
}

func TestGatewayBudgetRefusalParksTheRunUntilResumed(t *testing.T) {
	t.Parallel()
	provider := newGatewayProvider(t)
	r := newGatewayRun(t, provider, "sandbox: none", nil)
	// An administrator lowers the team's limit while the run is on its way.
	provider.Answer(func(fakeprovider.Call) fakeprovider.Reply {
		r.gateway.limitTeam(1, true)
		return readFile("c1", "note.txt")
	})
	out, ok := r.iterion("run", "gateway.bot")
	run, _ := r.state()
	if ok || run.Status != store.RunStatusFailedResumable || run.FailureCode != runtime.ErrCodeUsageLimitBlocked {
		t.Fatalf("run = %s (%s), exit 0 = %v, want failed_resumable on USAGE_LIMIT_BLOCKED\n%s", run.Status, run.FailureCode, ok, out)
	}
	if n := len(provider.Calls()); n != 1 {
		t.Fatalf("the provider received %d calls, want the one before the limit\n%s", n, out)
	}
	r.gateway.requireCharged(provider)

	// The budget is back.
	r.gateway.limitTeam(0, false)
	provider.Script(aWholeRun()...)
	out, _ = r.iterion("resume")
	r.requireFinished(out)
	if n := provider.Left(); n != 0 {
		t.Errorf("%d replies left: the resumed node starts its conversation over", n)
	}
	r.gateway.requireCharged(provider)
}

// The refused call is sent again within the node. What is held here is the
// retry, not the wait: the delay is iterion's own backoff.
func TestGatewayUnavailableIsRetried(t *testing.T) {
	t.Parallel()
	provider := newGatewayProvider(t, append([]fakeprovider.Reply{fakeprovider.Failure(503, time.Second)}, aWholeRun()...)...)
	r := newGatewayRun(t, provider, "sandbox: none", nil)
	out, _ := r.iterion("run", "gateway.bot")
	retries := gatewayEvents(r.requireFinished(out), store.EventLLMRetry)
	if len(retries) != 1 || retries[0].Data["status_code"] != float64(503) {
		t.Errorf("%d retries, want one on the 503\n%s", len(retries), out)
	}
	if n := len(provider.Calls()); n != 4 {
		t.Errorf("%d calls, want the refused one and the three of the run\n%s", n, out)
	}
	// Nobody said the failed call was free: it counts what was held.
	r.gateway.requireChargedMoreThan(provider)
}

func TestGatewayContextOverflowMakesClawCompact(t *testing.T) {
	t.Parallel()
	const reads = 8
	var script []fakeprovider.Reply
	for i := range reads {
		script = append(script, readFile(fmt.Sprintf("c%d", i), fmt.Sprintf("part%d.txt", i)))
	}
	// vLLM's words, which claw does not read as such: the gateway's are.
	script = append(script, fakeprovider.OverflowVLLM(100_000, 98_000, 4096))
	provider := newGatewayProvider(t, append(script, theVerdict()...)...)
	r := newGatewayRun(t, provider, "sandbox: none", nil)
	for i := range reads {
		// Together well past the 32k tokens under which claw compacts nothing.
		part := strings.Repeat(fmt.Sprintf("line of part %d\n", i), 2000)
		if err := os.WriteFile(filepath.Join(r.workspace, fmt.Sprintf("part%d.txt", i)), []byte(part), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out, _ := r.iterion("run", "gateway.bot")
	r.requireFinished(out)
	calls := provider.Calls()
	if len(calls) != reads+3 {
		t.Fatalf("%d calls, want %d\n%s", len(calls), reads+3, out)
	}
	refused, again := calls[reads], calls[reads+1]
	if len(again.Messages) >= len(refused.Messages) || len(again.Body) >= len(refused.Body) {
		t.Errorf("after the refusal: %d messages and %d bytes, was %d and %d", len(again.Messages), len(again.Body), len(refused.Messages), len(refused.Body))
	}
	r.gateway.requireCharged(provider)
}

// requireNoteRead fails unless the model received what the tool read.
func requireNoteRead(t *testing.T, provider *fakeprovider.Server) {
	t.Helper()
	calls := provider.Calls()
	if len(calls) != 3 {
		t.Fatalf("%d calls, want 3", len(calls))
	}
	if got := toolResults(t, calls[1]); len(got) != 1 || !strings.Contains(got[0], gatewayNote) {
		t.Errorf("tool results of the second call = %q, want %q", got, gatewayNote)
	}
}

// requireBilledTokens fails unless iterion counted what the provider billed.
func requireBilledTokens(t *testing.T, provider *fakeprovider.Server, events []*store.Event) {
	t.Helper()
	var billed, counted int
	for _, b := range provider.Bills() {
		billed += b.Used.Input + b.Used.Output
	}
	for _, e := range gatewayEvents(events, store.EventLLMStepFinished) {
		in, _ := e.Data["input_tokens"].(float64)
		out, _ := e.Data["output_tokens"].(float64)
		counted += int(in + out)
	}
	if billed == 0 || counted != billed {
		t.Errorf("iterion counted %d tokens, the provider billed %d", counted, billed)
	}
}
