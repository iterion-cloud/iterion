package oidc

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
)

// recordingObserver hands out a fence and records what it observes.
type recordingObserver struct {
	mu         sync.Mutex
	fence      Fence
	fenceErr   error
	observeErr error
	calls      []string
	observed   []Observation
}

func (o *recordingObserver) Fence(context.Context, string) (Fence, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls = append(o.calls, "fence")
	return o.fence, o.fenceErr
}

func (o *recordingObserver) Observe(_ context.Context, f Fence, obs Observation) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls = append(o.calls, "observe")
	if f != o.fence {
		return errors.New("observed under another fence")
	}
	o.observed = append(o.observed, obs)
	return o.observeErr
}

// fakeProvider serves discovery, JWKS, token and userinfo; jwks names the
// location the document advertises and idToken whether the token response
// carries an ID token.
type fakeProvider struct {
	mu       sync.Mutex
	key      *rsa.PrivateKey
	jwksPath string
	idToken  bool
	fetches  int
	base     string
	// onKeys, when set, runs at each JWKS request; onDiscovery at each
	// discovery request. doc, when set, edits the document served.
	onKeys      func()
	onDiscovery func()
	doc         func(map[string]string)
}

func newFakeProvider(t *testing.T, tls bool) (*fakeProvider, *httptest.Server) {
	t.Helper()
	p := &fakeProvider{key: testRSAKey(t), jwksPath: "/jwks", idToken: true}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.fetches++
		if p.onDiscovery != nil {
			p.onDiscovery()
		}
		doc := map[string]string{"issuer": p.base, "authorization_endpoint": p.base + "/authorize",
			"token_endpoint": p.base + "/token", "userinfo_endpoint": p.base + "/userinfo", "jwks_uri": p.base + p.jwksPath}
		if p.doc != nil {
			p.doc(doc)
		}
		_ = json.NewEncoder(w).Encode(doc)
	})
	serveKeys := func(w http.ResponseWriter, _ *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.onKeys != nil {
			p.onKeys()
		}
		_ = json.NewEncoder(w).Encode(jwkSet{Keys: []jwk{rsaJWK("k1", &p.key.PublicKey)}})
	}
	mux.HandleFunc("/jwks", serveKeys)
	mux.HandleFunc("/jwks-new", serveKeys)
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		body := map[string]any{"access_token": "at", "token_type": "Bearer"}
		if p.idToken {
			body["id_token"] = signRS256(t, p.key, "k1", idClaims(p.base, "client", "sub-1", time.Now().Add(time.Hour)))
		}
		_ = json.NewEncoder(w).Encode(body)
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"sub": "sub-1", "email": "u@acme.example", "email_verified": true})
	})
	var ts *httptest.Server
	if tls {
		ts = httptest.NewTLSServer(mux)
	} else {
		ts = httptest.NewServer(mux)
	}
	t.Cleanup(ts.Close)
	p.base = ts.URL
	return p, ts
}

func (p *fakeProvider) count() int { p.mu.Lock(); defer p.mu.Unlock(); return p.fetches }

func TestDiscoveryObservation(t *testing.T) {
	ctx := context.Background()
	fence := Fence{Key: "org:o/oidc-x", Revision: 3, Epoch: 2}
	connector := func(t *testing.T, tls bool, obs DiscoveryObserver) (*GenericConnector, *fakeProvider) {
		p, ts := newFakeProvider(t, tls)
		return NewGenericConnectorWithSlug("oidc-x", ts.URL, "client", "secret", "X", nil, ts.Client(), false, obs), p
	}
	t.Run("ObservedOnce", func(t *testing.T) {
		obs := &recordingObserver{fence: fence}
		c, p := connector(t, true, obs)
		for range 2 {
			if _, err := c.AuthorizeURL(ctx, "https://app/cb", "s", "v"); err != nil {
				t.Fatal(err)
			}
		}
		want, _ := ConfigBinding(p.base, "client")
		want.JWKS, want.JWKSObserved = p.base+"/jwks", true
		if p.count() != 1 || len(obs.observed) != 1 || obs.observed[0].Binding != want || !obs.observed[0].EndpointsHTTPS {
			t.Fatalf("%d fetches, observed %+v; want one observation of %+v", p.count(), obs.observed, want)
		}
	})
	t.Run("FenceFailureServesAndRefetches", func(t *testing.T) {
		obs := &recordingObserver{fenceErr: errors.New("trust store unavailable")}
		c, p := connector(t, true, obs)
		for range 2 {
			if _, err := c.AuthorizeURL(ctx, "https://app/cb", "s", "v"); err != nil {
				t.Fatalf("a fence failure refused the sign-in: %v", err)
			}
		}
		if p.count() != 2 || len(obs.observed) != 0 {
			t.Fatalf("%d fetches, %d observations", p.count(), len(obs.observed))
		}
	})
	t.Run("ObserveFailureRedelivered", func(t *testing.T) {
		obs := &recordingObserver{fence: fence, observeErr: errors.New("write failed")}
		c, p := connector(t, true, obs)
		for range 2 {
			if _, err := c.AuthorizeURL(ctx, "https://app/cb", "s", "v"); err != nil {
				t.Fatal(err)
			}
		}
		if p.count() != 2 || len(obs.observed) != 2 {
			t.Fatalf("%d fetches, %d observations: a failed observation was not delivered again", p.count(), len(obs.observed))
		}
	})
	t.Run("PlaintextEndpointsNotHTTPS", func(t *testing.T) {
		obs := &recordingObserver{fence: fence}
		c, _ := connector(t, false, obs)
		if _, err := c.AuthorizeURL(ctx, "https://app/cb", "s", "v"); err != nil {
			t.Fatal(err)
		}
		if len(obs.observed) != 1 || obs.observed[0].EndpointsHTTPS {
			t.Fatalf("plaintext endpoints observed as https: %+v", obs.observed)
		}
	})
	t.Run("FenceBeforeFetch", func(t *testing.T) {
		seq := &sequenceObserver{}
		p, ts := newFakeProvider(t, true)
		p.onDiscovery = func() { seq.note("discovery") }
		c := NewGenericConnectorWithSlug("oidc-x", ts.URL, "client", "secret", "X", nil, ts.Client(), false, seq)
		if _, err := c.AuthorizeURL(ctx, "https://app/cb", "s", "v"); err != nil {
			t.Fatal(err)
		}
		if seq.epochBefore("discovery") == 0 || len(seq.observedUnder) != 1 || seq.observedUnder[0].Epoch != seq.epochBefore("discovery") {
			t.Fatalf("sequence %v, observed under %+v: want the fence read before the fetch it observes", seq.events, seq.observedUnder)
		}
	})
	t.Run("FencesReadOutsideTheDocumentLock", func(t *testing.T) {
		const starts = 4
		var inFlight sync.WaitGroup
		inFlight.Add(starts)
		release := make(chan struct{})
		go func() { inFlight.Wait(); close(release) }()
		obs := &barrierObserver{arrive: inFlight.Done, release: release}
		c, _ := connector(t, true, obs)
		done := make(chan error, starts)
		for range starts {
			go func() {
				_, err := c.AuthorizeURL(ctx, "https://app/cb", "s", "v")
				done <- err
			}()
		}
		for range starts {
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("concurrent sign-ins never had their fences in flight together: the fence is read under the document lock")
			}
		}
	})
	t.Run("UnbindableIssuerCached", func(t *testing.T) {
		p, ts := newFakeProvider(t, false)
		const issuer = "http://idp.ex\u00e4mple.test"
		p.base = issuer
		client := &http.Client{Transport: hostRewrite{target: ts.URL}}
		// The service refuses an observation that names no binding.
		obs := &recordingObserver{fence: fence, observeErr: errors.New("no configured binding")}
		c := NewGenericConnectorWithSlug("oidc-x", issuer, "client", "secret", "X", nil, client, false, obs)
		for range 3 {
			if _, err := c.AuthorizeURL(ctx, "https://app/cb", "s", "v"); err != nil {
				t.Fatal(err)
			}
		}
		if p.count() != 1 {
			t.Fatalf("%d discoveries for a connector with no binding, want its document cached", p.count())
		}
		ext, err := c.ExchangeCode(ctx, "code", "https://app/cb", "v")
		if err != nil || ext.Proof == nil || ext.Proof.Binding != (Binding{}) || len(obs.observed) != 0 {
			t.Fatalf("a connector with no binding signs in with %+v, %v, observed %d times; want a proof that names no binding, never observed", ext.Proof, err, len(obs.observed))
		}
	})
	for _, member := range []string{"authorization_endpoint", "token_endpoint", "userinfo_endpoint", "jwks_uri"} {
		t.Run("EndpointLengthBounded/"+member, func(t *testing.T) {
			for _, size := range []int{maxProviderURL, maxProviderURL + 1} {
				obs := &recordingObserver{fence: fence}
				c, p := connector(t, true, obs)
				p.doc = func(d map[string]string) {
					d[member] = p.base + "/" + strings.Repeat("k", size-len(p.base)-1)
				}
				_, err := c.AuthorizeURL(ctx, "https://app/cb", "s", "v")
				if refused := err != nil; refused != (size > maxProviderURL) {
					t.Fatalf("a %d-byte %s: %v; want refused only past %d bytes", size, member, err, maxProviderURL)
				}
			}
		})
	}
	t.Run("IssuerLengthBounded", func(t *testing.T) {
		doc := discoveryDoc{AuthorizeURL: "https://p/a", TokenURL: "https://p/t", UserInfoURL: "https://p/u"}
		for _, size := range []int{maxProviderURL, maxProviderURL + 1} {
			configured := &GenericConnector{issuerURL: "https://" + strings.Repeat("p", size-len("https://"))}
			published := doc
			published.Issuer = "https://p" + strings.Repeat("/", size-len("https://p"))
			for name, err := range map[string]error{"configured": configured.validateDiscovery(doc), "published": (&GenericConnector{issuerURL: "https://p"}).validateDiscovery(published)} {
				if refused := err != nil; refused != (size > maxProviderURL) {
					t.Errorf("a %d-byte %s issuer: %v; want refused only past %d bytes", size, name, err, maxProviderURL)
				}
			}
		}
	})
	t.Run("ConcurrentColdStartsFetchOnce", func(t *testing.T) {
		const starts = 8
		var inFlight sync.WaitGroup
		inFlight.Add(starts)
		release := make(chan struct{})
		go func() { inFlight.Wait(); close(release) }()
		obs := &barrierObserver{arrive: inFlight.Done, release: release, succeed: true}
		c, p := connector(t, true, obs)
		var done sync.WaitGroup
		for range starts {
			done.Add(1)
			go func() {
				defer done.Done()
				if _, err := c.AuthorizeURL(ctx, "https://app/cb", "s", "v"); err != nil {
					t.Error(err)
				}
			}()
		}
		done.Wait()
		if p.count() != 1 || obs.observations() != 1 {
			t.Fatalf("%d fetches and %d observations for %d concurrent cold sign-ins, want one of each: the cache is re-checked under the lock", p.count(), obs.observations(), starts)
		}
	})
	t.Run("DocumentExpires", func(t *testing.T) {
		obs := &recordingObserver{fence: fence}
		c, p := connector(t, true, obs)
		at := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
		c.now = func() time.Time { return at }
		if _, err := c.AuthorizeURL(ctx, "https://app/cb", "s", "v"); err != nil {
			t.Fatal(err)
		}
		at = at.Add(discoveryTTL - time.Second)
		if _, err := c.AuthorizeURL(ctx, "https://app/cb", "s", "v"); err != nil || p.count() != 1 {
			t.Fatalf("%d discoveries inside the TTL, %v", p.count(), err)
		}
		at = at.Add(2 * time.Second)
		if _, err := c.AuthorizeURL(ctx, "https://app/cb", "s", "v"); err != nil || p.count() != 2 || len(obs.observed) != 2 {
			t.Fatalf("%d discoveries, %d observations past the TTL, %v; want a fresh, observed fetch", p.count(), len(obs.observed), err)
		}
	})
	t.Run("ObservedJWKSCanonical", func(t *testing.T) {
		obs := &recordingObserver{fence: fence}
		c, p := connector(t, true, obs)
		p.doc = func(d map[string]string) { d["jwks_uri"] = strings.ToUpper(p.base) + "/jwks" }
		if _, err := c.AuthorizeURL(ctx, "https://app/cb", "s", "v"); err != nil {
			t.Fatal(err)
		}
		if len(obs.observed) != 1 || obs.observed[0].Binding.JWKS != idpbind.Canonical(strings.ToUpper(p.base)+"/jwks") || obs.observed[0].Binding.JWKS == strings.ToUpper(p.base)+"/jwks" {
			t.Fatalf("observed %+v, want the canonical JWKS location", obs.observed)
		}
	})
	t.Run("AbsentJWKSObservedEmpty", func(t *testing.T) {
		obs := &recordingObserver{fence: fence}
		c, p := connector(t, true, obs)
		p.doc = func(d map[string]string) { delete(d, "jwks_uri") }
		if _, err := c.AuthorizeURL(ctx, "https://app/cb", "s", "v"); err != nil {
			t.Fatal(err)
		}
		if len(obs.observed) != 1 || obs.observed[0].Binding.JWKS != "" || !obs.observed[0].Binding.JWKSObserved {
			t.Fatalf("observed %+v, want the empty location observed (D-19)", obs.observed)
		}
	})
	t.Run("NilObserverRefused", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("a connector was built without an observer")
			}
		}()
		NewGenericConnectorWithSlug("oidc-x", "https://idp.example", "client", "secret", "X", nil, nil, false, nil)
	})
	t.Run("ObserveFreshTouchesNothing", func(t *testing.T) {
		obs := &recordingObserver{fence: fence}
		c, p := connector(t, true, obs)
		got, err := c.ObserveFresh(ctx)
		if err != nil || !got.Binding.JWKSObserved || got.Binding.JWKS != p.base+"/jwks" {
			t.Fatalf("ObserveFresh = %+v, %v", got, err)
		}
		if len(obs.calls) != 0 {
			t.Fatalf("ObserveFresh called the observer: %v", obs.calls)
		}
		if _, err := c.AuthorizeURL(ctx, "https://app/cb", "s", "v"); err != nil || p.count() != 2 {
			t.Fatalf("ObserveFresh cached its document: %d fetches, %v", p.count(), err)
		}
	})
}

func TestExchangeTrustGeneration(t *testing.T) {
	ctx := context.Background()
	fence := Fence{Key: "org:o/oidc-x", Revision: 3, Epoch: 2}
	t.Run("FenceFirstAndCarried", func(t *testing.T) {
		obs := &recordingObserver{fence: fence}
		p, ts := newFakeProvider(t, true)
		c := NewGenericConnectorWithSlug("oidc-x", ts.URL, "client", "secret", "X", nil, ts.Client(), false, obs)
		ext, err := c.ExchangeCode(ctx, "code", "https://app/cb", "v")
		if err != nil {
			t.Fatal(err)
		}
		if len(obs.calls) == 0 || obs.calls[0] != "fence" {
			t.Fatalf("the exchange did not read its fence first: %v", obs.calls)
		}
		pr := ext.Proof
		if pr == nil || pr.Generation != (TrustGeneration{Key: fence.Key, Epoch: fence.Epoch}) || !pr.ExchangeHTTPS ||
			pr.Binding.JWKS != p.base+"/jwks" || !pr.Binding.JWKSObserved || pr.Binding.ClientID != "client" {
			t.Fatalf("proof %+v", pr)
		}
	})
	t.Run("FenceErrorFailsAVerifiedExchange", func(t *testing.T) {
		obs := &recordingObserver{fenceErr: errors.New("majority unavailable")}
		_, ts := newFakeProvider(t, true)
		c := NewGenericConnectorWithSlug("oidc-x", ts.URL, "client", "secret", "X", nil, ts.Client(), false, obs)
		if _, err := c.ExchangeCode(ctx, "code", "https://app/cb", "v"); err == nil {
			t.Fatal("a verified exchange without its trust generation succeeded")
		}
	})
	t.Run("FenceErrorIgnoredWithoutToken", func(t *testing.T) {
		obs := &recordingObserver{fenceErr: errors.New("majority unavailable")}
		p, ts := newFakeProvider(t, true)
		p.idToken = false
		c := NewGenericConnectorWithSlug("oidc-x", ts.URL, "client", "secret", "X", nil, ts.Client(), false, obs)
		ext, err := c.ExchangeCode(ctx, "code", "https://app/cb", "v")
		if err != nil || ext.Proof != nil {
			t.Fatalf("an exchange without an ID token: %+v, %v", ext.Proof, err)
		}
	})
	t.Run("ExchangeHTTPSFollowsTheDocument", func(t *testing.T) {
		obs := &recordingObserver{fence: fence}
		_, ts := newFakeProvider(t, false)
		c := NewGenericConnectorWithSlug("oidc-x", ts.URL, "client", "secret", "X", nil, ts.Client(), false, obs)
		ext, err := c.ExchangeCode(ctx, "code", "https://app/cb", "v")
		if err != nil || ext.Proof == nil || ext.Proof.ExchangeHTTPS {
			t.Fatalf("a plaintext provider's proof %+v, %v; want ExchangeHTTPS false", ext.Proof, err)
		}
	})
	t.Run("Generation/FenceBeforeVerify", func(t *testing.T) {
		seq := &sequenceObserver{}
		p, ts := newFakeProvider(t, true)
		p.onKeys = func() { seq.note("jwks") }
		c := NewGenericConnectorWithSlug("oidc-x", ts.URL, "client", "secret", "X", nil, ts.Client(), false, seq)
		ext, err := c.ExchangeCode(ctx, "code", "https://app/cb", "v")
		if err != nil {
			t.Fatal(err)
		}
		before := seq.epochBefore("jwks")
		if before == 0 || ext.Proof.Generation.Epoch != before {
			t.Fatalf("generation %+v, sequence %v: want the epoch of the fence read before the keys were fetched", ext.Proof.Generation, seq.events)
		}
	})
	t.Run("Generation/OneFencePerExchange", func(t *testing.T) {
		seq := &sequenceObserver{}
		_, ts := newFakeProvider(t, true)
		c := NewGenericConnectorWithSlug("oidc-x", ts.URL, "client", "secret", "X", nil, ts.Client(), false, seq)
		ext, err := c.ExchangeCode(ctx, "code", "https://app/cb", "v")
		if err != nil {
			t.Fatal(err)
		}
		if seq.fences != 1 || len(seq.observedUnder) != 1 || seq.observedUnder[0].Epoch != ext.Proof.Generation.Epoch {
			t.Fatalf("%d fences, observations under %+v, generation %+v: want one fence, observing and labelling", seq.fences, seq.observedUnder, ext.Proof.Generation)
		}
	})
	t.Run("Generation/DeploymentNotCachedWithDocument", func(t *testing.T) {
		seq := &sequenceObserver{}
		p, ts := newFakeProvider(t, true)
		c := NewGenericConnectorWithSlug("sso", ts.URL, "client", "secret", "SSO", nil, ts.Client(), false, seq)
		if _, err := c.AuthorizeURL(ctx, "https://app/cb", "s", "v"); err != nil {
			t.Fatal(err)
		}
		ext, err := c.ExchangeCode(ctx, "code", "https://app/cb", "v")
		if err != nil {
			t.Fatal(err)
		}
		if p.count() != 1 || ext.Proof.Generation.Epoch != 2 {
			t.Fatalf("%d discoveries, generation %+v: want the cached document and the exchange's own fence (epoch 2), not the one cached with the document", p.count(), ext.Proof.Generation)
		}
	})
	t.Run("JWKSCacheFollowsTheDocument", func(t *testing.T) {
		obs := &recordingObserver{fence: fence}
		p, ts := newFakeProvider(t, true)
		c := NewGenericConnectorWithSlug("oidc-x", ts.URL, "client", "secret", "X", nil, ts.Client(), false, obs)
		if _, err := c.ExchangeCode(ctx, "code", "https://app/cb", "v"); err != nil {
			t.Fatal(err)
		}
		p.mu.Lock()
		p.jwksPath, p.key = "/jwks-new", testRSAKey(t)
		p.mu.Unlock()
		c.Expire()
		ext, err := c.ExchangeCode(ctx, "code", "https://app/cb", "v")
		if err != nil || ext.Proof.Key.JWKSURL != p.base+"/jwks-new" || ext.Proof.Binding.JWKS != p.base+"/jwks-new" {
			t.Fatalf("after the provider moved its keys: %v, %+v", err, ext.Proof)
		}
	})
}

// sequenceObserver hands out a fence whose epoch counts the fences read,
// and records the order of fences and of the provider's events.
type sequenceObserver struct {
	mu            sync.Mutex
	fences        int
	events        []string
	epochs        []int64
	observedUnder []Fence
}

func (o *sequenceObserver) Fence(context.Context, string) (Fence, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.fences++
	o.events = append(o.events, "fence")
	o.epochs = append(o.epochs, int64(o.fences))
	return Fence{Key: "org:o/oidc-x", Revision: int64(o.fences), Epoch: int64(o.fences)}, nil
}

func (o *sequenceObserver) Observe(_ context.Context, f Fence, _ Observation) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.observedUnder = append(o.observedUnder, f)
	return nil
}

func (o *sequenceObserver) note(event string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, event)
	o.epochs = append(o.epochs, 0)
}

// epochBefore is the epoch of the last fence read before event's first
// occurrence; zero when none was.
func (o *sequenceObserver) epochBefore(event string) int64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	var last int64
	for i, e := range o.events {
		if e == event {
			return last
		}
		if e == "fence" {
			last = o.epochs[i]
		}
	}
	return 0
}

// barrierObserver holds each fence until every expected fence is in
// flight; its fences fail unless succeed, and it counts its observations.
type barrierObserver struct {
	arrive   func()
	release  chan struct{}
	succeed  bool
	mu       sync.Mutex
	observed int
}

func (o *barrierObserver) Fence(context.Context, string) (Fence, error) {
	o.arrive()
	<-o.release
	if o.succeed {
		return Fence{Key: "org:o/oidc-x", Revision: 1}, nil
	}
	return Fence{Key: "org:o/oidc-x"}, errors.New("fence unavailable")
}

func (o *barrierObserver) Observe(context.Context, Fence, Observation) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.observed++
	return nil
}

func (o *barrierObserver) observations() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.observed
}

// hostRewrite sends every request to target's host, keeping its path.
type hostRewrite struct{ target string }

func (h hostRewrite) RoundTrip(r *http.Request) (*http.Response, error) {
	u, err := url.Parse(h.target)
	if err != nil {
		return nil, err
	}
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host, r.Host = u.Scheme, u.Host, u.Host
	return http.DefaultTransport.RoundTrip(r)
}

func TestAdvertisedHTTPS(t *testing.T) {
	all := discoveryDoc{AuthorizeURL: "https://idp/a", TokenURL: "https://idp/t", UserInfoURL: "https://idp/u"}
	if !advertisedHTTPS(all) {
		t.Fatal("three https endpoints not https")
	}
	for name, edit := range map[string]func(*discoveryDoc){
		"authorization": func(d *discoveryDoc) { d.AuthorizeURL = "http://idp/a" },
		"token":         func(d *discoveryDoc) { d.TokenURL = "http://idp/t" },
		"userinfo":      func(d *discoveryDoc) { d.UserInfoURL = "http://idp/u" },
	} {
		d := all
		edit(&d)
		if advertisedHTTPS(d) {
			t.Errorf("a plaintext %s endpoint read as https", name)
		}
	}
}
