package proxy

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/fakeprovider"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/secure/seal"
)

func TestCertifyBelievesOnlyWhatItMeasures(t *testing.T) {
	sealer, err := seal.NewAESGCMSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	honest := fakeprovider.Options{Key: upstreamKey, Window: testWindow, Strict: true, OutputField: "max_tokens", BytesPerToken: 1}
	for _, c := range []struct {
		name   string
		server func(*fakeprovider.Options)
		target func(*catalog.Target)
		reply  fakeprovider.Reply
		only   string // the reply goes to the calls that hold this text
		says   string // "" when it certifies
	}{
		{name: "an honest provider"},
		{name: "a cap it does not read", target: func(t *catalog.Target) { t.Output = catalog.MaxCompletionTokens }, says: "a capped output"},
		{name: "a window it does not hold", server: func(o *fakeprovider.Options) { o.Window = 0 }, says: "its window is not the one declared"},
		{name: "no usage", reply: fakeprovider.Reply{NoUsage: true}, says: "no usage that can be counted"},
		{name: "a template larger than its allowance", reply: fakeprovider.Reply{Usage: &fakeprovider.Usage{Input: 9_000, Output: 1}}, says: "many tools"},
		{name: "an effort that ignores the cap", target: func(t *catalog.Target) { t.Efforts = []string{"high", "low"} }, reply: fakeprovider.Reply{Usage: &fakeprovider.Usage{Input: 10, Output: 900}}, only: `"reasoning_effort":"high"`, says: "at the effort high"},
		{name: "images in the window", target: func(t *catalog.Target) { t.Images = catalog.ImagesInWindow }},
		{name: "images billed apart", target: func(t *catalog.Target) { t.Images = catalog.ImagesInWindow }, reply: fakeprovider.Reply{Usage: &fakeprovider.Usage{Input: 10, Output: 1}}, only: "image_url", says: "an image"},
		{name: "a price nobody wrote", target: func(t *catalog.Target) { t.Prices.Output = nil }, says: "a price is unknown"},
		{name: "a wrong key", server: func(o *fakeprovider.Options) { o.Key = "another" }, says: "provider_misconfigured"},
	} {
		t.Run(c.name, func(t *testing.T) {
			opt := honest
			if c.server != nil {
				c.server(&opt)
			}
			fake := fakeprovider.New(t, opt)
			reply := c.reply
			reply.Text = strings.Repeat("a long story ", 100)
			fake.Answer(func(call fakeprovider.Call) fakeprovider.Reply {
				if !strings.Contains(string(call.Body), c.only) {
					return fakeprovider.Text("a short answer")
				}
				return reply
			})
			p := catalog.Provider{ID: "scw", Name: "Provider", BaseURL: fake.URL, Enabled: true}
			if err := p.Seal(sealer, upstreamKey); err != nil {
				t.Fatal(err)
			}
			target := catalog.Target{
				Provider: "scw", Upstream: "m", Window: testWindow, MaxOutput: testOutput, Output: catalog.MaxTokens, Efforts: []string{"low", "high"},
				// The fake bills every byte it receives, those the gateway adds included.
				Allowance: catalog.Allowance{Base: 100},
				Prices:    catalog.Prices{Input: price(1), Cached: price(1), Output: price(1)},
			}
			if c.target != nil {
				c.target(&target)
			}
			got, err := Certify(t.Context(), http.DefaultTransport, sealer, p, target)
			if c.says == "" {
				if err != nil || !got.Serves(p.BaseURL) {
					t.Fatalf("not certified: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.says) || got.Certified != "" {
				t.Errorf("certified %q, error %v; want one that says %q", got.Certified, err, c.says)
			}
		})
	}
}
