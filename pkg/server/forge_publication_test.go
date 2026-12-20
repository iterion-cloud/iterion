package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Force the other client to commit after the relevant reads, before the
// publication transaction can finish. Each barrier fires only once.
type publicationApps struct {
	forge.OAuthAppStore
	created, deleting func()
}

func (s *publicationApps) Create(ctx context.Context, a forge.ForgeOAuthApp) error {
	if err := s.OAuthAppStore.Create(ctx, a); err != nil {
		return err
	}
	if call := s.created; call != nil && credentialtx.InTransaction(ctx) {
		s.created = nil
		call()
	}
	return nil
}

func (s *publicationApps) Delete(ctx context.Context, id string) error {
	if call := s.deleting; call != nil && credentialtx.InTransaction(ctx) {
		s.deleting = nil
		call()
	}
	return s.OAuthAppStore.Delete(ctx, id)
}

type publicationConnections struct {
	connection.ForgeStore
	updated func(context.Context) error
}

func (s *publicationConnections) Update(ctx context.Context, c connection.ForgeConnection) error {
	if err := s.ForgeStore.Update(ctx, c); err != nil {
		return err
	}
	if call := s.updated; call != nil && credentialtx.InTransaction(ctx) {
		s.updated = nil
		return call(ctx)
	}
	return nil
}

func TestForgePublicationMongo(t *testing.T) {
	for _, name := range []string{"DeleteFirst", "ConnectFirst", "Replace", "Reauthorize", "UseStamp"} {
		t.Run(name, func(t *testing.T) {
			q, _ := stepUpMongoForge(t, identity.RoleOwner, false)
			ctx := store.WithTenant(t.Context(), "tx")
			other := q.newOwner("ox", "tx")
			const path = "/api/teams/tx/forge/oauth-apps/app"
			req := provisionFixture{policyFixture: q.policyFixture}
			access := q.member.AccessToken
			app, err := q.a.forgeOAuthApps.Get(ctx, "app")
			if err != nil {
				t.Fatal("missing app")
			}
			if name == "ConnectFirst" {
				p := q.start(access)
				apps := &publicationApps{OAuthAppStore: q.a.forgeOAuthApps, deleting: func() { q.complete(p, 302) }}
				q.a.forgeOAuthApps = apps
				w := req.call(q.a, other.AccessToken, "DELETE", path, "")
				live, err := apps.Get(ctx, app.ID)
				if apps.deleting != nil || w.Code != 409 || err != nil || live.WriteID != app.WriteID || !live.UpdatedAt.Equal(app.UpdatedAt) || len(q.rows()) != 1 {
					t.Fatal("deletion crossed a committed connection or publication changed the app revision")
				}
				return
			}
			change := func() {
				switch name {
				case "DeleteFirst":
					q.do(q.a, other.AccessToken, "DELETE", path, "", 204)
				case "UseStamp":
					if q.a.forgeOAuthApps.MarkUsed(ctx, "app", time.Now()) != nil {
						t.Fatal("usage stamp failed")
					}
				default:
					app.ClientID = "replacement"
					if q.a.forgeOAuthApps.Update(ctx, app) != nil {
						t.Fatal("replacement failed")
					}
				}
			}
			if name == "Reauthorize" {
				q.complete(q.start(access), 302)
				before := q.rows()[0]
				p := q.fromStart(q.do(q.a, access, "POST", forgeStarterPath+"/"+before.ID+"/reauthorize", "{}", 200))
				hook := &publicationConnections{ForgeStore: q.b.forgeConnections, updated: func(context.Context) error { change(); return nil }}
				q.b.forgeConnections = hook
				w := q.callback(p)
				if hook.updated != nil || w.Code != 409 || q.exchanges.Load() != 2 || !sameForgeTarget(before, q.rows()[0]) {
					t.Fatal("reauthorization crossed an app replacement")
				}
				return
			}
			p := q.start(access)
			hook := &heldForgeInsert{ForgeStore: q.b.forgeConnections, after: change}
			q.b.forgeConnections = hook
			w := q.callback(p)
			if hook.after != nil || q.exchanges.Load() != 1 {
				t.Fatal("missing barrier or repeated exchange")
			}
			live, err := q.a.forgeOAuthApps.Get(ctx, "app")
			if name == "UseStamp" {
				if w.Code != 302 || len(q.rows()) != 1 || err != nil || live.LastUsedAt == nil || live.WriteID != app.WriteID || !live.UpdatedAt.Equal(app.UpdatedAt) {
					t.Fatal("usage stamp invalidated the app or disappeared")
				}
				return
			}
			if name == "DeleteFirst" && !errors.Is(err, forge.ErrOAuthAppNotFound) || name == "Replace" && (err != nil || live.ClientID != app.ClientID) {
				t.Fatal("competing change failed")
			}
			if w.Code != 409 || len(q.rows()) != 0 || w.Header().Get("Location") != "" {
				t.Fatal("connection published across a deleted or replaced app")
			}
		})
	}
}

func TestForgeInstallationPublicationMongo(t *testing.T) {
	q, _ := stepUpMongoForge(t, identity.RoleOwner, false)
	ctx := store.WithTenant(t.Context(), "tx")
	sealed, err := forge.SealForgeAppPrivateKey(q.a.sealer, "gh", testAppKeyPEM(t))
	app := forge.ForgeOAuthApp{ID: "gh", TenantID: "tx", Provider: forge.ProviderGitHub, ProviderAppID: "42", AppSlug: "fixture", SealedPrivateKey: sealed}
	if err != nil || q.a.forgeOAuthApps.Create(ctx, app) != nil {
		t.Fatal("app setup")
	}
	start := q.do(q.a, q.member.AccessToken, "POST", forgeStarterPath, `{"provider":"github","mode":"app","oauth_app_id":"gh"}`, 200)
	u, err := url.Parse(policyResult[forgeConnectResp](t, start).InstallURL)
	if err != nil {
		t.Fatal("installation URL")
	}
	r := httptest.NewRequestWithContext(t.Context(), "GET", "/api/forge/github/app/callback?installation_id=87&state="+url.QueryEscape(u.Query().Get("state")), nil)
	for _, c := range start.Result().Cookies() {
		if strings.HasSuffix(c.Name, forgeAgentBindingCookie) {
			r.AddCookie(c)
		}
	}
	mints, revoked := 0, 0
	q.b.forgeHTTPClient().Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			defer r.Body.Close()
		}
		if r.URL.Host != "api.github.com" {
			t.Fatal("unexpected origin")
		}
		var data string
		switch r.Method + " " + r.URL.Path {
		case "GET /app/installations/87":
			data = `{"id":87,"account":{"login":"team"},"permissions":{"metadata":"read"}}`
		case "POST /app/installations/87/access_tokens":
			mints++
			data = fmt.Sprintf(`{"token":"fixture","expires_at":%q}`, time.Now().UTC().Add(time.Hour).Format(time.RFC3339))
		case "DELETE /installation/token":
			revoked++
			data = "{}"
		default:
			t.Fatal("unexpected installation call")
		}
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(data))}, nil
	})
	hook := &heldForgeInsert{ForgeStore: q.b.forgeConnections, after: func() {
		if q.a.forgeOAuthApps.Delete(ctx, app.ID) != nil {
			t.Fatal("delete during installation")
		}
	}}
	q.b.forgeConnections = hook
	w := httptest.NewRecorder()
	q.b.authMiddleware(q.b.mux).ServeHTTP(w, r)
	if hook.after != nil || mints != 1 || revoked != 1 || w.Code != 409 || len(q.rows()) != 0 {
		t.Fatal("deleted app kept an installation or grant")
	}
}

func TestForgeBorrowedSourceMongo(t *testing.T) {
	q, _ := stepUpMongoForge(t, identity.RoleOwner, false)
	ctx := store.WithTenant(t.Context(), "tx")
	sealed, err := connection.SealForgePAT(q.a.sealer, "source", "synthetic")
	source := forge.Connection{ID: "source", TenantID: "tx", Provider: forge.ProviderGitLab, Kind: forge.KindPAT, ForgeBaseURL: forgeStarterBase, Status: forge.StatusActive, SealedPayload: sealed}
	if err != nil || q.a.forgeConnections.Create(ctx, source) != nil || q.a.forgeOAuthApps.Delete(ctx, "app") != nil {
		t.Fatal("source setup")
	}
	hook := &publicationApps{OAuthAppStore: q.a.forgeOAuthApps, created: func() {
		source.AccountID = "replacement"
		if q.b.forgeConnections.Update(ctx, source) != nil {
			t.Fatal("source update")
		}
	}}
	q.a.forgeOAuthApps = hook
	created, removed := 0, 0
	q.a.forgeHTTPClient().Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			defer r.Body.Close()
		}
		if r.URL.Host != "gitlab.example.test" {
			t.Fatal("unexpected origin")
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v4/applications":
			created++
		case "DELETE /api/v4/applications/97":
			removed++
		default:
			t.Fatal("unexpected provider call")
		}
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"application_id":"created","secret":"synthetic","id":97}`))}, nil
	})
	req := provisionFixture{policyFixture: q.policyFixture}
	w := req.call(q.a, q.member.AccessToken, "POST", "/api/teams/tx/forge/oauth-apps", `{"provider":"gitlab","mode":"auto_from_connection","connection_id":"source"}`)
	apps, err := q.b.forgeOAuthApps.ListByTenant(ctx, "tx")
	if hook.created != nil || created != 1 || q.rows()[0].AccountID != "replacement" {
		t.Fatal("missing registration interleaving")
	}
	if w.Code != 409 || removed != 1 || err != nil || len(apps) != 0 {
		t.Fatal("registration survived replacement of the borrowed connection")
	}
}

func TestForgeAutomaticAvatarMongo(t *testing.T) {
	q, _ := stepUpMongoForge(t, identity.RoleOwner, false)
	uploads := 0
	q.a.forgeHTTPClient().Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			defer r.Body.Close()
		}
		if r.URL.Host != "gitlab.example.test" {
			t.Fatal("unexpected origin")
		}
		var data string
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v4/personal_access_tokens/self":
			data = fmt.Sprintf(`{"scopes":["api"],"active":true,"revoked":false,"expires_at":%q}`, time.Now().AddDate(0, 6, 0).Format("2006-01-02"))
		case "GET /api/v4/user":
			data = `{"id":575,"username":"group_1026_bot_aa","bot":true,"avatar_url":""}`
		case "PUT /api/v4/user/avatar":
			uploads++
			data = `{"avatar_url":"https://gitlab.example.test/uploads/avatar.png"}`
		default:
			t.Fatal("unexpected provider call")
		}
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(data))}, nil
	})
	body := `{"provider":"gitlab","mode":"pat","forge_base_url":"` + forgeStarterBase + `","pat":"glpat-synthetic"}`
	q.do(q.a, q.member.AccessToken, "POST", forgeStarterPath, body, 200)
	rows := q.rows()
	if len(rows) != 1 || uploads != 1 || rows[0].AvatarAppliedAt == nil {
		t.Fatal("expected a single automatic avatar upload after durable creation")
	}
}

func TestForgeSecurityReadPublication(t *testing.T) {
	for _, name := range []string{"Committed", "Revoked", "Replayed", "Aborted", "Uncertain", "Withheld"} {
		policyWitness(t, "Memory/"+name, func(f *policyFixture) {
			q := newFlowFixture(f, false, false)
			q.a.genericSecrets = secrets.NewMemoryGenericSecretStore()
			securityReadPublication(q, name)
		})
		t.Run("Mongo/"+name, func(t *testing.T) {
			q, db := stepUpMongoForge(t, identity.RoleOwner, false)
			generic := secrets.NewMongoGenericSecretStore(db)
			if generic.EnsureSchema(t.Context()) != nil {
				t.Fatal("store setup")
			}
			q.a.genericSecrets = generic
			securityReadPublication(q, name)
		})
	}
}

func securityReadPublication(q *flowFixture, name string) {
	ctx := store.WithTenant(q.Context(), "tx")
	c := forge.Connection{ID: "fresh", TenantID: "tx", Provider: forge.ProviderGitHub, Kind: forge.KindGitHubApp, Status: forge.StatusActive, AccountLogin: "team[bot]", InstallationAccount: "owner", InstallationID: 42}
	if q.b.forgeConnections.Create(ctx, c) != nil {
		q.Fatal("app fixture")
	}
	req := provisionFixture{policyFixture: q.policyFixture}
	call := func() *httptest.ResponseRecorder {
		return req.call(q.a, q.member.AccessToken, "PATCH", forgeStarterPath+"/fresh", `{"security_read_enabled":true}`, strings.Repeat("c", 32))
	}
	mints, undo := 0, 0
	revoke := func() { q.setStatus(identity.UserStatusPendingPasswordChange) }
	q.a.forgeSecurityMint = func(context.Context, forge.Connection) (string, time.Time, error) {
		mints++
		if name == "Revoked" {
			revoke()
		}
		if name == "Replayed" {
			if mints == 2 {
				return "winner", time.Now().Add(time.Hour), nil
			}
			if call().Code != 200 {
				q.Fatal("competing publication failed")
			}
		}
		return "fresh", time.Now().Add(time.Hour), nil
	}
	q.a.forgeHTTPClient().Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.github.com" || r.Method != "DELETE" || r.URL.Path != "/installation/token" || !strings.HasSuffix(r.Header.Get("Authorization"), " fresh") {
			q.Fatal("wrong cleanup target")
		}
		undo++
		return &http.Response{Request: r, StatusCode: 204, Body: http.NoBody}, nil
	})
	hook := &publicationConnections{ForgeStore: q.a.forgeConnections, updated: func(tx context.Context) error {
		switch name {
		case "Withheld":
			credentialtx.AfterCommit(tx, revoke)
		case "Uncertain":
			return auth.ErrCredentialNotDurable
		case "Aborted":
			return errors.New("publication refused")
		}
		return nil
	}}
	q.a.forgeConnections = hook
	w := call()
	rows := q.rows()
	values, err := q.a.genericSecrets.ListByTeam(ctx, "tx", "")
	published := name == "Committed" || name == "Withheld" || name == "Replayed"
	wantMaps := 0
	if published {
		wantMaps = 1
	}
	if len(rows) != 1 || rows[0].SecurityReadEnabled != published || err != nil || len(values) != wantMaps {
		q.Fatal("unexpected local publication")
	}
	if name == "Replayed" {
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"done":true`) || mints != 2 {
			q.Fatal("concurrent request did not receive a receipt")
		}
	} else if mints != 1 || name == "Committed" && w.Code != 200 || name != "Committed" && w.Code < 400 {
		q.Fatal("unexpected mint or response")
	}
	if name != "Revoked" && hook.updated != nil {
		q.Fatal("write hook did not run")
	}
	if name == "Withheld" && strings.Contains(w.Body.String(), "team[bot]") {
		q.Fatal("protected response after revocation")
	}
	wantUndo := 0
	if name == "Revoked" || name == "Replayed" || name == "Aborted" {
		wantUndo = 1
	}
	if undo != wantUndo {
		q.Fatalf("cleanup attempts %d, want %d", undo, wantUndo)
	}
}

// An old connection selected its app by host. A fresh grant belongs to
// the exact app the reauthorization used, including for future deletes.
func TestForgeReauthorizationPinsApp(t *testing.T) {
	run := func(q *flowFixture) {
		q.Helper()
		access := q.member.AccessToken
		q.complete(q.start(access), 302)
		old := q.rows()[0]
		old.OAuthAppID = ""
		if q.a.forgeConnections.Update(store.WithTenant(q.Context(), "tx"), old) != nil {
			q.Fatal("legacy fixture")
		}
		p := q.fromStart(q.do(q.a, access, "POST", forgeStarterPath+"/"+old.ID+"/reauthorize", "{}", 200))
		if q.callback(p).Code != 302 {
			q.Fatal("legacy reauthorization refused")
		}
		req := provisionFixture{policyFixture: q.policyFixture}
		w := req.call(q.a, access, "DELETE", "/api/teams/tx/forge/oauth-apps/app", "")
		if w.Code != 409 || q.rows()[0].OAuthAppID != "app" {
			q.Fatal("new grant lost its app after legacy reauthorization")
		}
	}
	policyWitness(t, "Memory", func(f *policyFixture) { run(newFlowFixture(f, false, false)) })
	t.Run("Mongo", func(t *testing.T) { q, _ := stepUpMongoForge(t, identity.RoleOwner, false); run(q) })
}
