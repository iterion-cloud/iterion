package model

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
)

func TestChainStopCarriesRoutesOutsideUnwrap(t *testing.T) {
	t.Parallel()
	prior := usageWindowErr()
	stopCause := &ForkReplayRefusal{Kind: ForkReplayConversation, Err: errors.New("replay refused")}
	reg := delegate.NewRegistry()
	reg.Register(delegate.BackendClaudeCode, &backendScriptedBackend{name: delegate.BackendClaudeCode, fail: prior, tokens: 7})
	reg.Register(delegate.BackendClaw, &backendScriptedBackend{name: delegate.BackendClaw})
	e := newFallbackExecutor(reg, EventHooks{})
	build := e.newElementBuilder("review", delegate.BackendClaudeCode, nil,
		func(_ context.Context, backend string) (*delegate.Task, error) {
			if backend == delegate.BackendClaw {
				return nil, stopCause
			}
			return &delegate.Task{NodeID: "review", Model: "claude-opus-5"}, nil
		})
	out, err := e.dispatchChain(context.Background(), "review",
		[]chainElement{{Label: "primary"}, {Label: "fallback", Backend: delegate.BackendClaw}},
		"claude-opus-5", build)
	var stopped *ErrChainStopped
	if !errors.As(err, &stopped) {
		t.Fatalf("error = %v, want ErrChainStopped", err)
	}
	if stopped.Unwrap() != stopCause || !errors.Is(err, stopCause) || !IsForkReplayRefusal(err) {
		t.Fatalf("unwrap = %v, want only the replay refusal", stopped.Unwrap())
	}
	var rate *delegate.ErrRateLimited
	var exhausted *ErrChainExhausted
	if errors.As(err, &rate) || errors.As(err, &exhausted) {
		t.Fatal("an earlier route reached ordinary error matching")
	}
	causes, routes := stopped.RouteFailures()
	if len(causes) != 2 || causes[0] != prior || causes[1] != stopCause || len(routes) != 2 || routes[0].Backend != delegate.BackendClaudeCode {
		t.Fatalf("route failures = (%v, %+v), want the primary window and fallback refusal", causes, routes)
	}
	if out.Result.Tokens != 7 {
		t.Fatalf("folded tokens = %d, want the earlier route's 7 only once", out.Result.Tokens)
	}
}

func TestChainCancellationStopCarriesEarlierRoute(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reg := delegate.NewRegistry()
	reg.Register(delegate.BackendClaudeCode, &backendScriptedBackend{name: delegate.BackendClaudeCode, fail: usageWindowErr()})
	reg.Register(delegate.BackendClaw, &cancellingBackend{cancel: cancel})
	e := newFallbackExecutor(reg, EventHooks{})
	build := e.newElementBuilder("review", delegate.BackendClaudeCode, nil,
		func(_ context.Context, _ string) (*delegate.Task, error) {
			return &delegate.Task{NodeID: "review"}, nil
		})
	_, err := e.dispatchChain(ctx, "review", []chainElement{{Label: "primary"}, {Label: "fallback", Backend: delegate.BackendClaw}}, "claude-opus-5", build)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want cancellation", err)
	}
	var rate *delegate.ErrRateLimited
	if errors.As(err, &rate) {
		t.Fatal("prior window changed the cancellation's error chain")
	}
	var stopped *ErrChainStopped
	if !errors.As(err, &stopped) {
		t.Fatalf("error = %v, want ErrChainStopped", err)
	}
	causes, routes := stopped.RouteFailures()
	if len(causes) != 2 || len(routes) != 2 || routes[0].Backend != delegate.BackendClaudeCode || routes[1].Backend != delegate.BackendClaw {
		t.Fatalf("route failures = (%v, %+v), want both visited routes", causes, routes)
	}
}

func TestChainAmbiguousStopCarriesEarlierRoute(t *testing.T) {
	t.Parallel()
	reg := delegate.NewRegistry()
	reg.Register(delegate.BackendClaudeCode, &backendScriptedBackend{name: delegate.BackendClaudeCode, fail: usageWindowErr()})
	reg.Register(delegate.BackendClaw, &backendScriptedBackend{name: delegate.BackendClaw, fail: errtrack.ErrAmbiguousEffect})
	e := newFallbackExecutor(reg, EventHooks{})
	build := e.newElementBuilder("review", delegate.BackendClaudeCode, nil,
		func(_ context.Context, _ string) (*delegate.Task, error) {
			return &delegate.Task{NodeID: "review"}, nil
		})
	_, err := e.dispatchChain(context.Background(), "review", []chainElement{{Label: "primary"}, {Label: "fallback", Backend: delegate.BackendClaw}}, "claude-opus-5", build)
	if !errtrack.IsAmbiguousEffect(err) {
		t.Fatalf("error = %v, want ambiguous effect", err)
	}
	var rate *delegate.ErrRateLimited
	if errors.As(err, &rate) {
		t.Fatal("prior window changed the ambiguous effect's error chain")
	}
	var stopped *ErrChainStopped
	if !errors.As(err, &stopped) {
		t.Fatalf("error = %v, want ErrChainStopped", err)
	}
	causes, routes := stopped.RouteFailures()
	if len(causes) != 2 || len(routes) != 2 || routes[0].Backend != delegate.BackendClaudeCode || routes[1].Backend != delegate.BackendClaw {
		t.Fatalf("route failures = (%v, %+v), want both visited routes", causes, routes)
	}
}

type effectingChainBackend struct{}

func (effectingChainBackend) Execute(ctx context.Context, _ delegate.Task) (delegate.Result, error) {
	if progress, ok := ctx.Value(acpProgressKey{}).(*acpToolProgress); ok {
		progress.effect.Store(true)
	}
	return delegate.Result{BackendName: delegate.BackendClaw, Tokens: 5}, errors.New("ACP failed after a tool effect")
}

func TestChainACPProgressStopCarriesEarlierRoute(t *testing.T) {
	t.Parallel()
	first := &backendScriptedBackend{name: delegate.BackendClaudeCode, fail: usageWindowErr(), tokens: 7}
	last := &backendScriptedBackend{name: delegate.BackendCodex}
	reg := delegate.NewRegistry()
	reg.Register(delegate.BackendClaudeCode, first)
	reg.Register(delegate.BackendClaw, effectingChainBackend{})
	reg.Register(delegate.BackendCodex, last)
	e := newFallbackExecutor(reg, EventHooks{})
	build := e.newElementBuilder("review", delegate.BackendClaudeCode, nil,
		func(_ context.Context, _ string) (*delegate.Task, error) {
			return &delegate.Task{NodeID: "review"}, nil
		})
	out, err := e.dispatchChain(context.Background(), "review", []chainElement{
		{Label: "primary"}, {Label: "acp", Backend: delegate.BackendClaw, Model: "acp/test"}, {Label: "last", Backend: delegate.BackendCodex},
	}, "claude-opus-5", build)
	var stopped *ErrChainStopped
	if !errors.As(err, &stopped) || len(last.tasks) != 0 {
		t.Fatalf("ACP effect did not stop the chain: err=%v last calls=%d", err, len(last.tasks))
	}
	causes, routes := stopped.RouteFailures()
	if len(causes) != 2 || len(routes) != 2 || routes[0].Backend != delegate.BackendClaudeCode || routes[1].Backend != delegate.BackendClaw {
		t.Fatalf("ACP stop lost visited route evidence: (%v, %+v)", causes, routes)
	}
	if out.Result.Tokens != 12 {
		t.Fatalf("folded tokens = %d, want the two calls' 12 tokens once", out.Result.Tokens)
	}
}
