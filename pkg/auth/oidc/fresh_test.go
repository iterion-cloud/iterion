package oidc

import (
	"encoding/json"
	"net/url"
	"testing"
	"time"
)

func TestFreshConnector(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	for _, raw := range []string{"0", "-1", "null", "1700000001", "1.5", "`quoted`", "9223372036854775808", `"1700000000"`} {
		if _, err := authenticationTime(json.RawMessage(raw), now); err == nil {
			t.Fatal("malformed or future authentication time accepted")
		}
	}
	if at, err := authenticationTime(nil, now); err != nil || !at.IsZero() {
		t.Fatal("missing claim manufactured an authentication time")
	}
	if at, err := authenticationTime(json.RawMessage("1700000000"), now); err != nil || !at.Equal(now) {
		t.Fatal("valid signed timestamp rejected")
	}
	c := NewGenericConnector("https://issuer.example", "client", "", "", nil, NoDiscoveryObserver)
	c.docOK, c.docObserved, c.discoveredAt, c.doc = true, true, time.Now(), discoveryDoc{AuthorizeURL: "https://issuer.example/auth?custom=kept&max_age=42&prompt=none"}
	raw, err := c.AuthorizeFreshURL(t.Context(), "https://app.example/callback", "state", "verifier", 15*time.Minute)
	if err != nil {
		t.Fatal("cannot create timed request")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal("invalid authorize URL")
	}
	q := u.Query()
	if len(q["max_age"]) != 1 || q.Get("max_age") != "900" || len(q["prompt"]) != 1 || q.Get("prompt") != "login" ||
		q.Get("state") != "state" || q.Get("custom") != "kept" || q.Get("code_challenge") == "" {
		t.Fatal("provider request did not preserve the exact maximum age, forced prompt, state and PKCE")
	}
	for _, connector := range []Connector{&GoogleConnector{}, &GitHubConnector{}} {
		if _, ok := connector.(FreshConnector); ok {
			t.Fatal("userinfo-only connector can promise a timed proof")
		}
	}
}

func TestPendingStepByValue(t *testing.T) {
	store := NewMemoryStateStore(time.Minute)
	p := PendingAuth{State: "state", IssuedAt: time.Now(), Answer: &LinkAnswer{Provider: "org", StartedAt: time.Now(), MaximumAge: time.Minute}}
	if err := store.Put(t.Context(), p); err != nil {
		t.Fatal("cannot create state")
	}
	p.Answer.MaximumAge = time.Hour
	first, err := store.Take(t.Context(), p.State)
	if err != nil || first.Answer == nil || first.Answer.MaximumAge != time.Minute {
		t.Fatal("pending state followed a mutable answer")
	}
	if _, err = store.Take(t.Context(), p.State); err == nil {
		t.Fatal("replayed state")
	}
}
