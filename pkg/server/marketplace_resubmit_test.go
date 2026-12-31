package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/marketplace"
)

// A cloud re-submit replaces an entry only for its submitter, a teammate of
// the team owning an org-scoped entry, or a super-admin, and every replace
// keeps the entry's submitter and owning team; another account's re-submit
// of the same slug is refused and changes nothing.
func TestMarketplace_CloudResubmitKeepsTheOwner(t *testing.T) {
	repo := t.TempDir()
	writeFixtureBundle(t, repo, "resubbot")
	srv := newCloudMarketplaceServer(t)
	owner := &auth.Identity{UserID: "u-owner", TeamID: "team-a"}
	teammate := &auth.Identity{UserID: "u-mate", TeamID: "team-a"}
	outsider := &auth.Identity{UserID: "u-out", TeamID: "team-b"}
	admin := &auth.Identity{UserID: "u-root", TeamID: "team-root", IsSuperAdmin: true}
	submit := func(id *auth.Identity, scope string) (int, string) {
		t.Helper()
		rec := doAs(t, srv, id, http.MethodPost, "/api/v1/marketplace/submit", `{"repo_url":"`+repo+`","scope":"`+scope+`"}`)
		return rec.Code, rec.Body.String()
	}
	stored := func(slug string) marketplace.Entry {
		t.Helper()
		e, ok, err := srv.marketplace.Get(t.Context(), slug)
		if err != nil || !ok {
			t.Fatalf("Get(%q) = %v, %v", slug, ok, err)
		}
		return *e
	}
	if code, body := submit(owner, "public"); code != http.StatusOK {
		t.Fatalf("owner submit = %d %s", code, body)
	}
	if code, body := submit(owner, "org"); code != http.StatusOK {
		t.Fatalf("owner org submit = %d %s", code, body)
	}
	steps := []struct {
		name string
		id   *auth.Identity
		scope,
		slug string
		want int
	}{
		{"the owner again", owner, "public", "resubbot", http.StatusOK},
		{"an outsider on the public entry", outsider, "public", "resubbot", http.StatusConflict},
		{"a teammate on the public entry", teammate, "public", "resubbot", http.StatusConflict},
		{"a teammate on the team's org entry", teammate, "org", "resubbot@team-a", http.StatusOK},
		{"a super-admin on the public entry", admin, "public", "resubbot", http.StatusOK},
	}
	for _, st := range steps {
		code, body := submit(st.id, st.scope)
		if code != st.want {
			t.Fatalf("%s: submit = %d %s, want %d", st.name, code, body, st.want)
		}
		if code == http.StatusConflict && !strings.Contains(body, "belongs to another submitter") {
			t.Fatalf("%s: refusal %s does not name the owner rule", st.name, body)
		}
		if got := stored(st.slug); got.SubmittedBy != "u-owner" || got.OrgID != "team-a" {
			t.Fatalf("%s: stored entry is now by %q of %q, want u-owner of team-a", st.name, got.SubmittedBy, got.OrgID)
		}
	}
}

// A submitted name whose slug holds the org-scope separator is refused, for
// a bot and for a plugin: no public entry takes the slug another team's
// org-scoped entry of that name would use.
func TestMarketplace_SubmitRefusesTheOrgSeparatorInAName(t *testing.T) {
	srv := newCloudMarketplaceServer(t)
	user := &auth.Identity{UserID: "u1", TeamID: "team-a"}
	bot := t.TempDir()
	writeFixtureBundle(t, bot, "name@team-b")
	plugin := t.TempDir()
	writePluginFixtureDir(t, plugin, "name@team-b")
	for name, repo := range map[string]string{"bot": bot, "plugin": plugin} {
		rec := doAs(t, srv, user, http.MethodPost, "/api/v1/marketplace/submit", `{"repo_url":"`+repo+`","scope":"public"}`)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "must not contain") {
			t.Fatalf("%s named name@team-b: submit = %d %s, want 400 refusing the separator", name, rec.Code, rec.Body.String())
		}
		if _, ok, err := srv.marketplace.Get(t.Context(), "name@team-b"); err != nil || ok {
			t.Fatalf("%s: the slug was taken (ok=%v err=%v)", name, ok, err)
		}
	}
}
