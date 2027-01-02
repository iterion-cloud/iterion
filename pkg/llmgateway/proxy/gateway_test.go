package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/iterion-cloud/iterion/internal/fakeprovider"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/secure/seal"
)

const upstreamKey = "upstream-key-that-stays-inside"

// rig is a gateway in memory, before a provider that enforces what a real one
// does.
type rig struct {
	t      *testing.T
	fake   *fakeprovider.Server
	cat    *catalog.Memory
	store  *ledger.Memory
	led    *ledger.Ledger
	g      *Gateway
	url    string
	secret string
	key    catalog.Key
	target catalog.Target
	prov   catalog.Provider
	log    *lockedBuffer
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func price(m ledger.Micros) *ledger.Micros { return &m }

const testWindow, testOutput = 20_000, 1_000

// newRig opens every budget without a limit. change edits the options and the
// provider before they are used.
func newRig(t *testing.T, change func(*Options, *catalog.Provider)) *rig {
	t.Helper()
	r := &rig{t: t, cat: catalog.NewMemory(), store: ledger.NewMemory(), log: &lockedBuffer{}}
	r.fake = fakeprovider.New(t, fakeprovider.Options{Key: upstreamKey, Window: testWindow, Strict: true, OutputField: "max_tokens", BytesPerToken: 1})
	sealer, err := seal.NewAESGCMSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	r.prov = catalog.Provider{ID: "scw", Name: "Provider", BaseURL: r.fake.URL, Enabled: true}
	if r.led, err = ledger.New(r.store, ledger.Options{Location: time.UTC}); err != nil {
		t.Fatal(err)
	}
	opt := Options{
		Catalog: r.cat, Ledger: r.led, Sealer: sealer, Log: iterlog.New(iterlog.LevelDebug, r.log),
		Transport: http.DefaultTransport.(*http.Transport).Clone(),
	}
	if change != nil {
		change(&opt, &r.prov)
	}
	if err := r.prov.Seal(sealer, upstreamKey); err != nil {
		t.Fatal(err)
	}
	r.target = catalog.Target{
		Provider: "scw", Upstream: "vendor/deep-model", Window: testWindow, MaxOutput: testOutput, Output: catalog.MaxTokens,
		Allowance: catalog.Allowance{Base: 100, PerItem: 10},
		Prices:    catalog.Prices{Input: price(1_000_000), Cached: price(100_000), Output: price(3_000_000)},
	}
	r.target.Certified = r.target.Digest(r.prov.BaseURL)
	r.putModel()
	r.putProvider()
	r.secret = catalog.NewSecret()
	sum, _ := catalog.SecretDigest(r.secret)
	r.key = catalog.Key{ID: "k1", Digests: []catalog.Digest{{Sum: sum}}, Org: "o1", Team: "t1", Member: "u1", Created: time.Now()}
	r.putKey(r.key)
	for _, h := range r.key.Holders() {
		r.limit(h, ledger.Settings{})
	}
	if r.g, err = New(opt); err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(r.g.Handler())
	t.Cleanup(s.Close)
	r.url = s.URL
	return r
}

func (r *rig) must(err error) {
	r.t.Helper()
	if err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) putModel() {
	r.t.Helper()
	m := catalog.Model{Name: "deep", Enabled: true, Targets: []catalog.Target{r.target}}
	if old, err := r.cat.Model(r.t.Context(), m.Name); err == nil {
		m.Rev = old.Rev
	}
	r.must(r.cat.PutModel(r.t.Context(), m))
}

func (r *rig) limit(h ledger.HolderID, s ledger.Settings) {
	r.t.Helper()
	found, err := r.store.Holders(context.Background(), []ledger.HolderID{h})
	r.must(err)
	r.must(r.store.Configure(context.Background(), h, found[h].Rev, s))
}

func (r *rig) stop(h ledger.HolderID, why ledger.Stop) {
	r.t.Helper()
	r.must(r.store.Stop(context.Background(), h, why, ledger.Mark{At: time.Now()}))
}

func (r *rig) putKey(k catalog.Key) {
	r.t.Helper()
	if old, err := r.cat.Key(context.Background(), k.ID); err == nil {
		k.Rev = old.Rev
	}
	r.must(r.cat.PutKey(context.Background(), k))
}

func (r *rig) putProvider() {
	r.t.Helper()
	if old, err := r.cat.Provider(context.Background(), r.prov.ID); err == nil {
		r.prov.Rev = old.Rev
	}
	r.must(r.cat.PutProvider(context.Background(), r.prov))
}

// counts is what holder h spent and holds, in total.
func (r *rig) counts(h ledger.HolderID) (spent, held ledger.Micros) {
	r.t.Helper()
	all, err := r.led.Accounts(context.Background(), h)
	r.must(err)
	for _, s := range all[h].Windows {
		if s.Period == ledger.Total {
			return s.Spent, s.Held
		}
	}
	r.t.Fatalf("holder %s has no total", h)
	return 0, 0
}

// charged checks that every holder counts want and holds nothing.
func (r *rig) charged(want ledger.Micros) {
	r.t.Helper()
	for _, h := range r.key.Holders() {
		if spent, held := r.counts(h); spent != want || held != 0 {
			r.t.Errorf("%s: spent %d, held %d; want %d and nothing held", h, spent, held, want)
		}
	}
}

func (r *rig) cost(u fakeprovider.Usage) ledger.Micros {
	rates, _ := r.target.Prices.Rates()
	return rates.Cost(catalog.Usage(u))
}

const hello = `{"model":"deep","messages":[{"role":"user","content":"hello"}]%s}`

func body(extra string) string { return fmt.Sprintf(hello, extra) }

func (r *rig) request(method, path, body string) *http.Request {
	r.t.Helper()
	q, err := http.NewRequest(method, r.url+path, strings.NewReader(body))
	r.must(err)
	q.Header.Set("Authorization", "Bearer "+r.secret)
	return q
}

type reply struct {
	status int
	header http.Header
	body   string
	code   string // of an error
}

func (r *rig) do(q *http.Request) reply {
	r.t.Helper()
	resp, err := http.DefaultClient.Do(q)
	r.must(err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	r.must(err)
	var e struct{ Error struct{ Code string } }
	_ = json.Unmarshal(b, &e)
	return reply{resp.StatusCode, resp.Header, string(b), e.Error.Code}
}

func (r *rig) post(extra string) reply {
	r.t.Helper()
	return r.do(r.request("POST", "/v1/chat/completions", body(extra)))
}

func (r *rig) wants(got reply, status int, code string) {
	r.t.Helper()
	if got.status != status || got.code != code {
		r.t.Errorf("answer %d %q, want %d %q: %s", got.status, got.code, status, code, got.body)
	}
}

// idle checks that nothing of a finished call stays in the process.
func (r *rig) idle() {
	r.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if len(r.g.calls) == 0 && r.g.buffered.Load() == 0 {
			return
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("%d calls and %d bytes are still counted", len(r.g.calls), r.g.buffered.Load())
		}
	}
}

func TestACallIsForwardedAndCharged(t *testing.T) {
	for name, extra := range map[string]string{"whole": "", "stream": `,"stream":true,"stream_options":{"include_usage":true}`} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, nil)
			r.fake.Script(fakeprovider.Text("an answer of some length"))
			q := r.request("POST", "/v1/chat/completions", body(extra))
			q.Header.Set("X-Client-Secret", "client-header")
			q.Header.Set("Cookie", "a=b")
			got := r.do(q)
			if got.status != 200 || !strings.Contains(got.body, "an answer") || !strings.Contains(got.body, `"usage"`) {
				t.Fatalf("answer %d: %s", got.status, got.body)
			}
			call, bill := r.fake.Calls()[0], r.fake.WaitBills(1)[0]
			if call.Model != "vendor/deep-model" || call.Cap != testOutput {
				t.Errorf("the provider received model %q and cap %d", call.Model, call.Cap)
			}
			for h := range call.Header {
				switch h {
				case "Authorization", "Content-Type", "Content-Length", "Accept", "Accept-Encoding", "User-Agent":
				default:
					t.Errorf("header %s went out", h)
				}
			}
			if got := call.Header.Get("Accept-Encoding"); got != "identity" {
				t.Errorf("the provider may compress: %q", got)
			}
			r.charged(r.cost(bill.Used))
			if got.header.Get("X-Request-Id") == "" {
				t.Error("no request id")
			}
			r.idle()
		})
	}
}

// The next call of an agent leaves as soon as it reads the end of this one, and
// must not be refused for an amount that is only held.
func TestTheBudgetIsChargedBeforeTheAnswerEnds(t *testing.T) {
	r := newRig(t, nil)
	r.fake.Script(fakeprovider.Text("one"), fakeprovider.Text("two"))
	resp, err := http.DefaultClient.Do(r.request("POST", "/v1/chat/completions", body(`,"stream":true`)))
	r.must(err)
	defer resp.Body.Close()
	lines, done := bufio.NewScanner(resp.Body), false
	for !done && lines.Scan() {
		done = strings.Contains(lines.Text(), "[DONE]")
	}
	if !done {
		t.Fatal("the stream has no end")
	}
	r.charged(r.cost(r.fake.WaitBills(1)[0].Used))

	q := r.request("POST", "/v1/chat/completions", body(""))
	resp, err = http.DefaultClient.Do(q)
	r.must(err)
	defer resp.Body.Close()
	if _, err := resp.Body.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	bills := r.fake.WaitBills(2)
	r.charged(r.cost(bills[0].Used) + r.cost(bills[1].Used))
}

func TestNoCallLeavesWithoutAHold(t *testing.T) {
	month := func(m ledger.Micros) ledger.Settings {
		return ledger.Settings{Limits: map[ledger.Period]ledger.Micros{ledger.Month: m}}
	}
	for _, c := range []struct {
		name   string
		set    func(*rig)
		q      func(*rig) *http.Request
		status int
		code   string
		says   string
	}{
		{name: "a limit", set: func(r *rig) { r.limit(ledger.Team("t1"), month(500)) }, status: 402, code: "budget_exceeded", says: "team's budget has 0.0005 € left (month)"},
		{name: "the platform's limit", set: func(r *rig) { r.limit(ledger.Global, month(0)) }, status: 402, code: "budget_exceeded", says: `"scope":"global"`},
		{name: "a pause", set: func(r *rig) { r.stop(ledger.Org("o1"), ledger.StopPaused) }, status: 402, code: "budget_exceeded", says: "organization's budget is paused"},
		{name: "a quota of zero", set: func(r *rig) {
			r.limit(ledger.Member("t1", "u1"), ledger.Settings{Quotas: map[ledger.Quota]int64{ledger.CallsPerMinute: 0}})
		}, status: 403, code: "calls_not_allowed", says: "member's budget admits no calls."},
		{name: "a quota, and a limit that no minute ends", set: func(r *rig) {
			r.limit(ledger.Member("t1", "u1"), ledger.Settings{Quotas: map[ledger.Quota]int64{ledger.CallsPerMinute: 0}})
			r.limit(ledger.Global, month(0))
		}, status: 402, code: "budget_exceeded", says: `"scope":"global"`},
		{name: "a team that is suspended", set: func(r *rig) { r.stop(ledger.Team("t1"), ledger.StopInactive) }, status: 403, code: "access_closed"},
		{name: "an organization that is suspended, over its budget", set: func(r *rig) {
			r.stop(ledger.Org("o1"), ledger.StopInactive)
			r.limit(ledger.Global, month(0))
		}, status: 403, code: "access_closed"},
		{name: "an organization nobody opened", set: func(r *rig) {
			r.key.Org = "o2"
			r.putKey(r.key)
		}, status: 403, code: "no_access"},
		{name: "a model the key may not use", set: func(r *rig) { r.limit(ledger.Key("k1"), ledger.Settings{Models: []string{"other"}}) }, status: 403, code: "model_not_allowed"},
		{name: "a provider closed to the organization", set: func(r *rig) {
			r.prov.Orgs = []string{"o9"}
			r.putProvider()
		}, status: 404, code: "model_not_found"},
		{name: "a disabled provider", set: func(r *rig) {
			r.prov.Enabled = false
			r.putProvider()
		}, status: 503, code: "model_unavailable"},
		{name: "a target changed since its certification", set: func(r *rig) { r.target.Window++; r.putModel() }, status: 503, code: "model_unavailable"},
		{name: "an unknown price", set: func(r *rig) { r.target.Prices.Cached = nil; r.putModel() }, status: 503, code: "model_unavailable"},
		{name: "a suspended target", set: func(r *rig) {
			r.must(r.cat.Suspend(t.Context(), catalog.Suspension{ID: r.target.Certified, Model: "deep", Attempt: "a", At: time.Now()}))
		}, status: 503, code: "model_unavailable"},
		{name: "an unknown model", q: func(r *rig) *http.Request {
			return r.request("POST", "/v1/chat/completions", `{"model":"other","messages":[{"role":"user","content":"x"}]}`)
		}, status: 404, code: "model_not_found"},
		{name: "a disabled key", set: func(r *rig) {
			r.key.Disabled = &ledger.Mark{At: time.Now()}
			r.putKey(r.key)
		}, status: 401, code: "invalid_api_key"},
		{name: "an expired key", set: func(r *rig) {
			r.key.Expires = time.Now().Add(-time.Second)
			r.putKey(r.key)
		}, status: 401, code: "invalid_api_key"},
		{name: "another key", set: func(r *rig) { r.secret = catalog.NewSecret() }, status: 401, code: "invalid_api_key"},
		{name: "no key", q: func(r *rig) *http.Request {
			q := r.request("POST", "/v1/chat/completions", body(""))
			q.Header.Del("Authorization")
			return q
		}, status: 401, code: "invalid_api_key"},
		{name: "a request nobody can read", q: func(r *rig) *http.Request {
			return r.request("POST", "/v1/chat/completions", `{"model":"deep"`)
		}, status: 400, code: "invalid_json"},
		{name: "an effort nobody certified", q: func(r *rig) *http.Request {
			return r.request("POST", "/v1/chat/completions", body(`,"reasoning_effort":"high"`))
		}, status: 400, code: "invalid_value", says: "no reasoning effort"},
		{name: "a cap above the model's", q: func(r *rig) *http.Request {
			return r.request("POST", "/v1/chat/completions", body(`,"max_tokens":1001`))
		}, status: 400, code: "max_tokens_too_large"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, nil)
			if c.set != nil {
				c.set(r)
			}
			q := r.request("POST", "/v1/chat/completions", body(""))
			if c.q != nil {
				q = c.q(r)
			}
			got := r.do(q)
			r.wants(got, c.status, c.code)
			if !strings.Contains(got.body, c.says) {
				t.Errorf("the answer does not say %q: %s", c.says, got.body)
			}
			if n := len(r.fake.Calls()); n != 0 {
				t.Errorf("the provider received %d calls", n)
			}
			r.idle()
		})
	}
}

// silent is a ledger whose database does not answer.
type silent struct{ ledger.Store }

func (silent) Insert(context.Context, ledger.Attempt) error { return errors.New("no majority") }

type mute struct{ catalog.Reader }

func (mute) KeyByDigest(context.Context, string) (catalog.Key, error) {
	return catalog.Key{}, errors.New("no primary")
}

func TestNoCallLeavesWhenADatabaseIsSilent(t *testing.T) {
	for name, change := range map[string]func(*Options, *rig){
		"the budgets": func(o *Options, r *rig) {
			l, err := ledger.New(silent{r.store}, ledger.Options{Location: time.UTC})
			r.must(err)
			o.Ledger = l
		},
		"the keys": func(o *Options, r *rig) { o.Catalog = mute{r.cat} },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, nil)
			change(&r.g.opt, r)
			got := r.post("")
			r.wants(got, 503, "gateway_unavailable")
			if got.header.Get("Retry-After") == "" {
				t.Error("no Retry-After")
			}
			if n := len(r.fake.Calls()); n != 0 {
				t.Errorf("the provider received %d calls", n)
			}
			r.idle()
		})
	}
}

// What each outcome counts: the table of ADR-196, "The path of a call".
func TestWhatEachOutcomeCounts(t *testing.T) {
	const stream = `,"stream":true`
	free := func(_ *Options, p *catalog.Provider) { p.FailuresUnbilled = true }
	for _, c := range []struct {
		name   string
		change func(*Options, *catalog.Provider)
		extra  string
		reply  fakeprovider.Reply
		status int
		code   string
		want   string // "used", "held" or "nothing"
	}{
		{"a refusal of the provider", nil, "", fakeprovider.OverflowVLLM(testWindow, 1, 1), 400, "context_length_exceeded", "nothing"},
		{"a refused key of the gateway", nil, "", fakeprovider.Unauthorized(), 502, "provider_misconfigured", "nothing"},
		{"a refusal whose bill is out of reach", nil, "", fakeprovider.Reply{Status: 400, Raw: `{"error":{"message":"` + strings.Repeat("x", maxRefusal) + `"},"usage":{"prompt_tokens":50,"completion_tokens":10}}`}, 400, "request_refused", "held"},
		{"a refusal whose bill makes no sense", nil, "", fakeprovider.Reply{Status: 400, Raw: `{"error":{"message":"no"},"usage":{"prompt_tokens":50}}`}, 400, "request_refused", "held"},
		{"a refusal cut inside its bill", nil, "", fakeprovider.Reply{Status: 400, Raw: `{"error":"bad","usage":{"prompt_tokens":10,"completion_tokens":`}, 400, "request_refused", "held"},
		{"a refusal cut before it can be read", nil, "", fakeprovider.Reply{Status: 400, Raw: `{"Usage":{"prompt_tokens":10,`}, 400, "request_refused", "held"},
		{"a refusal cut in a list", nil, "", fakeprovider.Reply{Status: 400, Raw: `[{"usage":{"prompt_tokens":10,`}, 400, "request_refused", "held"},
		{"a refusal in a list", nil, "", fakeprovider.Reply{Status: 400, Raw: `[{"error":{"message":"no"},"usage":{"prompt_tokens":10,"completion_tokens":1}}]`}, 400, "request_refused", "held"},
		{"a refusal whose bill is inside its error", nil, "", fakeprovider.Reply{Status: 400, Raw: `{"error":{"message":"no","Usage":{"prompt_tokens":50,"completion_tokens":10}}}`}, 400, "request_refused", "held"},
		{"a refusal whose bill has an escaped name", nil, "", fakeprovider.Reply{Status: 400, Raw: `{"error":"bad","\u0075sage":{"prompt_tokens":50}}`}, 400, "request_refused", "held"},
		{"a refusal whose bill is in a list", nil, "", fakeprovider.Reply{Status: 400, Raw: `{"errors":[{"detail":[{"usage":{"prompt_tokens":50}}]}]}`}, 400, "request_refused", "held"},
		{"a refusal with an empty bill and another", nil, "", fakeprovider.Reply{Status: 400, Raw: `{"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0},"error":{"usage":{"prompt_tokens":50,"completion_tokens":10}}}`}, 400, "request_refused", "held"},
		{"a refusal with two bills, the last one empty", nil, "", fakeprovider.Reply{Status: 400, Raw: `{"usage":{"prompt_tokens":50,"completion_tokens":1},"Usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0},"error":{"message":"bad"}}`}, 400, "request_refused", "held"},
		{"a refusal with a bill, then none", nil, "", fakeprovider.Reply{Status: 400, Raw: `{"usage":{"prompt_tokens":50},"Usage":null}`}, 400, "request_refused", "held"},
		{"a refusal with a bill and a larger one inside", nil, "", fakeprovider.Reply{Status: 400, Raw: `{"usage":{"prompt_tokens":5,"completion_tokens":1},"error":{"usage":{"prompt_tokens":50,"completion_tokens":10}}}`}, 400, "request_refused", "held"},
		{"a refusal whose first error holds a bill", nil, "", fakeprovider.Reply{Status: 400, Raw: `{"error":{"usage":{"prompt_tokens":50,"completion_tokens":10}},"error":{"message":"no"}}`}, 400, "request_refused", "held"},
		{"an error in one piece, with a bill inside and another", nil, "", fakeprovider.Reply{Status: 200, Raw: `{"error":{"message":"no","usage":{"prompt_tokens":50,"completion_tokens":10}},"usage":{"prompt_tokens":5,"completion_tokens":1}}`}, 502, "provider_error", "held"},
		{"a refusal whose bill counts twice", nil, "", fakeprovider.Reply{Status: 400, Raw: `{"usage":{"prompt_tokens":50,"completion_tokens":1,"prompt_tokens":0,"completion_tokens":0}}`}, 400, "request_refused", "held"},
		{"a refusal whose empty bill counts elsewhere", nil, "", fakeprovider.Reply{Status: 400, Raw: `{"usage":{"prompt_tokens":0,"completion_tokens":0,"input_tokens":50}}`}, 400, "request_refused", "held"},
		{"a refusal whose first bill is not the last", nil, "", fakeprovider.Reply{Status: 400, Raw: `{"usage":{"prompt_tokens":5,"completion_tokens":1}}` + strings.Repeat(" ", maxRefusal) + `{"usage":{"prompt_tokens":50,"completion_tokens":10}}`}, 400, "request_refused", "held"},
		{"a refusal whose connection drops after a bill", nil, "", fakeprovider.Reply{Status: 400, Header: map[string]string{"Content-Length": "500"}, Raw: `{"usage":{"prompt_tokens":5,"completion_tokens":1}}`}, 400, "request_refused", "held"},
		{"a refusal without a bill, and says so", nil, "", fakeprovider.Reply{Status: 400, Raw: `{"error":{"message":"no"},"usage":null}`}, 400, "request_refused", "nothing"},
		{"a refusal that says nothing", nil, "", fakeprovider.Reply{Status: 400, Raw: `null`}, 400, "request_refused", "held"},
		{"a refusal in one word", nil, "", fakeprovider.Reply{Status: 400, Raw: `"context window exceeded"`}, 400, "context_length_exceeded", "held"},
		{"a refusal that is a value", nil, "", fakeprovider.Reply{Status: 400, Raw: `true`}, 400, "request_refused", "held"},
		{"a refusal sent as a stream", nil, "", fakeprovider.Reply{Status: 400, Raw: "data: {\"error\":\"no\",\"usage\":{\"prompt_tokens\":50}}\n\n"}, 400, "request_refused", "held"},
		{"a refusal whose connection drops", nil, "", fakeprovider.Reply{Status: 400, Header: map[string]string{"Content-Length": "500"}, Raw: `bad request`}, 400, "request_refused", "held"},
		{"a refusal in a sentence", nil, "", fakeprovider.Reply{Status: 400, Raw: `context window exceeded`}, 400, "context_length_exceeded", "nothing"},
		{"a refusal in a page with a style", nil, "", fakeprovider.Reply{Status: 400, Raw: `<html><style>p{color:red}</style>bad request</html>`}, 400, "request_refused", "held"},
		{"a refusal whose bill is in a page", nil, "", fakeprovider.Reply{Status: 400, Raw: `<html><pre>{"usage":{"prompt_tokens":400,"completion_tokens":2}}</pre></html>`}, 400, "request_refused", "held"},
		{"a refusal that speaks of usage", nil, "", fakeprovider.Reply{Status: 400, Raw: `{"error":{"message":"the \"usage\" field is not supported"}}`}, 400, "request_refused", "nothing"},
		{"a refusal of a field named usage", nil, "", fakeprovider.Reply{Status: 400, Raw: `{"error":{"message":"no","param":"usage"}}`}, 400, "request_refused", "nothing"},
		{"a refusal in a page", nil, "", fakeprovider.Reply{Status: 400, Raw: `<html>bad request</html>`}, 400, "request_refused", "nothing"},
		{"a refusal that says it is free", nil, "", fakeprovider.Reply{Status: 400, Raw: `{"error":{"message":"no"},"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`}, 400, "request_refused", "nothing"},
		{"a rate limit", nil, "", fakeprovider.TooManyRequests(3 * time.Second), 429, "rate_limit_exceeded", "nothing"},
		{"a failure", nil, "", fakeprovider.Failure(500, 0), 502, "provider_error", "held"},
		{"a failure declared free", free, "", fakeprovider.Failure(503, 0), 503, "provider_unavailable", "nothing"},
		{"no usage", nil, "", fakeprovider.Reply{Text: "x", NoUsage: true}, 200, "", "held"},
		{"no usage in a stream", nil, stream, fakeprovider.Reply{Text: "x", NoUsage: true}, 200, "", "held"},
		{"a page instead of an answer", nil, "", fakeprovider.NotJSON(), 502, "provider_answer_unreadable", "held"},
		{"a stream cut with a running usage", nil, stream, fakeprovider.Reply{Text: strings.Repeat("x", 200), RunningUsage: true, Break: &fakeprovider.Break{After: 3}}, 200, "", "held"},
		{"a stream that ends well", nil, stream, fakeprovider.Reply{Text: "x", RunningUsage: true}, 200, "", "used"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.change)
			r.fake.Script(c.reply)
			got := r.post(c.extra)
			r.wants(got, c.status, c.code)
			var want ledger.Micros
			switch c.want {
			case "used":
				want = r.cost(r.fake.WaitBills(1)[0].Used)
			case "held":
				want = r.held(c.extra)
			}
			r.charged(want)
			r.idle()
		})
	}
}

// held is what a call with these options holds.
func (r *rig) held(extra string) ledger.Micros {
	r.t.Helper()
	q, prob := ParseRequest([]byte(body(extra)))
	if prob != nil {
		r.t.Fatal(prob)
	}
	b, prob := q.Bound(r.target)
	if prob != nil {
		r.t.Fatal(prob)
	}
	rates, _ := r.target.Prices.Rates()
	return b.Cost(rates)
}

func TestAProviderThatCannotBeReachedCostsNothing(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := newRig(t, func(_ *Options, p *catalog.Provider) { p.BaseURL = "http://" + l.Addr().String() })
	l.Close()
	r.wants(r.post(""), 502, "provider_unreachable")
	r.charged(0)
	r.idle()

	// Once connected, nobody knows whether the request was read.
	l, err = net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_, _ = c.Read(make([]byte, 1))
			c.Close()
		}
	}()
	r = newRig(t, func(_ *Options, p *catalog.Provider) { p.BaseURL = "http://" + l.Addr().String() })
	r.wants(r.post(""), 502, "provider_unreachable")
	r.charged(r.held(""))
	r.idle()
}

func TestATargetThatCostsMoreThanItsBoundStops(t *testing.T) {
	r := newRig(t, nil)
	lie := fakeprovider.Usage{Input: 50, Output: 5_000}
	r.fake.Script(fakeprovider.Reply{Text: "x", Usage: &lie})
	if got := r.post(""); got.status != 200 {
		t.Fatalf("answer %d: %s", got.status, got.body)
	}
	r.charged(r.cost(lie))
	r.wants(r.post(""), 503, "model_unavailable")
	if n := len(r.fake.Calls()); n != 1 {
		t.Errorf("the provider received %d calls, want the first alone", n)
	}
	r.unsuspends()
	r.fake.Script(fakeprovider.Text("back"))
	if got := r.post(""); got.status != 200 {
		t.Errorf("back in service: answer %d: %s", got.status, got.body)
	}
}

// hesitant is a catalog that is slow, or fails, to record a suspension.
type hesitant struct {
	*catalog.Memory
	wait  time.Duration
	fails atomic.Int64
	as    error
}

func (h *hesitant) Suspend(ctx context.Context, s catalog.Suspension) error {
	time.Sleep(h.wait)
	if h.fails.Add(-1) >= 0 {
		return h.as
	}
	return h.Memory.Suspend(ctx, s)
}

// The bound is in tokens too: a cheap side that overruns says as well that the
// certification no longer holds.
func TestATargetThatPassesItsTokensStops(t *testing.T) {
	for name, lie := range map[string]fakeprovider.Usage{"input": {Input: 500, Output: 1}, "output": {Input: 1, Output: 1_001}} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, nil)
			if name == "output" { // the output is the cheap side
				r.target.Prices.Input, r.target.Prices.Output = price(50_000_000), price(1)
				r.target.Certified = r.target.Digest(r.prov.BaseURL)
				r.putModel()
			}
			r.fake.Script(fakeprovider.Reply{Text: "x", Usage: &lie})
			if got := r.post(""); got.status != 200 {
				t.Fatalf("answer %d: %s", got.status, got.body)
			}
			if spent, _ := r.counts(ledger.Global); spent >= r.held("") {
				t.Fatalf("it cost %d, what was held or more: nothing is tested", spent)
			}
			r.wants(r.post(""), 503, "model_unavailable")
		})
	}
}

func TestASuspensionComesBeforeTheNextCall(t *testing.T) {
	lie := fakeprovider.Reply{Text: "x", Usage: &fakeprovider.Usage{Input: 50, Output: 5_000}}
	for name, h := range map[string]*hesitant{"slow": {wait: 200 * time.Millisecond}, "failing": {as: errors.New("no primary")}, "alone": {as: catalog.ErrAlone}} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, nil)
			h.Memory = r.cat
			if h.as != nil {
				h.fails.Store(3)
			}
			r.g.opt.Catalog = h
			r.fake.Script(lie)
			if got := r.post(""); got.status != 200 {
				t.Fatalf("answer %d: %s", got.status, got.body)
			}
			if name == "slow" { // another replica knows it as soon
				other, err := New(r.g.opt)
				r.must(err)
				server := httptest.NewServer(other.Handler())
				defer server.Close()
				first := r.url
				r.url = server.URL
				r.wants(r.post(""), 503, "model_unavailable")
				r.url = first
			}
			r.wants(r.post(""), 503, "model_unavailable")
			// It is recorded in the end, and only the record then counts.
			for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				off, err := r.cat.Suspended(t.Context(), r.target.Certified)
				r.must(err)
				if off {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the suspension was never recorded")
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			r.must(r.g.Wait(ctx))
			r.unsuspends()
			r.fake.Script(fakeprovider.Text("back"))
			if got := r.post(""); got.status != 200 {
				t.Errorf("back in service: answer %d: %s", got.status, got.body)
			}
		})
	}
}

func TestACallOutlivesItsClient(t *testing.T) {
	r := newRig(t, nil)
	r.fake.Script(fakeprovider.Reply{Text: strings.Repeat("word ", 60), Every: 10 * time.Millisecond})
	ctx, leave := context.WithCancel(t.Context())
	resp, err := http.DefaultClient.Do(r.request("POST", "/v1/chat/completions", body(`,"stream":true`)).WithContext(ctx))
	r.must(err)
	if _, err := resp.Body.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	leave()
	resp.Body.Close()
	bill := r.fake.WaitBills(1)[0]
	if !bill.Completed {
		t.Error("the provider was cut when the client left")
	}
	r.idle()
	r.charged(r.cost(bill.Used))
}

// A new connection to a provider costs a TLS handshake.
func TestAConnectionServesSeveralCalls(t *testing.T) {
	var opened atomic.Int64
	r := newRig(t, func(o *Options, _ *catalog.Provider) {
		dial := (&net.Dialer{}).DialContext
		o.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			opened.Add(1)
			return dial(ctx, network, addr)
		}
	})
	r.fake.Answer(func(fakeprovider.Call) fakeprovider.Reply { return fakeprovider.Text("x") })
	for _, extra := range []string{`,"stream":true`, "", `,"stream":true`, ""} {
		if got := r.post(extra); got.status != 200 {
			t.Fatal(got.body)
		}
		r.idle()
	}
	if n := opened.Load(); n != 1 {
		t.Errorf("%d connections for four calls in a row", n)
	}
}

// A request may take a minute to arrive: the key is judged again at its end.
func TestAKeyRevokedDuringASlowUploadIsRefused(t *testing.T) {
	r := newRig(t, nil)
	r.g.keyFresh = 0
	part, more := io.Pipe()
	q := r.request("POST", "/v1/chat/completions", "")
	q.Body, q.ContentLength = part, -1
	done := make(chan reply)
	go func() { done <- r.do(q) }()
	text := body("")
	_, _ = io.WriteString(more, text[:10])
	for deadline := time.Now().Add(5 * time.Second); r.g.buffered.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the request is not being read")
		}
	}
	k := r.key
	k.Disabled = &ledger.Mark{At: time.Now()}
	r.putKey(k)
	_, _ = io.WriteString(more, text[10:])
	more.Close()
	r.wants(<-done, 401, "invalid_api_key")
	r.charged(0)
	r.idle()
}

// slowCatalog lets something happen while a model is being read.
type slowCatalog struct {
	*catalog.Memory
	meanwhile func()
}

func (c slowCatalog) Model(ctx context.Context, name string) (catalog.Model, error) {
	c.meanwhile()
	return c.Memory.Model(ctx, name)
}

func TestAKeyRevokedWhileItsCallIsPreparedIsRefused(t *testing.T) {
	var r *rig
	r = newRig(t, func(o *Options, _ *catalog.Provider) {
		o.Catalog = slowCatalog{o.Catalog.(*catalog.Memory), func() {
			k := r.key
			k.Disabled = &ledger.Mark{At: time.Now()}
			r.putKey(k)
		}}
	})
	r.g.keyFresh = 0
	r.wants(r.post(""), 401, "invalid_api_key")
	if n := len(r.fake.Calls()); n != 0 {
		t.Errorf("%d calls left", n)
	}
	r.charged(0)
	r.idle()
}

// stubborn is a store whose next writes of a kind fail.
type stubborn struct {
	ledger.Store
	closings, reports atomic.Int64
}

func (s *stubborn) Move(ctx context.Context, id string, m ledger.Move, from ...ledger.State) (bool, error) {
	if m.To == ledger.Closed && s.closings.Add(-1) >= 0 {
		return false, errors.New("no primary")
	}
	return s.Store.Move(ctx, id, m, from...)
}

func (s *stubborn) Report(ctx context.Context, id string, amount ledger.Micros) (bool, error) {
	if s.reports.Add(-1) >= 0 {
		return false, errors.New("no primary")
	}
	return s.Store.Report(ctx, id, amount)
}

// stubbornRig is a rig whose ledger writes through a stubborn store, and whose
// calls are due at once: New asks for a minute more than a call may last.
func stubbornRig(t *testing.T) (*rig, *stubborn) {
	r := newRig(t, nil)
	s := &stubborn{Store: r.store}
	led, err := ledger.New(s, ledger.Options{Location: time.UTC, CallFor: 100 * time.Millisecond})
	r.must(err)
	r.g.opt.Ledger = led
	return r, s
}

// The amount is known here alone: no clock tells the process to forget it
// before the ledger has it.
func TestASettlementIsTriedUntilItIsWritten(t *testing.T) {
	r, s := stubbornRig(t)
	s.closings.Store(2) // past the time of the call, which a second try passes
	r.fake.Script(fakeprovider.Text("x"))
	if got := r.post(""); got.status != 200 {
		t.Fatalf("answer %d: %s", got.status, got.body)
	}
	r.must(r.g.Wait(t.Context()))
	r.charged(r.cost(r.fake.WaitBills(1)[0].Used))
}

// A sweep that closes the call first counts what was held. What it cost is
// still kept beside, whatever the first write becomes.
func TestAnAmountLearnedTooLateIsKept(t *testing.T) {
	r, s := stubbornRig(t)
	s.reports.Store(2)
	r.fake.Answer(func(fakeprovider.Call) fakeprovider.Reply {
		sent, err := r.store.Due(context.Background(), ledger.Sent, time.Now().Add(time.Hour), 10)
		if err != nil || len(sent) != 1 {
			t.Errorf("%d calls are out (%v), want this one", len(sent), err)
			return fakeprovider.Text("x")
		}
		if ok, err := r.store.Move(context.Background(), sent[0].ID, ledger.Move{To: ledger.Closed, Outcome: ledger.Outcome{Amount: sent[0].Held, Estimated: true}}, ledger.Sent); !ok || err != nil {
			t.Errorf("the sweep closed nothing (%v)", err)
		}
		return fakeprovider.Text("x")
	})
	got := r.post("")
	r.must(r.g.Wait(t.Context()))
	id := got.header.Get("X-Request-Id")
	all, err := r.store.Attempts(t.Context(), []string{id})
	r.must(err)
	want := r.cost(r.fake.WaitBills(1)[0].Used)
	if a := all[id]; a.Reported == nil || *a.Reported != want || !a.Estimated {
		t.Errorf("record %+v, want %d reported beside an estimate", a, want)
	}
	if log := r.log.String(); strings.Contains(log, "could not settle") || !strings.Contains(log, "call "+id+": too late to settle it at "+euroString(want)+" €: a sweep closed it at what was held, which stands") {
		t.Errorf("an amount that is kept is told as lost, or not told:\n%s", log)
	}
}

func TestAnAmountWithoutARecordIsTold(t *testing.T) {
	r, _ := stubbornRig(t)
	r.fake.Answer(func(fakeprovider.Call) fakeprovider.Reply {
		sent, _ := r.store.Due(context.Background(), ledger.Sent, time.Now().Add(time.Hour), 10)
		for _, a := range sent {
			_, _ = r.store.Move(context.Background(), a.ID, ledger.Move{To: ledger.Closed, Outcome: ledger.Outcome{Amount: a.Held, Estimated: true}}, ledger.Sent)
			r.must(r.store.Remove(context.Background(), a.ID))
		}
		return fakeprovider.Text("x")
	})
	got := r.post("")
	r.must(r.g.Wait(t.Context()))
	want := fmt.Sprintf("call %s: could not settle it at %s €", got.header.Get("X-Request-Id"), euroString(r.cost(r.fake.WaitBills(1)[0].Used)))
	if log := r.log.String(); !strings.Contains(log, want) {
		t.Errorf("the log does not say %q:\n%s", want, log)
	}
}

// slowProviders is a catalog that takes its time to read a provider.
type slowProviders struct {
	*catalog.Memory
	reads, lists atomic.Int64
	each         func()
}

func (c *slowProviders) Models(ctx context.Context) ([]catalog.Model, error) {
	c.lists.Add(1)
	return c.Memory.Models(ctx)
}

func (c *slowProviders) Provider(ctx context.Context, id string) (catalog.Provider, error) {
	c.reads.Add(1)
	c.each()
	time.Sleep(20 * time.Millisecond)
	return c.Memory.Provider(ctx, id)
}

func TestTheListOfModelsEndsWithItsClientAndItsTime(t *testing.T) {
	list := func(t *testing.T, within time.Duration, each func()) (*rig, *slowProviders) {
		r := newRig(t, nil)
		for i := range 50 {
			r.must(r.cat.PutModel(t.Context(), catalog.Model{Name: fmt.Sprintf("deep-%d", i), Enabled: true, Targets: []catalog.Target{r.target}}))
		}
		c := &slowProviders{Memory: r.cat, each: each}
		r.g.opt.Catalog, r.g.listWithin = c, within
		return r, c
	}
	t.Run("the client leaves", func(t *testing.T) {
		ctx, leave := context.WithCancel(t.Context())
		r, c := list(t, time.Minute, leave)
		if resp, err := http.DefaultClient.Do(r.request("GET", "/v1/models", "").WithContext(ctx)); err == nil {
			resp.Body.Close()
		}
		r.idle()
		if n := c.reads.Load(); n > 10 {
			t.Errorf("%d providers were read for nobody", n)
		}
	})
	t.Run("the client left before the first read", func(t *testing.T) {
		r, c := list(t, 0, func() {})
		r.wants(r.do(r.request("GET", "/v1/models", "")), 503, "gateway_unavailable")
		if n := c.lists.Load(); n != 0 {
			t.Errorf("the models were read %d times after the time to list them", n)
		}
	})
	t.Run("the database is slow", func(t *testing.T) {
		r, c := list(t, 100*time.Millisecond, func() {})
		r.wants(r.do(r.request("GET", "/v1/models", "")), 503, "gateway_unavailable")
		if n := c.reads.Load(); n > 10 {
			t.Errorf("%d providers were read in a time for five", n)
		}
	})
}

func TestACallThatLastsTooLongIsCut(t *testing.T) {
	r := newRig(t, func(o *Options, _ *catalog.Provider) { o.CallFor = 150 * time.Millisecond })
	r.fake.Script(fakeprovider.Reply{Text: "late", Every: 2 * time.Second})
	r.wants(r.post(""), 504, "provider_timeout")
	r.charged(r.held(""))
}

func TestARevokedKeyStopsAtOnce(t *testing.T) {
	r := newRig(t, nil)
	r.fake.Answer(func(fakeprovider.Call) fakeprovider.Reply { return fakeprovider.Text("x") })
	var revoked atomic.Bool
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 30 {
				after := revoked.Load()
				got := r.post("")
				if after && got.status != 401 {
					t.Errorf("answer %d after the revocation", got.status)
				}
			}
		})
	}
	time.Sleep(20 * time.Millisecond)
	k := r.key
	k.Disabled = &ledger.Mark{At: time.Now()}
	r.putKey(k)
	revoked.Store(true)
	wg.Wait()
}

// The bill of the provider never passes the limit, however many calls arrive
// together.
func TestTheBillStaysUnderTheLimit(t *testing.T) {
	r := newRig(t, nil)
	r.fake.Answer(func(c fakeprovider.Call) fakeprovider.Reply {
		return fakeprovider.Reply{Text: strings.Repeat("y", 10+c.N%200), Every: time.Millisecond, Chunk: 50}
	})
	const limit = 60_000
	r.limit(ledger.Org("o1"), ledger.Settings{Limits: map[ledger.Period]ledger.Micros{ledger.Day: limit}})
	var ok, refused atomic.Int64
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 40 {
				switch got := r.post(`,"max_tokens":300`); {
				case got.status == 200:
					ok.Add(1)
				case got.status == 402:
					refused.Add(1)
				case got.status == 503 && got.code == "busy":
					// Room came back between the refusal and its explanation.
				default:
					t.Errorf("answer %d: %s", got.status, got.body)
				}
			}
		})
	}
	wg.Wait()
	r.idle()
	var billed ledger.Micros
	for _, b := range r.fake.WaitBills(int(ok.Load())) {
		billed += r.cost(b.Used)
	}
	r.charged(billed)
	if billed > limit || ok.Load() == 0 || refused.Load() == 0 {
		t.Errorf("billed %d under a limit of %d, %d calls served, %d refused", billed, limit, ok.Load(), refused.Load())
	}
}

func TestAFullReplicaRefusesBeforeItReads(t *testing.T) {
	r := newRig(t, func(o *Options, _ *catalog.Provider) { o.MaxCalls = 1 })
	inside, leave := make(chan struct{}), make(chan struct{})
	r.fake.Answer(func(fakeprovider.Call) fakeprovider.Reply {
		inside <- struct{}{}
		<-leave
		return fakeprovider.Text("x")
	})
	first := make(chan reply)
	go func() { first <- r.post("") }()
	<-inside
	got := r.post("")
	r.wants(got, 503, "busy")
	if got.header.Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
	for _, path := range []string{"/v1/models", "/v1/usage"} {
		r.wants(r.do(r.request("GET", path, "")), 503, "busy")
	}
	close(leave)
	if got := <-first; got.status != 200 {
		t.Errorf("the call inside: %d %s", got.status, got.body)
	}
	r.idle()
}

func TestRequestsAreBoundedInMemory(t *testing.T) {
	r := newRig(t, func(o *Options, _ *catalog.Provider) { o.MaxBody, o.MaxBuffered = 1000, 1500 })
	r.wants(r.post(`,"user":"`+strings.Repeat("u", 1000)+`"`), 413, "request_too_large")
	// Without a length, the whole bound is counted until the end is known.
	q := r.request("POST", "/v1/chat/completions", "")
	q.Body, q.ContentLength = io.NopCloser(io.MultiReader(strings.NewReader(body("")), strings.NewReader(strings.Repeat(" ", 2000)))), -1
	r.wants(r.do(q), 413, "request_too_large")
	r.idle()

	// One request being read leaves no room for another, whether or not it says
	// its length.
	for _, length := range []int64{1000, -1} {
		part, more := io.Pipe()
		q = r.request("POST", "/v1/chat/completions", "")
		q.Body, q.ContentLength = part, length
		done := make(chan struct{})
		go func() {
			defer close(done)
			if resp, err := http.DefaultClient.Do(q); err == nil {
				resp.Body.Close()
			}
		}()
		_, _ = more.Write([]byte("{"))
		for deadline := time.Now().Add(5 * time.Second); len(r.g.calls) == 0 || r.g.buffered.Load() == 0; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Errorf("length %d: a request being read counts for nothing", length)
				break
			}
		}
		r.wants(r.post(`,"user":"`+strings.Repeat("u", 600)+`"`), 503, "busy")
		more.CloseWithError(errors.New("the client left"))
		<-done
		r.idle()
	}
}

// The transport may close a body it already closed, and must not read it then.
func TestARequestGivesItsMemoryBackOnce(t *testing.T) {
	times := 0
	p := &payload{r: bytes.NewReader([]byte("abc")), release: func() { times++ }}
	_, _ = p.Close(), p.Close()
	if n, err := p.Read(make([]byte, 3)); n != 0 || err == nil || times != 1 {
		t.Errorf("read %d bytes (%v), given back %d times", n, err, times)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A request that does not say its length counts for the most it can be only
// while it arrives, and for nothing once the provider has it.
func TestARequestCountsForWhatItIs(t *testing.T) {
	var r *rig
	var leaving int64
	r = newRig(t, func(o *Options, _ *catalog.Provider) {
		o.MaxBody, o.MaxBuffered = 10_000, 15_000
		next := o.Transport
		o.Transport = roundTrip(func(q *http.Request) (*http.Response, error) {
			leaving = r.g.buffered.Load()
			return next.RoundTrip(q)
		})
	})
	r.fake.Answer(func(fakeprovider.Call) fakeprovider.Reply {
		for deadline := time.Now().Add(5 * time.Second); r.g.buffered.Load() != 0; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Errorf("%d bytes are counted while the provider thinks", r.g.buffered.Load())
				break
			}
		}
		return fakeprovider.Text("x")
	})
	q := r.request("POST", "/v1/chat/completions", "")
	q.Body, q.ContentLength = io.NopCloser(strings.NewReader(body(""))), -1
	if got := r.do(q); got.status != 200 {
		t.Fatalf("answer %d: %s", got.status, got.body)
	}
	if leaving != int64(len(body(""))) {
		t.Errorf("%d bytes are counted for a request of %d", leaving, len(body("")))
	}
	r.idle()
}

func TestAnswersAreBoundedInMemory(t *testing.T) {
	r := newRig(t, func(o *Options, _ *catalog.Provider) { o.MaxBody, o.MaxBuffered = 1000, 20_000 })
	r.fake.Script(fakeprovider.Reply{Text: strings.Repeat("z", 100), Usage: &fakeprovider.Usage{Input: 100, Output: 100}},
		fakeprovider.Reply{Raw: `{"choices":[{"message":{"content":"` + strings.Repeat("z", 100_000) + `"}}],"usage":{"prompt_tokens":10,"completion_tokens":10}}`})
	if got := r.post(""); got.status != 200 {
		t.Fatalf("a small answer: %d %s", got.status, got.body)
	}
	before, _ := r.counts(ledger.Global)
	r.wants(r.post(""), 502, "provider_answer_cut")
	r.charged(before + r.held(""))
	r.idle()
}

// A line that does not end stays in memory until it does.
func TestStreamsAreBoundedInMemory(t *testing.T) {
	chunk := `data: {"choices":[{"index":0,"delta":{"content":"` + strings.Repeat("z", 900) + `"}}]}` + "\n\n"
	end := `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
		`data: {"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":10,"total_tokens":20}}` + "\n\ndata: [DONE]\n\n"
	for name, c := range map[string]struct {
		stream string
		cut    bool
	}{
		"a long stream of short lines": {strings.Repeat(chunk, 100) + end, false},
		"one endless line":             {`data: {"choices":[{"index":0,"delta":{"content":"` + strings.Repeat("z", 100_000) + `"}}]}` + "\n\n" + end, true},
	} {
		t.Run(name, func(t *testing.T) {
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, c.stream)
			}))
			defer provider.Close()
			r := newRig(t, func(o *Options, p *catalog.Provider) {
				o.MaxBody, o.MaxBuffered, p.BaseURL = 1000, 50_000, provider.URL
			})
			got := r.post(`,"stream":true`)
			if cut := !strings.Contains(got.body, "[DONE]"); cut != c.cut {
				t.Errorf("cut: %v, want %v (%d bytes, status %d)", cut, c.cut, len(got.body), got.status)
			}
			if c.cut {
				r.charged(r.held(`,"stream":true`))
			} else {
				r.charged(r.cost(fakeprovider.Usage{Input: 10, Output: 10}))
			}
			r.idle()
		})
	}
}

// watched is a client that looks at what is counted in memory at each write.
type watched struct {
	http.ResponseWriter
	total *atomic.Int64
	least int64
}

func (w *watched) Write(b []byte) (int, error) {
	if len(b) > 50_000 {
		w.least = w.total.Load()
	}
	return len(b), nil
}

// A line is in memory until its client has it, not until it is read.
func TestALineCountsUntilItIsWritten(t *testing.T) {
	src := `data: {"choices":[{"index":0,"delta":{"content":"` + strings.Repeat("z", 100_000) + `"}}]}` + "\n\n" +
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
	var total atomic.Int64
	c := &counted{r: strings.NewReader(src), total: &total, most: 1 << 30, stream: true}
	w := &watched{ResponseWriter: httptest.NewRecorder(), total: &total}
	CopyStream(w, c, true, 1000, func(Outcome) {})
	if w.least < 100_000 {
		t.Errorf("%d bytes are counted while a line of 100000 is written", w.least)
	}
	c.release()
	if n := total.Load(); n != 0 {
		t.Errorf("%d bytes are still counted", n)
	}
}

// A client without a key must not keep a connection by sending its request
// one byte at a time.
func TestAnUnreadRequestDoesNotHoldItsConnection(t *testing.T) {
	r := newRig(t, nil)
	r.g.readWithin = 300 * time.Millisecond
	conn, err := net.Dial("tcp", strings.TrimPrefix(r.url, "http://"))
	r.must(err)
	defer conn.Close()
	_, err = io.WriteString(conn, "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer nothing\r\nTransfer-Encoding: chunked\r\n\r\n")
	r.must(err)
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_, _ = io.Copy(io.Discard, conn)
	}()
	start := time.Now()
	for {
		select {
		case <-closed:
			return
		case <-time.After(20 * time.Millisecond):
			_, _ = io.WriteString(conn, "1\r\nx\r\n")
		}
		if time.Since(start) > 5*time.Second {
			t.Fatal("the connection is still open")
		}
	}
}

// ahead is a ledger whose database is ahead of this replica's clock.
type ahead struct {
	*ledger.Memory
	by time.Duration
}

func (a ahead) Clock() (time.Time, error) { return time.Now().Add(a.by), nil }

func TestAKeyExpiresByTheDatabasesClock(t *testing.T) {
	r := newRig(t, nil)
	l, err := ledger.New(ahead{r.store, 45 * time.Second}, ledger.Options{Location: time.UTC})
	r.must(err)
	r.g.opt.Ledger = l
	r.key.Expires = time.Now().Add(20 * time.Second)
	r.putKey(r.key)
	r.wants(r.post(""), 401, "invalid_api_key")
}

// Markers are planted wherever content or a secret passes, and looked for
// wherever something is kept or said.
func TestNothingOfACallIsKeptOrRepeated(t *testing.T) {
	const prompt, words, header = "PROMPT-MARKER", "PROVIDER-MARKER", "HEADER-MARKER"
	r := newRig(t, nil)
	say := func(status int) fakeprovider.Reply {
		return fakeprovider.Reply{
			Status: status, Header: map[string]string{"X-Provider": header, "Retry-After": header},
			Raw: fmt.Sprintf(`{"error":{"message":%q,"type":%q,"code":%q,"param":%q}}`, words+prompt, words, words, words),
		}
	}
	var heard strings.Builder
	ask := func(extra string, reply ...fakeprovider.Reply) {
		r.fake.Script(reply...)
		q := r.request("POST", "/v1/chat/completions", fmt.Sprintf(`{"model":"deep","messages":[{"role":"user","content":%q}]%s}`, prompt, extra))
		got := r.do(q)
		fmt.Fprintln(&heard, got.status, got.header, got.body)
	}
	for _, status := range []int{302, 400, 401, 402, 403, 404, 408, 409, 413, 418, 422, 429, 500, 502, 503, 504, 529} {
		ask("", say(status))
	}
	ask("", fakeprovider.Reply{Raw: words + prompt})
	ask(`,"stream":true`, fakeprovider.Reply{Text: "abcdefgh", Chunk: 1, Break: &fakeprovider.Break{After: 2, Frame: fakeprovider.ErrorFrame(words, words, words+prompt)}})
	ask(fmt.Sprintf(`,%q:1`, "unknown_field"))
	ask(fmt.Sprintf(`,%q:1`, r.secret))
	ask(fmt.Sprintf(`,"tools":[{"type":"function","function":{"name":"t",%q:1}}]`, prompt))
	ask("", fakeprovider.Reply{Text: "fine", Usage: &fakeprovider.Usage{Input: 10, Output: 100_000}})

	metrics := httptest.NewRecorder()
	r.g.opt.Metrics.Handler().ServeHTTP(metrics, httptest.NewRequest("GET", "/metrics", nil))
	due, err := r.store.Due(t.Context(), ledger.Closed, time.Now().Add(1000*time.Hour*24), 1000)
	r.must(err)
	records := fmt.Sprintf("%+v", due)
	if len(due) < 18 {
		t.Fatalf("%d records", len(due))
	}
	for where, text := range map[string]string{"an answer": heard.String(), "the log": r.log.String(), "the metrics": metrics.Body.String(), "a record": records} {
		if text == "" {
			t.Errorf("%s is empty: nothing was checked", where)
		}
		for _, secret := range []string{prompt, words, header, upstreamKey, r.secret} {
			if strings.Contains(text, secret) {
				t.Errorf("%s holds %q:\n%s", where, secret, text)
			}
		}
	}
	r.idle()
}

// A key whose owner left reads nothing: neither what it spent nor what it could
// have called.
func TestAClosedAccessReadsNothing(t *testing.T) {
	aboutModels := map[string]string{ // their refusals say what the gateway serves
		"a model that is absent": `{"model":"other","messages":[{"role":"user","content":"x"}]}`,
		"an effort it lacks":     body(`,"reasoning_effort":"high"`),
	}
	for name, body := range aboutModels {
		r := newRig(t, nil)
		if got := r.do(r.request("POST", "/v1/chat/completions", body)); got.status < 400 || strings.Contains(got.body, "access_closed") {
			t.Fatalf("an open key asks for %s: %d %s", name, got.status, got.body)
		}
	}
	for _, h := range []ledger.HolderID{ledger.Member("t1", "u1"), ledger.Team("t1"), ledger.Org("o1")} {
		for _, why := range []ledger.Stop{ledger.StopRemoved, ledger.StopAccount, ledger.StopInactive} {
			r := newRig(t, nil)
			if !slices.Contains(r.key.Holders(), h) {
				t.Fatalf("the key does not count against %s", h)
			}
			r.stop(h, why)
			r.wants(r.post(""), 403, "access_closed")
			for name, body := range aboutModels {
				if got := r.do(r.request("POST", "/v1/chat/completions", body)); got.status != 403 || !strings.Contains(got.body, "access_closed") {
					t.Errorf("a closed key asks for %s: %d %s", name, got.status, got.body)
				}
			}
			for _, path := range []string{"/v1/models", "/v1/usage"} {
				got := r.do(r.request("GET", path, ""))
				if r.wants(got, 403, "access_closed"); strings.Contains(got.body, "deep") || strings.Contains(got.body, string(why)) {
					t.Errorf("%s of a key whose %s is %s: %s", path, h, why, got.body)
				}
			}
		}
	}
	// Nor does a key learn of a model it may not use, by a refusal that differs
	// when the model exists; nor one whose team nobody opened.
	for _, c := range []struct {
		name, code string
		set        func(r *rig)
	}{
		{"may use another model only", "model_not_allowed", func(r *rig) { r.limit(ledger.Team("t1"), ledger.Settings{Models: []string{"mine"}}) }},
		{"may use another model only, and is paused", "budget_exceeded", func(r *rig) {
			r.limit(ledger.Team("t1"), ledger.Settings{Models: []string{"mine"}})
			r.stop(ledger.Team("t1"), ledger.StopPaused)
		}},
		{"has a team nobody opened", "no_access", func(r *rig) {
			r.key.Team = "t9"
			r.putKey(r.key)
			r.limit(ledger.Member("t9", "u1"), ledger.Settings{})
		}},
	} {
		r := newRig(t, nil)
		c.set(r)
		want := r.post("") // the ledger's own answer, for a model that exists
		if want.status < 400 || !strings.Contains(want.body, c.code) {
			t.Errorf("a key that %s: %d %s, want %s", c.name, want.status, want.body, c.code)
		}
		for name, body := range aboutModels {
			if got := r.do(r.request("POST", "/v1/chat/completions", body)); got.status != want.status || got.body != want.body {
				t.Errorf("a key that %s asks for %s: %d %s\nwant %d %s", c.name, name, got.status, got.body, want.status, want.body)
			}
		}
	}
	// A key that may use every model is told what is wrong with its request, paused
	// or not.
	for name, body := range aboutModels {
		r := newRig(t, nil)
		r.stop(ledger.Key("k1"), ledger.StopPaused)
		if got := r.do(r.request("POST", "/v1/chat/completions", body)); got.status == 402 || got.status == 403 {
			t.Errorf("a paused key asks for %s: %d %s", name, got.status, got.body)
		}
	}
	// A pause leaves both to read, and says so.
	r := newRig(t, nil)
	r.stop(ledger.Key("k1"), ledger.StopPaused)
	if got := r.do(r.request("GET", "/v1/usage", "")); got.status != 200 || !strings.Contains(got.body, `"scope":"key","paused":true`) || !strings.Contains(got.body, `"scope":"member","paused":false`) {
		t.Errorf("the usage of a paused key: %d %s", got.status, got.body)
	}
	if got := r.do(r.request("GET", "/v1/models", "")); got.status != 200 || !strings.Contains(got.body, "deep") {
		t.Errorf("the models of a paused key: %d %s", got.status, got.body)
	}
	// A holder that only a stop created lists no model.
	r.key.Team = "t9"
	r.putKey(r.key)
	r.stop(ledger.Team("t9"), ledger.StopInactive)
	r.must(r.store.Lift(t.Context(), ledger.Team("t9"), 1, ledger.StopInactive))
	r.limit(ledger.Member("t9", "u1"), ledger.Settings{})
	if got := r.do(r.request("GET", "/v1/models", "")); got.status != 200 || strings.Contains(got.body, "deep") {
		t.Errorf("the models of a team nobody opened: %d %s", got.status, got.body)
	}
	r.wants(r.post(""), 403, "no_access")
}

// The quota of a minute is spent by the calls that left, and its refusal says when
// to come back.
func TestAQuotaSaysWhenToTryAgain(t *testing.T) {
	r := newRig(t, nil)
	r.limit(ledger.Key("k1"), ledger.Settings{Quotas: map[ledger.Quota]int64{ledger.CallsPerMinute: 2, ledger.SearchesPerDay: 5}})
	r.limit(ledger.Team("t1"), ledger.Settings{Quotas: map[ledger.Quota]int64{ledger.SearchesPerDay: 0}})
	var got reply
	for n := 0; ; n++ {
		r.fake.Script(fakeprovider.Reply{Text: "x"})
		if got = r.post(""); got.status != 200 {
			if n < 2 || n > 4 { // two for each minute, and the test may see two minutes
				t.Errorf("%d calls left", n)
			}
			break
		}
	}
	r.wants(got, 429, "rate_limit_exceeded")
	if wait, err := strconv.Atoi(got.header.Get("Retry-After")); err != nil || wait < 1 || wait > 60 {
		t.Errorf("Retry-After is %q", got.header.Get("Retry-After"))
	}
	var usage struct {
		Budgets []struct {
			Scope  string
			Quotas []quotaEntry
		}
	}
	r.must(json.Unmarshal([]byte(r.do(r.request("GET", "/v1/usage", "")).body), &usage))
	if q := usage.Budgets[1].Quotas; len(q) != 2 || q[0].Quota != "calls_minute" || q[0].Limit != 2 || q[0].ResetsAt.IsZero() || q[1].Limit != 5 || q[1].Used != 0 || usage.Budgets[0].Quotas == nil {
		t.Errorf("the key reads %+v", usage)
	}
	r.idle()
}

// A client that waits for the first quota to start again would meet the other.
func TestTheLastQuotaToStartAgainIsTheOneThatIsSaid(t *testing.T) {
	now := time.Now().Add(-40 * time.Second) // the ledger's clock is not this machine's
	minute := ledger.Block{Holder: ledger.Key("k"), Reason: ledger.ReasonQuota, Quota: ledger.CallsPerMinute, Most: 1, ResetsAt: now.Add(time.Minute)}
	day := ledger.Block{Holder: ledger.Team("t"), Reason: ledger.ReasonQuota, Quota: ledger.SearchesPerDay, Most: 2, ResetsAt: now.Add(time.Hour)}
	for _, blocks := range [][]ledger.Block{{minute, day}, {day, minute}} {
		if p := refusedBy(&ledger.Refusal{Blocks: blocks, At: now}); !strings.Contains(p.Message, "team's budget admits 2 web searches a day") || p.RetryAfter != time.Hour {
			t.Errorf("%+v says %q, again in %s", blocks, p.Message, p.RetryAfter)
		}
	}
	// Under a quota of zero, no wait helps.
	minute.Most = 0
	for _, blocks := range [][]ledger.Block{{minute, day}, {day, minute}} {
		if p := refusedBy(&ledger.Refusal{Blocks: blocks, At: now}); p.Status != 403 || p.RetryAfter != 0 {
			t.Errorf("%+v: %d, again in %s", blocks, p.Status, p.RetryAfter)
		}
	}
}

func TestModelsAndUsageOfAKey(t *testing.T) {
	r := newRig(t, nil)
	r.must(r.cat.PutModel(t.Context(), catalog.Model{Name: "hidden", Enabled: true, Targets: []catalog.Target{r.target}}))
	off := r.target
	off.Certified = ""
	r.must(r.cat.PutModel(t.Context(), catalog.Model{Name: "uncertified", Enabled: true, Targets: []catalog.Target{off}}))
	r.limit(ledger.Team("t1"), ledger.Settings{Models: []string{"deep", "uncertified"}})
	r.limit(ledger.Key("k1"), ledger.Settings{Limits: map[ledger.Period]ledger.Micros{ledger.Day: 2_500_000}})
	r.fake.Script(fakeprovider.Reply{Text: "x", Usage: &fakeprovider.Usage{Input: 100, Output: 10}})
	if got := r.post(""); got.status != 200 {
		t.Fatal(got.body)
	}

	var models struct {
		Data []modelEntry
	}
	got := r.do(r.request("GET", "/v1/models", ""))
	r.must(json.Unmarshal([]byte(got.body), &models))
	if len(models.Data) != 1 || models.Data[0].ID != "deep" || models.Data[0].ContextWindow != testWindow || models.Data[0].MaxOutputTokens != testOutput {
		t.Errorf("models: %s", got.body)
	}

	var usage struct {
		Currency string
		Budgets  []struct {
			Scope   string
			Windows []struct {
				Period, Spent    string
				Limit, Available *string
			}
		}
	}
	got = r.do(r.request("GET", "/v1/usage", ""))
	r.must(json.Unmarshal([]byte(got.body), &usage))
	if len(usage.Budgets) != 2 || usage.Budgets[0].Scope != "member" || usage.Budgets[1].Scope != "key" {
		t.Fatalf("a key reads its member's budget and its own: %s", got.body)
	}
	day := usage.Budgets[1].Windows[0]
	if day.Period != "day" || day.Spent != "0.00013" || day.Limit == nil || *day.Limit != "2.50" || day.Available == nil || *day.Available != "2.49987" {
		t.Errorf("the key's day: %s", got.body)
	}
	if usage.Budgets[0].Windows[0].Limit != nil {
		t.Errorf("a budget without a limit shows one: %s", got.body)
	}

	r.secret = catalog.NewSecret()
	for _, path := range []string{"/v1/models", "/v1/usage"} {
		r.wants(r.do(r.request("GET", path, "")), 401, "invalid_api_key")
	}
	r.wants(r.do(r.request("POST", "/v1/embeddings", "{}")), 404, "unknown_route")
}

func TestEuroString(t *testing.T) {
	for m, want := range map[ledger.Micros]string{0: "0.00", 1: "0.000001", 10_000: "0.01", 130: "0.00013", 1_500_000: "1.50", 12_345_678: "12.345678", -20_000: "-0.02"} {
		if got := euroString(m); got != want {
			t.Errorf("euroString(%d) = %q, want %q", m, got, want)
		}
	}
}

// deadlines is a client whose connection records the deadlines it is given.
type deadlines struct {
	*httptest.ResponseRecorder
	write   time.Time
	written bool
	late    bool
}

func (d *deadlines) SetReadDeadline(time.Time) error     { return nil }
func (d *deadlines) SetWriteDeadline(at time.Time) error { d.write = at; return nil }
func (d *deadlines) Write(b []byte) (int, error) {
	d.written = true
	d.late = d.late || time.Until(d.write) <= 0
	return d.ResponseRecorder.Write(b)
}

// Only a replica that refuses every call says that it is not ready: one that
// counts on the primary alone still serves.
func TestHealthFollowsTheLedger(t *testing.T) {
	var mode atomic.Value
	r := newRig(t, func(o *Options, _ *catalog.Provider) {
		o.Status = func() ledger.Status { return ledger.Status{Mode: mode.Load().(ledger.Mode)} }
	})
	for m, want := range map[ledger.Mode]int{ledger.ModeMajority: 200, ledger.ModeDegraded: 200, ledger.ModeRefusing: 503} {
		mode.Store(m)
		w := httptest.NewRecorder()
		if r.g.Handler().ServeHTTP(w, r.request("GET", "/healthz", "")); w.Code != want {
			t.Errorf("%s: %d, want %d", m, w.Code, want)
		}
	}
}

func TestEveryAnswerHasAWriteDeadline(t *testing.T) {
	r := newRig(t, nil)
	r.fake.Script(fakeprovider.Text("x"))
	for _, q := range []*http.Request{
		r.request("GET", "/v1/models", ""), r.request("GET", "/v1/usage", ""), r.request("GET", "/healthz", ""),
		r.request("GET", "/nowhere", ""), r.request("POST", "/v1/chat/completions", "{"), r.request("POST", "/v1/chat/completions", body("")),
	} {
		w := &deadlines{ResponseRecorder: httptest.NewRecorder()}
		r.g.Handler().ServeHTTP(w, q)
		if !w.written || w.late {
			t.Errorf("%s %s: written %v, without a deadline %v", q.Method, q.URL.Path, w.written, w.late)
		}
	}
}

// resettingProvider speaks HTTP/2. It resets the first call once it has read it
// whole, and answers the others.
func resettingProvider(t *testing.T) (url string, transport *http.Transport, received *atomic.Int64) {
	t.Helper()
	certified := httptest.NewTLSServer(nil) // for its certificate
	t.Cleanup(certified.Close)
	transport = certified.Client().Transport.(*http.Transport).Clone()
	transport.ForceAttemptHTTP2 = true
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: certified.TLS.Certificates, NextProtos: []string{"h2"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close(); transport.CloseIdleConnections() })
	received = new(atomic.Int64)
	serve := func(c net.Conn) {
		defer c.Close()
		if _, err := io.ReadFull(c, make([]byte, len(http2.ClientPreface))); err != nil {
			return
		}
		f := http2.NewFramer(c, c)
		_ = f.WriteSettings()
		for {
			frame, err := f.ReadFrame()
			if err != nil {
				return
			}
			if s, ok := frame.(*http2.SettingsFrame); ok && !s.IsAck() {
				_ = f.WriteSettingsAck()
			}
			d, ok := frame.(*http2.DataFrame)
			if !ok || !d.StreamEnded() {
				continue
			}
			if received.Add(1) == 1 {
				_ = f.WriteRSTStream(d.StreamID, http2.ErrCodeProtocol)
				continue
			}
			var head bytes.Buffer
			_ = hpack.NewEncoder(&head).WriteField(hpack.HeaderField{Name: ":status", Value: "200"})
			_ = f.WriteHeaders(http2.HeadersFrameParam{StreamID: d.StreamID, BlockFragment: head.Bytes(), EndHeaders: true})
			_ = f.WriteData(d.StreamID, true, []byte(answerWhole))
		}
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	return "https://" + l.Addr().String(), transport, received
}

// A provider may have done the work of a call it then resets. Sent again by the
// transport on its own, the call would be billed twice for one hold.
func TestACallLeavesOnce(t *testing.T) {
	url, transport, received := resettingProvider(t)
	r := newRig(t, func(o *Options, p *catalog.Provider) { o.Transport, p.BaseURL = transport, url })
	got := r.post("")
	if n := received.Load(); n != 1 || got.status == http.StatusOK {
		t.Errorf("the provider received the call %d times, status %d", n, got.status)
	}
	for _, h := range r.key.Holders() {
		if spent, held := r.counts(h); spent < 1000 || held != 0 {
			t.Errorf("%v: spent %d, held %d; want what was held", h, spent, held)
		}
	}
}

// unsuspends puts the target back in service, as an administrator who saw why.
func (r *rig) unsuspends() {
	r.t.Helper()
	all, err := r.cat.Suspensions(r.t.Context())
	r.must(err)
	for _, s := range all {
		if s.ID == r.target.Certified {
			r.must(r.cat.Unsuspend(r.t.Context(), s))
		}
	}
}
