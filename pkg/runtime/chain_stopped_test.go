package runtime

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
)

func TestChainStopVerdictsDoNotClassifyReplayRefusalAsUsageWindow(t *testing.T) {
	t.Parallel()
	reset := time.Now().UTC().Add(time.Hour)
	window := &delegate.ErrRateLimited{Provider: "anthropic", Kind: delegate.RateLimitKindUsageWindow, ResetAt: reset}
	refusal := &model.ForkReplayRefusal{Kind: model.ForkReplayConversation, Err: errors.New("replay refused")}
	err := &model.ErrChainStopped{
		Cause: refusal,
		Errs:  []error{window, refusal},
		Routes: []model.ChainRoute{
			{Backend: delegate.BackendClaudeCode, Provider: "anthropic"},
			{Backend: delegate.BackendClaw, Provider: "openai"},
		},
	}
	if got := ClassifyError(err); got != ErrCodeResumeInvalid {
		t.Fatalf("classification = %s, want RESUME_INVALID", got)
	}
	if !model.IsForkReplayRefusal(err) || len(UsageWindowRoutes(err)) != 0 {
		t.Fatal("the prior window changed the stopping cause or armed a usage retry")
	}
	if got, want := ForkReplayRemedy(err), ForkReplayRemedy(refusal); got == "" || got != want {
		t.Fatalf("remedy = %q, want the stopping refusal's remedy %q", got, want)
	}
	rs := &runState{restartBackend: resumeBackendState{nodeID: "work"}}
	dropRefusedRestartPin(rs, "work", err)
	if rs.restartBackend.nodeID != "" {
		t.Fatal("the replay refusal did not release its restart pin")
	}
	verdicts := ChainRouteVerdicts(err)
	if len(verdicts) != 2 || verdicts[0]["code"] != string(ErrCodeUsageLimitBlocked) || verdicts[0]["provider"] != "anthropic" || verdicts[1]["code"] != string(ErrCodeResumeInvalid) || verdicts[1]["provider"] != "openai" {
		t.Fatalf("route verdicts = %+v, want the two routes with their own classifications", verdicts)
	}
}

func TestChainStopVerdictsDoNotClassifyCancellationAsUsageWindow(t *testing.T) {
	t.Parallel()
	window := &delegate.ErrRateLimited{Provider: "anthropic", Kind: delegate.RateLimitKindUsageWindow}
	err := &model.ErrChainStopped{Cause: context.Canceled, Errs: []error{window, context.Canceled}}
	if !errors.Is(err, context.Canceled) || ClassifyError(err) != ClassifyError(context.Canceled) || len(ChainRouteVerdicts(err)) != 2 {
		t.Fatalf("cancellation with prior window = %v, code %s, verdicts %+v", err, ClassifyError(err), ChainRouteVerdicts(err))
	}
}

func TestChainStopVerdictsDoNotClassifyAmbiguousEffectAsUsageWindow(t *testing.T) {
	t.Parallel()
	window := &delegate.ErrRateLimited{Provider: "anthropic", Kind: delegate.RateLimitKindUsageWindow}
	err := &model.ErrChainStopped{Cause: errtrack.ErrAmbiguousEffect, Errs: []error{window, errtrack.ErrAmbiguousEffect}}
	if !errtrack.IsAmbiguousEffect(err) || ClassifyError(err) != ErrCodeAmbiguousEffect || len(ChainRouteVerdicts(err)) != 2 {
		t.Fatalf("ambiguous effect with prior window = %v, code %s, verdicts %+v", err, ClassifyError(err), ChainRouteVerdicts(err))
	}
}
