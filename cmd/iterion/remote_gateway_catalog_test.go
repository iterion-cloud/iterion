package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	gatewayadmin "github.com/iterion-cloud/iterion/pkg/llmgateway/admin"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

// catalogInstance answers like an instance with one provider and two models, and
// keeps the writes it is asked. A certification that starts ends as ends says, at
// the third read.
type catalogInstance struct {
	*testing.T
	writes []string
	ends   string
	reads  int
}

func (g *catalogInstance) view() gatewayadmin.GatewayCatalogView {
	in, cached, out, cost := ledger.Micros(400_000), ledger.Micros(0), ledger.Micros(1_600_000), ledger.Micros(123_456)
	at := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	v := gatewayadmin.GatewayCatalogView{
		Rate: gatewayadmin.GatewayRateView{Rev: 6, USD: 1_170_000, At: &at},
		Providers: []gatewayadmin.GatewayProviderView{{ID: "scw", Rev: 3, Name: "Scaleway", BaseURL: "https://api.example.org", KeyLast4: "0042", Enabled: true,
			Orgs: []string{"o1"}, FailuresUnbilled: true}},
		Models: []gatewayadmin.GatewayModelView{
			{Name: "deep", Rev: 8, Provider: "scw", Upstream: "deep-v4", Window: 4000, MaxOutput: 1000, OutputField: "max_completion_tokens", Efforts: []string{"low"}, Images: true,
				AllowanceBase: 100, AllowancePerItem: 5, InputPrice: &in, CachedPrice: &cached, OutputPrice: &out, Lacks: []string{"not_certified"}, CertificationCost: &cost, SuspendedBy: "a7", SuspendedTimes: 3},
			{Name: "on", Rev: 9, Enabled: true, Provider: "scw", CertifiedAt: &at, CertificationCost: &cost,
				Certification: &gatewayadmin.GatewayCertificationView{State: "running", Current: true, StartedAt: at}},
			{Name: "large", Rev: 2, Provider: "scw", Uncertifiable: "a window of 9000000 tokens cannot be proved", CertifiedAt: &at,
				Certification: &gatewayadmin.GatewayCertificationView{State: "passed", Current: true, StartedAt: at}},
		},
	}
	if g.ends != "" {
		c := gatewayadmin.GatewayCertificationView{State: "running", Done: 12, Calls: 500, Spent: 7, Most: cost, StartedAt: at, Current: g.ends != "interrupted"}
		if g.reads >= 3 {
			c.State, c.Why = g.ends, "the window is not the one declared"
		}
		v.Models[0].Certification = &c
	}
	return v
}

func (g *catalogInstance) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		g.reads++
		if r.URL.Path != "/api/gateway/catalog" {
			g.Errorf("unexpected GET %s", r.URL)
		}
	} else {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			g.Error(err)
		}
		g.writes = append(g.writes, r.Method+" "+r.URL.RequestURI()+" "+string(body))
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(g.view()); err != nil {
		g.Error(err)
	}
}

func runGatewayCatalog(t *testing.T, ends string, args ...string) (writes []string, out string, err error) {
	t.Helper()
	g := &catalogInstance{T: t, ends: ends}
	ts := httptest.NewServer(g)
	defer ts.Close()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_REMOTE_URL", ts.URL)
	t.Setenv("ITERION_REMOTE_TOKEN", "test-gateway-token")
	t.Setenv("ITERION_REMOTE_TEAM", "")
	root := &cobra.Command{Use: "remote", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(newRemoteGatewayCmd())
	root.SetArgs(append([]string{"gateway"}, args...))
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	out = captureStdoutAllowingError(t, func() error { err = root.Execute(); return err })
	return g.writes, out, err
}

// What a command does not name is kept, at the revision that was read.
func TestRemoteGatewayCatalog_WhatIsNotNamedIsKept(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("the-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROVIDER_KEY", "the-other-key")
	const deep = `"provider":"scw","upstream":"deep-v4","window":4000,"max_output":1000,"output_field":"max_completion_tokens","efforts":["low"],"images":true,"allowance_base":100,"allowance_per_item":5,"input_price":400000,"cached_price":0,"output_price":`
	for _, c := range []struct{ args, want string }{
		{"rate 1.0825", `PUT /api/gateway/rate {"rev":6,"usd":1082500}`},
		{"provider scw --off", `PUT /api/gateway/providers {"id":"scw","rev":3,"name":"Scaleway","base_url":"https://api.example.org","enabled":false,"all_orgs":false,"orgs":["o1"],"failures_unbilled":true}`},
		{"provider scw --name X --all-orgs --failures-unbilled=false", `PUT /api/gateway/providers {"id":"scw","rev":3,"name":"X","base_url":"https://api.example.org","enabled":true,"all_orgs":true,"failures_unbilled":false}`},
		{"provider scw --url https://two.example.org --key-from-file " + key, `PUT /api/gateway/providers {"id":"scw","rev":3,"name":"Scaleway","base_url":"https://two.example.org","enabled":true,"all_orgs":false,"orgs":["o1"],"failures_unbilled":true,"key":"the-key"}`},
		{"provider new --url https://new.example.org --orgs o1,o2 --on --key-from-env PROVIDER_KEY", `PUT /api/gateway/providers {"id":"new","rev":0,"base_url":"https://new.example.org","enabled":true,"all_orgs":false,"orgs":["o1","o2"],"failures_unbilled":false,"key":"the-other-key"}`},
		{"model set deep --output 2", `PUT /api/gateway/models {"name":"deep","rev":8,` + deep + `2000000}`},
		{"model set deep --window 3000 --force", `PUT /api/gateway/models {"name":"deep","rev":8,` + strings.Replace(deep, "4000", "3000", 1) + `1600000,"force":true}`},
		{"model set new/one --provider scw --upstream u --window 9 --max-output 3 --efforts low,high --allowance 7 --allowance-per-item 2 --input 0.4 --cached 0 --output 1.6",
			`PUT /api/gateway/models {"name":"new/one","rev":0,"provider":"scw","upstream":"u","window":9,"max_output":3,"output_field":"max_tokens","efforts":["low","high"],"images":false,"allowance_base":7,"allowance_per_item":2,"input_price":400000,"cached_price":0,"output_price":1600000}`},
		{"model on deep", `PUT /api/gateway/models/enabled {"name":"deep","rev":8,"enabled":true}`},
		{"model off on", `PUT /api/gateway/models/enabled {"name":"on","rev":9,"enabled":false}`},
		{"model certify deep --max-cost 0.2", `POST /api/gateway/models/certify {"name":"deep","rev":8,"most":200000}`},
		{"model unsuspend deep", `POST /api/gateway/models/unsuspend {"name":"deep","rev":8,"suspended_by":"a7","suspended_times":3}`},
	} {
		writes, out, err := runGatewayCatalog(t, "", strings.Fields(c.args)...)
		if err != nil || len(writes) != 1 || writes[0] != c.want {
			t.Errorf("%s: %q, %v\nwant %q", c.args, writes, err, c.want)
		}
		if strings.Contains(out, "-key") {
			t.Errorf("%s shows the key: %s", c.args, out)
		}
	}
}

func TestRemoteGatewayCatalog_WhatIsNotClearWritesNothing(t *testing.T) {
	for args, why := range map[string]string{
		"rate dear": "is not a rate", "rate -1": "", "provider": "", "provider scw --on --off": "", "provider scw --orgs o1 --all-orgs": "",
		"provider scw --key-from-env NOT_THERE_AT_ALL": "", "model on nothing": "no model", "model set deep --input lots": "--input",
		"model certify deep": "up to 0.123456 €: run it again with --max-cost 0.123456", "model certify on": "up to 0.123456 €", "model certify large": "it cannot be certified as it is: a window of 9000000 tokens cannot be proved",
		"model certify deep --max-cost x": "--max-cost",
	} {
		if writes, _, err := runGatewayCatalog(t, "", strings.Fields(args)...); err == nil || len(writes) > 0 || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %q, %v", args, writes, err)
		}
	}
}

func TestRemoteGatewayCatalog_ShowsWhatAModelLacks(t *testing.T) {
	_, out, err := runGatewayCatalog(t, "failed", "catalog")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"1.17, since 2026-12-30", "scw", "…0042", "o1", "deep-v4", "0.40 €", "0.00 €", "1.60 €", "not_certified", "running", "unknown", "2026-12-30, running"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, ", passed") {
		t.Errorf("a certification that is over is shown twice:\n%s", out)
	}
}

func TestRemoteGatewayCatalog_WaitsForTheCertification(t *testing.T) {
	was := gatewayCertifyPoll
	gatewayCertifyPoll = time.Millisecond
	t.Cleanup(func() { gatewayCertifyPoll = was })
	for ends, ok := range map[string]bool{"passed": true, "failed": false, "interrupted": false} {
		writes, out, err := runGatewayCatalog(t, ends, "model", "certify", "deep", "--max-cost", "1", "--wait")
		calls := ends + ", 12 calls of 500, "
		if ends == "interrupted" {
			calls = "interrupted, at least 12 calls of 500, at least "
		}
		if (err == nil) != ok || len(writes) != 1 || !strings.Contains(out, calls) {
			t.Errorf("%s: %v, %q\n%s", ends, err, writes, out)
		}
		if changed := ends == "interrupted"; strings.Contains(out, "Changed since") != changed {
			t.Errorf("%s: the model changed since: %v, not in\n%s", ends, changed, out)
		}
	}
}
