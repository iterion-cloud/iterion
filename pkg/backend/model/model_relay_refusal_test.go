package model

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
)

// scriptedRelay settles each relayed turn with the next outcome, nil for a
// decision, and records the effort it was asked for.
type scriptedRelay struct {
	relayStub
	outcomes []error
	efforts  []string
}

func (s *scriptedRelay) RelayTurn(_ context.Context, _ json.RawMessage, _ int, effort string) (json.RawMessage, delegate.RelayUsage, error) {
	err := s.outcomes[len(s.efforts)]
	s.efforts = append(s.efforts, effort)
	return json.RawMessage(`{"stub":true}`), delegate.RelayUsage{}, err
}

type malformedFormatting struct{}

func (malformedFormatting) Error() string { return "malformed formatting" }
func (malformedFormatting) LowEffortRetry() (request, refusal json.RawMessage) {
	return json.RawMessage(`{"effort":"low"}`), json.RawMessage(`{"offer":true}`)
}

// TestModelRelayRefusalIsNotADecision has the vendor refuse calls of a runner
// that goes on. A refusal does not back a result, it stops counting once a call
// is answered, and one met by the formatting pass, made once, ends that pass
// alone.
func TestModelRelayRefusalIsNotADecision(t *testing.T) {
	t.Parallel()
	refused := api.NewHTTPError("anthropic", 503, "quoted-value", "")
	badKey := api.NewHTTPError("anthropic", 401, "quoted-value", "")
	tooLong := api.NewHTTPError("openai", 400, "context_length_exceeded", "")
	window := api.NewHTTPError("anthropic", 429, "You've hit your usage limit. Your limit resets at 2099-01-01T00:00:00Z.", "")
	bad := malformedFormatting{}
	failed := error(api.NewHTTPError("acp", 400, "the runner failed", ""))
	high, low := "high", "low"
	for _, tc := range []struct {
		name     string
		outcomes []error
		limit    int
		efforts  []string
		terminal bool  // the last call ends the relay
		verdict  error // the runner's
		settles  bool  // without an error
		carries  error // the refusal the node ends with
	}{
		{"cleared", []error{refused, nil}, 3, []string{high, high}, false, nil, true, nil},
		{"cleared, then a failure of the runner", []error{refused, nil}, 3, []string{high, high}, false, failed, false, nil},
		{"a success nothing backs", []error{refused}, 3, []string{high}, false, nil, false, nil},
		{"the runner gave up", []error{refused}, 3, []string{high}, false, failed, false, refused},
		{"a refused call after the decision", []error{nil, refused}, 3, []string{high, high}, false, nil, true, nil},
		{"no allowance left", []error{refused}, 1, []string{high}, true, nil, false, refused},
		{"a key refused", []error{badKey}, 3, []string{high}, true, nil, false, badKey},
		{"a shut usage window", []error{window}, 3, []string{high}, true, nil, false, window},
		{"compacted", []error{tooLong, nil}, 3, []string{high, high}, false, nil, true, nil},
		{"too long to compact", []error{tooLong}, 3, []string{high}, false, failed, false, tooLong},
		{"formatting refused", []error{bad, refused}, 4, []string{high, low}, false, nil, true, nil},
		{"formatting refused, no allowance left", []error{bad, refused}, 2, []string{high, low}, false, nil, true, nil},
		{"formatting refused for its key", []error{bad, badKey}, 4, []string{high, low}, false, failed, false, nil},
		{"formatting refused, then a new call", []error{bad, refused, nil}, 4, []string{high, low, high}, false, nil, true, nil},
		{"formatting skipped", []error{bad}, 4, []string{high}, false, nil, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &scriptedRelay{relayStub: relayStub{limit: tc.limit}, outcomes: tc.outcomes}
			task := delegate.Task{Model: relaySpec, ReasoningEffort: high, RedactSecrets: func(s string) string { return strings.ReplaceAll(s, "quoted-value", "masked") }}
			relay := newModelRelay(task, client)
			for i := range tc.outcomes {
				data := json.RawMessage(`{}`)
				if tc.efforts[i] == low {
					data = json.RawMessage(`{"effort":"low"}`)
				}
				reply, err := relay.request(t.Context(), data)
				terminal := tc.terminal && i == len(tc.outcomes)-1
				if len(reply) == 0 || errors.Is(err, delegate.ErrModelRelayTerminal) != terminal || !terminal && err != nil {
					t.Fatalf("call %d: %s, %v", i+1, reply, err)
				}
			}
			var out delegate.Result
			verdict := tc.verdict
			relay.completed = true
			relay.settle(t.Context(), &out, &verdict)
			if (verdict == nil) != tc.settles || verdict != nil && strings.Contains(verdict.Error(), "quoted-value") {
				t.Errorf("the node ends with %v", verdict)
			}
			for _, refusal := range []*api.APIError{refused, badKey, tooLong, window} {
				if errors.Is(verdict, refusal) != (tc.carries == error(refusal)) {
					t.Errorf("the node ends with %v, want the refusal %v", verdict, tc.carries)
				}
			}
			var first *api.APIError
			if tc.carries != nil && (!errors.As(verdict, &first) || error(first) != tc.carries) {
				t.Errorf("a reader takes %v for the cause, want %v", first, tc.carries)
			}
			if !slices.Equal(client.efforts, tc.efforts) {
				t.Errorf("efforts %v, want %v", client.efforts, tc.efforts)
			}
		})
	}
}

// TestARunnerCutAfterRefusalsLeavesNothingUndecided stops a runner in the wait
// that follows a refusal. Nothing was generated, so nothing outlived it.
func TestARunnerCutAfterRefusalsLeavesNothingUndecided(t *testing.T) {
	t.Parallel()
	refused := api.NewHTTPError("anthropic", 429, "slow down", "")
	for _, tc := range []struct {
		outcomes  []error
		undecided bool
	}{{[]error{refused, refused}, false}, {[]error{refused, nil}, true}, {[]error{nil, refused}, true}} {
		client := &scriptedRelay{relayStub: relayStub{limit: 9}, outcomes: tc.outcomes}
		relay := newModelRelay(delegate.Task{Model: relaySpec}, client)
		for range tc.outcomes {
			if _, err := relay.request(t.Context(), json.RawMessage(`{}`)); err != nil {
				t.Fatal(err)
			}
		}
		var out delegate.Result
		verdict := context.DeadlineExceeded
		ended, stop := context.WithCancel(t.Context())
		stop()
		relay.settle(ended, &out, &verdict)
		if errtrack.IsAmbiguousEffect(verdict) != tc.undecided || !errors.Is(verdict, context.DeadlineExceeded) || errors.Is(verdict, refused) {
			t.Errorf("after %v: %v", tc.outcomes, verdict)
		}
	}
}

// TestRetryWaitsTheDelayTheProviderAskedFor bounds that delay to a minute.
func TestRetryWaitsTheDelayTheProviderAskedFor(t *testing.T) {
	t.Parallel()
	policy := RetryPolicy{BackoffBase: time.Millisecond}
	for asked, want := range map[time.Duration]time.Duration{7 * time.Second: 7 * time.Second, time.Hour: time.Minute} {
		if got := policy.delay(0, &api.APIError{StatusCode: 429, RetryAfter: asked}); got != want {
			t.Errorf("asked %v, waits %v", asked, got)
		}
	}
	for _, err := range []error{errors.New("other"), &api.APIError{StatusCode: 503}} {
		if got := policy.delay(0, err); got <= 0 || got > 2*time.Millisecond {
			t.Errorf("%v waits %v", err, got)
		}
	}
}
