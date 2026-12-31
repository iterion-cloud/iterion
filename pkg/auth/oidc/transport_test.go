package oidc

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestConfigBinding(t *testing.T) {
	b, err := ConfigBinding("HTTPS://IdP.Example:443/realms/acme/", "client")
	if err != nil {
		t.Fatal(err)
	}
	want := Binding{Issuer: "https://idp.example/realms/acme", Discovery: "https://idp.example/realms/acme/.well-known/openid-configuration", ClientID: "client", Claims: ClaimMapping}
	if b != want {
		t.Fatalf("ConfigBinding = %+v, want %+v", b, want)
	}
	if b.JWKSObserved || b.JWKS != "" {
		t.Fatal("a configuration observes no JWKS")
	}
	for _, issuer := range []string{"https://login.corp-\u0130dp.com", "https://\u00e9xample.com/x"} {
		if _, err := ConfigBinding(issuer, "client"); err == nil {
			t.Errorf("ConfigBinding(%q) made a binding on a non-ASCII host", issuer)
		}
	}
	const host = "https://idp.example/"
	for _, size := range []int{maxProviderURL, maxProviderURL + 1, 1 << 20} {
		for name, c := range map[string][2]string{"client id": {host, strings.Repeat("c", size)}, "issuer": {host + strings.Repeat("i", size-len(host)), "client"}} {
			_, err := ConfigBinding(c[0], c[1])
			if (err != nil) != (size > maxProviderURL) || err != nil && len(err.Error()) > 512 {
				t.Errorf("%s of %d bytes: %.200v; want refused only past %d, in a short message", name, size, err, maxProviderURL)
			}
		}
	}
}

func chainRequests(t *testing.T, schemes string) []*http.Request {
	t.Helper()
	var out []*http.Request
	for i, s := range strings.Split(schemes, ",") {
		u, err := url.Parse(s + "://hop" + string(rune('a'+i)) + ".example/")
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, &http.Request{URL: u})
	}
	return out
}

// TestTransportPolicy: over every chain of up to eight hops, a hop is
// followed exactly when no https request precedes a plaintext one, so a
// followed chain is plaintext then https to its end (T5).
func TestTransportPolicy(t *testing.T) {
	policy := transportPolicy(nil)
	chains := 0
	for n := 2; n <= 8; n++ {
		for mask := 0; mask < 1<<n; mask++ {
			schemes := make([]string, n)
			for i := range n {
				schemes[i] = "http"
				if mask&(1<<i) != 0 {
					schemes[i] = "https"
				}
			}
			reqs := chainRequests(t, strings.Join(schemes, ","))
			chains++
			for hop := 1; hop < n; hop++ {
				err := policy(reqs[hop], reqs[:hop])
				downgrade := schemes[hop-1] == "https" && schemes[hop] == "http"
				if downgrade != errors.Is(err, ErrRedirectDowngrade) {
					t.Fatalf("chain %v hop %d: %v", schemes, hop, err)
				}
				if err != nil {
					break
				}
			}
		}
	}
	if chains != 508 {
		t.Fatalf("enumerated %d chains", chains)
	}
	t.Run("CallerFirst", func(t *testing.T) {
		stop := errors.New("caller stops")
		reqs := chainRequests(t, "https,https")
		if err := transportPolicy(func(*http.Request, []*http.Request) error { return stop })(reqs[1], reqs[:1]); !errors.Is(err, stop) {
			t.Fatalf("the caller's policy did not run first: %v", err)
		}
	})
	t.Run("CallerFirstOnADowngrade", func(t *testing.T) {
		stop := errors.New("caller stops")
		reqs := chainRequests(t, "https,http")
		if err := transportPolicy(func(*http.Request, []*http.Request) error { return stop })(reqs[1], reqs[:1]); !errors.Is(err, stop) {
			t.Fatalf("the downgrade check ran before the caller's policy: %v", err)
		}
	})
	t.Run("DefaultClientTimeout", func(t *testing.T) {
		if c := policyClient(nil); c.Timeout != defaultConnectorTimeout {
			t.Fatalf("default client timeout %s, want %s", c.Timeout, defaultConnectorTimeout)
		}
	})
	t.Run("TenHopLimit", func(t *testing.T) {
		reqs := chainRequests(t, strings.TrimSuffix(strings.Repeat("https,", 12), ","))
		if err := policy(reqs[11], reqs[:10]); err == nil {
			t.Fatal("an eleventh hop was followed")
		}
	})
}

// TestConnectorClientCensus: the three connectors' clients refuse a
// downgrade, and a caller's client is never mutated.
func TestConnectorClientCensus(t *testing.T) {
	caller := &http.Client{}
	clients := map[string]*http.Client{
		"generic":       NewGenericConnector("https://idp.example", "c", "s", "SSO", nil, NoDiscoveryObserver).httpClient,
		"generic-safe":  NewGenericConnectorWithSlug("oidc-x", "https://idp.example", "c", "s", "X", nil, SafeGenericClient(true), true, NoDiscoveryObserver).httpClient,
		"generic-given": NewGenericConnectorWithSlug("oidc-y", "https://idp.example", "c", "s", "Y", nil, caller, false, NoDiscoveryObserver).httpClient,
		"google":        NewGoogleConnector("c", "s", "Google").httpClient,
		"github":        NewGitHubConnector("c", "s", "GitHub").httpClient,
	}
	reqs := chainRequests(t, "https,http")
	for name, c := range clients {
		if c.CheckRedirect == nil {
			t.Errorf("%s: no redirect policy", name)
			continue
		}
		err := c.CheckRedirect(reqs[1], reqs[:1])
		if name == "generic-safe" {
			if err == nil {
				t.Errorf("%s: an SSRF-guarded client followed a redirect", name)
			}
			continue
		}
		if !errors.Is(err, ErrRedirectDowngrade) {
			t.Errorf("%s: a downgrade was followed: %v", name, err)
		}
	}
	if caller.CheckRedirect != nil {
		t.Fatal("the caller's client was mutated")
	}
}
