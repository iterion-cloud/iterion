package runner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/cloud/metrics"
	"github.com/iterion-cloud/iterion/pkg/credpool"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestRunSlotVerdictWithoutFingerprintKeepsCoarseAuth(t *testing.T) {
	t.Parallel()
	for _, missingFingerprint := range []bool{false, true} {
		t.Run(map[bool]string{false: "stamped", true: "missing fingerprint"}[missingFingerprint], func(t *testing.T) {
			t.Parallel()
			h := newPoolHarness(t, credpool.Limits{MaxUSDPerDay: 10})
			spend := credroute.Spend{Channel: credroute.ChannelRunForfait, Slot: "claude_code", Fingerprint: donorFingerprint}
			if missingFingerprint {
				spend.Fingerprint = ""
			}
			refusal := &model.ForkReplayRefusal{Kind: model.ForkReplayConversation, Err: errors.New("replay refused")}
			stopped := &model.ErrChainStopped{
				Cause: refusal, Errs: []error{&delegate.ErrAuthFailed{Provider: "anthropic", Detail: "401 donor"}, refusal},
				Routes: []model.ChainRoute{
					{Backend: delegate.BackendClaudeCode, Model: "claude-opus-5", Provider: "anthropic", Credential: spend},
					{Backend: delegate.BackendClaw, Model: "openai/gpt", Provider: "openai", Credential: credroute.Spend{Channel: credroute.ChannelPodEnv}},
				},
			}
			plan := map[string]string{"work|anthropic": donorFingerprint}
			usage := newMetricsEmitter(&recordingEmitter{}, metrics.New(), plan, nil)
			usage.observe(store.Event{Type: store.EventNodeRecovery, NodeID: "work", Data: map[string]any{
				"code": string(runtime.ErrCodeResumeInvalid), "chain_routes": runtime.ChainRouteVerdicts(stopped),
			}})
			fine := usage.fineConditions()
			if missingFingerprint {
				if fine != nil || !usage.unplacedVerdict || usage.noLeaseVerdict {
					t.Fatalf("missing run fingerprint: fine=%+v, unplaced=%t, no lease=%t; want unplaced and nil table", fine, usage.unplacedVerdict, usage.noLeaseVerdict)
				}
			} else if len(fine) != 1 || fine[0].Fingerprint != donorFingerprint || fine[0].Condition != credpool.ConditionAuthFailed || usage.unplacedVerdict {
				t.Fatalf("stamped run slot: fine=%+v, unplaced=%t; want its own auth row", fine, usage.unplacedVerdict)
			}
			h.runner.recordPoolSpend(&queue.RunMessage{RunID: "run-1", TenantID: "team-1", CredPlan: plan}, usage, stopped, false)
			p, err := h.pledges.Get(context.Background(), credpool.PledgeID("donor", credpool.SourceOAuth, "claude_code", ""))
			if err != nil {
				t.Fatal(err)
			}
			if p.ConsecutiveAuthFailures != 1 {
				t.Fatalf("donor auth streak = %d, want 1", p.ConsecutiveAuthFailures)
			}
		})
	}
}

func TestAmbientChainVerdictClearsCoarseConditionForEveryLease(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"auth", "window"} {
		for _, blankLease := range []bool{false, true} {
			t.Run(kind+map[bool]string{false: " stamped", true: " legacy"}[blankLease], func(t *testing.T) {
				t.Parallel()
				h := newPoolHarness(t, credpool.Limits{MaxUSDPerDay: 10})
				if blankLease {
					leases, err := h.leases.ListByRun(context.Background(), "run-1")
					if err != nil || len(leases) != 1 {
						t.Fatalf("leases = %+v, %v", leases, err)
					}
					lease := leases[0]
					lease.Fingerprint = ""
					if err := h.leases.Put(context.Background(), lease); err != nil {
						t.Fatal(err)
					}
				}
				routes := []model.ChainRoute{
					{Backend: delegate.BackendClaw, Model: "openai/gpt", Provider: "openai", Credential: credroute.Spend{Channel: credroute.ChannelPodEnv, Fingerprint: "ambient-account"}},
					{Backend: delegate.BackendClaudeCode, Model: "claude-opus-5", Provider: "anthropic", Credential: credroute.Spend{Channel: credroute.ChannelRunForfait, Slot: "claude_code", Fingerprint: donorFingerprint}},
				}
				var failed error
				var eventCode string
				if kind == "window" {
					failed = &model.ErrChainExhausted{
						Chain: "ambient, fallback", Errs: []error{&delegate.ErrRateLimited{Provider: "openai", Kind: delegate.RateLimitKindUsageWindow, ResetAt: time.Now().UTC().Add(time.Hour)}, errors.New("fallback unavailable")},
						Routes: routes,
					}
					eventCode = string(runtime.ErrCodeUsageLimitBlocked)
				} else {
					refusal := &model.ForkReplayRefusal{Kind: model.ForkReplayConversation, Err: errors.New("replay refused")}
					failed = &model.ErrChainStopped{Cause: refusal, Errs: []error{&delegate.ErrAuthFailed{Provider: "openai", Detail: "401 ambient"}, refusal}, Routes: routes}
					eventCode = string(runtime.ErrCodeResumeInvalid)
				}
				plan := map[string]string{"work|anthropic": donorFingerprint}
				usage := newMetricsEmitter(&recordingEmitter{}, metrics.New(), plan, nil)
				usage.observe(store.Event{Type: store.EventNodeRecovery, NodeID: "work", Data: map[string]any{
					"code": eventCode, "chain_routes": runtime.ChainRouteVerdicts(failed),
				}})
				fine := usage.fineConditions()
				if fine == nil || len(fine) != 0 || !usage.noLeaseVerdict || usage.unplacedVerdict {
					t.Fatalf("ambient verdict: fine=%+v, no lease=%t, unplaced=%t; want empty table", fine, usage.noLeaseVerdict, usage.unplacedVerdict)
				}
				h.runner.recordPoolSpend(&queue.RunMessage{RunID: "run-1", TenantID: "team-1", CredPlan: plan}, usage, failed, false)
				p, err := h.pledges.Get(context.Background(), credpool.PledgeID("donor", credpool.SourceOAuth, "claude_code", ""))
				if err != nil {
					t.Fatal(err)
				}
				if p.ConsecutiveAuthFailures != 0 || p.CooldownUntil != nil {
					t.Fatalf("ambient %s changed donor health: auth streak=%d, cooldown=%v", kind, p.ConsecutiveAuthFailures, p.CooldownUntil)
				}
			})
		}
	}
}

func TestRouteVerdictPlacementByChannel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		spend credroute.Spend
		want  string
		place bool
	}{
		{"run key", credroute.Spend{Channel: credroute.ChannelRunKey, Slot: "anthropic", Fingerprint: "own-key"}, "own-key", true},
		{"pinned key", credroute.Spend{Channel: credroute.ChannelPinnedKey, Slot: "anthropic", Fingerprint: "own-pinned"}, "own-pinned", true},
		{"run forfait", credroute.Spend{Channel: credroute.ChannelRunForfait, Slot: "claude_code", Fingerprint: "own-forfait"}, "own-forfait", true},
		{"gateway pair", credroute.Spend{Channel: credroute.ChannelGatewayPair, Slot: "openai_compatible", Fingerprint: "own-gateway"}, "own-gateway", true},
		{"pod env", credroute.Spend{Channel: credroute.ChannelPodEnv, Fingerprint: "ambient-account"}, "", true},
		{"host login", credroute.Spend{Channel: credroute.ChannelHostLogin}, "", true},
		{"own config", credroute.Spend{Channel: credroute.ChannelOwnConfig}, "", true},
		{"run key without fingerprint", credroute.Spend{Channel: credroute.ChannelRunKey, Slot: "anthropic"}, "", false},
		{"pinned key without fingerprint", credroute.Spend{Channel: credroute.ChannelPinnedKey, Slot: "anthropic"}, "", false},
		{"run forfait without fingerprint", credroute.Spend{Channel: credroute.ChannelRunForfait, Slot: "claude_code"}, "", false},
		{"gateway pair without fingerprint", credroute.Spend{Channel: credroute.ChannelGatewayPair, Slot: "openai_compatible"}, "", false},
		{"run channel without slot", credroute.Spend{Channel: credroute.ChannelRunKey, Fingerprint: "orphan"}, "", false},
		{"ambient channel with slot", credroute.Spend{Channel: credroute.ChannelPodEnv, Slot: "anthropic", Fingerprint: "ambient-account"}, "", false},
		{"unknown channel", credroute.Spend{Channel: "future channel"}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			usage := newMetricsEmitter(nil, nil, map[string]string{"work|anthropic": donorFingerprint}, nil)
			fp, placed := usage.routeCredentialLocked("work", routeKey{backend: delegate.BackendClaw, model: "anthropic/claude", credential: tc.spend}, "anthropic")
			if fp != tc.want || placed != tc.place {
				t.Fatalf("route placement = %q,%t; want %q,%t", fp, placed, tc.want, tc.place)
			}
		})
	}
}

func TestKeylessRouteVerdictPlacement(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		route    routeKey
		provider string
		want     string
		place    bool
	}{
		{"plan row", routeKey{backend: delegate.BackendClaw, model: "anthropic/claude"}, "anthropic", donorFingerprint, true},
		{"ambient claude session", routeKey{backend: delegate.BackendClaudeCode, source: "anthropic-env"}, "anthropic", "", true},
		{"ambient gateway without plan row", routeKey{backend: delegate.BackendClaw, model: "openai_compatible/gpt"}, "openai_compatible", "", true},
		{"keyless extraction", routeKey{backend: delegate.BackendClaw, model: "anthropic/claude", source: hostExtractionSource}, "anthropic", "", false},
		{"malformed slot without channel", routeKey{backend: delegate.BackendClaw, model: "anthropic/claude", credential: credroute.Spend{Slot: "anthropic"}}, "anthropic", "", false},
		{"unknown route", routeKey{backend: delegate.BackendClaw, model: "unknown"}, "unknown", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			usage := newMetricsEmitter(nil, nil, map[string]string{"work|anthropic": donorFingerprint}, nil)
			fp, placed := usage.routeCredentialLocked("work", tc.route, tc.provider)
			if fp != tc.want || placed != tc.place {
				t.Fatalf("route placement = %q,%t; want %q,%t", fp, placed, tc.want, tc.place)
			}
		})
	}
}

func TestUnchainedAuthVerdictKeepsCoarseCondition(t *testing.T) {
	t.Parallel()
	h := newPoolHarness(t, credpool.Limits{MaxUSDPerDay: 10})
	usage := newMetricsEmitter(&recordingEmitter{}, metrics.New(), map[string]string{"work|anthropic": donorFingerprint}, nil)
	usage.observe(store.Event{Type: store.EventNodeRecovery, NodeID: "work", Data: map[string]any{"code": string(runtime.ErrCodeAuthFailed)}})
	if fine := usage.fineConditions(); fine != nil {
		t.Fatalf("unchained auth fine table = %+v, want nil", fine)
	}
	h.runner.recordPoolSpend(&queue.RunMessage{RunID: "run-1", TenantID: "team-1"}, usage, &delegate.ErrAuthFailed{Provider: "anthropic"}, false)
	p, err := h.pledges.Get(context.Background(), credpool.PledgeID("donor", credpool.SourceOAuth, "claude_code", ""))
	if err != nil {
		t.Fatal(err)
	}
	if p.ConsecutiveAuthFailures != 1 {
		t.Fatalf("donor auth streak = %d, want 1", p.ConsecutiveAuthFailures)
	}
}
