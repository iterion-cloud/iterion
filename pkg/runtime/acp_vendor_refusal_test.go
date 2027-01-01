package runtime

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// refusedEngine runs a node's calls twice and the node once, as a run whose
// recovery has no recipe.
func refusedEngine(t *testing.T, s store.RunStore, wf *ir.Workflow, reg *model.Registry, opts ...model.ClawExecutorOption) *Engine {
	t.Helper()
	ws := t.TempDir()
	backends := delegate.NewRegistry()
	backends.Register(delegate.BackendClaw, model.NewClawBackend(reg, model.EventHooks{}, model.RetryPolicy{MaxAttempts: 2, MaxAttemptsTransient: 2, BackoffBase: time.Millisecond}))
	exec := model.NewClawExecutor(reg, wf, append([]model.ClawExecutorOption{model.WithBackendRegistry(backends), model.WithWorkDir(ws), model.WithLogger(iterlog.Nop()),
		model.WithRetryPolicy(model.RetryPolicy{MaxAttempts: 1, MaxAttemptsTransient: 1})}, opts...)...)
	t.Cleanup(func() { _ = exec.Close() })
	return New(wf, s, exec, WithWorkDir(ws), WithSandboxOverride("none"), WithLogger(iterlog.Nop()))
}

// refusingVendor is a direct provider that refuses its first calls.
type refusingVendor struct {
	refuse func() bool
	status int
}

func (v refusingVendor) StreamResponse(context.Context, api.CreateMessageRequest) (<-chan api.StreamEvent, error) {
	if v.refuse() {
		return nil, api.NewHTTPError("anthropic", v.status, http.StatusText(v.status), "")
	}
	ch := make(chan api.StreamEvent, 6)
	ch <- api.StreamEvent{Type: api.EventMessageStart, InputTokens: 1}
	ch <- api.StreamEvent{Type: api.EventContentBlockStart, ContentBlock: api.ContentBlockInfo{Type: "text"}}
	ch <- api.StreamEvent{Type: api.EventContentBlockDelta, Delta: api.Delta{Type: "text_delta", Text: "done"}}
	ch <- api.StreamEvent{Type: api.EventContentBlockStop}
	ch <- api.StreamEvent{Type: api.EventMessageDelta, StopReason: "end_turn"}
	ch <- api.StreamEvent{Type: api.EventMessageStop}
	close(ch)
	return ch, nil
}

// TestARefusedRunResumesOnceTheRefusalClears has the vendor refuse every call of
// a node, for a direct provider and for a native agent. The run ends with the
// cause of the refusal, holds no reservation, and a resume runs the node once
// the refusal is over.
func TestARefusedRunResumesOnceTheRefusalClears(t *testing.T) {
	for status, want := range map[int]store.FailureCode{
		401: store.FailureAuthFailed, 429: store.FailureRateLimited, 503: store.FailureNetworkTransient,
	} {
		for _, route := range []string{"anthropic", "acp"} {
			t.Run(http.StatusText(status)+"/"+route, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				s, err := store.New(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				var calls atomic.Int32
				refusals := int32(2) // both attempts of the first run
				if status == 401 {
					refusals = 1
				}
				refuse := func() bool { return calls.Add(1) <= refusals }
				reg := model.NewRegistry()
				reg.Register("anthropic", func(string) (api.APIClient, error) { return refusingVendor{refuse, status}, nil })
				host := acp.Host{Provision: acptest.RetryingProvision(t), Transport: acprunnertest.Transport(func(*http.Request) (*http.Response, error) {
					if r, err := s.LoadRun(ctx, "run"); err != nil || len(r.PendingModelEffects) != 1 {
						t.Errorf("the vendor is called without a reservation: %v", err)
					}
					if refuse() {
						return acprunnertest.Response(status, `{"error":{"message":"no"}}`), nil
					}
					return acprunnertest.Response(200, acprunnertest.VendorResponse(acprunnertest.ClaudeModel, `{"text":"done"}`)), nil
				})}
				client, err := host.Bind(acprunnertest.ClaudeModel, func(context.Context) (string, error) { return "test", nil })
				if err != nil {
					t.Fatal(err)
				}
				reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
				wf := enginefixture.CompileBotText(t, `agent first:
  backend: claw
  model: "`+route+"/"+acprunnertest.ClaudeModel+`"
  user: "Report your decision."
workflow w:
  entry: first
  worktree: none
  sandbox: none
  first -> done
`)
				engine := func() *Engine { return refusedEngine(t, s, wf, reg) }
				if err := engine().Run(ctx, "run", nil); err == nil {
					t.Fatal("the refused run succeeds")
				}
				r, err := s.LoadRun(ctx, "run")
				if err != nil {
					t.Fatal(err)
				}
				if r.FailureCode != want || r.Status != store.RunStatusFailedResumable || len(r.PendingModelEffects) != 0 || calls.Load() != refusals {
					t.Errorf("the run ends %s %s with %d reservations after %d calls, want %s", r.Status, r.FailureCode, len(r.PendingModelEffects), calls.Load(), want)
				}
				if err := engine().Resume(ctx, "run", nil); err != nil {
					t.Errorf("the resume ends with %v", err)
				}
				if r, err := s.LoadRun(ctx, "run"); err != nil || r.Status != store.RunStatusFinished || calls.Load() != refusals+1 {
					t.Errorf("the resumed run ends %s after %d calls, %v", r.Status, calls.Load(), err)
				}
			})
		}
	}
}

// probedRun has the vendor of a node's native agent answer each call with next,
// given its rank, and counts the runs of the node's probe tool.
func probedRun(t *testing.T, s store.RunStore, node string, next func(call int32) (*http.Response, error), direct api.APIClient) (engine *Engine, effects *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	host := acp.Host{Provision: acptest.RetryingProvision(t), Transport: acprunnertest.Transport(func(*http.Request) (*http.Response, error) {
		return next(calls.Add(1))
	})}
	client, err := host.Bind(acprunnertest.ClaudeModel, func(context.Context) (string, error) { return "test", nil })
	if err != nil {
		t.Fatal(err)
	}
	reg := model.NewRegistry()
	reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
	reg.Register("anthropic", func(string) (api.APIClient, error) { return direct, nil })
	wf := enginefixture.CompileBotText(t, `agent first:
  backend: claw
  model: "acp/`+acprunnertest.ClaudeModel+`"
  tools: [probe]
`+node+`  user: "Report your decision."
workflow w:
  entry: first
  worktree: none
  sandbox: none
  first -> done
`)
	effects = new(atomic.Int32)
	tools := tool.NewRegistry()
	if err := errors.Join(tool.RegisterClawTodo(tools), tool.RegisterAskUser(tools, nil)); err != nil {
		t.Fatal(err)
	}
	if err := tools.RegisterBuiltin("probe", "observe", json.RawMessage(`{"type":"object"}`), func(context.Context, json.RawMessage) (string, error) {
		effects.Add(1)
		return "observed", nil
	}); err != nil {
		t.Fatal(err)
	}
	return refusedEngine(t, s, wf, reg, model.WithToolRegistry(tools)), effects
}

func toolReply(name, arguments string) (*http.Response, error) {
	return acprunnertest.Response(200, acprunnertest.VendorResponse(acprunnertest.ClaudeModel, `{"calls":[{"name":"`+name+`","arguments":`+arguments+`}]}`)), nil
}

func refusedReply() (*http.Response, error) {
	return acprunnertest.Response(429, `{"error":{"message":"no"}}`), nil
}

// TestARefusalAfterADecisionKeepsTheReservation has the vendor answer a node's
// first call and refuse the next ones. The tool the answer asked for has run, so
// the run does not start the node over.
func TestARefusalAfterADecisionKeepsTheReservation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	engine, effects := probedRun(t, s, "", func(call int32) (*http.Response, error) {
		if call > 1 {
			return refusedReply()
		}
		return toolReply("probe", "{}")
	}, nil)
	if err := engine.Run(ctx, "run", nil); !IsAmbiguousEffect(err) {
		t.Errorf("the run ends with %v", err)
	}
	if r, err := s.LoadRun(ctx, "run"); err != nil || r.FailureCode != store.FailureAmbiguousEffect || len(r.PendingModelEffects) != 1 || effects.Load() != 1 {
		t.Errorf("the run keeps %d reservations after %d effects, %v", len(r.PendingModelEffects), effects.Load(), err)
	}
}

// TestAnAnsweredNodeIsNotStartedOverByItsFallback has a node run its tool, ask
// the operator, and be refused once answered. Its fallback would be handed the
// prompt alone, and run the tool again.
func TestAnAnsweredNodeIsNotStartedOverByItsFallback(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	node := "  interaction: human\n  fallbacks:\n    rescue:\n      backend: claw\n      model: \"anthropic/" + acprunnertest.ClaudeModel + "\"\n      on: [any]\n"
	direct := refusingVendor{refuse: func() bool { t.Error("the fallback is called"); return true }, status: 500}
	engine, effects := probedRun(t, s, node, func(call int32) (*http.Response, error) {
		switch call {
		case 1:
			return toolReply("probe", "{}")
		case 2:
			return toolReply("ask_user", `{"question":"Go on?"}`)
		}
		return refusedReply()
	}, direct)
	if err := engine.Run(ctx, "run", nil); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("the run ends with %v, want a question", err)
	}
	if err := engine.Resume(ctx, "run", map[string]any{delegate.AskUserQuestionKey: "yes"}); err == nil || effects.Load() != 1 {
		t.Errorf("the answered run ends with %v after %d effects", err, effects.Load())
	}
}
