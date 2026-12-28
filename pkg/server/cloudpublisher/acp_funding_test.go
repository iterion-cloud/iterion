package cloudpublisher

import (
	"errors"
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestACPLaunchPreviewAndCredentialPlan(t *testing.T) {
	for _, tc := range []struct {
		model string
		slot  secrets.Provider
		kind  secrets.OAuthKind
	}{{"claude-sonnet-4-6", secrets.ProviderAnthropic, secrets.OAuthKindClaudeCode}, {"gpt-5.4", secrets.ProviderOpenAI, secrets.OAuthKindCodex}} {
		t.Run(tc.model, func(t *testing.T) {
			agent := func(id, spec string) *ir.AgentNode {
				return &ir.AgentNode{BaseNode: ir.BaseNode{ID: id}, LLMFields: ir.LLMFields{Model: spec, Backend: "claw"}}
			}
			provider := string(tc.slot)
			view := model.RouteView{Workflow: &ir.Workflow{Nodes: map[string]ir.Node{"work": agent("work", "acp/"+tc.model)}}}
			routes := attributedRoutes(view)
			if !slices.Equal(routes.acpSites[provider], []string{"work"}) {
				t.Fatal("missing API-key site")
			}
			bundle := secrets.RunBundle{OAuthCredentials: map[string][]byte{string(tc.kind): []byte("synthetic")}, OAuthFingerprints: map[string]string{string(tc.kind): "subscription"}}
			x := &credentialPreview{oauth: map[string]int{string(tc.kind): 1}}
			check := func(posture unfundedPosture, wantRefusal bool) {
				t.Helper()
				for _, f := range []providerFunding{metadataFunding(x, posture), bundleFunding(bundle, posture)} {
					refusal := unfundedRefusalFor("team", routes, f, false, posture, gatewayRoutes{}, nil)
					if (refusal != nil) != wantRefusal || refusal != nil && (!refusal.ACP || !slices.Equal(refusal.Sites[provider], []string{"work"})) {
						t.Fatalf("launch or preview disagrees on missing ACP site, refused=%t", refusal != nil)
					}
				}
			}
			strict := unfundedPosture{Sovereign: true}
			check(strict, true)
			check(unfundedPosture{Knob: true}, true)
			if plan := model.CredentialPlan(model.EffectiveProviders(view, walkProviderSet), bundle); plan != nil {
				t.Fatal("predicted a subscription serving ACP")
			}
			view.Workflow.Nodes["other"] = agent("other", provider+"/"+tc.model)
			routes = attributedRoutes(view)
			check(unfundedPosture{Knob: true}, false)
			check(strict, true)
			check(unfundedPosture{TeamGateway: true}, true)
			delete(view.Workflow.Nodes, "other")
			routes = attributedRoutes(view)
			bundle.PinnedAPIKeys = map[secrets.Provider]string{tc.slot: "test-key"}
			bundle.APIKeyFingerprints = map[secrets.Provider]string{tc.slot: "shared"}
			x.pinnedAPI = map[secrets.Provider]int{tc.slot: 2}
			check(strict, false)
			check(unfundedPosture{Untrusted: true}, true)
			res := model.EffectiveProviders(view, walkProviderSet)
			plan := model.CredentialPlan(res, bundle)
			if plan["work"+model.PlanKeySep+provider] != "shared" || slices.Contains(res.ForfaitFirst, provider) {
				t.Fatal("did not predict the actual pinned key beside a subscription")
			}
			bundle.APIKeys = bundle.PinnedAPIKeys
			bundle.PinnedAPIKeys = nil
			x.api, x.pinnedAPI = x.pinnedAPI, nil
			check(strict, false)
		})
	}
}

// The preview and launch must agree after an override selects ACP.
func TestACPOverrideWithSubscriptionAndTeamKey(t *testing.T) {
	const src = `prompt p:
  Check.
agent work:
  backend: claw
  model: "anthropic/claude-sonnet-4-6"
  system: p
  user: p
  tools: []
workflow main:
  entry: work
  work -> done
`
	for _, tc := range []struct {
		spec string
		slot secrets.Provider
		kind secrets.OAuthKind
	}{
		{"acp/claude-sonnet-4-6", secrets.ProviderAnthropic, secrets.OAuthKindClaudeCode},
		{"acp/gpt-5.4", secrets.ProviderOpenAI, secrets.OAuthKindCodex},
	} {
		for _, key := range []bool{false, true} {
			name := tc.spec + "/subscription"
			if key {
				name += "-and-key"
			}
			t.Run(name, func(t *testing.T) {
				p, _ := llmFallbackPublisher(t, map[string]string{"team1": "none"})
				seedOAuthKind(t, p.oauthForfait, p.sealer, "owner1", tc.kind)
				if key {
					seedKeyFP(t, p.apiKeys, p.sealer, "team1", tc.slot, "synthetic-key", "fixture-id")
				}
				spec := previewSpec("team1", "owner1")
				spec.Launch.ModelOverrides = []runview.ModelOverrideEntry{{Selector: "work", Model: tc.spec}}
				ctx := store.WithTenant(t.Context(), "team1")
				v, err := p.PreviewCredentials(ctx, spec, compileTestSource(t, src))
				if err != nil {
					t.Fatal(err)
				}
				wf := compileTestSource(t, src)
				view := mustLaunchPreviewProgram(t, p, spec, wf).view
				_, err = p.resolveAndSealCredentials(ctx, "run-acp", "", "team1", "owner1", "", "", wf, nil, nil, view, nil, store.RunTrustDefault, nil, nil, nil, boundaryDerived, cloneTarget{})
				var refused *UnfundedProvidersError
				if key {
					if err != nil || v.Refusal != nil || len(v.Unfunded) != 0 {
						t.Errorf("valid API key refused: launch=%T previewRefusal=%t missing=%d", err, v.Refusal != nil, len(v.Unfunded))
					}
				} else if !errors.As(err, &refused) || !refused.ACP || v.Refusal == nil || v.Refusal.Conditional || v.Refusal.Reason != err.Error() || !slices.Equal(v.Unfunded, []string{string(tc.slot)}) {
					t.Errorf("wrong subscription-only decision: launch=%T previewRefusal=%t missing=%d", err, v.Refusal != nil, len(v.Unfunded))
				}
				funded, selected := 0, 0
				for _, c := range v.Candidates {
					if !c.Selected {
						continue
					}
					selected++
					if c.FundsProvider != "" {
						funded++
						if c.FundsProvider != string(tc.slot) || c.Provider != string(tc.slot) {
							t.Error("wrong candidate labeled as funding an ACP-only provider")
						}
					}
				}
				if selected == 0 || funded != 0 && !key || funded != 1 && key {
					t.Errorf("key=%t selected=%d labeled as funding=%d", key, selected, funded)
				}
			})
		}
	}
}

func TestACPHintedOverrideCannotUseEvenTheMatchingKey(t *testing.T) {
	for _, tc := range []struct {
		spec string
		slot secrets.Provider
	}{{"acp/claude-sonnet-4-6", secrets.ProviderAnthropic}, {"acp/gpt-5.4", secrets.ProviderOpenAI}} {
		p, _ := llmFallbackPublisher(t, map[string]string{"team1": "none"})
		seedKeyFP(t, p.apiKeys, p.sealer, "team1", tc.slot, "synthetic-key", "fixture-id")
		ctx := store.WithTenant(t.Context(), "team1")
		wf := wfPinning("anthropic")
		node := wf.Nodes["implement"].(*ir.AgentNode)
		node.Backend = "claw"
		spec := previewSpec("team1", "owner1")
		spec.Launch.ModelOverrides = []runview.ModelOverrideEntry{{Selector: "implement", Model: tc.spec, Provider: string(tc.slot)}}
		preview, err := p.PreviewCredentials(ctx, spec, wf)
		if err != nil {
			t.Fatalf("preview error %T", err)
		}
		view := mustLaunchPreviewProgram(t, p, spec, wf).view
		_, err = p.resolveAndSealCredentials(ctx, "run-acp", "", "team1", "owner1", "", "", wf, nil, nil, view, nil, store.RunTrustDefault, nil, nil, nil, boundaryDerived, cloneTarget{})
		var refusal *UnfundedProvidersError
		if !errors.As(err, &refusal) || !slices.Equal(refusal.ACPHints, []string{"implement"}) || preview.Refusal == nil || preview.Refusal.Reason != err.Error() || refusal.Waits() ||
			model.GatewayCrossingRefusal("claw", string(tc.slot), tc.spec) == nil {
			t.Fatalf("preview, launch or dispatch accepted %s with a provider override", tc.spec)
		}
	}
}

func TestACPSubscriptionCannotReplaceTemporarilyUnavailableKey(t *testing.T) {
	p := refusedPinnedFixture(t, secrets.ProviderAnthropic, nil)
	p.identity = &fakeTeamResolver{orgs: map[string]string{poolTeam: poolOrg}, orgDocs: map[string]identity.Org{poolOrg: {ID: poolOrg}}}
	p.requireLLMCredential = true
	wf := wfPinning("anthropic")
	n := wf.Nodes["implement"].(*ir.AgentNode)
	n.Backend, n.Provider, n.Model = "claw", "", "acp/claude-sonnet-4-6"
	spec := previewSpec(poolTeam, "webhook:private")
	view := model.RouteView{Workflow: wf}
	ctx := store.WithTenant(t.Context(), poolTeam)
	q := previewReadOnly(p)
	q.requireLLMCredential = true
	v, err := q.PreviewCredentials(ctx, spec, wf)
	if err != nil || v.Refusal != nil {
		t.Fatalf("preview failed to restore the key, error=%T", err)
	}
	_, err = p.resolveAndSealCredentials(ctx, "run-acp", poolOrg, poolTeam, spec.OwnerID, spec.Context.BotID, "", wf, nil, nil, view, nil, store.RunTrustDefault, derivePinnedProviders(view), nil, nil, boundaryDerived, cloneTarget{})
	if err != nil {
		t.Fatalf("key not restored for parking, error=%T", err)
	}
	for _, c := range v.Candidates {
		if c.Selected && c.Source == "api_key" && c.FundsProvider == "anthropic" {
			return
		}
	}
	t.Error("preview attributed the run to the wrong held slot")
}
