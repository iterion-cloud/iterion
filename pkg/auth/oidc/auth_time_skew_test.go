package oidc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// signInProvider serves a provider whose ID token stamps auth_time with its
// own clock, shifted by the requested offset from this process's clock.
func signInProvider(t *testing.T, offset *time.Duration, authTime func(time.Time) json.RawMessage) *httptest.Server {
	t.Helper()
	key := testRSAKey(t)
	var mu sync.Mutex
	var base string
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer":                 base,
			"authorization_endpoint": base + "/authorize",
			"token_endpoint":         base + "/token",
			"userinfo_endpoint":      base + "/userinfo",
			"jwks_uri":               base + "/jwks",
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jwkSet{Keys: []jwk{rsaJWK("k1", &key.PublicKey)}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		shift := *offset
		mu.Unlock()
		claims := idClaims(base, "client", "sub-1", time.Now().Add(time.Hour))
		if authTime != nil {
			claims.AuthTime = authTime(time.Now())
		} else {
			claims.AuthTime = json.RawMessage(strconv.FormatInt(time.Now().Add(shift).Unix(), 10))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "id_token": signRS256(t, key, "k1", claims)})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"sub": "sub-1", "email": "u@acme.example", "email_verified": true, "name": "U"})
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	base = ts.URL
	return ts
}

// A provider whose clock runs ahead of ours still signs a user in. Its
// wall-clock claim is not usable as an assertion, so the exchange keeps no
// asserted time: a timed action refuses the unasserted proof instead of the
// ordinary sign-in failing for a third party's clock.
func TestExchangeCodeProviderClockAheadStillSignsIn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		offset   time.Duration
		asserted bool
	}{
		{"providerBehind", -time.Minute, true},
		{"thirtySecondsAhead", 30 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			offset := tc.offset
			ts := signInProvider(t, &offset, nil)
			c := NewGenericConnectorWithSlug("oidc-org-x", ts.URL, "client", "secret", "Acme", nil, ts.Client(), false, NoDiscoveryObserver)
			ext, err := c.ExchangeCode(context.Background(), "code", "https://app/cb", "verifier")
			if err != nil {
				t.Fatalf("exchange failed: %v", err)
			}
			if ext.Subject != "sub-1" {
				t.Fatalf("subject %q, want sub-1", ext.Subject)
			}
			if got := !ext.AuthTime.IsZero(); got != tc.asserted {
				t.Fatalf("asserted time kept=%t, want %t (at=%v)", got, tc.asserted, ext.AuthTime)
			}
			if ext.AuthTime.After(time.Now()) {
				t.Fatalf("exchange kept a future asserted time %v", ext.AuthTime)
			}
		})
	}
}

// The claim counts whole seconds: the current one is asserted, the next is the
// provider's clock ahead of ours. Judged at a fixed instant, since an exchange
// over HTTP may outlast the second it was stamped in.
func TestExchangeAuthTimeAtTheSecond(t *testing.T) {
	now := time.Unix(1_800_000_000, int64(500*time.Millisecond))
	for shift, want := range map[int64]time.Time{
		-1: time.Unix(now.Unix()-1, 0),
		0:  time.Unix(now.Unix(), 0),
		1:  {},
	} {
		got, err := exchangeAuthTime(json.RawMessage(strconv.FormatInt(now.Unix()+shift, 10)), now)
		if err != nil || !got.Equal(want) {
			t.Errorf("a claim %d s from now: %v, %v; want %v", shift, got, err, want)
		}
	}
}

// A malformed authentication time still refuses the exchange.
func TestExchangeCodeMalformedAuthTimeRefused(t *testing.T) {
	for _, raw := range []string{"0", "1.5", `"1700000000"`} {
		t.Run(raw, func(t *testing.T) {
			var zero time.Duration
			ts := signInProvider(t, &zero, func(time.Time) json.RawMessage { return json.RawMessage(raw) })
			c := NewGenericConnectorWithSlug("oidc-org-x", ts.URL, "client", "secret", "Acme", nil, ts.Client(), false, NoDiscoveryObserver)
			if _, err := c.ExchangeCode(context.Background(), "code", "https://app/cb", "verifier"); err == nil || !strings.Contains(err.Error(), "authentication time") {
				t.Fatalf("malformed auth_time %s accepted: %v", raw, err)
			}
		})
	}
}
