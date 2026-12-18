package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/marketplace"
	"github.com/iterion-cloud/iterion/pkg/plugin"
)

func TestPluginAuthorityAfterSwap(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITERION_HOME", home)
	repo := t.TempDir()
	writePluginFixtureDir(t, repo, "demo")
	a, b, admin, demote := platformReplicas(t)
	ctx, err := auth.WithActID(auth.WithIdentity(t.Context(), admin), "")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/plugins/install", nil)
	guard := a.pluginGuard(req, "plugin.install", []string{repo})
	commit := guard.Commit
	calls := 0
	guard.Commit = func() (bool, error) {
		calls++
		if _, err := os.Stat(filepath.Join(home, "plugins", "demo", "plugin.yaml")); err != nil {
			t.Fatal("expected tentative install")
		}
		demote()
		return commit()
	}
	_, replay, err := plugin.Installing(plugin.InstallOptions{Source: repo}).Apply(ctx, guard)
	if calls != 1 || replay || !errors.Is(err, auth.ErrNotDerivable) {
		t.Fatalf("post-swap demotion: %v", err)
	}
	if _, err = os.Stat(filepath.Join(home, "plugins", "demo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("demotion left installation")
	}
	w := httptest.NewRecorder()
	if _, ok := b.pluginChange(w, req, "plugin.install", plugin.Installing(plugin.InstallOptions{Source: repo}), repo); ok || w.Code != http.StatusForbidden {
		t.Fatal("demoted writer passed on another replica")
	}
}

func TestPluginMutationReplay(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITERION_HOME", home)
	repo := t.TempDir()
	writePluginFixtureDir(t, repo, "demo")
	a, b, admin, demote := platformReplicas(t)
	actor := auth.WithIdentity(t.Context(), admin)
	ctx, err := auth.WithActID(actor, "")
	if err != nil {
		t.Fatal(err)
	}
	call := func(s *Server, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/plugins/install", strings.NewReader(`{"source":"`+filepath.ToSlash(path)+`"}`))
		rec := httptest.NewRecorder()
		s.handlePluginInstall(rec, req)
		return rec
	}
	if rec := call(a, repo); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"name":"demo"`) {
		t.Fatalf("initial install status %d", rec.Code)
	}
	if err := os.WriteFile(filepath.Join(repo, plugin.ManifestFile), []byte("invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rec := call(b, repo); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"done":true`) || strings.Contains(rec.Body.String(), `"plugin"`) {
		t.Fatalf("replayed installation disclosed a result or fetched the source, status %d", rec.Code)
	}
	if rec := call(b, t.TempDir()); rec.Code != 422 {
		t.Fatalf("substituted source got %d", rec.Code)
	}
	ctx, err = auth.WithActID(actor, "")
	if err != nil {
		t.Fatal(err)
	}
	uninstall := func(s *Server) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodDelete, "/api/v1/plugins/demo", nil)
		req.SetPathValue("name", "demo")
		w := httptest.NewRecorder()
		s.handlePluginUninstall(w, req)
		return w
	}
	if w := uninstall(b); w.Code != 200 || !strings.Contains(w.Body.String(), `"removed":true`) {
		t.Fatal("uninstall failed")
	}
	if w := uninstall(a); w.Code != 200 || !strings.Contains(w.Body.String(), `"done":true`) {
		t.Fatal("uninstall was repeated")
	}
	demote()
	if w := uninstall(b); w.Code != 403 {
		t.Fatalf("revoked actor read a receipt: %d", w.Code)
	}
}

func TestPluginMutationBindingExcludesCredentials(t *testing.T) {
	if pluginSourceIdentity("https://user:test@example.test/repo.git?x=test#query") != "https://example.test/repo.git" {
		t.Fatal("credential material in source identity")
	}
}

func TestPluginMutationCloudSubmitRechecks(t *testing.T) {
	repo := t.TempDir()
	writePluginFixtureDir(t, repo, "demo")
	a, _, admin, demote := platformReplicas(t)
	a.cfg.Mode = "cloud"
	registry, err := marketplace.NewJSONStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a.marketplace = registry
	a.marketplaceInspect = marketplace.InspectSource
	old := marketplace.Entry{Slug: "demo", Name: "demo", Kind: marketplace.KindPlugin, SubmittedBy: "owner", Scope: marketplace.ScopePublic, RepoURL: "prior"}
	if err = registry.UpsertGuarded(t.Context(), old, marketplace.WriteGuard{Any: true}); err != nil {
		t.Fatal(err)
	}
	demote()
	ctx, err := auth.WithActID(auth.WithIdentity(t.Context(), admin), "")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/marketplace/submit", strings.NewReader(`{"repo_url":"`+filepath.ToSlash(repo)+`","scope":"public"}`))
	w := httptest.NewRecorder()
	a.handleMarketplaceSubmit(w, req)
	row, found, err := registry.Get(ctx, "demo")
	if err != nil || !found || row.RepoURL != old.RepoURL || w.Code != http.StatusConflict {
		t.Fatalf("demoted writer changed listing, status %d", w.Code)
	}
}
