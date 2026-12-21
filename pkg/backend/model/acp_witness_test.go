package model

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/modelroute"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

const (
	acpCorrectionInvalid = `{"calls":[{"name":"structured_output","arguments":{"verdict":true}}]}`
	acpCorrectionValid   = `{"calls":[{"name":"structured_output","arguments":{"verdict":true,"reason":"fixed"}}]}`
)

// Q06: an invalid structured answer is corrected through the single lowered
// formatting retry of the same forced request, only the valid answer reaches
// the node output, and every attempt is billed.
func TestQ06ACPStructuredCorrection(t *testing.T) {
	t.Parallel()
	var calls, opens, steps, tokens atomic.Int32
	client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
		n := int(calls.Add(1))
		if !offersTool(req, "structured_output") {
			t.Error("schema tool missing from an ACP decision")
		}
		if req.ToolChoice == nil || req.ToolChoice.Type != "tool" || req.ToolChoice.Name != "structured_output" {
			t.Error("the correction did not keep the forced structured_output request")
		}
		if n > 1 {
			if last := lastUserMessageText(req.Messages); !strings.Contains(last, reaskPrompt) ||
				strings.Contains(last, "did not contain the structured result") {
				t.Errorf("the formatting retry changed the conversation: %q", last)
			}
		}
		switch n {
		case 1:
			return acpCorrectionInvalid
		case 2:
			return acpCorrectionValid
		default:
			t.Errorf("unexpected ACP decision %d", n)
			return `{"text":"unexpected"}`
		}
	})
	open := client.Open
	client.Open = func(ctx context.Context, limits acp.Limits) (acp.TurnLaunch, error) {
		n := opens.Add(1)
		if (n == 1 && limits.ReasoningEffort != "high") || (n == 2 && limits.ReasoningEffort != "low") {
			t.Errorf("attempt %d ran at effort %q, want high then low", n, limits.ReasoningEffort)
		}
		return open(ctx, limits)
	}
	reg := NewRegistry()
	reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
	hooks := EventHooks{OnLLMStepFinish: func(_ string, s LLMStepInfo) {
		steps.Add(1)
		tokens.Add(int32(s.InputTokens + s.OutputTokens))
	}}
	exec := newTestClawExecutor(reg, verdictWorkflow(), WithEventHooks(hooks))
	judge := verdictJudge(delegate.BackendClaw)
	judge.Model = "acp/test-model"
	judge.ReasoningEffort = "high"
	output, err := exec.Execute(WithRunID(context.Background(), "run-q06"), judge, map[string]any{})
	if err != nil {
		t.Fatalf("corrected answer was not delivered: %v", err)
	}
	if output["verdict"] != true || output["reason"] != "fixed" {
		t.Fatalf("output = %v, want the corrected structured answer", output)
	}
	if got, _ := output["_tokens"].(int); got != 26 {
		t.Errorf("_tokens = %v, want 26 across both paid attempts", output["_tokens"])
	}
	if calls.Load() != 2 || opens.Load() != 2 || steps.Load() != 2 || tokens.Load() != 26 {
		t.Fatalf("calls=%d opens=%d steps=%d tokens=%d, want 2/2/2/26", calls.Load(), opens.Load(), steps.Load(), tokens.Load())
	}
}

// Q06: an irrecoverable structured answer fails after the bounded
// correction, reports both malformed attempts, keeps their bills, and yields
// no output.
func TestQ06ACPStructuredExhaustion(t *testing.T) {
	t.Parallel()
	var calls, opens atomic.Int32
	client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
		calls.Add(1)
		if !offersTool(req, "structured_output") {
			t.Error("schema tool missing from an ACP decision")
		}
		if req.ToolChoice == nil || req.ToolChoice.Type != "tool" || req.ToolChoice.Name != "structured_output" {
			t.Error("the forced structured_output request was not preserved")
		}
		return acpCorrectionInvalid
	})
	open := client.Open
	client.Open = func(ctx context.Context, limits acp.Limits) (acp.TurnLaunch, error) {
		n := opens.Add(1)
		if (n == 1 && limits.ReasoningEffort != "high") || (n == 2 && limits.ReasoningEffort != "low") {
			t.Errorf("attempt %d ran at effort %q, want high then low", n, limits.ReasoningEffort)
		}
		return open(ctx, limits)
	}
	schema, err := SchemaToJSON(verdictWorkflow().Schemas["verdict_schema"])
	if err != nil {
		t.Fatal(err)
	}
	opts := GenerationOptions{
		Model:           "acp/test-model",
		Messages:        []api.Message{{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: reaskPrompt}}}},
		ExplicitSchema:  schema,
		ProviderOptions: map[string]any{"reasoning_effort": "high"},
	}
	result, err := GenerateObjectDirect[map[string]any](t.Context(), client, opts)
	var structured *StructuredOutputError
	if !errors.As(err, &structured) || len(structured.Attempts) != 2 {
		t.Fatalf("want a two-attempt StructuredOutputError, got %v (attempts=%v)", err, structured)
	}
	if calls.Load() != 2 || opens.Load() != 2 {
		t.Fatalf("calls=%d opens=%d, want the forced attempt and one lowered retry", calls.Load(), opens.Load())
	}
	if result == nil || result.TotalUsage.TotalTokens != 26 {
		t.Fatalf("result=%v, want both paid attempts billed (26 tokens)", result)
	}
	if _, leaked := result.Object["verdict"]; leaked {
		t.Fatalf("invalid structured result reached output: %v", result.Object)
	}
	if !strings.Contains(structured.Error(), "malformed") {
		t.Errorf("failure does not name the malformed forced attempts: %v", err)
	}
	if structured.Attempts[0].Finish != FinishError || structured.Attempts[1].Finish != FinishError ||
		structured.Attempts[1].Effort != "low" {
		t.Fatalf("attempts = %+v, want both failed turns with the second at low effort", structured.Attempts)
	}
}

func TestQ06LoweredFormattingEffortUsesLiteralLow(t *testing.T) {
	t.Parallel()
	opts := GenerationOptions{
		Model:           "acp/unknown-profile",
		ProviderOptions: map[string]any{"reasoning_effort": "high", "kept": "value"},
	}
	lowered, ok := loweredFormattingEffort(t.Context(), opts)
	if !ok || lowered.ProviderOptions["reasoning_effort"] != "low" || lowered.ProviderOptions["kept"] != "value" {
		t.Fatalf("lowered = %+v (ok=%t), want literal low with other options kept", lowered.ProviderOptions, ok)
	}
	if opts.ProviderOptions["reasoning_effort"] != "high" {
		t.Fatal("loweredFormattingEffort mutated its input options")
	}
	if _, ok := loweredFormattingEffort(t.Context(), GenerationOptions{ProviderOptions: map[string]any{"reasoning_effort": "low"}}); ok {
		t.Fatal("low effort was lowered again")
	}
	if _, ok := loweredFormattingEffort(t.Context(), GenerationOptions{}); ok {
		t.Fatal("an absent effort was lowered")
	}
}

// Q06: the same lowered formatting retry works through the sandbox relay,
// whose formatting offer compares the retried request byte for byte.
func TestQ06ACPStructuredCorrectionRelay(t *testing.T) {
	t.Parallel()
	const spec = "acp/claude-sonnet-4-6"
	var calls, opens atomic.Int32
	client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
		n := calls.Add(1)
		if req.ToolChoice == nil || req.ToolChoice.Type != "tool" || req.ToolChoice.Name != "structured_output" {
			t.Error("the relay retry did not keep the forced structured_output request")
		}
		if n == 1 {
			return acpCorrectionInvalid
		}
		return acpCorrectionValid
	})
	client.Model = modelroute.Parse(spec).Wire
	client.RelayMaxCalls = 2
	open := client.Open
	client.Open = func(ctx context.Context, limits acp.Limits) (acp.TurnLaunch, error) {
		n := opens.Add(1)
		if (n == 1 && limits.ReasoningEffort != "high") || (n == 2 && limits.ReasoningEffort != "low") {
			t.Errorf("attempt %d ran at effort %q, want high then low", n, limits.ReasoningEffort)
		}
		return open(ctx, limits)
	}
	task := delegate.Task{NodeID: "judge", Model: spec, UserPrompt: reaskPrompt, ReasoningEffort: "high"}
	relay := newModelRelay(task, client)
	peer := acp.NewRelayClient(client.Model, func(ctx context.Context, data json.RawMessage) (json.RawMessage, error) {
		raw, err := relay.request(ctx, data)
		if errors.Is(err, delegate.ErrModelRelayTerminal) && len(raw) > 0 {
			return raw, nil
		}
		return raw, err
	})
	schema, err := SchemaToJSON(verdictWorkflow().Schemas["verdict_schema"])
	if err != nil {
		t.Fatal(err)
	}
	opts := GenerationOptions{
		Model:           spec,
		Messages:        []api.Message{{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: reaskPrompt}}}},
		ExplicitSchema:  schema,
		ProviderOptions: map[string]any{"reasoning_effort": "high"},
	}
	result, err := GenerateObjectDirect[map[string]any](t.Context(), peer, opts)
	if err != nil || result == nil || result.Object["verdict"] != true || result.Object["reason"] != "fixed" {
		t.Fatalf("relay correction failed: result=%v err=%v", result, err)
	}
	if calls.Load() != 2 || opens.Load() != 2 {
		t.Fatalf("calls=%d opens=%d, want 2/2", calls.Load(), opens.Load())
	}
	if relay.usage.TotalTokens != 26 || result.TotalUsage.TotalTokens != 26 {
		t.Fatalf("relay tokens=%d result tokens=%d, want 26/26", relay.usage.TotalTokens, result.TotalUsage.TotalTokens)
	}
}

// Q06: an effort already at the formatting retry's low floor is not retried.
func TestQ06ACPStructuredNoRetryAtLowestEffort(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	client := acptest.Provider(t, func(api.CreateMessageRequest) string {
		calls.Add(1)
		return acpCorrectionInvalid
	})
	schema, err := SchemaToJSON(verdictWorkflow().Schemas["verdict_schema"])
	if err != nil {
		t.Fatal(err)
	}
	result, err := GenerateObjectDirect[map[string]any](t.Context(), client, GenerationOptions{
		Model:           "acp/test-model",
		Messages:        []api.Message{{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: reaskPrompt}}}},
		ExplicitSchema:  schema,
		ProviderOptions: map[string]any{"reasoning_effort": "low"},
	})
	var format formattingRetry
	if err == nil || !errors.As(err, &format) {
		t.Fatalf("want the formatting refusal, got %v", err)
	}
	if calls.Load() != 1 || result == nil || result.TotalUsage.TotalTokens != 13 {
		t.Fatalf("calls=%d result=%v, want one billed refusal (13 tokens)", calls.Load(), result)
	}
}

// Q06: an ambiguous first refusal is never retried as a formatting miss.
type ambiguousFormattingClient struct{ api.APIClient }

func (c ambiguousFormattingClient) StreamResponse(ctx context.Context, req api.CreateMessageRequest) (<-chan api.StreamEvent, error) {
	ch, err := c.APIClient.StreamResponse(ctx, req)
	if err != nil {
		var format formattingRetry
		if errors.As(err, &format) {
			return nil, errors.Join(errtrack.ErrAmbiguousEffect, err)
		}
	}
	return ch, err
}

func TestQ06ACPStructuredAmbiguousFirstRefusalIsNotRetried(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	client := acptest.Provider(t, func(api.CreateMessageRequest) string {
		calls.Add(1)
		return acpCorrectionInvalid
	})
	schema, err := SchemaToJSON(verdictWorkflow().Schemas["verdict_schema"])
	if err != nil {
		t.Fatal(err)
	}
	result, err := GenerateObjectDirect[map[string]any](t.Context(), ambiguousFormattingClient{client}, GenerationOptions{
		Model:           "acp/test-model",
		Messages:        []api.Message{{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: reaskPrompt}}}},
		ExplicitSchema:  schema,
		ProviderOptions: map[string]any{"reasoning_effort": "high"},
	})
	if !errtrack.IsAmbiguousEffect(err) || calls.Load() != 1 {
		t.Fatalf("ambiguous refusal retried: calls=%d err=%v", calls.Load(), err)
	}
	if result == nil || result.TotalUsage.TotalTokens != 13 {
		t.Fatalf("result=%v, want the single billed attempt (13 tokens)", result)
	}
}

type formattingRetryFaultClient struct {
	api.APIClient
	calls atomic.Int32
	fault func() error
}

func (c *formattingRetryFaultClient) StreamResponse(ctx context.Context, req api.CreateMessageRequest) (<-chan api.StreamEvent, error) {
	if c.calls.Add(1) == 2 {
		return nil, c.fault()
	}
	return c.APIClient.StreamResponse(ctx, req)
}

func q06RetryOptions(t *testing.T) GenerationOptions {
	t.Helper()
	schema, err := SchemaToJSON(verdictWorkflow().Schemas["verdict_schema"])
	if err != nil {
		t.Fatal(err)
	}
	return GenerationOptions{
		Model:           "acp/test-model",
		Messages:        []api.Message{{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: reaskPrompt}}}},
		ExplicitSchema:  schema,
		ProviderOptions: map[string]any{"reasoning_effort": "high"},
	}
}

// Q06: a retry that fails before answering becomes a CallError attempt and
// keeps the first attempt's bill.
func TestQ06ACPStructuredRetryCallFailure(t *testing.T) {
	t.Parallel()
	transportErr := errors.New("reply transport failed")
	var underlying atomic.Int32
	client := acptest.Provider(t, func(api.CreateMessageRequest) string {
		underlying.Add(1)
		return acpCorrectionInvalid
	})
	faulty := &formattingRetryFaultClient{APIClient: client, fault: func() error { return transportErr }}
	result, err := GenerateObjectDirect[map[string]any](t.Context(), faulty, q06RetryOptions(t))
	var structured *StructuredOutputError
	if !errors.As(err, &structured) || len(structured.Attempts) != 2 ||
		structured.Attempts[1].CallError == "" || !errors.Is(structured.Cause, transportErr) {
		t.Fatalf("want a CallError attempt carrying the retry error, got %v (attempts=%+v)", err, structured)
	}
	if underlying.Load() != 1 || faulty.calls.Load() != 2 || result == nil || result.TotalUsage.TotalTokens != 13 {
		t.Fatalf("underlying=%d calls=%d result=%v, want one billed first attempt", underlying.Load(), faulty.calls.Load(), result)
	}
}

// Q06: an ambiguous or cancelled formatting retry is not hidden behind
// StructuredOutputError, and neither retries again.
func TestQ06ACPStructuredRetryFaultStaysVisible(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, faulty *formattingRetryFaultClient) error
		want func(error) bool
	}{
		{
			name: "ambiguous",
			run: func(t *testing.T, faulty *formattingRetryFaultClient) error {
				faulty.fault = func() error { return errors.Join(errtrack.ErrAmbiguousEffect, errors.New("undecided")) }
				_, err := GenerateObjectDirect[map[string]any](t.Context(), faulty, q06RetryOptions(t))
				return err
			},
			want: errtrack.IsAmbiguousEffect,
		},
		{
			name: "cancelled",
			run: func(t *testing.T, faulty *formattingRetryFaultClient) error {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				faulty.fault = func() error { cancel(); return context.Canceled }
				_, err := GenerateObjectDirect[map[string]any](ctx, faulty, q06RetryOptions(t))
				return err
			},
			want: func(err error) bool { return errors.Is(err, context.Canceled) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var underlying atomic.Int32
			base := acptest.Provider(t, func(api.CreateMessageRequest) string {
				underlying.Add(1)
				return acpCorrectionInvalid
			})
			faulty := &formattingRetryFaultClient{APIClient: base}
			err := tc.run(t, faulty)
			var structured *StructuredOutputError
			if err == nil || errors.As(err, &structured) || !tc.want(err) {
				t.Fatalf("retry fault masked: err=%v", err)
			}
			if underlying.Load() != 1 || faulty.calls.Load() != 2 {
				t.Fatalf("underlying=%d calls=%d, want one answer and one fault", underlying.Load(), faulty.calls.Load())
			}
		})
	}
}

// Q06: the helper maps a gateway route through its accepted list rather
// than coercing to a vendor model matrix.
func TestQ06LoweredFormattingEffortMapsGatewayRoute(t *testing.T) {
	t.Parallel()
	ctx := credroute.WithEnv(t.Context(), map[string]string{
		"OPENAI_COMPATIBLE_REASONING_EFFORTS": `{"gw/model":["minimal"]}`,
	})
	opts := GenerationOptions{
		Model:           "openai_compatible/gw/model",
		ProviderOptions: map[string]any{"reasoning_effort": "high"},
	}
	lowered, ok := loweredFormattingEffort(ctx, opts)
	if !ok || lowered.ProviderOptions["reasoning_effort"] != "minimal" {
		t.Fatalf("lowered = %+v (ok=%t), want the gateway's accepted minimal effort", lowered.ProviderOptions, ok)
	}
}

// Q06: a formatting refusal without a failed call does not emit the
// "re-ask's call failed" warning; an actual call error still does.
func TestQ06ReaskWarningOnlyForCallFailure(t *testing.T) {
	t.Parallel()
	var buf strings.Builder
	logger := iterlog.New(iterlog.LevelWarn, &buf)
	cause := errors.New("refused")
	logReaskCallFailure(logger, "judge", &StructuredOutputError{
		Schema: "verdict_schema",
		Attempts: []StructuredAttempt{
			{Label: "forced structured_output", Finish: FinishError},
			{Label: "lowered formatting retry", Finish: FinishError},
		},
		Cause: cause,
	})
	if buf.Len() != 0 {
		t.Fatalf("formatting refusal warned as a call failure: %s", buf.String())
	}
	logReaskCallFailure(logger, "judge", &StructuredOutputError{
		Schema: "verdict_schema",
		Attempts: []StructuredAttempt{
			{Label: "forced structured_output"},
			{Label: "unforced re-ask", CallError: "the request did not complete"},
		},
		Cause: cause,
	})
	if !strings.Contains(buf.String(), "re-ask's call failed") {
		t.Fatalf("a failed call was not logged: %s", buf.String())
	}
}
