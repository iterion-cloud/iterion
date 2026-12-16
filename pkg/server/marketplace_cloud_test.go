package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/marketplace"
)

func newCloudMarketplaceServer(t *testing.T) *Server {
	t.Helper()
	store, err := marketplace.NewJSONStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := New(Config{
		DisableAuth: true, // skip the auth middleware; we inject identities directly
		Mode:        "cloud",
		Marketplace: store,
	}, iterlog.New(iterlog.LevelError, nil))
	srv.handler = srv.mux
	// The fixtures are local repositories, which the cloud inspector refuses
	// (TestMarketplace_CloudSubmitNeverReadsAServerPath): these tests are
	// about moderation, so they inspect the fixture in place.
	srv.marketplaceInspect = marketplace.InspectSource
	return srv
}

// A cloud submitter names a repository, never a path of the server: a local
// directory holding a valid bot is refused, and nothing of it is read back.
func TestMarketplace_CloudSubmitNeverReadsAServerPath(t *testing.T) {
	repo := t.TempDir()
	writeFixtureBundle(t, repo, "serverpathbot")
	srv := newCloudMarketplaceServer(t)
	srv.marketplaceInspect = nil // production: chosen by mode

	user := &auth.Identity{UserID: "u1", TeamID: "orgA"}
	rec := doAs(t, srv, user, http.MethodPost, "/api/v1/marketplace/submit", `{"repo_url":"`+repo+`","scope":"public"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("cloud submit of a server path = %d, want 400; %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "serverpathbot") {
		t.Fatalf("the refusal carries what the server path holds: %s", rec.Body.String())
	}
	if _, ok, err := srv.marketplace.Get(t.Context(), "serverpathbot"); err != nil || ok {
		t.Fatalf("a server path became an entry: ok=%v err=%v", ok, err)
	}
}

// doAs issues a request carrying the given identity in its context (the
// auth middleware is bypassed in tests, so handlers read it via
// auth.FromContext).
func doAs(t *testing.T, srv *Server, id *auth.Identity, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	if id != nil {
		r = r.WithContext(auth.WithIdentity(r.Context(), *id))
	}
	rec := httptest.NewRecorder()
	srv.handler.ServeHTTP(rec, r)
	return rec
}

func TestMarketplace_CloudModerationFlow(t *testing.T) {
	repo := t.TempDir()
	writeFixtureBundle(t, repo, "cloudbot")
	srv := newCloudMarketplaceServer(t)

	user := &auth.Identity{UserID: "u1", TeamID: "orgA"}
	admin := &auth.Identity{UserID: "root", IsSuperAdmin: true}

	// Config advertises the cloud scope set.
	rec := doAs(t, srv, nil, http.MethodGet, "/api/v1/marketplace/config", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("config = %d; %s", rec.Code, rec.Body.String())
	}
	var cfg marketplaceConfigResponse
	json.Unmarshal(rec.Body.Bytes(), &cfg)
	if cfg.Mode != "cloud" || !cfg.Moderated || len(cfg.Scopes) == 0 {
		t.Fatalf("unexpected config: %+v", cfg)
	}

	// Anonymous submit is rejected (auth required in cloud).
	if rec := doAs(t, srv, nil, http.MethodPost, "/api/v1/marketplace/submit", `{"repo_url":"`+repo+`","scope":"public"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anon submit = %d, want 401", rec.Code)
	}

	// A user submits a public-scope bot → lands pending.
	rec = doAs(t, srv, user, http.MethodPost, "/api/v1/marketplace/submit", `{"repo_url":"`+repo+`","scope":"public"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("submit = %d; %s", rec.Code, rec.Body.String())
	}
	var entry marketplace.Entry
	json.Unmarshal(rec.Body.Bytes(), &entry)
	if entry.Status != marketplace.StatusPending || entry.SubmittedBy != "u1" {
		t.Fatalf("submitted entry not pending/owned: %+v", entry)
	}

	// Anonymous browse does not see the pending entry.
	rec = doAs(t, srv, nil, http.MethodGet, "/api/v1/marketplace/bots", "")
	var list struct {
		Bots []marketplace.Entry `json:"bots"`
	}
	json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list.Bots) != 0 {
		t.Fatalf("anon browse showed pending entry: %+v", list.Bots)
	}

	// The submitter sees their own pending entry.
	rec = doAs(t, srv, user, http.MethodGet, "/api/v1/marketplace/bots", "")
	json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list.Bots) != 1 {
		t.Fatalf("owner browse = %d entries, want 1", len(list.Bots))
	}

	// Moderation queue: a regular user is forbidden; super-admin sees it.
	if rec := doAs(t, srv, user, http.MethodGet, "/api/v1/marketplace/moderation", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("user moderation list = %d, want 403", rec.Code)
	}
	rec = doAs(t, srv, admin, http.MethodGet, "/api/v1/marketplace/moderation", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("admin moderation list = %d; %s", rec.Code, rec.Body.String())
	}
	json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list.Bots) != 1 || list.Bots[0].Slug != "cloudbot" {
		t.Fatalf("moderation queue = %+v", list.Bots)
	}
	// The moderation queue stays whole: the moderator needs the submitter.
	if list.Bots[0].SubmittedBy != "u1" {
		t.Fatalf("moderation queue lost submitted_by: %+v", list.Bots[0])
	}

	// A non-admin cannot approve; the super-admin can.
	if rec := doAs(t, srv, user, http.MethodPost, "/api/v1/marketplace/moderation/cloudbot/approve", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("user approve = %d, want 403", rec.Code)
	}
	if rec := doAs(t, srv, admin, http.MethodPost, "/api/v1/marketplace/moderation/cloudbot/approve", ""); rec.Code != http.StatusOK {
		t.Fatalf("admin approve = %d; %s", rec.Code, rec.Body.String())
	}

	// Now anonymous browse sees the approved public entry.
	rec = doAs(t, srv, nil, http.MethodGet, "/api/v1/marketplace/bots", "")
	json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list.Bots) != 1 || list.Bots[0].Status != marketplace.StatusApproved {
		t.Fatalf("post-approve anon browse = %+v", list.Bots)
	}

	// The public view: the approved entry carries submitted_by (u1) and
	// reviewed_by/reviewed_at (root) in the store, but neither an
	// anonymous reader nor another authenticated user gets them; the
	// submitter and the super-admin still do.
	other := &auth.Identity{UserID: "u2", TeamID: "orgA"}
	decodeList := func(rec *httptest.ResponseRecorder) map[string]any {
		t.Helper()
		var raw struct {
			Bots []map[string]any `json:"bots"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("decode raw list: %v", err)
		}
		if len(raw.Bots) != 1 {
			t.Fatalf("raw list = %d entries; %s", len(raw.Bots), rec.Body.String())
		}
		return raw.Bots[0]
	}
	decodeOne := func(rec *httptest.ResponseRecorder) map[string]any {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("detail = %d; %s", rec.Code, rec.Body.String())
		}
		var raw map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("decode raw detail: %v", err)
		}
		return raw
	}
	assertPublicMarketplaceView(t, "anon browse", decodeList(doAs(t, srv, nil, http.MethodGet, "/api/v1/marketplace/bots", "")))
	assertPublicMarketplaceView(t, "anon detail", decodeOne(doAs(t, srv, nil, http.MethodGet, "/api/v1/marketplace/bots/cloudbot", "")))
	assertPublicMarketplaceView(t, "other user browse", decodeList(doAs(t, srv, other, http.MethodGet, "/api/v1/marketplace/bots", "")))
	assertPublicMarketplaceView(t, "other user detail", decodeOne(doAs(t, srv, other, http.MethodGet, "/api/v1/marketplace/bots/cloudbot", "")))
	assertViewerOnlyKeysPresent(t, "owner browse", decodeList(doAs(t, srv, user, http.MethodGet, "/api/v1/marketplace/bots", "")), "submitted_by", "reviewed_by", "reviewed_at")
	assertViewerOnlyKeysPresent(t, "owner detail", decodeOne(doAs(t, srv, user, http.MethodGet, "/api/v1/marketplace/bots/cloudbot", "")), "submitted_by", "reviewed_by", "reviewed_at")
	assertViewerOnlyKeysPresent(t, "super-admin detail", decodeOne(doAs(t, srv, admin, http.MethodGet, "/api/v1/marketplace/bots/cloudbot", "")), "submitted_by", "reviewed_by", "reviewed_at")
}

// A cloud re-submit updates the submitter's own entry only: another account
// naming the same slug is refused, and the entry stays its owner's.
func TestMarketplace_CloudResubmitKeepsTheOwnersEntry(t *testing.T) {
	repo := t.TempDir()
	writeFixtureBundle(t, repo, "ownedbot")
	srv := newCloudMarketplaceServer(t)
	owner := &auth.Identity{UserID: "u-owner", TeamID: "orgA"}
	other := &auth.Identity{UserID: "u-other", TeamID: "orgB"}
	body := `{"repo_url":"` + repo + `","scope":"public"}`

	if rec := doAs(t, srv, owner, http.MethodPost, "/api/v1/marketplace/submit", body); rec.Code != http.StatusOK {
		t.Fatalf("owner submit = %d; %s", rec.Code, rec.Body.String())
	}
	if rec := doAs(t, srv, other, http.MethodPost, "/api/v1/marketplace/submit", body); rec.Code != http.StatusConflict {
		t.Fatalf("another account's re-submit = %d, want 409; %s", rec.Code, rec.Body.String())
	}
	got, ok, err := srv.marketplace.Get(t.Context(), "ownedbot")
	if err != nil || !ok || got.SubmittedBy != "u-owner" {
		t.Fatalf("entry after a refused re-submit = %+v, %v, %v; want the owner's", got, ok, err)
	}
	if rec := doAs(t, srv, owner, http.MethodPost, "/api/v1/marketplace/submit", body); rec.Code != http.StatusOK {
		t.Fatalf("owner re-submit = %d; %s", rec.Code, rec.Body.String())
	}
}

// A cloud download reads a submitted (git) entry from its repository only:
// an entry whose RepoURL is a path of the server is never packed, while the
// host's own builtin catalog entry still is.
func TestMarketplace_CloudDownloadNeverPacksAServerPath(t *testing.T) {
	repo := t.TempDir()
	writeFixtureBundle(t, repo, "pathbot")
	srv := newCloudMarketplaceServer(t)
	owner := &auth.Identity{UserID: "u-owner", TeamID: "orgA"}
	for _, tc := range []struct {
		slug   string
		source marketplace.Source
		want   int
	}{
		{"pathbot", marketplace.SourceGit, http.StatusBadGateway},
		{"builtinbot", marketplace.SourceBuiltin, http.StatusOK},
	} {
		if err := srv.marketplace.Upsert(t.Context(), marketplace.Entry{
			Slug: tc.slug, Name: tc.slug, RepoURL: repo, Version: "0.1.0", Source: tc.source,
			Status: marketplace.StatusApproved, Scope: marketplace.ScopePublic, SubmittedBy: "u-owner",
		}); err != nil {
			t.Fatal(err)
		}
		rec := doAs(t, srv, owner, http.MethodGet, "/api/v1/marketplace/bots/"+tc.slug+"/download", "")
		if rec.Code != tc.want {
			t.Fatalf("%s download = %d, want %d; %.200s", tc.slug, rec.Code, tc.want, rec.Body.String())
		}
	}
}
