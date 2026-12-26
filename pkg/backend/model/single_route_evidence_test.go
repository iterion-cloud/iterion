package model

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
)

// A chain of one route that fails returns its route as evidence: the error
// unwraps to the route's own failure alone, so classification reads what it
// read before, and RouteFailures names the route and the credential it spent.
func TestASingleRouteFailureCarriesItsRoute(t *testing.T) {
	t.Parallel()
	refused := &delegate.ErrAuthFailed{Provider: "openai", Detail: "invalid api key"}
	ownConfig := credroute.Spend{Channel: credroute.ChannelOwnConfig}
	reg := delegate.NewRegistry()
	reg.Register(delegate.BackendOpenCode, &backendScriptedBackend{name: delegate.BackendOpenCode, fail: refused, credential: ownConfig})
	e := newFallbackExecutor(reg, EventHooks{})
	build := e.newElementBuilder("work", delegate.BackendOpenCode, nil,
		func(context.Context, string) (*delegate.Task, error) {
			return &delegate.Task{NodeID: "work", Model: "openai/gpt-5.5"}, nil
		})
	_, err := e.dispatchChain(context.Background(), "work", []chainElement{{Label: "only"}}, "openai/gpt-5.5", build)
	var auth *delegate.ErrAuthFailed
	if !errors.As(err, &auth) || errors.Unwrap(err) != error(refused) {
		t.Fatalf("error = %v, want one that unwraps to the route's auth failure alone", err)
	}
	var stopped *ErrChainStopped
	if !errors.As(err, &stopped) {
		t.Fatalf("error = %T, want the route evidence carrier", err)
	}
	causes, routes := stopped.RouteFailures()
	if len(causes) != 1 || len(routes) != 1 || routes[0].Credential != ownConfig {
		t.Fatalf("route failures = %v over %+v, want the one route and its own-config credential", causes, routes)
	}
}
