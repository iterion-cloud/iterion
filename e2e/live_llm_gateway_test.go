//go:build live

package e2e

import (
	"context"
	"math"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/liveledger"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/proxy"
	"github.com/iterion-cloud/iterion/pkg/secure/seal/sealtest"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The LLM gateway before a real provider (ADR-196, S2): its target is
// certified, then a claw run goes through it. What only a real model can prove:
// the bound holds on the provider's own tokenizer and chat template, it reads
// the output cap in the field declared, it refuses what passes its window, and
// it reports a usage the budgets can count.
//
// Requires, in the environment:
//
//	LIVE_LLM_GATEWAY_URL       the provider's base URL
//	LIVE_LLM_GATEWAY_KEY_FILE  a file that holds its key; the key is never printed
//	LIVE_LLM_GATEWAY_MODEL     the model's id at the provider
//	LIVE_LLM_GATEWAY_LIMITS    window, largest output: "256000,32000"
//	LIVE_LLM_GATEWAY_PRICES    euros per million tokens, in, cached, out: "0.6,0.6,1.8"
//	LIVE_LLM_GATEWAY_EFFORTS   optional: "low,medium,high"
//	LIVE_LLM_GATEWAY_IMAGES    optional: "1" if it takes images, counted in its window
//	LIVE_LLM_GATEWAY_FIELD     optional: max_tokens (default) or max_completion_tokens
//	LIVE_LLM_GATEWAY_THROUGH_PROXY  optional: "1" leaves through the proxy of the
//	                           environment, not by the gateway's own dialer
//
// Expected: a few minutes and a few cents. The certification sends one
// request past the window, which the provider must refuse: if it takes it, that
// one costs a whole window of input.
func TestLive_LLMGateway_CertifiesAndServesAClawRun(t *testing.T) {
	tracker := liveledger.Track(t)
	// The target is the subject, and a binary of its own runs the bot.
	refuseRetargetWithoutSeam(t, "the iterion binary, behind the LLM gateway")
	need := func(name string) string {
		t.Helper()
		v := os.Getenv("LIVE_LLM_GATEWAY_" + name)
		if v == "" {
			skipLive(t, "LIVE_LLM_GATEWAY_%s is not set", name)
		}
		return v
	}
	numbers := func(name string, want int) []float64 {
		t.Helper()
		var out []float64
		for part := range strings.SplitSeq(need(name), ",") {
			n, err := strconv.ParseFloat(strings.TrimSpace(part), 64)
			if err != nil {
				t.Fatalf("LIVE_LLM_GATEWAY_%s: %v", name, err)
			}
			out = append(out, n)
		}
		if len(out) != want {
			t.Fatalf("LIVE_LLM_GATEWAY_%s: %d numbers, want %d", name, len(out), want)
		}
		return out
	}
	url, model := need("URL"), need("MODEL")
	raw, err := os.ReadFile(need("KEY_FILE"))
	if err != nil {
		t.Fatal("LIVE_LLM_GATEWAY_KEY_FILE cannot be read")
	}
	key := strings.TrimSpace(string(raw))
	limits, prices := numbers("LIMITS", 2), numbers("PRICES", 3)
	micros := func(euros float64) *ledger.Micros {
		m := ledger.Micros(math.Ceil(euros * 1e6))
		return &m
	}
	target := gatewayTarget{url: url, key: key, Target: catalog.Target{
		Provider: "provider", Upstream: model, Window: int(limits[0]), MaxOutput: int(limits[1]), Output: catalog.MaxTokens,
		Allowance: catalog.Allowance{Base: 2000, PerItem: 32},
		Prices:    catalog.Prices{Input: micros(prices[0]), Cached: micros(prices[1]), Output: micros(prices[2])},
	}}
	if field := os.Getenv("LIVE_LLM_GATEWAY_FIELD"); field != "" {
		target.Output = catalog.OutputField(field)
	}
	if os.Getenv("LIVE_LLM_GATEWAY_IMAGES") == "1" {
		target.Images = catalog.ImagesInWindow
	}
	if efforts := os.Getenv("LIVE_LLM_GATEWAY_EFFORTS"); efforts != "" {
		target.Efforts = strings.Split(efforts, ",")
	}

	sealer := sealtest.New(t)
	p := catalog.Provider{ID: "provider", Name: "Provider", BaseURL: url, Enabled: true}
	if err := p.Seal(sealer, key); err != nil {
		t.Fatal(err)
	}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()
	var calls int
	var cost ledger.Micros
	target.Target, err = proxy.Certify(ctx, providerTransport(true), sealer, p, target.Target, func(n int, spent ledger.Micros) error {
		calls, cost = n, spent
		return nil
	})
	t.Logf("the certification made %d calls, for %d micro-euros", calls, cost)
	if err != nil {
		t.Fatal(err)
	}

	r := newGatewayRunOn(t, target, "sandbox: none", nil)
	out, _ := r.iterion("run", "gateway.bot")
	s, err := store.New(r.storeDir)
	if err != nil {
		t.Fatal(err)
	}
	feedLedgerCost(t, tracker, s, r.id)
	run, events := r.state()
	if run.Status != store.RunStatusFinished {
		t.Fatalf("run = %s (%s: %s)\n%s", run.Status, run.FailureCode, run.Error, out)
	}
	if len(gatewayEvents(events, store.EventLLMStepFinished)) == 0 {
		t.Error("no model call is recorded")
	}
	closed, err := r.gateway.store.Due(context.Background(), ledger.Closed, time.Now().Add(365*24*time.Hour), 1000)
	if err != nil {
		t.Fatal(err)
	}
	var spent ledger.Micros
	for _, a := range closed {
		spent += a.Amount
		if a.Estimated || a.Usage == nil || a.Amount > a.Held {
			t.Errorf("call %s: %+v held %d, counted %d, estimated %v", a.ID, a.Usage, a.Held, a.Amount, a.Estimated)
		}
	}
	accounts, err := r.gateway.ledger.Accounts(context.Background(), ledger.Team("team"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range accounts[ledger.Team("team")].Windows {
		if s.Spent != spent || s.Held != 0 || spent == 0 {
			t.Errorf("the team counts %d spent and %d held (%s), its calls %d", s.Spent, s.Held, s.Period, spent)
		}
	}
	t.Logf("%d calls, %d micro-euros", len(closed), spent)
}
