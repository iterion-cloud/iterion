package catalog

import (
	"errors"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/secure/seal"
)

var now = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

func price(v ledger.Micros) *ledger.Micros { return &v }

func aProvider() Provider {
	return Provider{ID: "scaleway", Name: "Scaleway – Paris", BaseURL: "https://api.example.com/v1", Sealed: []byte{1}, Last4: "wxyz", Enabled: true, Orgs: []string{"org-1", "org-2"}}
}

func aTarget() Target {
	return Target{
		Provider: "scaleway", Upstream: "qwen/qwen3:235b", Window: 1000, MaxOutput: 999, Output: MaxTokens,
		Efforts: []string{"low", "high"}, Images: ImagesInWindow, Allowance: Allowance{Base: 10, PerItem: 5},
		Prices: Prices{Input: price(1), Cached: price(0), Output: price(MaxPrice)},
	}
}

func aModel() Model {
	return Model{Name: "qwen/small:free", Enabled: true, Targets: []Target{aTarget()}}
}

func aKey(id string, secrets ...string) Key {
	k := Key{ID: id, Name: "Éditeur de Zoé", Last4: "abcd", Org: "org-1", Team: "team-1", Member: "user-1", Created: now}
	for _, s := range secrets {
		k.Digests = append(k.Digests, Digest{Sum: digest(s)})
	}
	return k
}

// refusals runs each change on a valid entry and wants an error that names the
// field, given as the case's name up to a '/'.
func refusals[T interface{ Validate() error }](t *testing.T, valid func() T, changes map[string]func(*T)) {
	t.Helper()
	if err := valid().Validate(); err != nil {
		t.Fatalf("the valid entry: %v", err)
	}
	for name, change := range changes {
		v := valid()
		change(&v)
		field, _, _ := strings.Cut(name, "/")
		if err := v.Validate(); err == nil || !strings.HasPrefix(err.Error(), "catalog: "+field) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestProviderValidate(t *testing.T) {
	at := func(url string) func(*Provider) { return func(p *Provider) { p.BaseURL = url } }
	refusals(t, aProvider, map[string]func(*Provider){
		"provider id/empty":           func(p *Provider) { p.ID = "" },
		"provider id/colon":           func(p *Provider) { p.ID = "a:b" },
		"provider name/control":       func(p *Provider) { p.Name = "a\nb" },
		"provider name/long":          func(p *Provider) { p.Name = strings.Repeat("a", 129) },
		"provider name/not UTF-8":     func(p *Provider) { p.Name = "\xff" },
		"provider sealed":             func(p *Provider) { p.Sealed = nil },
		"provider last4":              func(p *Provider) { p.Last4 = "vwxyz" },
		"provider orgs/shape":         func(p *Provider) { p.Orgs = []string{"a/b"} },
		"provider orgs/twice":         func(p *Provider) { p.Orgs = []string{"a", "a"} },
		"provider base_url/empty":     at(""),
		"provider base_url/no host":   at("https:///v1"),
		"provider base_url/opaque":    at("https:api.example.com"),
		"provider base_url/scheme":    at("ftp://api.example.com"),
		"provider base_url/user":      at("https://user@api.example.com"),
		"provider base_url/query":     at("https://api.example.com/v1?"),
		"provider base_url/fragment":  at("https://api.example.com/v1#"),
		"provider base_url/dots":      at("https://api.example.com/a/../v1"),
		"provider base_url/slashes":   at("https://api.example.com//v1"),
		"provider base_url/escape":    at("https://api.example.com/a%2Fb"),
		"provider base_url/host":      at("https://api.exa mple.com"),
		"provider base_url/comma":     at("https://a,b"),
		"provider base_url/http":      at("http://api.example.com"),
		"provider base_url/private":   at("http://10.0.0.5"),
		"provider base_url/cluster":   at("http://vllm.models.svc"),
		"provider base_url/link":      at("http://169.254.169.254"),
		"provider base_url/localhost": at("http://localhost.example.com"),
	})
	for _, url := range []string{"http://localhost:8080", "http://127.0.0.1/v1", "http://[::1]:80", "https://10.0.0.5"} {
		p := aProvider()
		p.BaseURL = url
		if err := p.Validate(); err != nil {
			t.Errorf("%s: %v", url, err)
		}
	}
	p := aProvider()
	p.BaseURL = "https://user:hunter2@api.example.com:x"
	if err := p.Validate(); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("a refusal quotes the password: %v", err)
	}
	if p := (Provider{ID: "draft", BaseURL: "https://api.example.com"}); p.Validate() != nil {
		t.Errorf("a disabled provider without a key: %v", p.Validate())
	}
}

func TestModelValidate(t *testing.T) {
	target := func(change func(*Target)) func(*Model) { return func(m *Model) { change(&m.Targets[0]) } }
	refusals(t, aModel, map[string]func(*Model){
		"model name/empty":                       func(m *Model) { m.Name = "" },
		"model name/space":                       func(m *Model) { m.Name = "a b" },
		"model targets":                          func(m *Model) { m.Targets = nil },
		"model targets[1].provider":              func(m *Model) { m.Targets = append(m.Targets, Target{}) },
		"model targets[0].provider":              target(func(t *Target) { t.Provider = "a:b" }),
		"model targets[0].upstream/empty":        target(func(t *Target) { t.Upstream = "" }),
		"model targets[0].upstream/line":         target(func(t *Target) { t.Upstream = "a\n" }),
		"model targets[0].window/zero":           target(func(t *Target) { t.Window = 0 }),
		"model targets[0].window/huge":           target(func(t *Target) { t.Window = MaxCount + 1 }),
		"model targets[0].max_output/zero":       target(func(t *Target) { t.MaxOutput = 0 }),
		"model targets[0].max_output/window":     target(func(t *Target) { t.MaxOutput = t.Window }),
		"model targets[0].output_field":          target(func(t *Target) { t.Output = "" }),
		"model targets[0].efforts/shape":         target(func(t *Target) { t.Efforts = []string{""} }),
		"model targets[0].efforts/twice":         target(func(t *Target) { t.Efforts = []string{"low", "low"} }),
		"model targets[0].images":                target(func(t *Target) { t.Images = "billed" }),
		"model targets[0].allowance.base":        target(func(t *Target) { t.Allowance.Base = -1 }),
		"model targets[0].allowance.per_item":    target(func(t *Target) { t.Allowance.PerItem = -1 }),
		"model targets[0].allowance.base/huge":   target(func(t *Target) { t.Allowance.Base = MaxCount + 1 }),
		"model targets[0].prices.input/negative": target(func(t *Target) { t.Prices.Input = price(-1) }),
		"model targets[0].prices.cached/dearer":  target(func(t *Target) { t.Prices.Input, t.Prices.Cached = price(5), price(6) }),
		"model targets[0].prices.cached/huge":    target(func(t *Target) { t.Prices.Cached = price(MaxPrice + 1) }),
		"model targets[0].prices.output/huge":    target(func(t *Target) { t.Prices.Output = price(MaxPrice + 1) }),
		"model targets[0].certified":             target(func(t *Target) { t.Certified = strings.ToUpper(digest("a")) }),
	})
	unpriced := aModel()
	unpriced.Targets[0].Prices = Prices{}
	if err := unpriced.Validate(); err != nil {
		t.Errorf("a model whose prices are unknown can be kept: %v", err)
	}
}

func TestKeyValidate(t *testing.T) {
	refusals(t, func() Key { return aKey("k1", "a", "b") }, map[string]func(*Key){
		"key id/empty":          func(k *Key) { k.ID = "" },
		"key id/slash":          func(k *Key) { k.ID = "a/b" },
		"key name":              func(k *Key) { k.Name = " a" },
		"key digests/none":      func(k *Key) { k.Digests = nil },
		"key digests/three":     func(k *Key) { k.Digests = append(k.Digests, Digest{Sum: digest("c")}) },
		"key digests/twice":     func(k *Key) { k.Digests[1] = k.Digests[0] },
		"key digests/SHA-256":   func(k *Key) { k.Digests[0].Sum = strings.Repeat("a", 64) },
		"key digests/uppercase": func(k *Key) { k.Digests[0].Sum = strings.Repeat("A", 96) },
		"key last4":             func(k *Key) { k.Last4 = "abcde" },
		"key org/empty":         func(k *Key) { k.Org = "" },
		"key org/slash":         func(k *Key) { k.Org = "a/b" },
		"key team/empty":        func(k *Key) { k.Team = "" },
		"key team/slash":        func(k *Key) { k.Team = "a/b" },
		"key team/line":         func(k *Key) { k.Team = "a\n" },
		"key member":            func(k *Key) { k.Member = "a/b" },
		"key bot":               func(k *Key) { k.Bot = "revi" },
		"key bot/shape":         func(k *Key) { k.Member, k.Bot = "", "a:b" },
		"key created":           func(k *Key) { k.Created = time.Time{} },
	})
}

// Two keys whose owners differ never share a member's holder: an id that would
// make them collide is refused.
func TestOwnersNeverShareAHolder(t *testing.T) {
	a, b := aKey("k1", "a"), aKey("k2", "b")
	a.Team, a.Member = "t/u", "v"
	b.Team, b.Member = "t", "u/v"
	if a.Holders()[3] != b.Holders()[3] {
		t.Fatal("these ids no longer collide: the test shows nothing")
	}
	if a.Validate() == nil || b.Validate() == nil {
		t.Fatal("two owners share a holder")
	}
}

func TestHolders(t *testing.T) {
	k := aKey("k1", "a")
	want := []ledger.HolderID{ledger.Global, ledger.Org("org-1"), ledger.Team("team-1"), ledger.Member("team-1", "user-1"), ledger.Key("k1")}
	if got := k.Holders(); !slices.Equal(got, want) {
		t.Errorf("a member's key: %v", got)
	}
	k.Member, k.Bot = "", "revi"
	if got := k.Holders(); !slices.Equal(got, slices.Delete(want, 3, 4)) {
		t.Errorf("a bot's key: %v", got)
	}
}

func TestEndpoint(t *testing.T) {
	const want = "https://api.example.com/v1/chat/completions"
	for _, base := range []string{
		"https://api.example.com", "https://api.example.com/", "https://api.example.com/v1", "https://api.example.com/v1/",
		"HTTPS://API.example.com:443/v1", "https://api.example.com:/v1",
	} {
		if got := (Provider{BaseURL: base}).Endpoint(); got != want {
			t.Errorf("%s: %q", base, got)
		}
	}
	for base, want := range map[string]string{
		"https://api.example.com:8443/openai": "https://api.example.com:8443/openai/v1/chat/completions",
		"https://api.example.com/xv1":         "https://api.example.com/xv1/v1/chat/completions",
		"http://[0:0::1]:8080":                "http://[::1]:8080/v1/chat/completions",
		"https://api.example.com/v1?a=b":      "",
	} {
		if got := (Provider{BaseURL: base}).Endpoint(); got != want {
			t.Errorf("%s: %q, want %q", base, got, want)
		}
	}
}

func TestUsageValid(t *testing.T) {
	for u, want := range map[Usage]bool{
		{}:                                     true,
		{Input: 5, Cached: 5, Output: 1}:       true,
		{Input: MaxCount, Output: MaxCount}:    true,
		{Input: 5, Cached: 6}:                  false,
		{Input: -1, Cached: -1}:                false,
		{Input: 1, Cached: -1}:                 false,
		{Output: -1}:                           false,
		{Input: MaxCount + 1}:                  false,
		{Input: 1, Output: MaxCount + 1}:       false,
		{Input: MaxCount + 1, Cached: 1 << 30}: false,
	} {
		if u.Valid() != want {
			t.Errorf("%+v: %v", u, !want)
		}
	}
}

// Cost is the exact sum rounded up, and no accepted price and usage bring it
// past what the ledger settles.
func TestCost(t *testing.T) {
	counts := []int{0, 1, 999_999, 1_000_000, 1_000_001, MaxCount - 1, MaxCount}
	prices := []ledger.Micros{0, 1, 600_000, MaxPrice - 1, MaxPrice}
	million := big.NewInt(1_000_000)
	most := ledger.Micros(0)
	for _, in := range counts {
		for _, cached := range counts {
			for _, out := range counts {
				u := Usage{Input: in, Cached: cached, Output: out}
				if !u.Valid() {
					continue
				}
				for _, pi := range prices {
					for _, pc := range prices {
						for _, po := range prices {
							sum := new(big.Int)
							for _, m := range [][2]int64{{int64(in - cached), int64(pi)}, {int64(cached), int64(pc)}, {int64(out), int64(po)}} {
								sum.Add(sum, new(big.Int).Mul(big.NewInt(m[0]), big.NewInt(m[1])))
							}
							want, rest := new(big.Int).QuoRem(sum, million, new(big.Int))
							if rest.Sign() > 0 {
								want.Add(want, big.NewInt(1))
							}
							got := Rates{Input: pi, Cached: pc, Output: po}.Cost(u)
							if big.NewInt(int64(got)).Cmp(want) != 0 {
								t.Fatalf("%+v at %d/%d/%d: %d, want %s", u, pi, pc, po, got, want)
							}
							most = max(most, got)
						}
					}
				}
			}
		}
	}
	if most != ledger.MaxHeld {
		t.Errorf("the highest cost is %d, the ledger settles %d at most", most, ledger.MaxHeld)
	}
	// Three thirds of a micro-euro are one, not three.
	if got := (Rates{Input: 1, Cached: 1, Output: 1}).Cost(Usage{Input: 666_666, Cached: 333_333, Output: 333_333}); got != 1 {
		t.Errorf("rounded more than once: %d", got)
	}
}

func TestRates(t *testing.T) {
	full := Prices{Input: price(1), Cached: price(0), Output: price(3)}
	if r, ok := full.Rates(); !ok || r != (Rates{1, 0, 3}) {
		t.Errorf("%+v %v", r, ok)
	}
	for _, p := range []Prices{{Cached: full.Cached, Output: full.Output}, {Input: full.Input, Output: full.Output}, {Input: full.Input, Cached: full.Cached}} {
		if _, ok := p.Rates(); ok {
			t.Errorf("%+v: a price is unknown", p)
		}
	}
}

func TestServes(t *testing.T) {
	const base = "https://api.example.com"
	certified := func() Target {
		target := aTarget()
		target.Certified = target.Digest(base)
		return target
	}
	if c := certified(); !c.Serves(base) || !c.Serves(base+"/v1/") || !digestShape.MatchString(c.Certified) {
		t.Fatal("a certified target serves, however its address is written")
	}
	for name, change := range map[string]func(*Target){
		"never certified": func(t *Target) { t.Certified = "" },
		"upstream":        func(t *Target) { t.Upstream += "x" },
		"window":          func(t *Target) { t.Window++ },
		"max output":      func(t *Target) { t.MaxOutput-- },
		"output field":    func(t *Target) { t.Output = MaxCompletionTokens },
		"images":          func(t *Target) { t.Images = ImagesRefused },
		"allowance":       func(t *Target) { t.Allowance.Base++ },
		"item allowance":  func(t *Target) { t.Allowance.PerItem++ },
		"a new effort":    func(t *Target) { t.Efforts = append(slices.Clone(t.Efforts), "xhigh") },
		"unknown price":   func(t *Target) { t.Prices.Cached = nil },
	} {
		target := certified()
		change(&target)
		if target.Serves(base) {
			t.Errorf("%s: it still serves", name)
		}
	}
	target := certified()
	if target.Serves("https://other.example.com") {
		t.Error("it serves at another address")
	}
	target.Certified = ""
	if target.Serves("not a URL") {
		t.Error("an uncertified target serves at no address")
	}
	target = certified()
	target.Prices.Input = price(7)
	if !target.Serves(base) {
		t.Error("a price change asks for no certification")
	}
}

func TestRefuses(t *testing.T) {
	k := aKey("k1", "new", "old")
	k.Expires, k.Digests[1].Until = now.Add(2*time.Hour), now.Add(time.Hour)
	for _, c := range []struct {
		secret string
		after  time.Duration
		want   string
	}{
		{"new", 0, ""},
		{"old", time.Hour - 1, ""},
		{"old", time.Hour, KeySecretExpired},
		{"new", time.Hour, ""},
		{"new", 2 * time.Hour, KeyExpired},
		{"another", 0, KeySecretExpired},
	} {
		if got := k.Refuses(digest(c.secret), now.Add(c.after)); got != c.want {
			t.Errorf("%s after %s: %q, want %q", c.secret, c.after, got, c.want)
		}
	}
	for _, stop := range []func(k *Key){
		func(k *Key) { k.Disabled = &ledger.Mark{At: now} }, func(k *Key) { k.Revoked = &ledger.Mark{At: now} },
	} {
		k := k
		if stop(&k); k.Refuses(digest("new"), now) != KeyDisabled {
			t.Errorf("a stopped key passes: %+v", k)
		}
	}
	k.Disabled = &ledger.Mark{At: now}
	if got := k.Refuses(digest("new"), now); got != KeyDisabled {
		t.Errorf("disabled: %q", got)
	}
}

func TestSecrets(t *testing.T) {
	s := NewSecret()
	if len(s) != 48 || !strings.HasPrefix(s, "itgw_") || s == NewSecret() {
		t.Fatalf("%d characters", len(s))
	}
	if sum, ok := SecretDigest(s); !ok || sum != digest(s) || !digestShape.MatchString(sum) {
		t.Fatalf("%q %v", sum, ok)
	}
	body := strings.Repeat("A", 43)
	for name, bad := range map[string]string{
		"empty": "", "prefix alone": "itgw_", "no prefix": body, "another prefix": "itgx_" + body,
		"short": "itgw_" + body[1:], "long": "itgw_" + body + "A", "alphabet": "itgw_" + body[1:] + "+",
		"line break": "itgw_" + body[1:] + "\n", "spare bits": "itgw_" + body[1:] + "B",
	} {
		if sum, ok := SecretDigest(bad); ok || sum != "" {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSealedKey(t *testing.T) {
	s, err := seal.NewAESGCMSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	p := aProvider()
	const secret = "scw-0123456789"
	if err := p.Seal(s, secret); err != nil || p.Last4 != "6789" {
		t.Fatalf("%v, last4 %q", err, p.Last4)
	}
	same := p
	same.BaseURL = "https://API.example.com/"
	for _, p := range []Provider{p, same} {
		if got, err := p.Open(s); err != nil || got != secret {
			t.Errorf("%s: %q %v", p.BaseURL, got, err)
		}
	}
	for name, change := range map[string]func(*Provider){
		"another provider": func(p *Provider) { p.ID = "other" },
		"another host":     func(p *Provider) { p.BaseURL = "https://evil.example.com/v1" },
		"another port":     func(p *Provider) { p.BaseURL = "https://api.example.com:8443/v1" },
		"another path":     func(p *Provider) { p.BaseURL = "https://api.example.com/x/v1" },
		"http":             func(p *Provider) { p.BaseURL = "http://api.example.com/v1" },
	} {
		moved := p
		change(&moved)
		if _, err := moved.Open(s); !errors.Is(err, seal.ErrSealedAuthenticate) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, bad := range []string{"", "a b", "a\n", "clé"} {
		kept := p
		if err := kept.Seal(s, bad); err == nil || string(kept.Sealed) != string(p.Sealed) || bad != "" && strings.Contains(err.Error(), bad) {
			t.Errorf("key %q: %v", bad, err)
		}
	}
	nowhere := p
	nowhere.BaseURL = "nowhere"
	if _, err := nowhere.Open(s); err == nil {
		t.Error("opened at no address")
	}
	if err := nowhere.Seal(s, secret); err == nil {
		t.Error("sealed for no address")
	}
	if _, err := p.Open(nil); !errors.Is(err, seal.ErrNilSealer) {
		t.Errorf("no sealer: %v", err)
	}
	if err := p.Seal(nil, secret); !errors.Is(err, seal.ErrNilSealer) {
		t.Errorf("no sealer: %v", err)
	}
}
