package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/retrypolicy"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Exercise the engine, the record the runner reads on redelivery and the
// timeline. Let both branches report their own failure before the join.
func TestWaitAllPersistsProviderRefusal(t *testing.T) {
	const runID = "fanout-refused"
	const reason = "reasoning_effort must be high"
	exec := newStubExecutor()
	for _, node := range []string{"agent_a", "agent_b"} {
		exec.on(node, func(map[string]any) (map[string]any, error) {
			return nil, &api.APIError{StatusCode: 400, Message: reason}
		})
	}
	s := tmpStore(t)
	eng := New(fanOutWorkflow(ir.AwaitWaitAll), s, exec, WithSimulation(Simulation{BranchesRunToTheirEnd: true}))
	err := eng.Run(t.Context(), runID, nil)
	var rt *RuntimeError
	if !errors.As(err, &rt) || rt.Code != ErrCodeProviderRequestInvalid {
		t.Errorf("wait_all error = %v, want PROVIDER_REQUEST_INVALID", err)
	}
	if !strings.Contains(RemedyOf(err).Hint, reason) {
		t.Errorf("provider's explanation missing from remedy: %q", RemedyOf(err).Hint)
	}
	run, err := s.LoadRun(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	if run.FailureCode != ErrCodeProviderRequestInvalid || !retrypolicy.IsDeterministic(run.FailureCode) {
		t.Errorf("persisted %q, want a deterministic provider refusal", run.FailureCode)
	}
	events, err := s.LoadEvents(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	var branches, failures int
	for _, event := range events {
		switch event.Type {
		case store.EventBranchFinished:
			branches++
		case store.EventRunFailed:
			failures++
		default:
			continue
		}
		if code := event.Data["code"]; code != string(ErrCodeProviderRequestInvalid) {
			t.Errorf("%s code = %v, want PROVIDER_REQUEST_INVALID", event.Type, code)
		}
	}
	if branches != 2 || failures != 1 {
		t.Errorf("got %d branch_finished and %d run_failed events, want 2 and 1", branches, failures)
	}
}

func TestWaitAllClassifiesIndependentBranchFailures(t *testing.T) {
	refusal := &api.APIError{StatusCode: 400, Message: "reasoning_effort must be high"}
	unavailable := &api.APIError{StatusCode: 404}
	network := &api.APIError{StatusCode: 503}
	typed := &RuntimeError{Code: ErrCodeProviderRequestInvalid, Cause: refusal}
	// The first route alone cannot decide the chain. Here its alternative
	// met a transient outage, so the node as a whole remains retryable.
	chain := &model.ErrChainExhausted{Chain: "a,b", Errs: []error{typed, network}}
	if got := errorCode(chain); got != string(ErrCodeNetworkTransient) {
		t.Errorf("branch event code = %q, want the whole chain's NETWORK_TRANSIENT", got)
	}
	for _, tc := range []struct {
		name string
		a, b error
		want ErrorCode
	}{
		{"wrapped and typed", fmt.Errorf("branch: %w", refusal), typed, ErrCodeProviderRequestInvalid},
		{"unavailable", unavailable, unavailable, ErrCodeModelUnavailable},
		{"authentication", &api.APIError{StatusCode: 401}, &api.APIError{StatusCode: 401}, ErrCodeAuthFailed},
		{"stopped sibling", refusal, context.Canceled, ErrCodeProviderRequestInvalid},
		{"successful sibling", refusal, nil, ErrCodeProviderRequestInvalid},
		{"chain and outage", chain, network, ErrCodeNetworkTransient},
		{"chain and refusal", chain, typed, ErrCodeExecutionFailed},
		{"distinct refusals", refusal, unavailable, ErrCodeExecutionFailed},
		{"tool parser", shellFailure(t, 1, `reading config "https://x.io/a": yaml: unexpected EOF`), nil, ErrCodeExecutionFailed},
		{"tool transport", shellFailure(t, 1, `Get "https://x": net/http: HTTP/1.x transport connection broken: unexpected EOF`), nil, ErrCodeNetworkTransient},
		{"generic sibling", refusal, errors.New("unknown"), ErrCodeExecutionFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, results := range bothOrders(&branchResult{branchID: "a", err: tc.a}, &branchResult{branchID: "b", err: tc.b}) {
				err := convergeWaitAll(t, results)
				if got := ClassifyError(err); got != tc.want {
					t.Errorf("finished %s first: classified %q, want %q", results[0].branchID, got, tc.want)
				}
			}
		})
	}
}

func TestWaitAllRetainsOnlyAnAgreedProviderCause(t *testing.T) {
	refusal := &api.APIError{StatusCode: 400, Message: "reasoning_effort must be high"}
	child := &RuntimeError{Code: ErrCodeProviderRequestInvalid, Cause: refusal}
	wrapped := &RuntimeError{Code: child.Code, Cause: child}
	branch := &branchResult{branchID: "a", err: wrapped}
	err := convergeWaitAll(t, []*branchResult{branch})
	if !errors.Is(err, refusal) || !strings.Contains(RemedyOf(err).Hint, refusal.Message) {
		t.Errorf("missing cause or remedy for child refusal: %v", err)
	}
	if errors.Is(err, wrapped) || errors.Is(err, child) {
		t.Error("join also exposed the child's runtime verdict")
	}
	other := &branchResult{branchID: "b", err: &RuntimeError{Code: ErrCodeNoOutgoingEdge}}
	err = convergeWaitAll(t, []*branchResult{branch, other})
	if errors.Is(err, refusal) || RemedyOf(err).Hint != "" || ClassifyError(err) != ErrCodeExecutionFailed {
		t.Errorf("a child decided the mixed outcome: %v", err)
	}
}

func TestWaitAllRetainsTheDecisiveProviderRoute(t *testing.T) {
	request := &api.APIError{StatusCode: 422, Message: "field required"}
	grammar := &api.APIError{StatusCode: 500, Message: "xgrammar error from schema"}
	for _, routes := range [][]error{{request, grammar}, {grammar, request}} {
		chain := &model.ErrChainExhausted{Chain: "a,b", Errs: routes}
		child := &RuntimeError{Code: ClassifyError(chain), Cause: chain}
		err := convergeWaitAll(t, []*branchResult{{branchID: "a", err: child}})
		if ClassifyError(err) != ErrCodeSchemaUnusable || !errors.Is(err, grammar) ||
			!strings.Contains(RemedyOf(err).Hint, grammar.Message) {
			t.Error("join lost the schema refusal that decided the fallback chain")
		}
	}
}

// Like the executor's redacted error, this exposes a type to classifiers
// but does not publish an underlying cause to diagnostic readers.
type maskedBranchError struct{ inner error }

func (e maskedBranchError) Error() string      { return "masked" }
func (e maskedBranchError) As(target any) bool { return errors.As(e.inner, target) }

func TestWaitAllRespectsMaskedProviderDetails(t *testing.T) {
	const marker = "example-unpublished-detail"
	masked := maskedBranchError{&api.APIError{StatusCode: 400, Message: "reasoning_effort must be high " + marker}}
	for _, branch := range []error{masked, &RuntimeError{Code: ErrCodeProviderRequestInvalid, Cause: masked}} {
		err := convergeWaitAll(t, []*branchResult{{branchID: "a", err: branch}})
		if ClassifyError(err) != ErrCodeProviderRequestInvalid {
			t.Error("masked error lost its classification")
		}
		if strings.Contains(err.Error(), marker) || strings.Contains(RemedyOf(err).Hint, marker) {
			t.Error("join published details hidden by the executor")
		}
	}
}

func TestProviderParameterCauseKeepsItsScope(t *testing.T) {
	stream := &model.APIError{StatusCode: 400, Message: "reasoning_effort must be high"}
	if got := providerParameterCause(fmt.Errorf("stream: %w", stream)); got != stream.Message {
		t.Errorf("stream parameter detail = %q", got)
	}
	general := &api.APIError{StatusCode: 422, Message: "field required"}
	if got := providerParameterCause(general); got != "request parameter rejected" {
		t.Error("general request refusal used as a parameter diagnosis")
	}
}

func TestWaitAllKeepsRefusalPrecedenceAcrossRoutes(t *testing.T) {
	param := &model.APIError{StatusCode: 400, Message: "unsupported parameter: temperature"}
	request := &api.APIError{StatusCode: 422, Message: "required field missing"}
	other := &api.APIError{StatusCode: 422, Message: "invalid field"}
	for _, routes := range [][]error{{param, request, other}, {other, request, param}} {
		chain := &model.ErrChainExhausted{Chain: "a,b,c", Errs: routes}
		child := &RuntimeError{Code: ClassifyError(chain), Cause: chain}
		err := convergeWaitAll(t, []*branchResult{{branchID: "a", err: child}})
		if child.Code != ErrCodeProviderRequestInvalid || RemedyOf(err).Hint != RemedyOf(child).Hint {
			t.Error("join changed the provider's refusal precedence")
		}
		if providerParameterCause(chain) != param.Message {
			t.Error("parameter diagnosis lost the stream error")
		}
	}
}
