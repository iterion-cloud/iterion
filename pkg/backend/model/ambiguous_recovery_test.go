package model

import (
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
)

// Every formatting pass can lose its own acknowledgement. Neither lowering
// the effort nor treating the first pass's prose as a parse fallback can
// resolve that outcome. An ask joined to the error cannot turn it into a pause.
func TestAmbiguousEffectStopsFormattingRecovery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		failureAt    int
		tools, lower bool
		wantTokens   int
	}{
		{"nudge_with_question", 2, true, false, 101},
		{"prose_before_recovery", 2, false, false, 101},
		{"recovery_before_lowering", 2, false, true, 101},
		{"lowered_recovery", 3, false, true, 101},
		{"unforced_reask", 3, false, false, 112},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &funcClient{fn: func(n int, _ api.CreateMessageRequest) ([]api.StreamEvent, error) {
				if n == 1 {
					return textEvents("narration", 100, 1), nil
				}
				if n == tc.failureAt {
					cause := errtrack.ErrAmbiguousEffect
					if tc.tools {
						cause = errors.Join(cause, &delegate.ErrAskUser{Question: "Proceed?"})
					}
					return nil, cause
				}
				if n < tc.failureAt {
					if tc.lower {
						return nil, errors.New("ordinary failure")
					}
					return textEvents("another narration", 10, 1), nil
				}
				return toolUseEvents("answer", "structured_output", `{"batch_id":"b1","notes":"replayed"}`, 100, 20), nil
			}}
			b := NewClawBackend(NewRegistry(), EventHooks{}, RetryPolicy{})
			opts := recoveryRetryOpts()
			if !tc.lower {
				opts.ProviderOptions = nil
			}
			res, err := b.generateTextWithToolsAndSchema(t.Context(), client, delegate.Task{
				NodeID: "judge", Model: opts.Model, OutputSchema: opts.ExplicitSchema, HasTools: tc.tools,
			}, opts)
			if !errtrack.IsAmbiguousEffect(err) || client.count() != tc.failureAt || res.Tokens != tc.wantTokens || res.UnreportedCalls != 1 || res.ParseFallback {
				t.Fatalf("calls=%d, tokens=%d, unreported=%d, fallback=%t, err=%v", client.count(), res.Tokens, res.UnreportedCalls, res.ParseFallback, err)
			}
		})
	}
}

func TestAmbiguousEffectStopsCompactionRetry(t *testing.T) {
	t.Parallel()
	opts := recoveryRetryOpts()
	opts.Messages = charMessagesOfSize(20, 16_000)
	for _, ambiguous := range []bool{false, true} {
		client := &funcClient{fn: func(n int, _ api.CreateMessageRequest) ([]api.StreamEvent, error) {
			if n == 1 {
				overflow := errors.New("maximum context length exceeded")
				if ambiguous {
					return nil, errors.Join(overflow, errtrack.ErrAmbiguousEffect)
				}
				return nil, overflow
			}
			return toolUseEvents("answer", "structured_output", `{"batch_id":"b1","notes":"recovered"}`, 100, 20), nil
		}}
		_, err := GenerateObjectDirect[map[string]any](t.Context(), client, opts)
		if ambiguous {
			if client.count() != 1 || !errtrack.IsAmbiguousEffect(err) {
				t.Fatalf("ambiguous request calls=%d err=%v", client.count(), err)
			}
		} else if client.count() != 2 || err != nil {
			t.Fatalf("ordinary overflow calls=%d err=%v", client.count(), err)
		}
	}
}

func TestAmbiguousEffectStopsGrammarRetry(t *testing.T) {
	t.Parallel()
	gw := &forcedChoiceGateway{refusal: errors.Join(regexEmptinessRefusal(), errtrack.ErrAmbiguousEffect), scripts: [][]api.StreamEvent{
		toolUseEvents("c1", "read_image", `{}`, 11, 7), textEvents("done", 11, 7),
	}}
	var executed int
	var refusals []error
	_, err := GenerateTextDirect(t.Context(), gw, gatewayGeneration(recoveryRetryOpts().Messages, &executed, &refusals))
	if got := len(gw.requests()); got != 1 || !errtrack.IsAmbiguousEffect(err) || executed != 0 || len(refusals) != 0 {
		t.Fatalf("requests=%d, effects=%d, retries=%d, err=%v", got, executed, len(refusals), err)
	}
}
