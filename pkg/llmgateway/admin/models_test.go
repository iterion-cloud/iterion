package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/proxy"
	"github.com/iterion-cloud/iterion/pkg/pricefeed"
	"github.com/iterion-cloud/iterion/pkg/secure/seal"
)

func aSealer(t testing.TB) seal.Sealer {
	t.Helper()
	s, err := seal.NewAESGCMSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

const (
	companyKey    = "scw-secret-0042"
	companyWindow = 4000
)

// company answers in the place of a provider, whose window is companyWindow. Each
// call takes it the time of slow, and used is what it says of one.
type company struct {
	slow   time.Duration
	used   int
	over   int            // the call that uses more than its bound, when there is one
	down   int            // the call from which it answers only failures, likewise
	before func(call int) // told of each call, before it is answered

	mu    sync.Mutex
	calls []string // the address and the key of each
}

func (c *company) made() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.calls)
}

func (c *company) RoundTrip(r *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.calls = append(c.calls, r.URL.String()+" "+r.Header.Get("Authorization"))
	n := len(c.calls)
	c.mu.Unlock()
	if c.before != nil {
		c.before(n)
	}
	select {
	case <-r.Context().Done():
		return nil, r.Context().Err()
	case <-time.After(c.slow):
	}
	status, answer := 200, ""
	used := max(1, c.used) + strings.Count(string(body), "image_url")
	if n == c.over {
		used = companyWindow - 1000
	}
	switch {
	case c.down > 0 && n >= c.down:
		status, answer = 500, `{"error":{"message":"down"}}`
	case r.Header.Get("Authorization") != "Bearer "+companyKey:
		status, answer = 401, `{"error":{"message":"no such key"}}`
	case len(body) > 6*companyWindow:
		status, answer = 400, fmt.Sprintf(`{"object":"error","message":"This model's maximum context length is %d tokens. However, you requested %d tokens. Please reduce the length of the messages.","type":"BadRequestError","code":400}`, companyWindow, len(body))
	case strings.Contains(string(body), `"stream":true`):
		answer = fmt.Sprintf("data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"a\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n", used)
	default:
		answer = fmt.Sprintf(`{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"a"},"finish_reason":"stop"}],"usage":{"prompt_tokens":%d,"completion_tokens":1}}`, used)
	}
	kind := "application/json"
	if strings.HasPrefix(answer, "data:") {
		kind = "text/event-stream"
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {kind}}, Body: io.NopCloser(strings.NewReader(answer)), Request: r}, nil
}

func micros(n ledger.Micros) *ledger.Micros { return &n }

func aProvider(rev int64) GatewayProviderRequest {
	return GatewayProviderRequest{ID: "scw", Rev: rev, Name: "Scaleway", BaseURL: "https://api.example.org/p1", Enabled: true, AllOrgs: true, Key: companyKey}
}

func aModel(rev int64) GatewayModelRequest {
	return GatewayModelRequest{
		Name: "deep", Rev: rev, Provider: "scw", Upstream: "deep-v4", Window: companyWindow, MaxOutput: 1000, OutputField: catalog.MaxTokens,
		Efforts: []string{"low", "high"}, AllowanceBase: 100,
		InputPrice: micros(400_000), CachedPrice: micros(40_000), OutputPrice: micros(1_600_000),
	}
}

func (r *rig) model(name string) catalog.Model {
	r.Helper()
	m, err := r.Catalog.Model(r.Context(), name)
	r.must(err)
	return m
}

// certifies writes that the model passed, as a certification would.
func (r *rig) certifies(name string) {
	r.Helper()
	m := r.model(name)
	p, err := r.Catalog.Provider(r.Context(), m.Targets[0].Provider)
	r.must(err)
	m.Targets[0].Certified, m.Targets[0].CertifiedAt = m.Targets[0].Digest(p.BaseURL), time.Now().UTC().Truncate(time.Millisecond)
	r.must(r.Catalog.PutModel(r.Context(), m))
}

// serving is a gateway with one model that is on: deep, at revision 3.
func serving(t *testing.T) *rig {
	r := newRig(t)
	r.must(r.PutRate(t.Context(), 0, 1_170_000, "root"))
	r.must(r.PutProvider(t.Context(), aProvider(0)))
	r.must(r.PutModel(t.Context(), aModel(0)))
	r.certifies("deep")
	r.must(r.SwitchModel(t.Context(), "deep", 2, true))
	return r
}

// told is what the platform's price feeds say of the gateway's models.
func (r *rig) told() map[string]map[string]any {
	r.Helper()
	rec, err := r.Feeds.Get(r.Context(), pricefeed.PlatformConfigDocID)
	r.must(err)
	if rec == nil {
		return nil
	}
	r.must(pricefeed.ValidateConfig(rec))
	for i, f := range rec.Feeds {
		if f.Name == FeedName {
			if i != 0 || !f.Enabled {
				r.Errorf("the gateway's feed is number %d of %d, enabled: %v", i+1, len(rec.Feeds), f.Enabled)
			}
			out := map[string]map[string]any{}
			r.must(json.Unmarshal([]byte(f.Params[pricefeed.DeclaredParamEntries]), &out))
			return out
		}
	}
	return nil
}

func TestAProviderSaysWhomItServes(t *testing.T) {
	r := newRig(t)
	for name, change := range map[string]func(*GatewayProviderRequest){
		"nobody":                  func(q *GatewayProviderRequest) { q.AllOrgs = false },
		"everybody and somebody":  func(q *GatewayProviderRequest) { q.Orgs = []string{"o1"} },
		"an organization nowhere": func(q *GatewayProviderRequest) { q.AllOrgs, q.Orgs = false, []string{"o1", "o9"} },
		"a wrong address":         func(q *GatewayProviderRequest) { q.BaseURL = "https://api.example.org/?key=1" },
		"a plain address":         func(q *GatewayProviderRequest) { q.BaseURL = "http://api.example.org" },
		"no key":                  func(q *GatewayProviderRequest) { q.Key = "" },
		"a key with a space":      func(q *GatewayProviderRequest) { q.Key = "a b" },
		"no id":                   func(q *GatewayProviderRequest) { q.ID = "" },
	} {
		q := aProvider(0)
		change(&q)
		if err := r.PutProvider(t.Context(), q); !errors.Is(err, ErrInvalid) && !errors.Is(err, catalog.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	q := aProvider(0)
	q.AllOrgs, q.Orgs, q.FailuresUnbilled = false, []string{"o1"}, true
	r.must(r.PutProvider(t.Context(), q))
	r.wants(r.PutProvider(t.Context(), q), catalog.ErrConflict)
	v, err := r.Shelf(t.Context())
	r.must(err)
	want := GatewayProviderView{ID: "scw", Rev: 1, Name: "Scaleway", BaseURL: q.BaseURL, KeyLast4: "0042", Enabled: true, Orgs: []string{"o1"}, FailuresUnbilled: true}
	if !reflect.DeepEqual(v.Providers, []GatewayProviderView{want}) {
		t.Errorf("%+v", v.Providers)
	}

	// An organization that is gone since does not hold back the other edits.
	delete(r.dir.orgs, "o1")
	q.Rev, q.Key, q.Enabled = 1, "", false
	r.must(r.PutProvider(t.Context(), q))
	q.Rev, q.AllOrgs, q.Orgs = 2, true, nil
	r.must(r.PutProvider(t.Context(), q))
	if v, err = r.Shelf(t.Context()); err != nil || !v.Providers[0].AllOrgs || v.Providers[0].Enabled {
		t.Errorf("%+v %v", v.Providers, err)
	}
	down := errors.New("iterion's database is down")
	r.dir.err = down
	q.Rev, q.AllOrgs, q.Orgs = 3, false, []string{"o2"}
	r.wants(r.PutProvider(t.Context(), q), down)
}

func TestTheKeyOfAProviderStaysWithItsAddress(t *testing.T) {
	r := serving(t)
	opens := func(want string) {
		t.Helper()
		p, err := r.Catalog.Provider(t.Context(), "scw")
		r.must(err)
		if got, err := p.Open(r.Sealer); err != nil || got != want {
			t.Errorf("the key is %q, %v", got, err)
		}
	}
	q := aProvider(1)
	q.Key, q.Name = "", "Another name"
	q.BaseURL += "/v1/" // the same address, in other words
	r.must(r.PutProvider(t.Context(), q))
	opens(companyKey)
	q.Rev, q.Key = 2, "another"
	r.must(r.PutProvider(t.Context(), q))
	opens("another")

	// A provider that serves no model that is on moves as it likes.
	other := aProvider(0)
	other.ID = "other"
	r.must(r.PutProvider(t.Context(), other))
	other.Rev, other.BaseURL = 1, "https://other.example.com"
	r.must(r.PutProvider(t.Context(), other))

	q.Rev, q.BaseURL = 3, "https://api.example.com"
	r.wants(r.PutProvider(t.Context(), q), ErrModelOn)
	r.must(r.SwitchModel(t.Context(), "deep", 3, false))
	q.Key = ""
	r.wants(r.PutProvider(t.Context(), q), ErrInvalid)
	opens("another")
	q.Key = companyKey
	r.must(r.PutProvider(t.Context(), q))
	opens(companyKey)
	v, err := r.Shelf(t.Context())
	r.must(err)
	if m := v.Models[0]; !slices.Equal(m.Lacks, []string{LacksCertification}) || m.CertifiedAt != nil {
		t.Errorf("a model of a provider that moved: %+v", m)
	}
}

func TestAModelIsTurnedOnOnceItServes(t *testing.T) {
	r := newRig(t)
	r.must(r.PutProvider(t.Context(), aProvider(0)))
	q := aModel(0)
	q.CachedPrice = nil
	r.must(r.PutModel(t.Context(), q))
	if v, err := r.Shelf(t.Context()); err != nil || v.Models[0].Uncertifiable != "a price is unknown" || v.Models[0].CertificationCost != nil {
		t.Errorf("without a price: %+v, %v", v.Models, err)
	}
	lacks := func(want ...string) {
		t.Helper()
		m := r.model("deep")
		err := r.SwitchModel(t.Context(), "deep", m.Rev, true)
		if len(want) > 0 {
			r.wants(err, ErrNotReady)
			if err != nil && !strings.HasSuffix(err.Error(), ": "+strings.Join(want, ", ")) {
				t.Errorf("%v, want %v", err, want)
			}
		} else if err != nil {
			t.Error(err)
		}
		v, err := r.Shelf(t.Context())
		r.must(err)
		if !slices.Equal(v.Models[0].Lacks, want) || v.Models[0].Enabled != (len(want) == 0) {
			t.Errorf("lacks %v, on: %v; want %v", v.Models[0].Lacks, v.Models[0].Enabled, want)
		}
		if told := r.told(); (told["deep"] != nil) != (len(want) == 0) {
			t.Errorf("iterion is told %v", told)
		}
	}
	lacks(LacksPrice, LacksCertification, LacksRate)
	q.Rev, q.CachedPrice = 1, micros(0)
	r.must(r.PutModel(t.Context(), q))
	lacks(LacksCertification, LacksRate)
	r.certifies("deep")
	lacks(LacksRate)
	r.must(r.PutRate(t.Context(), 0, 1_170_000, "root"))
	off := aProvider(1)
	off.Enabled = false
	r.must(r.PutProvider(t.Context(), off))
	lacks(LacksProviderOn)
	r.must(r.PutProvider(t.Context(), aProvider(2)))
	digest := r.model("deep").Targets[0].Certified
	r.must(r.Catalog.Suspend(t.Context(), catalog.Suspension{ID: digest, Model: "deep", Attempt: "a1", At: time.Now()}))
	lacks(Suspended)
	if v, err := r.Shelf(t.Context()); err != nil || v.Models[0].SuspendedBy != "a1" || v.Models[0].SuspendedTimes != 1 {
		t.Errorf("%+v, %v", v.Models[0], err)
	}
	saw := GatewayUnsuspendRequest{Name: "deep", Rev: r.model("deep").Rev, SuspendedBy: "a1", SuspendedTimes: 1}
	stale := saw
	stale.Rev = 1
	r.wants(r.Unsuspend(t.Context(), stale), catalog.ErrConflict)
	r.must(r.Catalog.Suspend(t.Context(), catalog.Suspension{ID: digest, Model: "deep", Attempt: "a2", At: time.Now()}))
	r.wants(r.Unsuspend(t.Context(), saw), catalog.ErrConflict)
	lacks(Suspended)
	saw.SuspendedTimes = 2
	r.must(r.Unsuspend(t.Context(), saw))
	r.wants(r.SwitchModel(t.Context(), "deep", 1, true), catalog.ErrConflict)
	r.wants(r.SwitchModel(t.Context(), "shallow", 0, true), catalog.ErrNotFound)
	lacks()

	r.must(r.SwitchModel(t.Context(), "deep", r.model("deep").Rev, false))
	if r.model("deep").Enabled || r.told() != nil {
		t.Errorf("off: %+v, iterion is told %v", r.model("deep"), r.told())
	}
}

func TestAModelIsReadWholeOrRefused(t *testing.T) {
	r := newRig(t)
	r.must(r.PutProvider(t.Context(), aProvider(0)))
	for name, change := range map[string]func(*GatewayModelRequest){
		"a capital":          func(q *GatewayModelRequest) { q.Name = "Deep" },
		"no provider":        func(q *GatewayModelRequest) { q.Provider = "ovh" },
		"no window":          func(q *GatewayModelRequest) { q.Window = 0 },
		"an unknown effort":  func(q *GatewayModelRequest) { q.Efforts = []string{"huge"} },
		"an effort twice":    func(q *GatewayModelRequest) { q.Efforts = []string{"low", "low"} },
		"a negative price":   func(q *GatewayModelRequest) { q.InputPrice = micros(-1) },
		"a dearer cache":     func(q *GatewayModelRequest) { q.CachedPrice = micros(400_001) },
		"another cap field":  func(q *GatewayModelRequest) { q.OutputField = "n" },
		"an output too long": func(q *GatewayModelRequest) { q.MaxOutput = companyWindow },
	} {
		q := aModel(0)
		change(&q)
		if err := r.PutModel(t.Context(), q); !errors.Is(err, ErrInvalid) && !errors.Is(err, catalog.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	q := aModel(0)
	q.Images, q.AllowancePerItem = true, 7
	r.must(r.PutModel(t.Context(), q))
	r.wants(r.PutModel(t.Context(), q), catalog.ErrConflict)
	v, err := r.Shelf(t.Context())
	r.must(err)
	_, most, err := proxy.CertifyCost(r.model("deep").Targets[0])
	r.must(err)
	want := GatewayModelView{
		Name: "deep", Rev: 1, Provider: "scw", Upstream: "deep-v4", Window: companyWindow, MaxOutput: 1000, OutputField: "max_tokens",
		Efforts: []string{"low", "high"}, Images: true, AllowanceBase: 100, AllowancePerItem: 7,
		InputPrice: micros(400_000), CachedPrice: micros(40_000), OutputPrice: micros(1_600_000),
		Lacks: []string{LacksCertification, LacksRate}, CertificationCost: &most,
	}
	if !reflect.DeepEqual(v.Models, []GatewayModelView{want}) {
		t.Errorf("read %+v\nwant %+v", v.Models, want)
	}
}

// A model that passed can be certified again, for what the catalog says it costs.
func TestACertifiedModelSaysWhatAnotherCertificationCosts(t *testing.T) {
	r := serving(t)
	_, most, err := proxy.CertifyCost(r.model("deep").Targets[0])
	r.must(err)
	v, err := r.Shelf(t.Context())
	r.must(err)
	m := v.Models[0]
	if m.CertifiedAt == nil || m.CertificationCost == nil || *m.CertificationCost != most || m.Uncertifiable != "" {
		t.Fatalf("a certified model: %+v", m)
	}
	r.wants(r.Certify(t.Context(), "deep", m.Rev, most-1, "root"), ErrDearer)
	r.must(r.SwitchModel(t.Context(), "deep", m.Rev, false))
	q := aModel(m.Rev + 1)
	q.InputPrice = nil // a certification does not cover the prices
	r.must(r.PutModel(t.Context(), q))
	v, err = r.Shelf(t.Context())
	r.must(err)
	if m := v.Models[0]; m.CertifiedAt == nil || m.CertificationCost != nil || m.Uncertifiable != "a price is unknown" {
		t.Errorf("a certified model without a price: %+v", m)
	}
}

// changes are the edits of what a certification covers, and whether each takes
// something from the name.
var changes = map[string]struct {
	edit   func(*GatewayModelRequest)
	narrow bool
}{
	"a smaller window":  {func(q *GatewayModelRequest) { q.Window-- }, true},
	"a larger window":   {func(q *GatewayModelRequest) { q.Window++ }, false},
	"a shorter output":  {func(q *GatewayModelRequest) { q.MaxOutput-- }, true},
	"a longer output":   {func(q *GatewayModelRequest) { q.MaxOutput++ }, false},
	"an effort less":    {func(q *GatewayModelRequest) { q.Efforts = []string{"low"} }, true},
	"another effort":    {func(q *GatewayModelRequest) { q.Efforts = []string{"low", "max"} }, true},
	"an effort more":    {func(q *GatewayModelRequest) { q.Efforts = []string{"low", "high", "max"} }, false},
	"no image any more": {func(q *GatewayModelRequest) { q.Images = false }, true},
	"another upstream":  {func(q *GatewayModelRequest) { q.Upstream = "deep-v5" }, false},
	"another allowance": {func(q *GatewayModelRequest) { q.AllowanceBase++ }, false},
	"another cap field": {func(q *GatewayModelRequest) { q.OutputField = catalog.MaxCompletionTokens }, false},
	"another provider":  {func(q *GatewayModelRequest) { q.Provider = "twin" }, false},
}

func TestWhatACertificationCoversChangesWhileTheModelIsOff(t *testing.T) {
	for name, c := range changes {
		t.Run(name, func(t *testing.T) {
			r := serving(t)
			twin := aProvider(0)
			twin.ID = "twin" // another account, at the same address
			r.must(r.PutProvider(t.Context(), twin))
			q := aModel(3)
			q.Images = true
			r.must(r.SwitchModel(t.Context(), "deep", 3, false))
			q.Rev = 4
			r.must(r.PutModel(t.Context(), q))
			r.certifies("deep")
			r.must(r.SwitchModel(t.Context(), "deep", 6, true))

			q.Rev = 7
			c.edit(&q)
			q.Force = true
			r.wants(r.PutModel(t.Context(), q), ErrModelOn)
			r.must(r.SwitchModel(t.Context(), "deep", 7, false))
			q.Rev, q.Force = 8, false
			if c.narrow {
				r.wants(r.PutModel(t.Context(), q), ErrNarrower)
				q.Force = true
			}
			r.must(r.PutModel(t.Context(), q))
		})
	}
	// Nobody counts on a name that never served.
	r := newRig(t)
	r.must(r.PutProvider(t.Context(), aProvider(0)))
	r.must(r.PutModel(t.Context(), aModel(0)))
	q := aModel(1)
	q.Window--
	r.must(r.PutModel(t.Context(), q))
}

func TestThePricesOfAModelThatIsOnChange(t *testing.T) {
	r := serving(t)
	q := aModel(3)
	q.OutputPrice = nil
	r.wants(r.PutModel(t.Context(), q), ErrInvalid)
	q.OutputPrice = micros(3_200_000)
	r.must(r.PutModel(t.Context(), q))
	if m := r.model("deep"); !m.Enabled || r.told()["deep"]["output_usd_per_mtok"] != 3.744 {
		t.Errorf("%+v, and iterion is told %v", m, r.told())
	}
	if s, err := r.Shelf(t.Context()); err != nil || len(s.Models[0].Lacks) != 0 || s.Models[0].CertifiedAt == nil {
		t.Errorf("a price took its certification: %+v, %v", s.Models[0], err)
	}
	r.wants(r.PutRate(t.Context(), 0, 1_000_000, "root"), catalog.ErrConflict)
	r.wants(r.PutRate(t.Context(), 1, 1, "root"), catalog.ErrInvalid)
	r.must(r.PutRate(t.Context(), 1, 1_000_000, "root"))
	if told := r.told()["deep"]["output_usd_per_mtok"]; told != 3.2 {
		t.Errorf("at the new rate iterion is told %v", told)
	}
	v, err := r.Shelf(t.Context())
	if err != nil || v.Rate.Rev != 2 || v.Rate.USD != 1_000_000 || v.Rate.By != "root" || v.Rate.At == nil {
		t.Errorf("%+v %v", v.Rate, err)
	}
}

// iterion reads the gateway's models as it reads any other price feed.
func TestIterionKnowsTheModelsThatAreOn(t *testing.T) {
	r := serving(t)
	free := aModel(0)
	free.Name, free.Images, free.Efforts = "a/free:1", true, nil
	free.InputPrice, free.CachedPrice, free.OutputPrice = micros(1), micros(0), micros(0)
	r.must(r.PutModel(t.Context(), free))
	if told := r.told(); len(told) != 1 {
		t.Errorf("told of a model that is off: %v", told)
	}
	r.certifies("a/free:1")
	r.must(r.SwitchModel(t.Context(), "a/free:1", 2, true))
	rec, err := r.Feeds.Get(t.Context(), pricefeed.PlatformConfigDocID)
	r.must(err)
	table := pricefeed.Fold(pricefeed.FoldConfig{Budget: pricefeed.DefaultBudget, Now: time.Now()}, pricefeed.ScopeState{Config: rec})
	deep, there := table.Lookup("deep", time.Now())
	if s := deep.Spec; !there || s.InputCostPerM != 0.468 || s.CacheReadCostPerM != 0.0468 || s.OutputCostPerM != 1.872 ||
		s.ContextWindow != companyWindow || s.MaxOutputTokens != 1000 || !slices.Equal(table.Efforts["deep"].Values, []string{"low", "high"}) || !*s.Reasoning || *s.ImageInput {
		t.Errorf("deep: %+v", s)
	}
	// The smallest price is one: a feed has no other word for free.
	one, there := table.Lookup("a/free:1", time.Now())
	if s := one.Spec; !there || s.InputCostPerM != 0.000002 || s.CacheReadCostPerM != 0.000001 || s.OutputCostPerM != 0.000001 ||
		len(s.ReasoningEfforts) != 0 || *s.Reasoning || !*s.ImageInput {
		t.Errorf("free: %+v", s)
	}
}

func TestTheFeedOfTheGatewayIsItsOwn(t *testing.T) {
	r := serving(t)
	other := pricefeed.FeedConfig{Name: "other", Type: pricefeed.TypeModelsDev, Params: map[string]string{"provider": "scaleway"}, Enabled: true, Interval: pricefeed.D(time.Hour), Timeout: pricefeed.D(time.Minute)}
	names := func() (out []string) {
		rec, err := r.Feeds.Get(t.Context(), pricefeed.PlatformConfigDocID)
		r.must(err)
		for _, f := range rec.Feeds {
			out = append(out, f.Name)
		}
		return out
	}
	rec, err := r.Feeds.Get(t.Context(), pricefeed.PlatformConfigDocID)
	r.must(err)
	own := rec.Feeds[0]
	edited := own
	edited.Enabled = false
	want := []string{FeedName, "other"}
	for name, feeds := range map[string][]pricefeed.FeedConfig{
		"removed": {other}, "moved": {other, own}, "turned off": {edited, other},
	} {
		r.must(r.Feeds.Put(t.Context(), pricefeed.PlatformConfigDocID, &pricefeed.ConfigRecord{Feeds: feeds}))
		_, err := r.Reconcile(t.Context(), Orphans{})
		r.must(err)
		if got := names(); !slices.Equal(got, want) || len(r.told()) != 1 {
			t.Errorf("%s: %v", name, got)
		}
	}
	// What says so already is not written again.
	rec, err = r.Feeds.Get(t.Context(), pricefeed.PlatformConfigDocID)
	r.must(err)
	r.must(r.Declare(t.Context()))
	if now, err := r.Feeds.Get(t.Context(), pricefeed.PlatformConfigDocID); err != nil || !now.UpdatedAt.Equal(rec.UpdatedAt) {
		t.Errorf("written again: %v", err)
	}
	r.must(r.SwitchModel(t.Context(), "deep", 3, false))
	if got := names(); !slices.Equal(got, []string{"other"}) {
		t.Errorf("without a model: %v", got)
	}

	taken := other
	taken.Name = FeedName
	r.must(r.Feeds.Put(t.Context(), pricefeed.PlatformConfigDocID, &pricefeed.ConfigRecord{Feeds: []pricefeed.FeedConfig{taken}}))
	if err := r.SwitchModel(t.Context(), "deep", 4, true); err == nil || !strings.Contains(err.Error(), "rename it") {
		t.Errorf("a feed that somebody else named so: %v", err)
	}
	if r.model("deep").Enabled || !slices.Equal(names(), []string{FeedName}) {
		t.Error("the model is on, or somebody's feed was replaced")
	}
}

// feedsBetween runs then once, after the platform's feeds were read.
type feedsBetween struct {
	pricefeed.ConfigStore
	then func()
}

func (f *feedsBetween) Get(ctx context.Context, id string) (*pricefeed.ConfigRecord, error) {
	rec, err := f.ConfigStore.Get(ctx, id)
	if then := f.then; then != nil {
		f.then = nil
		then()
	}
	return rec, err
}

// modelsBetween runs then once, after the models were read.
type modelsBetween struct {
	catalog.Store
	then func()
}

func (m *modelsBetween) Models(ctx context.Context) ([]catalog.Model, error) {
	all, err := m.Store.Models(ctx)
	if then := m.then; then != nil {
		m.then = nil
		then()
	}
	return all, err
}

// Whoever writes the feeds from what they read a while ago starts again: the
// models, or the feeds of others, changed since.
func TestIterionIsNeverToldOfOlderModels(t *testing.T) {
	for _, at := range []string{"feeds", "models"} {
		t.Run(at, func(t *testing.T) {
			r := serving(t)
			feeds, models := r.Feeds, r.Catalog
			// Somebody took the gateway's feed away: whoever comes first writes it.
			r.must(feeds.Put(t.Context(), pricefeed.PlatformConfigDocID, &pricefeed.ConfigRecord{}))
			other := pricefeed.FeedConfig{Name: "other", Type: pricefeed.TypeModelsDev, Params: map[string]string{"provider": "scaleway"}, Interval: pricefeed.D(time.Hour), Timeout: pricefeed.D(time.Minute)}
			meanwhile := func() {
				r.Feeds, r.Catalog = feeds, models
				q := aModel(3)
				q.OutputPrice = micros(3_200_000)
				r.must(r.PutModel(t.Context(), q))
				rec, err := feeds.Get(t.Context(), pricefeed.PlatformConfigDocID)
				r.must(err)
				rec.Feeds = append(rec.Feeds[:0:0], other) // the gateway's own is gone again
				r.must(feeds.Put(t.Context(), pricefeed.PlatformConfigDocID, rec))
			}
			slow := Admin{Catalog: models, Feeds: feeds, Ledger: r.Ledger}
			if at == "feeds" {
				slow.Feeds = &feedsBetween{feeds, meanwhile}
			} else {
				slow.Catalog = &modelsBetween{models, meanwhile}
			}
			r.must(slow.Declare(t.Context()))
			if told := r.told()["deep"]["output_usd_per_mtok"]; told != 3.744 {
				t.Errorf("iterion is told %v", told)
			}
			if rec, err := feeds.Get(t.Context(), pricefeed.PlatformConfigDocID); err != nil || len(rec.Feeds) != 2 || rec.Feeds[1].Name != "other" {
				t.Errorf("the feed of somebody else is lost: %+v, %v", rec, err)
			}
		})
	}
}

// A client's configuration is written from what the model was certified with.
func TestAClientIsToldWhatAModelTakes(t *testing.T) {
	r := serving(t)
	for _, images := range []bool{false, true} {
		if images {
			r.must(r.SwitchModel(t.Context(), "deep", r.model("deep").Rev, false))
			m := aModel(r.model("deep").Rev)
			m.Images, m.AllowancePerItem = true, 7
			r.must(r.PutModel(t.Context(), m))
			r.certifies("deep")
			r.must(r.SwitchModel(t.Context(), "deep", r.model("deep").Rev, true))
		}
		o, err := r.Offer(t.Context())
		r.must(err)
		want := []GatewayCallable{{Name: "deep", Window: companyWindow, MaxOutput: 1000, Images: images}}
		if got := o.Through("o1", ledger.Holder{}, ledger.Holder{Settings: ledger.Settings{Models: []string{"other", "deep"}}}); !slices.Equal(got, want) {
			t.Errorf("a client is told %+v, want %+v", got, want)
		}
	}
}

func TestAnOrganizationIsOfferedWhatItMayCall(t *testing.T) {
	r := serving(t)
	offered := func(org string, want ...string) {
		t.Helper()
		o, err := r.Offer(t.Context())
		r.must(err)
		if got := o.To(org); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", org, got, want)
		}
	}
	offered("o1", "deep")
	q := aProvider(1)
	q.AllOrgs, q.Orgs = false, []string{"o2"}
	r.must(r.PutProvider(t.Context(), q))
	offered("o1")
	offered("o2", "deep")
	q.Rev, q.Enabled = 2, false
	r.must(r.PutProvider(t.Context(), q))
	offered("o2")
	q.Rev, q.Enabled = 3, true
	r.must(r.PutProvider(t.Context(), q))
	r.must(r.SwitchModel(t.Context(), "deep", 3, false))
	offered("o2")
}

// certifying is a gateway in a bubble whose model deep is off and uncertified.
func certifying(t *testing.T, c *company, then func(r *rig)) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		life, leave := context.WithCancel(context.Background())
		defer func() { leave(); r.trials.Wait() }()
		r.life, r.Transport = life, c
		r.must(r.PutProvider(t.Context(), aProvider(0)))
		r.must(r.PutModel(t.Context(), aModel(0)))
		then(r)
	})
}

func (r *rig) certification() GatewayCertificationView {
	r.Helper()
	v, err := r.Shelf(r.Context())
	r.must(err)
	if v.Models[0].Certification == nil {
		r.Fatal("no certification")
	}
	return *v.Models[0].Certification
}

func (r *rig) cost() ledger.Micros {
	r.Helper()
	_, most, err := proxy.CertifyCost(r.model("deep").Targets[0])
	r.must(err)
	return most
}

func TestACertificationRunsToItsEnd(t *testing.T) {
	c := &company{slow: time.Second}
	certifying(t, c, func(r *rig) {
		began := time.Now().UTC()
		r.wants(r.Certify(r.Context(), "deep", 0, r.cost(), "root"), catalog.ErrConflict)
		r.wants(r.Certify(r.Context(), "deep", 1, r.cost()-1, "root"), ErrDearer)
		if n := len(c.made()); n != 0 {
			t.Fatalf("%d calls left before anybody allowed them", n)
		}
		r.must(r.Certify(r.Context(), "deep", 1, r.cost(), "root"))
		time.Sleep(100 * time.Second)
		synctest.Wait()
		v := r.certification()
		if v.State != catalog.CertificationRuns || v.Done < 85 || v.Done > 100 || v.Spent == 0 || v.Calls < 400 || v.By != "root" || v.Most != r.cost() || v.EndedAt != nil {
			t.Errorf("after 100 seconds: %+v", v)
		}
		r.wants(r.Certify(r.Context(), "deep", 1, r.cost(), "root"), ErrCertifying)
		if r.model("deep").Targets[0].Certified != "" {
			t.Error("certified before the end")
		}
		// A price is not what it proves.
		q := aModel(1)
		q.InputPrice = micros(500_000)
		r.must(r.PutModel(r.Context(), q))

		r.trials.Wait()
		v = r.certification()
		if v.State != catalog.CertificationPassed || v.Done != v.Calls || v.Why != "" || v.EndedAt == nil || v.EndedAt.Sub(began) < 400*time.Second {
			t.Errorf("at the end: %+v", v)
		}
		m := r.model("deep")
		if m.Rev != 3 || *m.Targets[0].Prices.Input != 500_000 || m.Targets[0].Certified != m.Targets[0].Digest("https://api.example.org/p1") || m.Targets[0].CertifiedAt.IsZero() {
			t.Errorf("the model: %+v", m)
		}
		for _, call := range c.made() {
			if call != "https://api.example.org/p1/v1/chat/completions Bearer "+companyKey {
				t.Fatalf("a call to %s", call)
			}
		}
	})
}

func TestACertificationThatProvesNothingSaysWhy(t *testing.T) {
	for name, c := range map[string]struct {
		company *company
		during  func(r *rig)
		most    ledger.Micros
		why     string
	}{
		"the target used more than its bound": {company: &company{used: 3000}, why: "stopped after five failures"},
		"another key":                         {company: &company{}, during: nil, why: "answered 401"},
		"the model changed": {company: &company{slow: time.Second}, during: func(r *rig) {
			q := aModel(1)
			q.AllowanceBase++
			r.must(r.PutModel(r.Context(), q))
		}, why: errReplaced.Error()},
		"the provider moved": {company: &company{slow: time.Second}, during: func(r *rig) {
			q := aProvider(1)
			q.BaseURL = "https://api.example.com"
			r.must(r.PutProvider(r.Context(), q))
		}, why: errReplaced.Error()},
		"it lasts too long": {company: &company{slow: time.Minute}, why: errTooLong.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			certifying(t, c.company, func(r *rig) {
				rev := int64(1)
				if name == "another key" {
					q := aProvider(1)
					q.Key = "wrong"
					r.must(r.PutProvider(r.Context(), q))
				}
				r.must(r.Certify(r.Context(), "deep", rev, r.cost(), "root"))
				if c.during != nil {
					time.Sleep(30 * time.Second)
					c.during(r)
				}
				r.trials.Wait()
				v := r.certification()
				if v.State != catalog.CertificationFailed || !strings.Contains(v.Why, c.why) || v.EndedAt == nil {
					t.Errorf("%+v, want %q", v, c.why)
				}
				if changed := c.why == errReplaced.Error(); v.Current == changed {
					t.Errorf("current: %v, though the target changed: %v", v.Current, changed)
				}
				if m := r.model("deep"); m.Targets[0].Certified != "" || c.during == nil && m.Rev != 1 {
					t.Errorf("the model: %+v", m)
				}
				if strings.Contains(v.Why, companyKey) || len(v.Why) > whyMost+10 {
					t.Errorf("it says %q", v.Why)
				}
			})
		})
	}
}

// A model that passed once and is found out later serves nothing, whatever ended the
// certification that found it out. One that could not be measured keeps its proof.
func TestACertificationTakesBackWhatItDisproves(t *testing.T) {
	for name, c := range map[string]struct {
		company    *company
		during     func(r *rig, leave func())
		lost, down int
		state, why string
		keeps      bool // the model keeps serving
	}{
		"it uses more than its bound": {company: &company{used: 3000}, state: catalog.CertificationFailed, why: errDisproved.Error()},
		"one call does, late":         {company: &company{over: 400}, state: catalog.CertificationFailed, why: errDisproved.Error()},
		"it costs more than allowed":  {company: &company{used: 50_000_000}, state: catalog.CertificationFailed, why: errOverrun.Error()},
		"then the provider is down":   {company: &company{over: 3, down: 4}, state: catalog.CertificationFailed, why: errDisproved.Error()},
		"then the server leaves": {company: &company{over: 3, slow: time.Second}, state: catalog.CertificationInterrupted, why: errLeft.Error(),
			during: func(_ *rig, leave func()) { leave() }},
		"an answer of the database is lost": {company: &company{over: 3}, lost: 1, state: catalog.CertificationFailed, why: errDisproved.Error()},
		"the database fails for a while":    {company: &company{over: 3}, down: 3, state: catalog.CertificationFailed, why: errDisproved.Error()},
		"the database fails":                {company: &company{over: 3}, down: 99, state: catalog.CertificationFailed, why: errMayServe.Error(), keeps: true},

		"the provider is down": {company: &company{down: 1}, state: catalog.CertificationFailed, why: "answered 500", keeps: true},
		"it goes down later":   {company: &company{down: 200}, state: catalog.CertificationFailed, why: "answered 500", keeps: true},
		"it lasts too long":    {company: &company{slow: time.Minute}, state: catalog.CertificationFailed, why: errTooLong.Error(), keeps: true},
		"the server leaves":    {company: &company{slow: time.Second}, state: catalog.CertificationInterrupted, why: errLeft.Error(), keeps: true, during: func(_ *rig, leave func()) { leave() }},
		"a price changed as well": {company: &company{over: 3, slow: time.Second}, state: catalog.CertificationFailed, why: errDisproved.Error(), during: func(r *rig, _ func()) {
			q := aModel(3)
			q.InputPrice = micros(500_000)
			r.must(r.PutModel(r.Context(), q))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			certifying(t, c.company, func(r *rig) {
				life, leave := context.WithCancel(context.Background())
				defer leave()
				r.life = life
				r.must(r.PutRate(r.Context(), 0, 1_170_000, "root"))
				r.certifies("deep")
				r.must(r.SwitchModel(r.Context(), "deep", 2, true))
				proved := r.model("deep").Targets[0]
				time.Sleep(time.Hour)

				store := r.Catalog
				r.Catalog = &unclear{Store: store, lost: c.lost, down: c.down}
				r.must(r.Certify(r.Context(), "deep", 3, r.cost(), "root"))
				if c.during != nil {
					time.Sleep(30 * time.Second)
					c.during(r, leave)
				}
				r.trials.Wait()
				r.Catalog = store

				v, m := r.certification(), r.model("deep")
				if v.State != c.state || !strings.HasPrefix(v.Why, map[bool]string{true: errDisproved.Error()}[!c.keeps]) || !strings.Contains(v.Why, c.why) || strings.Contains(v.Why, "gateway-db") {
					t.Errorf("%+v, want %s and %q", v, c.state, c.why)
				}
				o, err := r.Offer(r.Context())
				r.must(err)
				if serves := len(o.To("o1")) == 1; serves != c.keeps || m.Targets[0].Serves("https://api.example.org/p1") != c.keeps {
					t.Errorf("it serves: %t, certified %q", serves, m.Targets[0].Certified)
				}
				if !m.Enabled || !m.Targets[0].CertifiedAt.Equal(proved.CertifiedAt) {
					t.Errorf("the model: %+v", m)
				}
				if c.keeps {
					return
				}
				// Off, it does not come back without a certification, and its name served.
				r.must(r.SwitchModel(r.Context(), "deep", m.Rev, false))
				if err := r.SwitchModel(r.Context(), "deep", m.Rev+1, true); !errors.Is(err, ErrNotReady) || !strings.Contains(err.Error(), LacksCertification) {
					t.Errorf("turned on again: %v", err)
				}
				q := aModel(m.Rev + 1)
				q.MaxOutput = 500
				r.wants(r.PutModel(r.Context(), q), ErrNarrower)
				r.life, r.Transport = context.Background(), &company{}
				r.must(r.Certify(r.Context(), "deep", m.Rev+1, r.cost(), "root"))
				r.trials.Wait()
				r.must(r.SwitchModel(r.Context(), "deep", m.Rev+2, true))
			})
		})
	}
}

// What a certification measured says nothing of the target that replaced its own.
func TestACertificationDisprovesOnlyItsTarget(t *testing.T) {
	certifying(t, &company{over: 3, slow: time.Second}, func(r *rig) {
		r.must(r.Certify(r.Context(), "deep", 1, r.cost(), "root"))
		time.Sleep(30 * time.Second)
		q := aModel(1)
		q.AllowanceBase = 4000
		r.must(r.PutModel(r.Context(), q))
		r.certifies("deep")
		r.trials.Wait()
		if v, m := r.certification(), r.model("deep"); v.State != catalog.CertificationFailed || !strings.HasPrefix(v.Why, "proxy: certify") || m.Rev != 3 || !m.Targets[0].Serves("https://api.example.org/p1") {
			t.Errorf("%+v, the model %+v", v, m)
		}
	})
}

// A certification that lost its lease still takes back the proof it found there, and
// not the one that another server made since.
func TestACertificationLeavesANewerProof(t *testing.T) {
	for name, passed := range map[string]bool{"another server passed since": true, "another server runs": false} {
		t.Run(name, func(t *testing.T) {
			certifying(t, &company{over: 3, slow: time.Second}, func(r *rig) {
				r.certifies("deep")
				time.Sleep(time.Hour)
				r.must(r.Certify(r.Context(), "deep", 2, r.cost(), "root"))
				time.Sleep(20 * time.Second)
				last, err := r.Catalog.Certification(r.Context(), "deep")
				r.must(err)
				last.Token = "another"
				r.must(r.Catalog.PutCertification(r.Context(), last))
				if passed {
					r.certifies("deep")
				}
				r.trials.Wait()
				if m := r.model("deep"); m.Targets[0].Serves("https://api.example.org/p1") != passed || m.Rev != 3 {
					t.Errorf("the model: %+v", m)
				}
			})
		})
	}
}

// A server that leaves says that it did, and one that died is found out by its
// lease. Nothing starts the certification again but an administrator.
func TestACertificationIsInterruptedAndNeverStartsAgainAlone(t *testing.T) {
	c := &company{slow: time.Second}
	certifying(t, c, func(r *rig) {
		life, leave := context.WithCancel(context.Background())
		r.life = life
		r.must(r.Certify(r.Context(), "deep", 1, r.cost(), "root"))
		time.Sleep(20 * time.Second)
		leave()
		r.trials.Wait()
		v := r.certification()
		if v.State != catalog.CertificationInterrupted || !strings.Contains(v.Why, "left") || v.Done < 19 {
			t.Errorf("%+v", v)
		}
		made := len(c.made())
		_, err := r.Reconcile(r.Context(), Orphans{})
		r.must(err)
		time.Sleep(time.Hour)
		synctest.Wait()
		if now := len(c.made()); now != made {
			t.Errorf("%d calls since", now-made)
		}

		// This one died at its first beat.
		dead := catalog.Certification{Model: "deep", Rev: 3, Token: "dead", Digest: r.model("deep").Targets[0].Digest("https://api.example.org/p1"),
			State: catalog.CertificationRuns, Lease: time.Now().Add(certifyLease), Started: time.Now()}
		last, err := r.Catalog.Certification(r.Context(), "deep")
		r.must(err)
		dead.Rev = last.Rev
		r.must(r.Catalog.PutCertification(r.Context(), dead))
		r.life = context.Background()
		r.wants(r.Certify(r.Context(), "deep", 1, r.cost(), "root"), ErrCertifying)
		time.Sleep(certifyLease)
		if v := r.certification(); v.State != catalog.CertificationInterrupted {
			t.Errorf("a lease that is over: %+v", v)
		}
		r.must(r.Certify(r.Context(), "deep", 1, r.cost(), "root"))
		r.trials.Wait()
		if v := r.certification(); v.State != catalog.CertificationPassed {
			t.Errorf("started again: %+v", v)
		}
	})
}

// lapse is a catalog whose certifications cannot be written for a time.
type lapse struct {
	catalog.Store
	mu   sync.Mutex
	down error
}

func (l *lapse) fails(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.down = err
}

// unclear is a catalog that loses the answers of lost writes of a model, then
// answers down for the next ones.
type unclear struct {
	catalog.Store
	lost int
	down int
}

func (u *unclear) PutModel(ctx context.Context, m catalog.Model) error {
	failed := errors.New("mongodb://iterion:password@gateway-db down")
	if u.lost > 0 {
		u.lost--
		return errors.Join(u.Store.PutModel(ctx, m), failed)
	}
	if u.down > 0 {
		u.down--
		return failed
	}
	return u.Store.PutModel(ctx, m)
}

// What passed is said to have passed when its write was made, answered or not.
func TestACertificationSaysWhatIsWritten(t *testing.T) {
	for name, c := range map[string]struct {
		lost, down int
		state      string
	}{
		"an answer is lost":           {lost: 1, state: catalog.CertificationPassed},
		"it does not answer a while":  {down: 3, state: catalog.CertificationPassed},
		"it does not answer any more": {down: 99, state: catalog.CertificationFailed},
	} {
		t.Run(name, func(t *testing.T) {
			certifying(t, &company{}, func(r *rig) {
				r.Catalog = &unclear{Store: r.Catalog, lost: c.lost, down: c.down}
				r.must(r.Certify(r.Context(), "deep", 1, r.cost(), "root"))
				r.trials.Wait()
				v, m := r.certification(), r.model("deep")
				if v.State != c.state || (m.Targets[0].Certified != "") != (c.state == catalog.CertificationPassed) || strings.Contains(v.Why, "gateway-db") {
					t.Errorf("%+v, certified %q", v, m.Targets[0].Certified)
				}
				if c.lost > 0 && m.Rev != 2 {
					t.Errorf("written again, at revision %d", m.Rev)
				}
			})
		})
	}
}

func (l *lapse) PutCertification(ctx context.Context, c catalog.Certification) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.down != nil {
		return l.down
	}
	return l.Store.PutCertification(ctx, c)
}

// The calls stop before another server can start its own.
func TestACertificationStopsWithItsLease(t *testing.T) {
	c := &company{slow: time.Second}
	certifying(t, c, func(r *rig) {
		l := &lapse{Store: r.Catalog}
		r.Catalog = l
		began := time.Now()
		r.must(r.Certify(r.Context(), "deep", 1, r.cost(), "root"))
		time.Sleep(20 * time.Second)
		l.fails(errors.New("no majority"))
		time.Sleep(20 * time.Second)
		l.fails(nil) // it was back in time
		time.Sleep(60 * time.Second)
		l.fails(errors.New("no majority"))
		time.Sleep(20 * time.Second)
		l.fails(nil) // and a second time
		time.Sleep(20 * time.Second)
		if v := r.certification(); v.State != catalog.CertificationRuns || v.Done < 100 {
			t.Fatalf("a database that was back in time: %+v", v)
		}
		l.fails(errors.New("no majority"))
		r.trials.Wait()
		last, err := r.Catalog.Certification(r.Context(), "deep")
		r.must(err)
		if left := time.Since(began); time.Now().After(last.Lease) || left > 4*time.Minute {
			t.Errorf("it stopped after %s, %s after its lease", left, time.Since(last.Lease))
		}
		l.fails(nil)
		if v := r.certification(); v.State != catalog.CertificationRuns { // until the lease is over
			t.Errorf("%+v", v)
		}
		time.Sleep(certifyLease)
		if v := r.certification(); v.State != catalog.CertificationInterrupted {
			t.Errorf("%+v", v)
		}
	})
	// Another server took it.
	c = &company{slow: time.Second}
	certifying(t, c, func(r *rig) {
		r.must(r.Certify(r.Context(), "deep", 1, r.cost(), "root"))
		time.Sleep(20 * time.Second)
		last, err := r.Catalog.Certification(r.Context(), "deep")
		r.must(err)
		last.Token, last.Done = "another", 0
		r.must(r.Catalog.PutCertification(r.Context(), last))
		r.trials.Wait()
		if n := len(c.made()); n > 31 {
			t.Errorf("%d calls, most of them after another server took it", n)
		}
		now, err := r.Catalog.Certification(r.Context(), "deep")
		r.must(err)
		if last.Rev++; !reflect.DeepEqual(now, last) {
			t.Errorf("the other's record: %+v, was %+v", now, last)
		}
	})
}

// What was allowed is a limit, whatever the target says it used.
func TestACertificationSpendsWhatItIsAllowed(t *testing.T) {
	c := &company{used: 50_000_000}
	certifying(t, c, func(r *rig) {
		r.must(r.Certify(r.Context(), "deep", 1, r.cost(), "root"))
		r.trials.Wait()
		v := r.certification()
		if v.State != catalog.CertificationFailed || !strings.Contains(v.Why, errOverrun.Error()) || v.Done != 1 || v.Spent <= v.Most || len(c.made()) != 1 {
			t.Errorf("%d calls: %+v", len(c.made()), v)
		}
	})
}
