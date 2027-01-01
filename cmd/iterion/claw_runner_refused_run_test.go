package main

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acprunnertest"
	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runtime/recovery"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// boxedExecutor keeps the sandbox its test gave it, which an engine told "none"
// would clear.
type boxedExecutor struct{ *model.ClawExecutor }

func (boxedExecutor) SetSandbox(sandbox.Run) {}

// TestARefusedRunEndsTheSameInASandbox has the vendor refuse every call of a
// node, in process and behind a sandboxed runner, under the engine and the
// recovery the product wires. The run stops with the same cause after the same
// calls and holds no reservation, and one that failed is resumed once the
// refusal is over.
func TestARefusedRunEndsTheSameInASandbox(t *testing.T) {
	for _, tc := range []struct {
		name, body, node string
		status           int
		want             store.FailureCode // none for a run paused on its operator
		calls            int32
	}{
		{"bad key", `{"error":{"type":"authentication_error","message":"bad key"}}`, "", 401, "", 1},
		{"no model", `{"error":{"type":"not_found_error","message":"no such model"}}`, "", 404, store.FailureModelUnavailable, 1},
		{"too long to compact", `{"error":{"code":"context_length_exceeded","message":"Too long."}}`, "", 400, store.FailureContextLengthExceeded, 3},
		{"stopped in the wait", `{"error":{"message":"slow down"}}`, "  timeout: \"3s\"\n", 429, store.FailureTimeout, 1},
	} {
		for name, boxed := range map[string]bool{"in process": false, "sandboxed": true} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				s, err := store.New(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				var calls atomic.Int32
				var over atomic.Bool
				host := acp.Host{Provision: acptest.RetryingProvision(t), RelayMaxCalls: 20, Transport: acprunnertest.Transport(func(*http.Request) (*http.Response, error) {
					calls.Add(1)
					if over.Load() {
						return acprunnertest.Response(200, acprunnertest.VendorResponse(acprunnertest.CodexModel, `{"text":"done"}`)), nil
					}
					resp := acprunnertest.Response(tc.status, tc.body)
					resp.Header = http.Header{"Retry-After": {"50"}}
					return resp, nil
				})}
				client, err := host.Bind(acprunnertest.CodexModel, func(context.Context) (string, error) { return "test", nil })
				if err != nil {
					t.Fatal(err)
				}
				reg := model.NewRegistry()
				reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
				wf := enginefixture.CompileBotText(t, "agent a:\n  backend: claw\n  model: \"acp/"+acprunnertest.CodexModel+"\"\n  user: \"Go.\"\n"+tc.node+"workflow w:\n  entry: a\n  worktree: none\n  sandbox: none\n  a -> done\n")
				engine := func() *runtime.Engine {
					ws := t.TempDir()
					policy := model.RetryPolicy{MaxAttempts: 2, MaxAttemptsTransient: 2, BackoffBase: time.Millisecond}
					backends := delegate.NewRegistry()
					backends.Register(delegate.BackendClaw, model.NewClawBackend(reg, model.EventHooks{}, policy))
					tools := tool.NewRegistry()
					if err := tool.RegisterClawTodo(tools); err != nil {
						t.Fatal(err)
					}
					exec := model.NewClawExecutor(reg, wf, model.WithToolRegistry(tools), model.WithBackendRegistry(backends), model.WithWorkDir(ws), model.WithLogger(iterlog.Nop()), model.WithRetryPolicy(policy))
					t.Cleanup(func() { _ = exec.Close() })
					if boxed {
						exec.SetSandbox(&acpRunnerSandbox{workspace: ws, home: t.TempDir(), mode: "complete"})
					}
					return runtime.New(wf, s, boxedExecutor{exec}, runtime.WithWorkDir(ws), runtime.WithSandboxOverride("none"), runtime.WithLogger(iterlog.Nop()), runtime.WithRecoveryDispatch(recovery.Dispatch(recovery.DefaultRecipes())))
				}
				runErr := engine().Run(ctx, "run", nil)
				r, err := s.LoadRun(ctx, "run")
				if err != nil {
					t.Fatal(err)
				}
				status := store.RunStatusFailedResumable
				if tc.want == "" {
					status = store.RunStatusPausedWaitingHuman
				}
				if r.Status != status || r.FailureCode != tc.want || len(r.PendingModelEffects) != 0 || calls.Load() != tc.calls {
					t.Errorf("the run ends %s %s with %d reservations after %d calls (%v), want %s %s after %d", r.Status, r.FailureCode, len(r.PendingModelEffects), calls.Load(), runErr, status, tc.want, tc.calls)
				}
				if tc.want == "" {
					return
				}
				over.Store(true)
				if err := engine().Resume(ctx, "run", nil); err != nil || calls.Load() != tc.calls+1 {
					t.Errorf("the resume ends with %v after %d calls", err, calls.Load())
				}
			})
		}
	}
}
