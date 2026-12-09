package github

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

func TestInspectToken_ReadsScopesAndExpiryFromTheHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/user" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-OAuth-Scopes", "repo, workflow")
		w.Header().Set("GitHub-Authentication-Token-Expiration", "2027-03-01 12:30:00 UTC")
		_, _ = w.Write([]byte(`{"id":1,"login":"octo"}`))
	}))
	defer srv.Close()
	facts, err := New(srv.Client(), srv.URL, "ghp_x").InspectToken(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !facts.ScopesReported || !slices.Equal(facts.Scopes, []string{"repo", "workflow"}) {
		t.Fatalf("scopes = %v (reported %v), want [repo workflow]", facts.Scopes, facts.ScopesReported)
	}
	want := time.Date(2027, 3, 1, 12, 30, 0, 0, time.UTC)
	if facts.ExpiresAt == nil || !facts.ExpiresAt.Equal(want) {
		t.Fatalf("expiry = %v, want %v", facts.ExpiresAt, want)
	}
}

// A fine-grained token: no scopes header, expiry with a numeric offset. A
// token that never expires carries no expiry header at all.
func TestTokenFactsFromHeaders(t *testing.T) {
	hdr := http.Header{}
	hdr.Set("GitHub-Authentication-Token-Expiration", "2027-03-01 14:30:00 +0200")
	facts, err := tokenFactsFromHeaders(hdr)
	if err != nil {
		t.Fatal(err)
	}
	if facts.ScopesReported {
		t.Fatal("scopes reported with no X-OAuth-Scopes header")
	}
	if want := time.Date(2027, 3, 1, 12, 30, 0, 0, time.UTC); facts.ExpiresAt == nil || !facts.ExpiresAt.Equal(want) {
		t.Fatalf("expiry = %v, want %v", facts.ExpiresAt, want)
	}

	hdr = http.Header{}
	hdr.Set("X-OAuth-Scopes", "")
	facts, err = tokenFactsFromHeaders(hdr)
	if err != nil {
		t.Fatal(err)
	}
	if !facts.ScopesReported || len(facts.Scopes) != 0 || facts.ExpiresAt != nil {
		t.Fatalf("facts = %+v, want scopes reported empty and no expiry", facts)
	}

	hdr = http.Header{}
	hdr.Set("GitHub-Authentication-Token-Expiration", "next tuesday")
	if _, err := tokenFactsFromHeaders(hdr); err == nil {
		t.Fatal("an unreadable expiry was accepted")
	}
}
