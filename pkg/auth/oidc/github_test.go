package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
)

// rewriteTransport redirects every request to base (the httptest server),
// preserving path+query — so the connector's hardcoded github.com /
// api.github.com URLs hit the fake server.
type rewriteTransport struct{ host, scheme string }

func (rt rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme = rt.scheme
	req.URL.Host = rt.host
	return http.DefaultTransport.RoundTrip(req)
}

func fakeGitHub(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/login/oauth/access_token", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "at", "token_type": "bearer"})
	})
	mux.HandleFunc("/user", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "login": "alice", "name": "Alice"})
	})
	mux.HandleFunc("/user/emails", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{{"email": "alice@acme.example", "primary": true, "verified": true}})
	})
	mux.HandleFunc("/user/orgs", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{{"login": "Acme"}, {"login": "beta"}})
	})
	mux.HandleFunc("/user/teams", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"slug": "Eng", "organization": map[string]any{"login": "Acme"}},
		})
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts
}

func TestGitHubConnector_FetchesOrgsAndTeams(t *testing.T) {
	ts := fakeGitHub(t)
	u, _ := url.Parse(ts.URL)
	c := NewGitHubConnector("cid", "secret", "GitHub")
	c.httpClient.Transport = rewriteTransport{host: u.Host, scheme: u.Scheme}

	ext, err := c.ExchangeCode(context.Background(), "code", "https://app/cb", "verifier")
	if err != nil {
		t.Fatalf("ExchangeCode: %v", err)
	}
	if ext.Provider != "github" || ext.Subject != "42" || ext.Email != "alice@acme.example" {
		t.Errorf("unexpected ext: %+v", ext)
	}
	got := append([]string(nil), ext.Groups...)
	sort.Strings(got)
	want := []string{"acme/*", "acme/eng", "beta/*"} // lowercased org/* + org/team
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("groups = %v, want %v", got, want)
	}
}

func TestGitHubConnector_ScopeIncludesReadOrg(t *testing.T) {
	c := NewGitHubConnector("cid", "secret", "")
	au, err := c.AuthorizeURL(context.Background(), "https://app/cb", "state", "verifier")
	if err != nil {
		t.Fatalf("AuthorizeURL: %v", err)
	}
	if !strings.Contains(au, "read%3Aorg") && !strings.Contains(au, "read:org") {
		t.Errorf("authorize URL missing read:org scope: %s", au)
	}
}

func TestNextGitHubLink(t *testing.T) {
	h := `<https://api.github.com/user/orgs?page=2>; rel="next", <https://api.github.com/user/orgs?page=5>; rel="last"`
	if got := nextGitHubLink(h); got != "https://api.github.com/user/orgs?page=2" {
		t.Errorf("next = %q", got)
	}
	if got := nextGitHubLink(`<https://x>; rel="last"`); got != "" {
		t.Errorf("expected no next, got %q", got)
	}
}

// recordingTransport notes each URL as the connector asks for it, before the
// rewrite to the fake server. It names next after the first page of the
// organizations, and answers the URL moved with a redirect to its value.
type recordingTransport struct {
	rewriteTransport
	next  string
	moved map[string]string
	mu    sync.Mutex
	urls  []string
}

func (rt *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	asked := req.URL.String()
	rt.mu.Lock()
	rt.urls = append(rt.urls, asked)
	endless := len(rt.urls) > 50
	rt.mu.Unlock()
	if endless {
		return nil, errors.New("the connector never stops asking")
	}
	if to := rt.moved[asked]; to != "" {
		return &http.Response{StatusCode: http.StatusTemporaryRedirect, Header: http.Header{"Location": {to}}, Body: http.NoBody, Request: req}, nil
	}
	resp, err := rt.rewriteTransport.RoundTrip(req)
	if err == nil && rt.next != "" && asked == githubOrgsURL {
		resp.Header.Set("Link", "<"+rt.next+`>; rel="next"`)
	}
	return resp, err
}

// exchange signs a user in through a GitHub that answers as rt says.
func (rt *recordingTransport) exchange(t *testing.T) error {
	t.Helper()
	u, err := url.Parse(fakeGitHub(t).URL)
	if err != nil {
		t.Fatal(err)
	}
	rt.rewriteTransport = rewriteTransport{host: u.Host, scheme: u.Scheme}
	c := NewGitHubConnector("cid", "secret", "GitHub")
	c.httpClient.Transport = rt
	_, err = c.ExchangeCode(context.Background(), "code", "https://app/cb", "verifier")
	return err
}

// TestGitHubPagesStayOnTheirOrigin: the access token goes with every page, so
// a cursor is followed on the list's own scheme and host only, and one off it
// fails the sign-in rather than dropping memberships.
func TestGitHubPagesStayOnTheirOrigin(t *testing.T) {
	exchange := func(t *testing.T, next string) (*recordingTransport, error) {
		rt := &recordingTransport{next: next}
		return rt, rt.exchange(t)
	}
	for _, next := range []string{"https://api.github.com/user/orgs?page=2", "HTTPS://API.github.com/user/orgs?page=2", "https://api.github.com:443/user/orgs?page=2"} {
		rt, err := exchange(t, next)
		if err != nil || !slices.ContainsFunc(rt.urls, func(u string) bool { return strings.HasSuffix(u, "/user/orgs?page=2") }) {
			t.Errorf("a next page on the origin, %s: %v, asked %v", next, err, rt.urls)
		}
	}
	for _, next := range []string{
		"http://api.github.com/user/orgs?page=2",
		"http://api.github.com:443/user/orgs?page=2",
		"https://elsewhere.example/user/orgs?page=2",
		"https://api.github.com@elsewhere.example/user/orgs?page=2",
		"https://api.github.com:8443/user/orgs?page=2",
		"//api.github.com/user/orgs?page=2",
		"/user/orgs?page=2",
	} {
		rt, err := exchange(t, next)
		if !errors.Is(err, errOffOrigin) || slices.ContainsFunc(rt.urls, func(u string) bool { return strings.Contains(u, "page=2") }) {
			t.Errorf("a next page off the origin, %s: %v, asked %v", next, err, rt.urls)
		}
	}
}

// TestGitHubRedirectsStayOnTheirOrigin: Go's client forwards the access token
// to a subdomain of the first host, and a 307 re-sends the client's secret.
func TestGitHubRedirectsStayOnTheirOrigin(t *testing.T) {
	for asked, targets := range map[string][]string{
		githubOrgsURL:   {"https://sink.api.github.com/collect", "https://elsewhere.example/collect", "https://api.github.com:8443/collect"},
		githubUserURL:   {"https://sink.api.github.com/collect"},
		githubEmailsURL: {"https://sink.api.github.com/collect"},
		githubTokenURL:  {"https://sink.github.com/collect", "https://elsewhere.example/collect"},
	} {
		for _, to := range targets {
			rt := &recordingTransport{moved: map[string]string{asked: to}}
			if err := rt.exchange(t); !errors.Is(err, errOffOrigin) || slices.Contains(rt.urls, to) {
				t.Errorf("%s moved to %s: %v, asked %v", asked, to, err, rt.urls)
			}
		}
	}
	rt := &recordingTransport{moved: map[string]string{githubOrgsURL: "https://api.github.com/user/orgs?moved=1"}}
	if err := rt.exchange(t); err != nil || !slices.Contains(rt.urls, "https://api.github.com/user/orgs?moved=1") {
		t.Errorf("a redirect on the origin: %v, asked %v", err, rt.urls)
	}
	rt = &recordingTransport{moved: map[string]string{githubOrgsURL: githubOrgsURL}}
	if err := rt.exchange(t); err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Errorf("an endless redirect: %v after %d requests", err, len(rt.urls))
	}
}
