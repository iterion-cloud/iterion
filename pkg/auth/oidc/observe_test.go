package oidc

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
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
	// onKeys, when set, runs at each JWKS request.
	onKeys func()
}

func newFakeProvider(t *testing.T, tls bool) (*fakeProvider, *httptest.Server) {
	t.Helper()
	p := &fakeProvider{key: testRSAKey(t), jwksPath: "/jwks", idToken: true}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.fetches++
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": p.base, "authorization_endpoint": p.base + "/authorize",
			"token_endpoint": p.base + "/token", "userinfo_endpoint": p.base + "/userinfo", "jwks_uri": p.base + p.jwksPath})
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
