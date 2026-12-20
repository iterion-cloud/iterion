package model

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

type relayStub struct {
	api.APIClient
	limit, calls int
	cap          int
	effort       string
	bill         delegate.RelayUsage
	cause        error
}

func (s *relayStub) SandboxCallLimit() int { return s.limit }
func (s *relayStub) RelayTurn(_ context.Context, _ json.RawMessage, ceiling int, effort string) (json.RawMessage, delegate.RelayUsage, error) {
	s.cap, s.effort = ceiling, effort
	s.calls++
	return json.RawMessage(`{"stub":true}`), s.bill, s.cause
}

const relaySpec = "acp/claude-sonnet-4-6"

func TestModelRelayRegistryPinsTheRunnerAndItsChildren(t *testing.T) {
	t.Parallel()
	client := &relayStub{}
	if NewRegistry().BindModelRelay(relaySpec, client) == nil {
		t.Fatal("bound a launcher registry as a runner")
	}
	runner := NewSandboxRunnerRegistry(nil)
	for _, spec := range []string{"", "acp/", "openai/alternate"} {
		if runner.BindModelRelay(spec, client) == nil {
			t.Fatal("accepted invalid relay route")
		}
	}
	if runner.BindModelRelay(relaySpec, nil) == nil || runner.BindModelRelay(relaySpec, client) != nil || runner.BindModelRelay(relaySpec, client) == nil {
		t.Fatal("missing or duplicate binding")
	}
	runner.Register("openai", func(string) (api.APIClient, error) { t.Fatal("attempted ambient route in relay"); return nil, nil })
	for _, spec := range []string{relaySpec, "acp/other", "openai/alternate", "anthropic/claude-sonnet-4-6"} {
		for _, resolve := range []func(string) (api.APIClient, error){runner.Resolve, func(id string) (api.APIClient, error) { return runner.ResolveWithContext(t.Context(), id) }} {
			got, err := resolve(spec)
			var unsupported *delegate.ErrCapabilityUnsupported
			if spec == relaySpec {
				if err != nil || got != client {
					t.Fatal("relay unreachable")
				}
			} else if got != nil || !errors.As(err, &unsupported) {
				t.Fatal("resolved a second model")
			}
		}
	}
}

func TestModelRelayAdmissionBeforeProvision(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	if _, err := resolveModelRelay(ctx, nil, credroute.Call{Spec: relaySpec}); err == nil {
		t.Fatal("missing registry admitted")
	}
	sealed := secrets.WithCredentials(ctx, secrets.Credentials{AmbientRefused: true})
	fork := credroute.WithRunTrust(ctx, store.RunTrustFork)
	for _, tc := range []struct {
		name, hint string
		ctx        context.Context
		limit      int
		allowed    bool
	}{
		{"fork", "", fork, 1, false},
		{"sealed", "", sealed, 1, false},
		{"hint", "openai", ctx, 1, false},
		{"not enabled", "", ctx, 0, false},
		{"enabled", "", ctx, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &relayStub{limit: tc.limit}
			r := NewRegistry()
			resolved := 0
			r.Register("acp", func(string) (api.APIClient, error) { resolved++; return client, nil })
			call := credroute.Call{Backend: delegate.BackendClaw, Spec: relaySpec, Sandbox: credroute.Sandbox{Contained: true}, Leg: credroute.Leg{Provider: tc.hint}}
			got, err := resolveClawCall(tc.ctx, r, call)
			if (err == nil) != tc.allowed || (got.relay == client) != tc.allowed || len(got.env) != 0 || len(got.facts.funds) != 0 || client.calls != 0 {
				t.Fatal("unexpected placement, credentials, or inference")
			}
			if !tc.allowed && tc.limit != 0 && resolved != 0 {
				t.Fatal("host consulted for a refused placement")
			}
		})
	}
}

func TestModelRelayRefusesProxiedSandbox(t *testing.T) {
	t.Parallel()
	r := NewRegistry()
	client := &relayStub{limit: 1}
	r.Register("acp", func(string) (api.APIClient, error) { return client, nil })
	b := NewClawBackend(r, EventHooks{}, RetryPolicy{})
	_, err := b.Execute(t.Context(), delegate.Task{NodeID: "test", Model: relaySpec, Sandbox: proxiedFakeRun{endpoint: "http://proxy.invalid"}})
	var unsupported *delegate.ErrCapabilityUnsupported
	if !errors.As(err, &unsupported) || client.calls != 0 {
		t.Fatal("proxy-bound run escaped its egress policy")
	}
}

func TestModelRelayRechecksScreenedFields(t *testing.T) {
	t.Parallel()
	const canary = "fixture-value"
	task := delegate.Task{Model: relaySpec, ScreenModelText: func(s string) string {
		return strings.NewReplacer(canary, "masked", "9007199254740993", "masked").Replace(s)
	}}
	for _, payload := range []string{`{"messages":[{"text":"fixture-\u0076alue"}]}`, `{"fixture-value":1}`, `{"x":"fixture-value","x":0}`, `{"x":[9007199254740993]}`} {
		client := &relayStub{limit: 2}
		relay := newModelRelay(task, client)
		if _, err := relay.request(t.Context(), []byte(payload)); err == nil || strings.Contains(err.Error(), canary) {
			t.Fatal("unscreened relay input")
		}
		if _, err := relay.request(t.Context(), []byte("{}")); err == nil || client.calls != 0 {
			t.Fatal("reopened refused relay")
		}
	}
}

func TestModelRelaySettlesOnlyHostUsage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                 string
		interrupted, unknown bool
		cause                error
	}{
		{"ok", false, false, nil},
		{"disconnect", true, false, nil},
		{"lost receipt", false, true, errtrack.ErrAmbiguousEffect},
		{"cap", false, false, relayUnsupported("fixture-detail")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &relayStub{limit: 2, bill: delegate.RelayUsage{Input: 10, Output: 3, CacheRead: 1, Thinking: 2}}
			task := delegate.Task{Model: relaySpec, MaxTokens: 42, ReasoningEffort: "high"}
			relay := newModelRelay(task, client)
			if _, err := relay.request(t.Context(), nil); err != nil || client.cap != 42 || client.effort != "high" {
				t.Fatal("launcher limits lost")
			}
			client.cause = tc.cause
			wantTokens, wantUnknown := 26, 0
			if tc.unknown {
				client.bill = delegate.RelayUsage{UnreportedCalls: 1}
				wantTokens, wantUnknown = 13, 1
			}
			reply, requestErr := relay.request(t.Context(), nil)
			if len(reply) == 0 || (requestErr != nil) != (tc.cause != nil) || errors.Is(requestErr, delegate.ErrModelRelayTerminal) != (tc.cause != nil) {
				t.Fatal("terminal response was dropped or allowed another model request")
			}
			relay.completed = !tc.interrupted
			result := delegate.Result{Tokens: 99, CostIsSessionTotal: true, CostUSD: 99, Output: map[string]any{"text": "answer", "_tokens": -1}}
			var err error
			relay.settle(t.Context(), &result, &err)
			if result.CostIsSessionTotal || result.CostUSD <= 0 || result.CostUSD >= 99 || result.Tokens != wantTokens || result.Output["_tokens"] != wantTokens || result.UnreportedCalls != wantUnknown {
				t.Fatal("host receipts replaced or billed twice")
			}
			if errtrack.IsAmbiguousEffect(err) != (tc.interrupted || tc.unknown) || (err != nil) != (tc.interrupted || tc.cause != nil) {
				t.Fatalf("incorrect verdict %v", err)
			}
			if err != nil && (result.Output["text"] != nil || strings.Contains(err.Error(), "fixture-detail")) {
				t.Fatal("published refused data")
			}
		})
	}
}

func TestModelRelayInvalidBillStopsBeforeRelease(t *testing.T) {
	t.Parallel()
	provider := &relayStub{limit: 3, bill: delegate.RelayUsage{Input: 5}}
	relay := newModelRelay(delegate.Task{Model: relaySpec}, provider)
	if _, err := relay.request(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	provider.bill.Input = math.MaxInt
	if reply, err := relay.request(t.Context(), nil); reply != nil || !errtrack.IsAmbiguousEffect(err) {
		t.Fatal("accepted overflowing receipt")
	}
	if relay.usage.TotalTokens != 5 || relay.usage.UnreportedCalls != 1 {
		t.Fatal("incorrect partial charge")
	}
}
