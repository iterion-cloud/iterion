package server

import (
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// An account at its cap of second factors and SSO links starts no other
// SSO connection: under a cap of one, the first link lands, and the next
// start answers 409 credential_limit_reached before any redirect to the
// identity provider.
func TestSSOLinkStartStopsAtTheCredentialCap(t *testing.T) {
	var key [32]byte
	rand.Read(key[:])
	ring, err := secrets.NewKeyRingSealer(map[string][]byte{"r": key[:]}, "r")
	if err != nil {
		t.Fatal(err)
	}
	f := &derivationFixture{authRouteFixture: newAuthRouteFixtureWithAuth(t, func(c *auth.Config) {
		records, err := auth.NewRecords(mfa.NewMemoryStore(), ring, auth.NewMemoryCredentialActs(nil, ring, 0, 0), auth.Backfill{Sessions: c.Sessions.(auth.ProofStore)}, mfa.Options{})
		if err != nil {
			t.Fatal(err)
		}
		c.Records, c.MaxAccountCredentials = records, 1
	}, nil)}
	f.srv = httptest.NewServer(f.s.Handler())
	t.Cleanup(f.srv.Close)
	access := f.user.AccessToken
	f.withStubSSO(oidc.ExternalUser{Provider: "testsso", Subject: "first", Email: fixtureEmail})
	if target := f.ssoRoundTrip(t, "/api/me/sso/testsso/link/start", access, nil); !contains(target, "sso_linked") {
		t.Fatalf("the first connection landed on %q", target)
	}
	f.withStubSSO(oidc.ExternalUser{Provider: "testsso", Subject: "second", Email: fixtureEmail})
	code, header, body := f.call(t, http.MethodGet, "/api/me/sso/testsso/link/start", access, "")
	if code != http.StatusConflict || !contains(body, "credential_limit_reached") || header.Get("Location") != "" {
		t.Fatalf("a link start at the cap answered %d %s (Location %q), want 409 credential_limit_reached", code, body, header.Get("Location"))
	}
}
