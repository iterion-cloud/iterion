package e2e

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/fakeprovider"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/proxy"
	"github.com/iterion-cloud/iterion/pkg/secure/httpdial"
	"github.com/iterion-cloud/iterion/pkg/secure/seal/sealtest"
)

// llmGateway is iterion's own gateway, in memory, before a provider. The
// key it gives belongs to a team, and stands where a tenant's gateway key does.
type llmGateway struct {
	t      *testing.T
	url    string
	key    string
	store  *ledger.Memory
	ledger *ledger.Ledger
	rates  catalog.Rates
}

// gatewayTarget is what stands behind the gateway: a provider's address and key,
// and the certified target it serves.
type gatewayTarget struct {
	url, key string
	catalog.Target
}

// fakeTarget is the target of a fake provider. Certify is tested beside its
// code.
func fakeTarget(provider *fakeprovider.Server) gatewayTarget {
	input, cached, output := ledger.Micros(600_000), ledger.Micros(60_000), ledger.Micros(1_800_000)
	g := gatewayTarget{url: provider.URL, key: gatewayProviderKey, Target: catalog.Target{
		Upstream: "vendor/upstream-model", Window: 1_000_000, MaxOutput: 4096, Output: catalog.MaxTokens,
		Allowance: catalog.Allowance{Base: 1000, PerItem: 20}, Prices: catalog.Prices{Input: &input, Cached: &cached, Output: &output},
	}}
	g.Certified = g.Digest(provider.URL)
	return g
}

// providerTransport reaches a provider as the gateway does, or through the proxy of
// the environment where a sandbox leaves no other way out.
func providerTransport(strict bool) *http.Transport {
	tr := httpdial.SafeTransport(strict)
	if os.Getenv("LIVE_LLM_GATEWAY_THROUGH_PROXY") == "1" {
		tr.Proxy, tr.DialContext = http.ProxyFromEnvironment, nil
	}
	return tr
}

func startLLMGateway(t *testing.T, target gatewayTarget) *llmGateway {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	rates, _ := target.Prices.Rates()
	g := &llmGateway{t: t, store: ledger.NewMemory(), key: catalog.NewSecret(), rates: rates}
	var err error
	g.ledger, err = ledger.New(g.store, ledger.Options{Location: time.UTC})
	must(err)

	sealer, cat := sealtest.New(t), catalog.NewMemory()
	p := catalog.Provider{ID: "provider", Name: "Provider", BaseURL: target.url, Enabled: true}
	must(p.Seal(sealer, target.key))
	target.Provider = p.ID
	sum, _ := catalog.SecretDigest(g.key)
	key := catalog.Key{ID: "k1", Digests: []catalog.Digest{{Sum: sum}}, Org: "org", Team: "team", Created: time.Now()}
	must(cat.PutProvider(t.Context(), p))
	must(cat.PutModel(t.Context(), catalog.Model{Name: gatewayModel, Enabled: true, Targets: []catalog.Target{target.Target}}))
	must(cat.PutKey(t.Context(), key))
	for _, h := range key.Holders() {
		must(g.store.Configure(t.Context(), h, 0, ledger.Settings{}))
	}

	service, err := proxy.New(proxy.Options{Catalog: cat, Ledger: g.ledger, Sealer: sealer, Transport: providerTransport(false)})
	must(err)
	server := httptest.NewServer(service.Handler())
	t.Cleanup(server.Close)
	g.url = server.URL
	return g
}

// limitTeam sets what the team may spend in a month, in micro-euros; none
// lifts the limit.
func (g *llmGateway) limitTeam(limit ledger.Micros, limited bool) {
	g.t.Helper()
	var s ledger.Settings
	if limited {
		s.Limits = map[ledger.Period]ledger.Micros{ledger.Month: limit}
	}
	team := ledger.Team("team")
	found, err := g.store.Holders(context.Background(), []ledger.HolderID{team})
	if err != nil {
		g.t.Fatal(err)
	}
	if err := g.store.Configure(context.Background(), team, found[team].Rev, s); err != nil {
		g.t.Fatal(err)
	}
}

// requireCharged fails unless every budget counts exactly what the provider
// billed, and nothing is held any more.
func (g *llmGateway) requireCharged(provider *fakeprovider.Server) {
	g.t.Helper()
	g.requireSpent(provider, func(spent, bill ledger.Micros) bool { return spent == bill })
}

// requireChargedMoreThan is requireCharged after a call nobody reported.
func (g *llmGateway) requireChargedMoreThan(provider *fakeprovider.Server) {
	g.t.Helper()
	g.requireSpent(provider, func(spent, bill ledger.Micros) bool { return spent > bill })
}

func (g *llmGateway) requireSpent(provider *fakeprovider.Server, right func(spent, bill ledger.Micros) bool) {
	g.t.Helper()
	var bill ledger.Micros
	for _, b := range provider.Bills() {
		bill += g.rates.Cost(catalog.Usage(b.Used))
	}
	holders := []ledger.HolderID{ledger.Global, ledger.Org("org"), ledger.Team("team"), ledger.Key("k1")}
	accounts, err := g.ledger.Accounts(context.Background(), holders...)
	if err != nil {
		g.t.Fatal(err)
	}
	for _, h := range holders {
		for _, s := range accounts[h].Windows {
			if !right(s.Spent, bill) || s.Held != 0 || bill == 0 {
				g.t.Errorf("%s counts %d spent and %d held (%s), the provider billed %d", h, s.Spent, s.Held, s.Period, bill)
			}
		}
	}
}

// requireOwnKeyOnly fails if the key of the team reached the provider.
func (g *llmGateway) requireOwnKeyOnly(provider *fakeprovider.Server) {
	g.t.Helper()
	for _, c := range provider.Calls() {
		if c.Header.Get("Authorization") != "Bearer "+gatewayProviderKey || c.Model != "vendor/upstream-model" {
			g.t.Errorf("the provider received model %q with a key that is not its own", c.Model)
		}
		if bytes.Contains(c.Body, []byte(g.key)) {
			g.t.Error("the provider received the key of the team")
		}
	}
}
