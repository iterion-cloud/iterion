package server

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// A member's API launch of a bot holding the statuses scope cannot choose the
// check its verdict answers: a gate_context naming another bot's required
// check is refused (422, typed), before any forge call and with no grant
// minted, whether the repository pins a context or the bot's declared
// default decides it. The pinned check itself — named or left out — launches
// and stamps the grant with it.
func TestALaunchCannotChooseTheCheckItsVerdictAnswers(t *testing.T) {
	w := newDispatchWorld(t)
	ctx := context.Background()
	w.s.forgeGateClientFor = func(context.Context, forge.Connection) (forgeGateClient, error) {
		return &fakeGateClient{headSHA: "0123456789abcdef0123456789abcdef01234567"}, nil
	}
	prURL := w.conn.ForgeBaseURL + "/acme/widgets/pull/7"
	launch := func(gateCtx string) (ForgePublishGrant, error) {
		t.Helper()
		vars := map[string]string{"pr_url": prURL}
		if gateCtx != "" {
			vars[gateContextVar] = gateCtx
		}
		_, minted, err := w.s.applyPRLaunchContext(ctx, "team1", "", "review-pr", vars, nil)
		if err != nil {
			if minted != "" {
				t.Fatalf("a refused launch minted a grant")
			}
			return ForgePublishGrant{}, err
		}
		g, ok := w.s.forgePublishTokens.lookup(string(minted))
		if !ok {
			t.Fatal("control: no grant minted")
		}
		return g, nil
	}
	// No repository pin: review-pr's declared default (revi/review) decides.
	if _, err := launch("vetty/deps"); !errors.Is(err, errGateContextNotPinned) || prLaunchContextStatus(err) != http.StatusUnprocessableEntity {
		t.Fatalf("review-pr launched with gate_context vetty/deps and no pin: err = %v, want errGateContextNotPinned (422)", err)
	}
	if g, err := launch("revi/review"); err != nil || g.GateContext != "revi/review" {
		t.Fatalf("witness: review-pr on its own default: grant context %q, err %v", g.GateContext, err)
	}
	// The repository's operator pins iterion/review for its bots.
	cfgs := webhooks.NewMemoryConfigStore()
	w.s.webhookConfigs = cfgs
	if err := cfgs.Create(ctx, webhooks.Config{ID: "wh1", TenantID: "team1", OperatorLaunchVars: map[string]string{gateContextVar: "iterion/review"}}); err != nil {
		t.Fatal(err)
	}
	ri, err := w.s.forgeIntegrations.Get(ctx, "integ1")
	if err != nil {
		t.Fatal(err)
	}
	ri.WebhookID = "wh1"
	if err := w.s.forgeIntegrations.Update(ctx, ri); err != nil {
		t.Fatal(err)
	}
	for _, asked := range []string{"vetty/deps", "revi/review"} {
		if _, err := launch(asked); !errors.Is(err, errGateContextNotPinned) {
			t.Fatalf("review-pr launched with gate_context %q on a repository pinning iterion/review: err = %v, want errGateContextNotPinned", asked, err)
		}
	}
	for _, asked := range []string{"iterion/review", ""} {
		if g, err := launch(asked); err != nil || g.GateContext != "iterion/review" {
			t.Fatalf("witness: gate_context %q on a repository pinning iterion/review: grant context %q, err %v", asked, g.GateContext, err)
		}
	}
}
