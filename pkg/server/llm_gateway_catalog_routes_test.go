package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/audit"
	gatewayadmin "github.com/iterion-cloud/iterion/pkg/llmgateway/admin"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/pricefeed"
)

// thrifty is a provider that answers every call with the least usage there is, and
// refuses what passes its window of 4000 tokens.
type thrifty struct{}

func (thrifty) RoundTrip(r *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	time.Sleep(time.Second)
	status, kind := 200, "application/json"
	answer := `{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"a"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`
	switch {
	case len(body) > 24_000:
		status, answer = 400, `{"error":{"message":"This model's maximum context length is 4000 tokens.","code":"context_length_exceeded"}}`
	case strings.Contains(string(body), `"stream":true`):
		kind = "text/event-stream"
		answer = "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n"
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {kind}}, Body: io.NopCloser(strings.NewReader(answer)), Request: r}, nil
}

// An administrator connects a provider, declares a model, certifies it and turns it
// on: an organization is offered it, and iterion knows its prices.
func TestAModelGoesFromItsProviderToItsUsers(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		f.gateway.Transport = thrifty{}
		shelf := func(status int, code, method, path, body string) gatewayadmin.GatewayCatalogView {
			f.Helper()
			w := f.wants(status, code, "platform", method, path, body)
			if strings.Contains(w.Body.String(), "ovh-secret") {
				t.Fatalf("an answer holds the key: %s", w.Body)
			}
			return policyResult[gatewayadmin.GatewayCatalogView](f.T, w)
		}
		const url = "/api/gateway/"
		v := shelf(200, "", "PUT", url+"providers", `{"id":"ovh","rev":0,"base_url":"https://ovh.example.org/v1","enabled":true,"orgs":["ox"],"key":"ovh-secret-0099"}`)
		if len(v.Providers) != 2 || v.Providers[0].KeyLast4 != "0099" || v.Providers[0].AllOrgs || !slices.Equal(v.Providers[0].Orgs, []string{"ox"}) {
			t.Errorf("%+v", v.Providers)
		}
		model := func(rev int64, more string) string {
			return fmt.Sprintf(`{"name":"qwen/q:3","rev":%d,"provider":"ovh","upstream":"q3","window":4000,"max_output":500,"output_field":"max_tokens","allowance_base":100,"input_price":100000,"cached_price":0,"output_price":300000%s}`, rev, more)
		}
		v = shelf(200, "", "PUT", url+"models", model(0, ""))
		m := v.Models[1]
		if m.Name != "qwen/q:3" || m.Rev != 1 || m.Enabled || m.CertificationCost == nil || !slices.Equal(m.Lacks, []string{"not_certified"}) {
			t.Fatalf("%+v", m)
		}
		shelf(409, "gateway_model_not_ready", "PUT", url+"models/enabled", `{"name":"qwen/q:3","rev":1,"enabled":true}`)
		shelf(409, "gateway_certification_dearer", "POST", url+"models/certify", `{"name":"qwen/q:3","rev":1,"most":1}`)
		most := fmt.Sprintf(`{"name":"qwen/q:3","rev":1,"most":%d}`, *m.CertificationCost)
		v = shelf(200, "", "POST", url+"models/certify", most)
		if c := v.Models[1].Certification; c == nil || c.State != "running" || c.By != f.ids["platform"] {
			t.Errorf("%+v", c)
		}
		shelf(409, "gateway_certifying", "POST", url+"models/certify", most)
		time.Sleep(20 * time.Minute)
		synctest.Wait()
		for _, who := range gatewayNames() { // the sessions are over
			f.bearers[who] = f.login(who)
		}
		v = shelf(200, "", "GET", url+"catalog", "")
		m = v.Models[1]
		if m.Certification.State != "passed" || m.CertifiedAt == nil || len(m.Lacks) != 0 {
			t.Fatalf("%+v %+v", m, m.Certification)
		}
		offered := func(who, path string) []string {
			f.Helper()
			return policyResult[struct {
				Offered []string `json:"offered_models"`
			}](f.T, f.wants(200, "", who, "GET", path, "")).Offered
		}
		if got := offered("orgadmin", "/api/orgs/ox/gateway"); len(got) != 0 {
			t.Errorf("a model that is off is offered: %v", got)
		}
		shelf(200, "", "PUT", url+"models/enabled", fmt.Sprintf(`{"name":"qwen/q:3","rev":%d,"enabled":true}`, m.Rev))
		for path, want := range map[string]struct {
			who    string
			models []string
		}{
			"/api/orgs/ox/gateway":  {"orgadmin", []string{"qwen/q:3"}},
			"/api/teams/tx/gateway": {"teamadmin", []string{"qwen/q:3"}},
			"/api/orgs/oy/gateway":  {"stranger", []string{}},
		} {
			if got := offered(want.who, path); !slices.Equal(got, want.models) || got == nil {
				t.Errorf("%s offers %v, want %v", path, got, want.models)
			}
		}
		q := gatewayadmin.GatewayCallable{Name: "qwen/q:3", Window: 4000, MaxOutput: 500}
		callable := func(who string, want ...gatewayadmin.GatewayCallable) {
			f.Helper()
			mine := policyResult[gatewayadmin.GatewayMyView](f.T, f.wants(200, "", who, "GET", "/api/me/gateway", ""))
			if len(mine.Teams) != 1 || !slices.Equal(mine.Teams[0].Callable, want) || mine.Teams[0].Callable == nil {
				t.Errorf("%s may call %+v, want %+v", who, mine.Teams, want)
			}
		}
		callable("member", q)
		callable("stranger")
		// A budget with a list of its own leaves the others out, whichever it is.
		for _, id := range []ledger.HolderID{ledger.Global, ledger.Org("ox"), ledger.Team("tx"), ledger.Member("tx", f.ids["member"])} {
			h := f.holder(id)
			narrow := h.Settings
			narrow.Models = []string{"another"}
			f.ok(f.books.Configure(f.Context(), id, h.Rev, narrow))
			callable("member")
			team := policyResult[gatewayadmin.GatewayTeamView](f.T, f.wants(200, "", "teamadmin", "GET", "/api/teams/tx/gateway", "")).Callable
			if want := id == ledger.Member("tx", f.ids["member"]); slices.Equal(team, []gatewayadmin.GatewayCallable{q}) != want || team == nil {
				t.Errorf("with a list on %s, the team may call %+v", id, team)
			}
			f.ok(f.books.Configure(f.Context(), id, h.Rev+1, h.Settings))
		}
		callable("member", q)
		rec, err := f.gateway.Feeds.Get(f.Context(), pricefeed.PlatformConfigDocID)
		f.ok(err)
		if rec == nil || !strings.Contains(rec.Feeds[0].Params["entries"], `"qwen/q:3":{"context_window":4000,"max_output_tokens":500,"input_usd_per_mtok":0.117,"output_usd_per_mtok":0.351,"cache_read_usd_per_mtok":0.000001`) {
			t.Errorf("iterion is told %+v", rec)
		}

		on := m.Rev + 1
		shelf(409, "gateway_model_on", "PUT", url+"models", strings.Replace(model(on, ""), "4000", "5000", 1))
		shelf(400, "gateway_invalid", "PUT", url+"models", strings.Replace(model(on, ""), "100000", "-1", 1))
		shelf(409, "gateway_conflict", "PUT", url+"models", model(1, ""))
		shelf(200, "", "PUT", url+"models/enabled", fmt.Sprintf(`{"name":"qwen/q:3","rev":%d,"enabled":false}`, on))
		shelf(409, "gateway_model_narrower", "PUT", url+"models", strings.Replace(model(on+1, ""), "4000", "3000", 1))
		shelf(200, "", "PUT", url+"models", strings.Replace(model(on+1, `,"force":true`), "4000", "3000", 1))
		v = shelf(200, "", "PUT", url+"rate", `{"rev":1,"usd":1200000}`)
		if v.Rate.USD != 1_200_000 || v.Rate.By != f.ids["platform"] {
			t.Errorf("%+v", v.Rate)
		}
		shelf(400, "gateway_invalid", "PUT", url+"rate", `{"rev":2,"usd":1}`)
		for _, path := range []string{"providers", "models", "models/enabled"} {
			shelf(400, "gateway_invalid", "PUT", url+path, `{"rev":1}`)
		}

		digest := func() string {
			m, err := f.gateway.Catalog.Model(f.Context(), "mistral/deep:v4")
			f.ok(err)
			return m.Targets[0].Certified
		}()
		f.ok(f.gateway.Catalog.Suspend(f.Context(), catalog.Suspension{ID: digest, Model: "mistral/deep:v4", Attempt: "a", At: time.Now()}))
		if v = shelf(200, "", "GET", url+"catalog", ""); v.Models[0].SuspendedAt == nil || !slices.Equal(v.Models[0].Lacks, []string{"suspended"}) {
			t.Errorf("%+v", v.Models[0])
		}
		shelf(409, "gateway_conflict", "POST", url+"models/unsuspend", `{"name":"mistral/deep:v4","rev":1}`)
		if v = shelf(200, "", "POST", url+"models/unsuspend", `{"name":"mistral/deep:v4","rev":1,"suspended_by":"a","suspended_times":1}`); v.Models[0].SuspendedAt != nil {
			t.Errorf("%+v", v.Models[0])
		}
	})
}

// The audit says what was there and what was asked, never a key.
func TestTheAuditOfTheCatalogSaysWhatChanged(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		f.wants(200, "", "platform", "PUT", "/api/gateway/providers", `{"id":"scw","rev":1,"name":"New","base_url":"https://api.example.org","enabled":true,"all_orgs":true,"key":"another-secret"}`)
		f.wants(200, "", "platform", "PUT", "/api/gateway/providers", `{"id":"two","rev":0,"base_url":"https://two.example.org","all_orgs":true,"key":"another-secret"}`)
		f.wants(200, "", "platform", "PUT", "/api/gateway/models/enabled", `{"name":"mistral/deep:v4","rev":1,"enabled":true}`)
		f.wants(200, "", "platform", "PUT", "/api/gateway/models/enabled", `{"name":"mistral/deep:v4","rev":2,"enabled":false}`)
		f.wants(409, "gateway_conflict", "platform", "PUT", "/api/gateway/providers", `{"id":"scw","rev":1,"base_url":"https://api.example.org","all_orgs":true}`)
		rows := f.rows("", "llm_gateway.provider")
		if len(rows) != 2 {
			t.Fatalf("%d rows", len(rows))
		}
		slices.SortFunc(rows, func(a, b audit.Event) int { return strings.Compare(a.TargetID, b.TargetID) })
		before, _ := rows[0].Meta["before"].(map[string]any)
		asked, _ := rows[0].Meta["asked"].(map[string]any)
		if rows[0].TargetID != "scw" || rows[0].Target != "llm_gateway_provider" || rows[0].ActorID != f.ids["platform"] ||
			before["name"] != nil || before["key_last4"] != "0042" || asked["name"] != "New" || asked["key_replaced"] != true || asked["all_orgs"] != true {
			t.Errorf("%+v", rows[0])
		}
		if before, _ := rows[1].Meta["before"].(map[string]any); before != nil {
			t.Errorf("before the first provider two: %v", before)
		}
		if text := fmt.Sprint(rows); strings.Contains(text, "another-secret") {
			t.Errorf("a row holds the key: %s", text)
		}
		for _, action := range []string{"llm_gateway.model_on", "llm_gateway.model_off"} {
			if rows := f.rows("", action); len(rows) != 1 || rows[0].TargetID != "mistral/deep:v4" || rows[0].Target != "llm_gateway_model" {
				t.Errorf("%s: %+v", action, rows)
			}
		}
	})
}

// catalogDown is a catalog whose models do not answer.
type catalogDown struct{ catalog.Store }

func (catalogDown) Models(ctx context.Context) ([]catalog.Model, error) {
	return nil, errors.New("mongodb://iterion:password@gateway-db down")
}

func TestACatalogThatDoesNotAnswerIsNoEmptyOne(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		f.gateway.Catalog = catalogDown{f.gateway.Catalog}
		for path, who := range map[string]string{
			"/api/gateway/catalog": "platform", "/api/orgs/ox/gateway": "orgadmin", "/api/teams/tx/gateway": "teamadmin", "/api/me/gateway": "member",
		} {
			if w := f.wants(503, "llm_gateway_unavailable", who, "GET", path, ""); strings.Contains(w.Body.String(), "gateway-db") {
				t.Errorf("%s: %s", path, w.Body)
			}
		}
	})
}
