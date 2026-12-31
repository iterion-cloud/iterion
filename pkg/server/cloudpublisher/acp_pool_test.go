package cloudpublisher

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/credpool"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/llmroute"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/usagecap"
)

func acpPoolNodes(mixed bool) []guaranteeProvider {
	acp := guaranteeProviders[0]
	acp.model = "acp/claude-sonnet-4-6"
	acp.node = "acp-review"
	named := []guaranteeProvider{acp}
	if mixed {
		named = append(named, guaranteeProviders[0])
	}
	return named
}

func TestACPPoolChoosesUsableGrant(t *testing.T) {
	for _, arm := range []waitArm{waitArmKnob, waitArmTeamGateway} {
		for _, mixed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/mixed-%t", arm, mixed), func(t *testing.T) {
				p := legacyDonorsFixture(t, secrets.ProviderAnthropic, nil)
				p.requireLLMCredential = arm == waitArmKnob
				w := &waitWorld{arm: arm, pub: p}
				named := acpPoolNodes(mixed)
				if w.previewRefusal(t, named) != "" {
					t.Error("available key refused by preview")
				}
				first, err := w.launch("run-1", named)
				defer w.rollback(first)
				if err != nil || first.grant == nil || first.grant.Source != credpool.SourceAPIKey {
					t.Fatalf("usable key skipped: failure=%T grant=%t", err, first.grant != nil)
				}
			})
		}
	}
}

// Releasing the competing lease is the witness for a capacity refusal.
// One ordinary site under the deployment knob can use an available
// subscription. Under the strict boundary the ACP primary also needs a key.
func TestACPPoolWaitsOnlyForApplicableCredential(t *testing.T) {
	for _, arm := range []waitArm{waitArmKnob, waitArmTeamGateway} {
		for _, attached := range []bool{false, true} {
			for _, mode := range []string{"subscription", "mixed", "key"} {
				t.Run(fmt.Sprintf("%s/attached-%t/%s", arm, attached, mode), func(t *testing.T) {
					w := newWaitWorld(t, arm, attached)
					named := acpPoolNodes(mode == "mixed")
					if mode == "key" {
						named = []guaranteeProvider{guaranteeProviders[1]}
						named[0].model = "acp/gpt-5.4"
					}
					w.shape(t, named[0], entryWouldServe)
					previewWait := strings.Contains(w.previewRefusal(t, named), ErrCredentialAtCapacity.Error())
					first, err := w.launch("first", named)
					w.rollback(first)
					var refusal *UnfundedProvidersError
					if !errors.As(err, &refusal) || !refusal.ACP {
						t.Fatalf("expected ACP refusal, got %T", err)
					}
					w.free(t)
					last, after := w.launch("last", named)
					defer w.rollback(last)
					want := mode == "key" || mode == "mixed" && arm == waitArmKnob
					if refusal.Waits() != want || previewWait != want || (after == nil) != want {
						t.Errorf("want wait=%t preview=%t launch=%t after free=%T", want, previewWait, refusal.Waits(), after)
					}
				})
			}
		}
	}
}

func TestACPMixedPoolWaitsForRequiredKey(t *testing.T) {
	w := &waitWorld{arm: waitArmTeamGateway, pub: legacyDonorsFixture(t, secrets.ProviderAnthropic, nil)}
	key := credpool.Credential{Source: credpool.SourceAPIKey, Ref: "anthropic"}
	held, err := w.pub.credPool.Acquire(t.Context(), credpool.Request{RunID: "held", OrgID: poolOrg, TenantID: poolTeam, UserID: "other", BotID: "docs-refresh", Wants: []credpool.Credential{key}, AttemptID: "held#1"})
	if err != nil || held == nil || held.Source != key.Source || held.Ref != key.Ref {
		t.Fatalf("fixture key loan failed (%T)", err)
	}
	named := acpPoolNodes(true)
	wait := strings.Contains(w.previewRefusal(t, named), ErrCredentialAtCapacity.Error())
	first, err := w.launch("initial", named)
	w.rollback(first)
	var refusal *UnfundedProvidersError
	if !wait || !errors.As(err, &refusal) || !refusal.ACP || !refusal.Waits() {
		t.Fatalf("ready subscription hid a busy key: previewWait=%t err=%T", wait, err)
	}
	if err := w.pub.credPool.Report(t.Context(), "held", credpool.Outcome{CostUSD: 0.01}); err != nil {
		t.Fatalf("fixture release failed (%T)", err)
	}
	after, err := w.launch("after", named)
	defer w.rollback(after)
	if err != nil || after.grant == nil || after.grant.Source != credpool.SourceAPIKey {
		t.Fatal("the available key did not serve both sites")
	}
}

func TestACPPoolDoesNotSpendTheOnlyGrantOnRescue(t *testing.T) {
	for _, attached := range []bool{false, true} {
		t.Run(fmt.Sprintf("attached-%t", attached), func(t *testing.T) {
			w := newWaitWorld(t, waitArmTeamGateway, attached)
			needed := guaranteeProviders[1]
			needed.model = "acp/gpt-5.4"
			workflow := func() *ir.Workflow {
				wf := w.workflow([]guaranteeProvider{needed})
				wf.Nodes[needed.node].(*ir.AgentNode).Fallbacks = []ir.Fallback{{Name: "rescue", Backend: "claw", Model: guaranteeProviders[0].model}}
				return wf
			}
			ctx := store.WithTenant(t.Context(), poolTeam)
			check := func(id string, busy bool) {
				t.Helper()
				spec := previewSpec(poolTeam, "requester")
				spec.PoolAttachment = w.att
				v, err := previewReadOnly(w.pub).PreviewCredentials(ctx, spec, workflow())
				if err != nil {
					t.Fatalf("preview error %T", err)
				}
				wf := workflow()
				r, err := w.pub.resolveAndSealCredentials(ctx, id, poolOrg, poolTeam, "requester", "docs-refresh", "", wf, nil, nil, model.RouteView{Workflow: wf}, nil, store.RunTrustDefault, nil, nil, w.att, boundaryDerived, cloneTarget{})
				defer w.rollback(r)
				if !busy {
					if v.Refusal != nil || err != nil {
						t.Fatalf("available key refused, preview=%t launch=%T", v.Refusal != nil, err)
					}
					return
				}
				var refused *UnfundedProvidersError
				if !errors.As(err, &refused) || !refused.Waits() || v.Refusal == nil || !strings.Contains(v.Refusal.Reason, ErrCredentialAtCapacity.Error()) {
					t.Error("an optional subscription hid the primary key's wait")
				}
			}
			w.shape(t, needed, entryWouldServe)
			check("held", true)
			w.free(t)
			check("free", false)
		})
	}
}

func TestACPAttachedPoolPreservesOrder(t *testing.T) {
	w := &waitWorld{arm: waitArmTeamGateway, pub: legacyDonorsFixture(t, secrets.ProviderAnthropic, nil), att: frozenAttachment("pool-1")}
	named := acpPoolNodes(true)
	if w.previewRefusal(t, named) != "" {
		t.Error("one attached loan hid the other")
	}
	c, err := w.launch("initial", named)
	defer w.rollback(c)
	if err != nil || len(c.grants) != 2 || c.grants[0].Source != credpool.SourceOAuth || c.grants[1].Source != credpool.SourceAPIKey {
		t.Fatalf("ordinary subscription lost its position, failure=%T loans=%d", err, len(c.grants))
	}
}

// Count selected keys without opening any bundle. The real loan(s) and
// the recorded fingerprints distinguish an available key from one that
// was already serving the route.
func checkACPPool(t *testing.T, w *waitWorld, wf *ir.Workflow, spec runview.CredentialPreviewSpec) (credResolution, bool, int, error) {
	t.Helper()
	ctx := store.WithTenant(t.Context(), poolTeam)
	spec.PoolAttachment = w.att
	q := previewReadOnly(w.pub)
	q.requireLLMCredential = w.pub.requireLLMCredential
	v, e := q.PreviewCredentials(ctx, spec, wf)
	if e != nil {
		t.Fatalf("preview error %T", e)
	}
	count := 0
	for _, c := range v.Candidates {
		if c.Selected && c.Source == "api_key" && c.FundsProvider == "anthropic" {
			count++
		}
	}
	prog := mustLaunchPreviewProgram(t, q, spec, wf)
	cr, err := w.pub.resolveAndSealCredentials(ctx, "run-acp-pool", poolOrg, poolTeam, spec.OwnerID, spec.Context.BotID, "", wf, nil, nil, prog.view, nil, store.RunTrustDefault, prog.pinned, spec.LLMRoutePolicy, w.att, boundaryDerived, cloneTarget{})
	t.Cleanup(func() { w.rollback(cr) })
	return cr, v.Refusal != nil, count, err
}

func TestACPAttachedPoolPreservesSealedOrgKey(t *testing.T) {
	for _, attached := range []bool{false, true} {
		name := "legacy"
		if attached {
			name = "attached"
		}
		t.Run(name, func(t *testing.T) {
			p := legacyDonorsFixture(t, secrets.ProviderAnthropic, nil)
			p.identity = &fakeTeamResolver{orgs: map[string]string{poolTeam: poolOrg}, orgDocs: map[string]identity.Org{poolOrg: {ID: poolOrg, CredentialAudience: identity.CredentialAudience{Teams: []string{poolTeam}}}}}
			p.oauthForfait = secrets.NewMemoryOAuthStore()
			seedOAuth(t, p.oauthForfait, p.sealer, "requester", "fixture")
			seedKeyFP(t, p.apiKeys, p.sealer, secrets.OrgTierTenantID(poolOrg), secrets.ProviderAnthropic, "fixture-org", "selected-org")
			w := &waitWorld{arm: waitArmTeamGateway, pub: p}
			if attached {
				w.att = frozenAttachment("pool-1")
			}
			cr, refused, count, err := checkACPPool(t, w, w.workflow(acpPoolNodes(false)), previewSpec(poolTeam, "requester"))
			if refused || count != 1 || err != nil || len(cr.grants) != 0 || cr.grant != nil || !slices.Contains(cr.fingerprints, "selected-org") {
				t.Error("an earlier sealed org key must hold the only ACP slot")
			}
		})
	}
}

func TestACPFallbackPreservesNativePrimary(t *testing.T) {
	for _, acp := range []bool{false, true} {
		name := "control"
		if acp {
			name = "acpFallback"
		}
		t.Run(name, func(t *testing.T) {
			w := newWaitWorld(t, waitArmTeamGateway, false)
			wf := w.workflow(guaranteeProviders[:1])
			n := wf.Nodes["review"].(*ir.AgentNode)
			n.Fallbacks = []ir.Fallback{{Name: "rescue", Backend: "claw", Model: guaranteeProviders[1].model}}
			if acp {
				n.Fallbacks = append(n.Fallbacks, ir.Fallback{Name: "other", Backend: "claw", Model: "acp/claude-sonnet-4-6"})
			}
			cr, refused, _, err := checkACPPool(t, w, wf, previewSpec(poolTeam, "requester"))

			ordinary := cr.grant != nil && cr.grant.Source == credpool.SourceOAuth
			if err != nil || refused || !ordinary {
				t.Error("a rescue hid the only usable primary")
			}
		})
	}
}

func TestACPTenantKeyRestoredBesideSubscription(t *testing.T) {
	for _, subscription := range []bool{false, true} {
		name := "control"
		if subscription {
			name = "withSubscription"
		}
		t.Run(name, func(t *testing.T) {
			w := newWaitWorld(t, waitArmSovereign, false)
			p := w.pub
			p.oauthForfait = secrets.NewMemoryOAuthStore()
			if subscription {
				seedOAuth(t, p.oauthForfait, p.sealer, "requester", "fixture")
			}
			seedKeyFP(t, p.apiKeys, p.sealer, poolTeam, secrets.ProviderAnthropic, "fixture-tenant", "selected-tenant")
			p.usageCaps = usagecap.NewMemStore()
			recordRefusal(t, p.usageCaps, usagecap.TenantScope(poolTeam), "selected-tenant")
			cr, refused, count, err := checkACPPool(t, w, w.workflow(acpPoolNodes(false)), previewSpec(poolTeam, "requester"))
			if refused || err != nil || count != 1 || !slices.Contains(cr.fingerprints, "selected-tenant") {
				t.Error("the tenant's only serving temporarily blocked key should be restored")
			}
		})
	}
}

func TestACPRequiredSharedKeyRestoredOnMixedRun(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		name := "control"
		if mixed {
			name = "mixed"
		}
		t.Run(name, func(t *testing.T) {
			p := refusedPinnedFixture(t, secrets.ProviderAnthropic, nil)
			p.identity = &fakeTeamResolver{orgs: map[string]string{poolTeam: poolOrg}, orgDocs: map[string]identity.Org{poolOrg: {ID: poolOrg}}}
			seedGatewayKey(t, p.apiKeys, p.sealer, poolTeam, nil)
			w := &waitWorld{arm: waitArmTeamGateway, pub: p}
			_, refused, count, err := checkACPPool(t, w, w.workflow(acpPoolNodes(mixed)), previewSpec(poolTeam, "requester"))
			if refused || err != nil || count != 1 {
				t.Error("the mandatory ACP route still requires the key beside an ordinary route")
			}
		})
	}
}

func TestACPPoolObeysPairOrder(t *testing.T) {
	for _, attached := range []bool{false, true} {
		for _, keyAllowed := range []bool{false, true} {
			for _, mixed := range []bool{false, true} {
				name := fmt.Sprintf("attached-%t/keyAllowed-%t/mixed-%t", attached, keyAllowed, mixed)
				t.Run(name, func(t *testing.T) {
					p := legacyDonorsFixture(t, secrets.ProviderAnthropic, nil)
					p.requireLLMCredential = true
					w := &waitWorld{arm: waitArmKnob, pub: p}
					if attached {
						w.att = frozenAttachment("pool-1")
					}
					spec := previewSpec(poolTeam, "requester")
					spec.LLMRoutePolicy = &store.RunLLMRoutePolicy{PairOrder: []string{llmroute.Pair(llmroute.HarnessClaudeCode, llmroute.CredClaudeForfait)}}
					if keyAllowed {
						spec.LLMRoutePolicy.PairOrder = append(spec.LLMRoutePolicy.PairOrder, llmroute.Pair(llmroute.HarnessClaw, "anthropic_key"))
					}
					wf := w.workflow(acpPoolNodes(mixed))

					_, refused, count, err := checkACPPool(t, w, wf, spec)
					admit := keyAllowed || mixed
					if refused == admit || (err == nil) != admit || (count == 1) != keyAllowed {
						t.Errorf("wrong availability under pair_order, refused=%t keys=%d launch=%T", refused, count, err)
					}
				})
			}
		}
	}
}

func TestACPImplicitProviderMatchesSingleLeg(t *testing.T) {
	for _, variant := range []string{"direct", "auto", "autoWithStepModel", "autoOverride", "explicitOverride"} {
		for _, onlyOAuth := range []bool{false, true} {
			name := fmt.Sprintf("%s/onlyOAuth-%t", variant, onlyOAuth)
			t.Run(name, func(t *testing.T) {
				slot := secrets.ProviderAnthropic
				if onlyOAuth {
					slot = secrets.ProviderOpenAI
				}
				p := legacyDonorsFixture(t, slot, nil)
				p.requireLLMCredential = true
				w := &waitWorld{arm: waitArmKnob, pub: p}
				spec := previewSpec(poolTeam, "requester")
				wf := w.workflow(acpPoolNodes(false))
				n := wf.Nodes["acp-review"].(*ir.AgentNode)
				acp := n.Model
				switch variant {
				case "auto":
					n.Provider = "auto"
				case "autoWithStepModel":
					n.Model = "anthropic/claude-sonnet-4-6"
					n.Provider = "auto:" + acp
				case "autoOverride":
					n.Provider = "anthropic"
					spec.Launch.ModelOverrides = []runview.ModelOverrideEntry{{Selector: n.ID, Provider: "auto", Model: acp}}
				case "explicitOverride":
					n.Provider = "anthropic"
					spec.Launch.ModelOverrides = []runview.ModelOverrideEntry{{Selector: n.ID, Provider: "auto:" + acp}}
					n.Model = "anthropic/claude-sonnet-4-6"
				}
				prog := mustLaunchPreviewProgram(t, p, spec, wf)
				legs := model.Legs(prog.view, n)
				if len(legs) != 1 || legs[0].Provider != "" {
					t.Fatal("not a single implicit provider")
				}
				want := legs[0].Model
				if want == "" {
					want = model.Baseline(prog.view, n)
				}
				if want != acp || model.GatewayCrossingRefusal("claw", legs[0].Provider, want) != nil {
					t.Fatal("not exactly ACP")
				}

				_, refused, count, err := checkACPPool(t, w, wf, spec)
				if refused != onlyOAuth || (err != nil) != onlyOAuth || (count == 1) == onlyOAuth {
					t.Errorf("auto provider diverged from dispatch, refused=%t keys=%d launch=%T", refused, count, err)
				}
			})
		}
	}
}
