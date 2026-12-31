package runner

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/cloud/metrics"
	"github.com/iterion-cloud/iterion/pkg/credpool"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestOwnConfigAuthVerdictDoesNotRestDonor(t *testing.T) {
	t.Parallel()
	if got := runtime.ClassifyError(errors.New("delegate: opencode: invalid api key")); got != runtime.ErrCodeAuthFailed {
		t.Fatalf("OpenCode auth error classified as %s, want AUTH_FAILED", got)
	}
	for _, tc := range []struct {
		name          string
		failed        model.ChainRoute
		wantFineCount int
		wantFailures  int
	}{
		{
			name: "OpenCode own config",
			failed: model.ChainRoute{Backend: delegate.BackendOpenCode, Model: "openai/gpt", Provider: "openai",
				Credential: credroute.Spend{Channel: credroute.ChannelOwnConfig}},
		},
		{
			name: "run slot control",
			failed: model.ChainRoute{Backend: delegate.BackendClaudeCode, Model: "claude-opus-5", Provider: "anthropic",
				Credential: credroute.Spend{Channel: credroute.ChannelRunForfait, Slot: "claude_code", Fingerprint: donorFingerprint}},
			wantFineCount: 1, wantFailures: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newPoolHarness(t, credpool.Limits{MaxUSDPerDay: 10})
			refusal := &model.ForkReplayRefusal{Kind: model.ForkReplayConversation, Err: errors.New("replay refused")}
			stopped := &model.ErrChainStopped{
				Cause:  refusal,
				Errs:   []error{errors.New("delegate: opencode: invalid api key"), refusal},
				Routes: []model.ChainRoute{tc.failed, {Backend: delegate.BackendClaudeCode, Model: "claude-opus-5", Provider: "anthropic"}},
			}
			plan := map[string]string{"work|anthropic": donorFingerprint}
			usage := newMetricsEmitter(&recordingEmitter{}, metrics.New(), plan, nil)
			usage.observe(store.Event{Type: store.EventNodeRecovery, NodeID: "work", Data: map[string]any{
				"code": string(runtime.ErrCodeResumeInvalid), "chain_routes": runtime.ChainRouteVerdicts(stopped),
			}})
			fine := usage.fineConditions()
			if fine == nil || len(fine) != tc.wantFineCount || usage.unplacedVerdict || (tc.wantFineCount == 0) != usage.noLeaseVerdict {
				t.Fatalf("fine table = %+v, unplaced=%t, no lease=%t; want %d rows", fine, usage.unplacedVerdict, usage.noLeaseVerdict, tc.wantFineCount)
			}
			if tc.wantFineCount == 1 && (fine[0].Fingerprint != donorFingerprint || fine[0].Condition != credpool.ConditionAuthFailed) {
				t.Fatalf("run-slot verdict = %+v; want donor auth failure", fine[0])
			}
			h.runner.recordPoolSpend(&queue.RunMessage{RunID: "run-1", TenantID: "team-1", CredPlan: plan}, usage, stopped, false)
			p, err := h.pledges.Get(context.Background(), credpool.PledgeID("donor", credpool.SourceOAuth, "claude_code", ""))
			if err != nil {
				t.Fatal(err)
			}
			if p.ConsecutiveAuthFailures != tc.wantFailures {
				t.Fatalf("donor auth failures = %d, want %d", p.ConsecutiveAuthFailures, tc.wantFailures)
			}
		})
	}
}

// A node with a single route carries that route's evidence too: an auth
// failure on its own-config credential rests no donor, while one on the
// donor's own run slot rests it.
func TestASingleRoutesAuthVerdictRestsOnlyItsOwnCredential(t *testing.T) {
	t.Parallel()
	refused := &delegate.ErrAuthFailed{Provider: "openai", Detail: "invalid api key"}
	for _, tc := range []struct {
		name         string
		credential   credroute.Spend
		wantFailures int
	}{
		{"own config", credroute.Spend{Channel: credroute.ChannelOwnConfig}, 0},
		{"the donor's run slot", credroute.Spend{Channel: credroute.ChannelRunForfait, Slot: "claude_code", Fingerprint: donorFingerprint}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := &model.ErrChainStopped{
				Cause:  refused,
				Errs:   []error{refused},
				Routes: []model.ChainRoute{{Backend: delegate.BackendOpenCode, Model: "openai/gpt", Provider: "openai", Credential: tc.credential}},
			}
			h := newPoolHarness(t, credpool.Limits{MaxUSDPerDay: 10})
			plan := map[string]string{"work|anthropic": donorFingerprint}
			usage := newMetricsEmitter(&recordingEmitter{}, metrics.New(), plan, nil)
			usage.observe(store.Event{Type: store.EventNodeRecovery, NodeID: "work", Data: map[string]any{
				"code": string(runtime.ClassifyError(err)), "chain_routes": runtime.ChainRouteVerdicts(err),
			}})
			h.runner.recordPoolSpend(&queue.RunMessage{RunID: "run-1", TenantID: "team-1", CredPlan: plan}, usage, err, false)
			p, getErr := h.pledges.Get(context.Background(), credpool.PledgeID("donor", credpool.SourceOAuth, "claude_code", ""))
			if getErr != nil {
				t.Fatal(getErr)
			}
			if p.ConsecutiveAuthFailures != tc.wantFailures {
				t.Fatalf("donor auth failures = %d, want %d (fine table %+v)", p.ConsecutiveAuthFailures, tc.wantFailures, usage.fineConditions())
			}
		})
	}
}
