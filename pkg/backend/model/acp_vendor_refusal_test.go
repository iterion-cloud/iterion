package model_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acprunnertest"
	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
	"github.com/iterion-cloud/iterion/pkg/runtime"
)

// TestACPVendorRefusalIsTheTurnsOutcome has a vendor refuse the inference of an
// ACP turn, before and after a tool of the node ran. The node reads the refusal
// a direct provider would give it: retried when it may clear, final otherwise,
// with the cause the run's recovery acts on. The tool runs once, and the turn
// ends without waiting for a CLI that retries.
func TestACPVendorRefusalIsTheTurnsOutcome(t *testing.T) {
	t.Parallel()
	const call = `{"calls":[{"name":"probe","arguments":{}}]}`
	for _, tc := range []struct {
		name, body string
		status     int
		clears     bool
		want       runtime.ErrorCode
	}{
		{"rate limit", `{"error":{"type":"rate_limit_error","message":"slow down"}}`, 429, true, runtime.ErrCodeRateLimited},
		{"overloaded", `{"error":{"type":"overloaded_error","message":"Overloaded"}}`, 529, true, runtime.ErrCodeNetworkTransient},
		{"unavailable, no envelope", `<html>private-page</html>`, 503, true, runtime.ErrCodeNetworkTransient},
		{"bad key", `{"error":{"type":"authentication_error","message":"invalid x-api-key"}}`, 401, false, runtime.ErrCodeAuthFailed},
		{"no credit", `{"error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the API."}}`, 400, false, runtime.ErrCodeUsageLimitBlocked},
		{"context", `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"Too many tokens."}}`, 400, false, runtime.ErrCodeContextLengthExceeded},
	} {
		for _, vendor := range []string{acprunnertest.ClaudeModel, acprunnertest.CodexModel} {
			for _, afterTool := range []bool{false, true} {
				name := tc.name + "/" + vendor
				if afterTool {
					name += "/after a tool"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					var calls, refused, effects atomic.Int32
					clears := false
					answers := []string{call, `{"text":"done"}`}
					if !afterTool {
						answers = answers[1:]
					}
					host := acp.Host{Provision: acptest.RetryingProvision(t), Transport: acprunnertest.Transport(func(*http.Request) (*http.Response, error) {
						n := int(calls.Add(1))
						if n == len(answers) || n > len(answers) && !clears {
							refused.Add(1)
							return acprunnertest.Response(tc.status, tc.body), nil
						}
						return acprunnertest.Response(200, acprunnertest.VendorResponse(vendor, answers[min(n, len(answers))-1])), nil
					})}
					run := func() (delegate.Result, error) {
						calls.Store(0)
						refused.Store(0)
						effects.Store(0)
						client, err := host.Bind(vendor, func(context.Context) (string, error) { return "test", nil })
						if err != nil {
							t.Fatal(err)
						}
						reg := model.NewRegistry()
						reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
						b := model.NewClawBackend(reg, model.EventHooks{}, model.RetryPolicy{MaxAttempts: 2, MaxAttemptsTransient: 2, BackoffBase: time.Millisecond})
						ctx, cancel := context.WithTimeout(model.WithNodeID(model.WithRunID(t.Context(), "run"), "work"), 30*time.Second)
						defer cancel()
						task := delegate.Task{NodeID: "work", Model: "acp/" + vendor, UserPrompt: "go"}
						if afterTool {
							task.HasTools, task.ToolMaxSteps = true, 3
							task.ToolDefs = []delegate.ToolDef{{Name: "probe", Description: "Probe.", InputSchema: json.RawMessage(`{"type":"object"}`),
								Execute: func(context.Context, json.RawMessage) (string, error) { effects.Add(1); return "observed", nil }}}
						}
						return b.Execute(ctx, task)
					}

					res, err := run()
					if res.UnreportedCalls != 0 || (res.Tokens > 0) != afterTool {
						t.Errorf("%d tokens and %d unreported calls", res.Tokens, res.UnreportedCalls)
					}
					var refusal *api.APIError
					if !errors.As(err, &refusal) || refusal.StatusCode != tc.status || errtrack.IsAmbiguousEffect(err) || strings.Contains(err.Error(), "private-page") {
						t.Fatalf("the node ends with %v", err)
					}
					// Only the vendor's words may widen the retries to a network failure's.
					if delegate.IsNetworkError(err) != strings.Contains(tc.body, "Overloaded") {
						t.Errorf("the network is blamed for %v", err)
					}
					if got := runtime.ClassifyError(err); got != tc.want {
						t.Errorf("the run reads %s, want %s", got, tc.want)
					}
					want := int32(1)
					if tc.clears {
						want = 2
					}
					if refused.Load() != want || effects.Load() != int32(len(answers)-1) {
						t.Errorf("%d refusals and %d effects, want %d and %d", refused.Load(), effects.Load(), want, len(answers)-1)
					}
					if !tc.clears {
						return
					}
					clears = true
					if _, err := run(); err != nil || refused.Load() != 1 || effects.Load() != int32(len(answers)-1) {
						t.Errorf("once the refusal clears: %v, %d refusals, %d effects", err, refused.Load(), effects.Load())
					}
				})
			}
		}
	}
}

// TestTheVendorsDelayPacesTheRetry stops a node in the wait that follows a
// refusal: the wait is the one the vendor asked for.
func TestTheVendorsDelayPacesTheRetry(t *testing.T) {
	t.Parallel()
	host := acp.Host{Provision: acptest.RetryingProvision(t), Transport: acprunnertest.Transport(func(*http.Request) (*http.Response, error) {
		resp := acprunnertest.Response(429, "")
		resp.Header = http.Header{"Retry-After": {"30"}}
		return resp, nil
	})}
	client, err := host.Bind(acprunnertest.ClaudeModel, func(context.Context) (string, error) { return "test", nil })
	if err != nil {
		t.Fatal(err)
	}
	reg := model.NewRegistry()
	reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var waits []time.Duration
	hooks := model.EventHooks{OnLLMRetry: func(_ string, info model.RetryInfo) { waits = append(waits, info.Delay); stop() }}
	b := model.NewClawBackend(reg, hooks, model.RetryPolicy{BackoffBase: time.Millisecond})
	if _, err := b.Execute(ctx, delegate.Task{NodeID: "work", Model: "acp/" + acprunnertest.ClaudeModel, UserPrompt: "go"}); !errors.Is(err, context.Canceled) || errtrack.IsAmbiguousEffect(err) {
		t.Errorf("the stopped node ends with %v", err)
	}
	if !slices.Equal(waits, []time.Duration{30 * time.Second}) {
		t.Errorf("waits %v", waits)
	}
}
