package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Use the public ports and a synthetic transport. Neither provider call
// can see the original request's Authorization header or use its session.
func TestForgeGitHubStanding(t *testing.T) {
	for _, test := range []string{"success", "before-manifest", "inside-manifest", "before-install", "reading-install", "inside-install", "swapped-app"} {
		policyWitness(t, test, func(f *policyFixture) {
			q := newFlowFixture(f, false, false)
			ctx := store.WithTenant(f.Context(), "tx")
			revoke := func() { q.setStatus(identity.UserStatusPendingPasswordChange) }
			key := testAppKeyPEM(f.T)
			var converts, reads, mints, revokes int
			q.b.forgeHTTPClient().Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Body != nil {
					defer r.Body.Close()
				}
				if r.URL.Host != "api.github.com" {
					return nil, fmt.Errorf("unexpected origin")
				}
				var body string
				switch r.Method + " " + r.URL.Path {
				case "POST /app-manifests/synthetic/conversions":
					converts++
					if test == "inside-manifest" {
						revoke()
					}
					body = fmt.Sprintf(`{"id":42,"slug":"test-bot","client_id":"test-app","client_secret":"synthetic","pem":%q,"owner":{"login":"team","type":"Organization"}}`, key)
				case "GET /app/installations/87":
					reads++
					if test == "reading-install" {
						revoke()
					}
					body = `{"id":87,"account":{"login":"team"},"permissions":{"metadata":"read"}}`
				case "POST /app/installations/87/access_tokens":
					mints++
					if test == "inside-install" {
						revoke()
					}
					body = fmt.Sprintf(`{"token":"synthetic","expires_at":%q}`, time.Now().UTC().Add(time.Hour).Format(time.RFC3339))
				case "DELETE /installation/token":
					revokes++
					body = "{}"
				default:
					return nil, fmt.Errorf("unexpected provider request")
				}
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			callback := func(w *httptest.ResponseRecorder, state, path string) *httptest.ResponseRecorder {
				f.Helper()
				if !strings.HasPrefix(state, forgeStateV1) {
					f.Fatal("missing bound state")
				}
				r := httptest.NewRequestWithContext(f.Context(), "GET", path+"&state="+url.QueryEscape(state), nil)
				for _, c := range w.Result().Cookies() {
					if strings.HasSuffix(c.Name, forgeAgentBindingCookie) {
						r.AddCookie(c)
					}
				}
				call := func() *httptest.ResponseRecorder {
					out := httptest.NewRecorder()
					q.b.authMiddleware(q.b.mux).ServeHTTP(out, r.Clone(f.Context()))
					return out
				}
				first := call()
				if call().Code < 400 {
					f.Fatal("replayed callback")
				}
				return first
			}
			start := f.do(q.a, q.member.AccessToken, "POST", "/api/teams/tx/forge/oauth-apps/github-manifest", "{}", 200)
			var m struct{ State string }
			if json.Unmarshal(start.Body.Bytes(), &m) != nil {
				f.Fatal("manifest start")
			}
			if test == "before-manifest" {
				revoke()
			}
			result := callback(start, m.State, "/api/forge/github/app-manifest/callback?code=synthetic")
			apps, err := q.a.forgeOAuthApps.ListByTenant(ctx, "tx")
			if err != nil {
				f.Fatal("cannot read applications")
			}
			var app forge.ForgeOAuthApp
			for _, a := range apps {
				if a.Provider == forge.ProviderGitHub {
					app = a
				}
			}
			if strings.HasSuffix(test, "manifest") {
				if app.ID != "" || result.Code < 400 || result.Header().Get("Location") != "" {
					f.Fatal("recorded manifest after authority loss")
				}
				if test == "before-manifest" && converts != 0 || test == "inside-manifest" && (converts != 1 || !strings.Contains(result.Body.String(), "delete it")) {
					f.Fatal("wrong manifest boundary")
				}
				return
			}
			if app.ID == "" || result.Code != 302 || converts != 1 {
				f.Fatalf("manifest result %d", result.Code)
			}
			start = f.do(q.a, q.member.AccessToken, "POST", forgeStarterPath, fmt.Sprintf(`{"provider":"github","mode":"app","oauth_app_id":%q}`, app.ID), 200)
			u, err := url.Parse(policyResult[forgeConnectResp](f.T, start).InstallURL)
			if err != nil {
				f.Fatal("no installation url")
			}
			switch test {
			case "before-install":
				revoke()
			case "swapped-app":
				if err := q.a.forgeOAuthApps.Update(ctx, app); err != nil {
					f.Fatal("update app")
				}
			}
			result = callback(start, u.Query().Get("state"), "/api/forge/github/app/callback?installation_id=87")
			rows := q.rows()
			if test == "success" {
				if result.Code != 302 || len(rows) != 1 || rows[0].CreatedBy != q.member.User.ID || rows[0].OAuthAppID != app.ID || reads != 1 || mints != 1 || revokes != 0 {
					f.Fatalf("installation result %d", result.Code)
				}
				return
			}
			if result.Code < 400 || len(rows) != 0 || result.Header().Get("Location") != "" {
				f.Fatal("stored a stale installation")
			}
			switch test {
			case "inside-install":
				if mints != 1 || revokes != 1 {
					f.Fatal("unfinished installation must revoke only its own grant")
				}
			case "reading-install":
				if reads != 1 || mints != 0 || revokes != 0 {
					f.Fatal("mint after loss of authority")
				}
			default:
				if reads+mints+revokes != 0 {
					f.Fatal("stale flow reached the forge")
				}
			}
		})
	}
}
