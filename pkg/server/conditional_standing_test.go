package server

import (
	"context"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/configshare"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/marketplace"
	"github.com/iterion-cloud/iterion/pkg/pricefeed"
)

const branchProviders = "/api/orgs/ox/sso/providers"
const branchGitHub = `{"kind":"github","enabled":true,"grants":[{"github_org":"acme","team_slug":"eng","role":"member","verified":true}]}`

func branchFixture(f *policyFixture, local bool) (auth.LoginResult, string) {
	f.Helper()
	ctx := f.Context()
	f.put(policyPlatform, `{"grace_seconds":3600}`)
	team := "ty"
	if local {
		team = "tx"
	}
	for _, p := range []orgsso.OrgSSOProvider{
		{ID: "q", TenantID: team, Kind: orgsso.KindOIDC, Enabled: true, IssuerURL: "https://q.example.test", ClientID: "app", DefaultRole: identity.RoleMember, CreatedAt: time.Now()},
		{ID: "p", TenantID: "tx", Kind: orgsso.KindOIDC, Enabled: true, IssuerURL: "https://p.example.test", ClientID: "app", DefaultRole: identity.RoleMember, CreatedAt: time.Now()},
	} {
		if err := f.providers.Create(ctx, p); err != nil {
			f.Fatal(err)
		}
		f.evidence.Catalog = append(f.evidence.Catalog, auth.ProviderFact{ID: p.ID, TeamID: p.TenantID, Kind: p.Kind, DefaultRole: p.DefaultRole})
	}
	principal := oidc.ExternalUser{Provider: "oidc-org-q", Subject: "q-admin", Name: "admin", Email: "q-admin@example.test"}
	first, err := f.a.authSvc.LoginWithExternalForOrg(ctx, principal, team, "q", "ua", "ip")
	if err != nil {
		f.Fatal(err)
	}
	u, err := f.a.authStore().GetUser(ctx, first.User.ID)
	if err != nil {
		f.Fatal(err)
	}
	yes := true
	u.Provenance.SetPlatformRole(yes, time.Now())
	if _, err = f.a.authStore().PatchUser(ctx, u.ID, identity.UserPatch{IsSuperAdmin: &yes, Provenance: u.Provenance}); err != nil {
		f.Fatal(err)
	}
	if local {
		seedOrgRow(f.T, f.a, u.ID, "ox", identity.OrgRoleAdmin)
	}
	pat := f.mint(f.admin.AccessToken, "")
	feeds := pricefeed.NewMemoryConfigStore()
	states := pricefeed.NewMemoryStateStore()
	for _, s := range []*Server{f.a, f.b} {
		s.orgSSO = f.providers
		s.registerOrgSSORoutes()
		s.priceFeedConfigs, s.priceFeedStates = feeds, states
		s.priceFeedTransitions = map[string]string{}
		s.registerPriceFeedRoutes()
	}
	armStoredRoutes(f)
	q, err := f.b.authSvc.LoginWithExternalForOrg(ctx, principal, team, "q", "ua", "ip")
	if err != nil || q.Restricted || q.ActiveTeamID != team {
		f.Fatal("expected ordinary full session in grace")
	}
	id, err := f.a.signer.Verify(q.AccessToken)
	if err != nil || !id.IsSuperAdmin {
		f.Fatal("missing platform role")
	}
	return q, pat.Token
}

func platformBranchCases(t *testing.T) {
	policyWitness(t, "W71/Branch", func(f *policyFixture) {
		q, _ := branchFixture(f, true)
		f.do(f.a, q.AccessToken, "GET", branchProviders, "", 200)
		f.do(f.b, q.AccessToken, "POST", branchProviders, branchGitHub, 403)
		added := policyResult[orgSSOProviderView](f.T, f.do(f.a, f.admin.AccessToken, "POST", branchProviders, branchGitHub, 200))
		if len(added.Grants) != 1 || !added.Grants[0].Verified {
			f.Fatal("independent override was not applied")
		}
	})
	policyWitness(t, "W102/PlatformFallback", func(f *policyFixture) {
		q, pat := branchFixture(f, false)
		const path = "/api/orgs/ox/price-feeds"
		body := priceFeedPutBody("fixture-price-source")
		f.do(f.a, q.AccessToken, "PUT", path, body, 403)
		f.do(f.a, q.AccessToken, "POST", branchProviders, branchGitHub, 403)
		f.do(f.a, q.AccessToken, "DELETE", branchProviders+"/p", "", 403)
		if _, err := f.providers.Get(f.Context(), "p"); err != nil {
			f.Fatal("provider disappeared")
		}
		f.do(f.b, f.admin.AccessToken, "PUT", path, body, 200)
		f.do(f.a, pat, "PUT", path, body, 403)
		f.do(f.b, f.admin.AccessToken, "DELETE", branchProviders+"/p", "", 204)
	})
	policyWitness(t, "W123/SwitchNoGrant", func(f *policyFixture) {
		q, _ := branchFixture(f, false)
		switched := policyResult[AuthSessionResponse](f.T, f.do(f.a, q.AccessToken, "POST", "/api/auth/me/org/ox", "", 200))
		id, err := f.b.signer.Verify(switched.AccessToken)
		if err != nil || id.OrgID != "ox" || id.OrgRole != "" || id.Role != "" || !id.IsSuperAdmin {
			f.Fatal("platform switch invented a local grant")
		}
		f.do(f.b, switched.AccessToken, "PATCH", branchProviders+"/p", `{"issuer_url":"https://p.example.test","client_id":"app","display_name":"edited"}`, 403)
	})
}

type conditionalShareFile struct {
	file          forge.FileRef
	writes        int
	before, after func()
}

func (c *conditionalShareFile) GetFile(context.Context, string, string, string) (forge.FileRef, error) {
	if f := c.before; f != nil {
		c.before = nil
		f()
	}
	return c.file, nil
}
func (c *conditionalShareFile) PutFile(_ context.Context, repo string, p forge.PutFile) (forge.FileRef, error) {
	if repo != "o/r" || p.Path != "settings.json" || p.Branch != "main" || p.PrevSHA != c.file.SHA {
		return forge.FileRef{}, forge.ErrFileConflict
	}
	c.writes++
	sha := "written"
	if c.writes == 2 {
		sha = "old"
	}
	c.file = forge.FileRef{SHA: sha, Content: p.Content}
	out := c.file
	if f := c.after; f != nil {
		c.after = nil
		f()
	}
	return out, nil
}

func TestConditionalSharePublication(t *testing.T) {
	for _, when := range []string{"before", "after", "moved", "same-revision", "policy", "success"} {
		policyWitness(t, when, func(f *policyFixture) {
			ctx := f.Context()
			seedOrg(f.T, f.a, "oz", "org-z")
			seedTeamInOrg(f.T, f.a, "tz", "oz")
			f.put(policyPlatform, `{"grace_seconds":3600}`)
			armStoredRoutes(f)
			shares := configshare.NewMemoryStore()
			sh := &configshare.Share{ID: "sh", TenantID: "tz", BotID: "feed", RepoURL: "https://github.com/o/r", RepoRef: "main", ConfigPath: "settings.json", Category: "a11y", Enabled: true, AllowedPaths: []string{"categories.a11y.editorial"}}
			if err := shares.Create(ctx, sh); err != nil {
				f.Fatal(err)
			}
			const original = `{"categories":{"a11y":{"editorial":"original"}}}`
			file := &conditionalShareFile{file: forge.FileRef{Content: []byte(original), SHA: "old"}}
			revoke := func() {
				if err := f.b.authSvc.Logout(ctx, f.admin.RefreshToken); err != nil {
					f.Fatal(err)
				}
			}
			f.a.configShares = shares
			f.a.configShareSvc = configshare.NewService(shares)
			f.a.configShareFC = func(context.Context, *configshare.Share) (forge.FileClient, error) { return file, nil }
			f.a.registerConfigEditorRoutes()
			wantStatus, writes, sha, count := 401, 0, "old", 0
			switch when {
			case "before":
				file.before = revoke
			case "after":
				file.after = revoke
				writes = 2
			case "moved":
				file.after = func() { revoke(); file.file = forge.FileRef{SHA: "other", Content: []byte("another edit")} }
				writes, sha = 1, "other"
			case "same-revision":
				file.after = func() { revoke(); file.file.Content = []byte("other content") }
				writes, sha = 1, "written"
			case "policy":
				file.after = func() {
					other := *sh
					other.RepoRef = "other"
					if err := shares.Update(ctx, &other); err != nil {
						f.Fatal(err)
					}
				}
				wantStatus, writes = 409, 2
			case "success":
				wantStatus, writes, sha, count = 200, 1, "written", 1
			}
			f.do(f.a, f.admin.AccessToken, "PATCH", "/api/teams/tz/config-editor/shares/sh/config", `{"patch":{"categories":{"a11y":{"editorial":"updated"}}},"sha":"old"}`, wantStatus)
			if file.writes != writes || file.file.SHA != sha || sha == "old" && string(file.file.Content) != original {
				f.Fatal("wrong publication or restoration")
			}
			deliveries, err := shares.ListDeliveries(ctx, "sh", 5)
			if err != nil || len(deliveries) != count {
				f.Fatal("invalid committed delivery count")
			}
		})
	}
}

func TestActionTargets(t *testing.T) {
	ctx := t.Context()
	listings, err := marketplace.NewJSONStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{marketplace: listings, forgeConnections: connection.NewMemoryForgeStore()}
	entry := marketplace.Entry{Slug: "sample", Status: marketplace.StatusPending}
	if err = listings.Upsert(ctx, entry); err != nil {
		t.Fatal(err)
	}
	old, ok, err := listings.Get(ctx, entry.Slug)
	if !ok || err != nil {
		t.Fatal("missing listing")
	}
	if err = s.matchListing(ctx, entry.Slug, nil); err != errPlatformCAS {
		t.Fatal("insert overwrote an existing listing")
	}
	old.Installs++
	if err = s.matchListing(ctx, entry.Slug, old); err != nil {
		t.Fatal("usage invalidated a listing decision")
	}
	entry.Status = marketplace.StatusApproved
	if err = listings.Upsert(ctx, entry); err != nil {
		t.Fatal(err)
	}
	if err = s.matchListing(ctx, entry.Slug, old); err != errPlatformCAS {
		t.Fatal("moderation relied on a stale listing")
	}
	conn := forge.Connection{ID: "one", TenantID: "team", Provider: forge.ProviderGitHub, Status: forge.StatusActive, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	proofs := []controlProof{{id: conn.ID, created: conn.CreatedAt, updated: conn.UpdatedAt}}
	if err = s.forgeConnections.Create(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if err = s.checkSSOProofs(ctx, "team", proofs); err != nil {
		t.Fatal("unchanged control proof refused")
	}
	if err = s.forgeConnections.Update(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if err = s.checkSSOProofs(ctx, "team", proofs); err != errPlatformCAS {
		t.Fatal("replacement inherited provider control")
	}
}
