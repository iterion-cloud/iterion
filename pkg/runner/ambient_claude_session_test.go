package runner

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/cloud/metrics"
	"github.com/iterion-cloud/iterion/pkg/credpool"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A claude_code session on the pod's ambient anthropic env, its label bare
// or fingerprinted, spent a credential no lease lends: its auth verdict rests
// no donor, whether or not the plan names one for the node.
func TestAnAmbientClaudeSessionsVerdictRestsNoDonor(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		plan         bool
	}{
		{"bare ambient control", "anthropic-env", true},
		{"fingerprinted ambient without plan", "anthropic-env:ambient-fp", false},
		{"fingerprinted ambient with donor plan", "anthropic-env:ambient-fp", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPoolHarness(t, credpool.Limits{MaxUSDPerDay: 10})
			refusal := &model.ForkReplayRefusal{Kind: model.ForkReplayConversation, Err: errors.New("replay refused")}
			stopped := &model.ErrChainStopped{
				Cause: refusal,
				Errs:  []error{&delegate.ErrAuthFailed{Provider: "anthropic", Detail: "401 ambient"}, refusal},
				Routes: []model.ChainRoute{
					{Backend: delegate.BackendClaudeCode, Model: "claude-opus-5", Provider: "anthropic", Source: tc.source},
					{Backend: delegate.BackendClaw, Model: "openai/gpt", Provider: "openai"},
				},
			}
			var plan map[string]string
			if tc.plan {
				plan = map[string]string{"work|anthropic": donorFingerprint}
			}
			usage := newMetricsEmitter(&recordingEmitter{}, metrics.New(), plan, nil)
			usage.observe(store.Event{Type: store.EventNodeRecovery, NodeID: "work", Data: map[string]any{
				"code": string(runtime.ErrCodeResumeInvalid), "chain_routes": runtime.ChainRouteVerdicts(stopped),
			}})
			if fine := usage.fineConditions(); fine == nil || len(fine) != 0 {
				t.Errorf("fine conditions = %+v, want an empty table: the verdict is on no lease", fine)
			}
			h.runner.recordPoolSpend(&queue.RunMessage{RunID: "run-1", TenantID: "team-1", CredPlan: plan}, usage, stopped, false)
			p, err := h.pledges.Get(context.Background(), credpool.PledgeID("donor", credpool.SourceOAuth, "claude_code", ""))
			if err != nil {
				t.Fatal(err)
			}
			if p.ConsecutiveAuthFailures != 0 {
				t.Fatalf("the ambient session's auth failure rested the donor: %d consecutive failures", p.ConsecutiveAuthFailures)
			}
		})
	}
}

// The same session's spend books on no donor's fine row, whatever the plan
// predicted for the node.
func TestAnAmbientClaudeSessionsSpendBooksOnNoDonor(t *testing.T) {
	for _, source := range []string{"anthropic-env", "anthropic-env:ambient-fp"} {
		t.Run(source, func(t *testing.T) {
			usage := newMetricsEmitter(&recordingEmitter{}, metrics.New(), map[string]string{"work|anthropic": donorFingerprint}, nil)
			usage.observe(store.Event{Type: store.EventDelegateFinished, NodeID: "work", Data: map[string]any{
				"backend": delegate.BackendClaudeCode, "route_model": "claude-opus-5", "provider": "anthropic",
				"fingerprint": source, "tokens": 100.0, "cost_usd": 1.0,
			}})
			rows, _ := usage.fineSnapshot()
			if _, charged := rows[donorFingerprint]; charged {
				t.Fatalf("the ambient session's spend booked on the donor's row: %+v", rows)
			}
		})
	}
}
