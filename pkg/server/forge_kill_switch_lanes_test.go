package server

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// killSwitchStripped is caps minus what the operator's kill switch keeps:
// the mutating capabilities a disarmed repository's grant must not carry.
func killSwitchStripped(caps []string) []string {
	var out []string
	for _, c := range caps {
		if mutatingCapability(c) && c != publishCapGateStatus {
			out = append(out, c)
		}
	}
	return out
}

// The operator's per-repo disarm is read at the mint every lane crosses: the
// API pull-request lane, where the repository's policy sits UNDER the
// caller's vars, mints no mutation even when the caller's own var says
// "true"; the repo-targeted launch naming no pull request reads the policy
// too. The witness on an armed repository keeps its mutations.
func TestTheKillSwitchHoldsOnEveryAPILaneMint(t *testing.T) {
	w := newDispatchWorld(t)
	ctx := context.Background()
	ri, err := w.s.forgeIntegrations.Get(ctx, "integ1")
	if err != nil {
		t.Fatal(err)
	}
	cfgs := webhooks.NewMemoryConfigStore()
	w.s.webhookConfigs = cfgs
	if err := cfgs.Create(ctx, webhooks.Config{ID: "wh1", TenantID: "team1", OperatorLaunchVars: map[string]string{publishMutationKillSwitchVar: "false"}}); err != nil {
		t.Fatal(err)
	}
	ri.WebhookID = "wh1"
	if err := w.s.forgeIntegrations.Update(ctx, ri); err != nil {
		t.Fatal(err)
	}
	w.s.forgeGateClientFor = func(context.Context, forge.Connection) (forgeGateClient, error) {
		return &fakeGateClient{headSHA: "0123456789abcdef0123456789abcdef01234567"}, nil
	}
	prURL := w.conn.ForgeBaseURL + "/acme/widgets/pull/7"
	capsOf := func(minted mintedGrant) []string {
		t.Helper()
		g, ok := w.s.forgePublishTokens.lookup(string(minted))
		if minted == "" || !ok {
			t.Fatal("control: no grant minted")
		}
		return g.Capabilities
	}
	for _, callerPin := range []string{"", "true"} {
		vars := map[string]string{"pr_url": prURL}
		if callerPin != "" {
			vars[publishMutationKillSwitchVar] = callerPin
		}
		_, minted, err := w.s.applyPRLaunchContext(ctx, "team1", "", "dep-update-guard", vars, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := killSwitchStripped(capsOf(minted)); len(got) != 0 {
			t.Fatalf("API pull-request launch with the caller's %s=%q on a disarmed repository minted %v", publishMutationKillSwitchVar, callerPin, got)
		}
	}
	_, minted, err := w.s.injectRepoGrant(ctx, "team1", "", "feature-dev", hostOfURL(w.conn.ForgeBaseURL), "acme/widgets", map[string]string{publishMutationKillSwitchVar: "true"}, nil, store.RunTrustDefault)
	if err != nil {
		t.Fatal(err)
	}
	if got := killSwitchStripped(capsOf(minted)); len(got) != 0 {
		t.Fatalf("repo-targeted launch on a disarmed repository minted %v", got)
	}

	// Witness: the operator re-arms the repository.
	if err := cfgs.Update(ctx, webhooks.Config{ID: "wh1", TenantID: "team1", OperatorLaunchVars: map[string]string{publishMutationKillSwitchVar: "true"}}); err != nil {
		t.Fatal(err)
	}
	_, minted, err = w.s.applyPRLaunchContext(ctx, "team1", "", "dep-update-guard", map[string]string{"pr_url": prURL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := capsOf(minted); !slices.Contains(got, publishCapMergeNow) {
		t.Fatalf("witness: an armed repository's launch minted %v, want its merge gestures", got)
	}
}

// failingIntegrationList is an integration store whose list cannot answer.
type failingIntegrationList struct{ forge.RepoIntegrationStore }

func (failingIntegrationList) ListByTenant(context.Context, string) ([]forge.RepoIntegration, error) {
	return nil, errors.New("store unavailable")
}

// A mint that cannot read the repository's policy cannot prove the
// repository armed: it strips the mutations.
func TestTheKillSwitchFailsClosedOnAnUnreadablePolicy(t *testing.T) {
	s, _ := newForgePublishTestServer(t)
	s.forgeIntegrations = failingIntegrationList{forge.NewMemoryRepoIntegrationStore()}
	vars, minted, err := s.registerRunGrant(context.Background(), ForgePublishGrant{TeamID: "team1", ConnectionID: "conn1", Repo: "o/r", PullNumber: 42,
		Capabilities: []string{publishCapGateStatus, publishCapMergeNow, publishCapPRThreadRead}}, "github.com", forge.ProviderGitHub, map[string]string{}, "https://iterion.example")
	if err != nil || minted == "" {
		t.Fatalf("mint: %v", err)
	}
	g, _ := s.forgePublishTokens.lookup(vars[forgePublishVarToken])
	if !slices.Equal(g.Capabilities, []string{publishCapGateStatus, publishCapPRThreadRead}) {
		t.Fatalf("a mint with an unreadable policy kept %v", g.Capabilities)
	}
}
