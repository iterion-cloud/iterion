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
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/retrypolicy"
	runtime "github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runtime/recovery"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A stopped chain's earlier verdicts are booked per credential. An auth
// failure on the environment's credential, which no lease lends, rests no
// donor; one on a named team key rests that key only; one that cannot be
// placed keeps the conservative run-wide condition.
func TestAStoppedChainsEarlierAuthVerdictRestsOnlyItsOwnCredential(t *testing.T) {
	refusal := &model.ForkReplayRefusal{Kind: model.ForkReplayConversation, Err: errors.New("replay refused")}
	prior := &delegate.ErrAuthFailed{Provider: "openai", Detail: "401 invalid ambient key"}
	makeStop := func(priorCredential credroute.Spend) error {
		return &model.ErrChainStopped{
			Cause: refusal,
			Errs:  []error{prior, refusal},
			Routes: []model.ChainRoute{
				{Backend: delegate.BackendClaw, Model: "openai/gpt", Provider: "openai", Credential: priorCredential},
				{Backend: delegate.BackendClaudeCode, Model: "claude-opus-5", Provider: "anthropic", Credential: credroute.Spend{Channel: credroute.ChannelRunForfait, Slot: "claude_code", Fingerprint: donorFingerprint}},
			},
		}
	}
	for _, tc := range []struct {
		name     string
		err      error
		wantAuth bool
		wantFine int
	}{
		{"ambient earlier auth", makeStop(credroute.Spend{Channel: credroute.ChannelPodEnv, Fingerprint: "ambient-account"}), false, 0},
		{"known team earlier auth", makeStop(credroute.Spend{Channel: credroute.ChannelRunKey, Slot: "openai", Fingerprint: "fp-team-openai"}), false, 1},
		{"unplaced earlier auth", makeStop(credroute.Spend{}), true, 0},
		// An unplaced verdict beside one on the environment's credential:
		// the unplaced one could be the donor's, so the run-wide condition
		// stands.
		{"unplaced beside ambient earlier auth", &model.ErrChainStopped{
			Cause: refusal,
			Errs:  []error{prior, prior, refusal},
			Routes: []model.ChainRoute{
				{Backend: delegate.BackendClaw, Model: "openai/gpt", Provider: "openai", Credential: credroute.Spend{Channel: credroute.ChannelPodEnv, Fingerprint: "ambient-account"}},
				{Backend: delegate.BackendClaw, Model: "openai/gpt-mini", Provider: "openai"},
				{Backend: delegate.BackendClaudeCode, Model: "claude-opus-5", Provider: "anthropic", Credential: credroute.Spend{Channel: credroute.ChannelRunForfait, Slot: "claude_code", Fingerprint: donorFingerprint}},
			},
		}, true, 0},
		{"pre-carrier control", refusal, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPoolHarness(t, credpool.Limits{MaxUSDPerDay: 10})
			plan := map[string]string{"work|anthropic": donorFingerprint}
			usage := newMetricsEmitter(&recordingEmitter{}, metrics.New(), plan, nil)
			st, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			wf := &ir.Workflow{
				Name: "chain_stop_pool_probe", Entry: "work",
				Nodes: map[string]ir.Node{
					"work": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "work"}},
					"done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
				},
				Edges: []*ir.Edge{{From: "work", To: "done"}},
			}
			recoveryEvents, eventRoutes := 0, 0
			observe := func(evt store.Event) {
				usage.observe(evt)
				if evt.Type == store.EventNodeRecovery {
					recoveryEvents++
					if routes, ok := evt.Data["chain_routes"].([]map[string]any); ok {
						eventRoutes = len(routes)
					}
				}
			}
			eng := runtime.New(wf, st, chainStopErrorExecutor{err: tc.err},
				runtime.WithEventObserver(observe),
				runtime.WithRecoveryDispatch(recovery.Dispatch(recovery.DefaultRecipes())),
				runtime.WithWorkDir(t.TempDir()))
			runErr := eng.Run(context.Background(), "run-1", map[string]any{})
			if code := runtime.ClassifyError(runErr); code != runtime.ErrCodeResumeInvalid {
				t.Fatalf("run code = %s, want RESUME_INVALID", code)
			}
			fine := usage.fineConditions()
			h.runner.recordPoolSpend(&queue.RunMessage{RunID: "run-1", TenantID: "team-1", CredPlan: plan}, usage, runErr, false)
			p, err := h.pledges.Get(context.Background(), credpool.PledgeID("donor", credpool.SourceOAuth, "claude_code", ""))
			if err != nil {
				t.Fatal(err)
			}
			gotAuth := p.ConsecutiveAuthFailures > 0
			if recoveryEvents == 0 || eventRoutes != len(runtime.ChainRouteVerdicts(tc.err)) {
				t.Fatalf("node_recovery omitted route verdicts")
			}
			if gotAuth != tc.wantAuth || len(fine) != tc.wantFine {
				t.Fatalf("donor auth=%t fine rows=%+v, want auth=%t and %d fine rows", gotAuth, fine, tc.wantAuth, tc.wantFine)
			}
		})
	}
}

// An earlier route's window behind a stop changes none of the runner's
// decisions on the stop: no usage-window retry, the stop's own pool
// condition, the same delivery disposition.
func TestAStoppedChainsEarlierWindowKeepsTheRunnersDisposition(t *testing.T) {
	refusal := &model.ForkReplayRefusal{Kind: model.ForkReplayConversation, Err: errors.New("replay refused")}
	window := &delegate.ErrRateLimited{Provider: "anthropic", Kind: delegate.RateLimitKindUsageWindow, ResetAt: time.Now().UTC().Add(time.Hour)}
	stopped := &model.ErrChainStopped{Cause: refusal, Errs: []error{window, refusal}}
	var baseline execOutcome
	for i, cause := range []error{refusal, stopped} {
		runErr := &runtime.RuntimeError{Code: runtime.ErrCodeResumeInvalid, Cause: cause, Message: cause.Error()}
		_, _, retry := usageWindowRetryAt(runErr, retrypolicy.Normalize(retrypolicy.Policy{}), time.Now().UTC(), time.Time{}, 0)
		condition, _ := classifyPoolCondition(runErr, time.Now().UTC())
		outcome := classifyExecResult(runErr, "run")
		if retry || condition != credpool.ConditionOK {
			t.Fatalf("prior window changed the stop's runner decision")
		}
		if i == 0 {
			baseline = outcome
		} else if outcome.action != baseline.action || outcome.finalStatus != baseline.finalStatus {
			t.Fatalf("runner disposition changed from %s/%v to %s/%v", baseline.finalStatus, baseline.action, outcome.finalStatus, outcome.action)
		}
	}
}
