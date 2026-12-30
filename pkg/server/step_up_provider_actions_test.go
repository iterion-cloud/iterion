package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

func providerWorld(f *policyFixture, second bool) string {
	f.Helper()
	ctx := f.Context()
	if second {
		seedTeamInOrg(f.T, f.a, "tz", "ox")
	}
	primary, err := f.a.firstTeamInOrg(ctx, "ox")
	if err != nil {
		f.Fatal(err)
	}
	other := primary
	if second {
		other = "tx"
		if primary == "tx" {
			other = "tz"
		}
	}
	for _, p := range []orgsso.OrgSSOProvider{
		{ID: "q", TenantID: other, Kind: orgsso.KindOIDC, Enabled: true, IssuerURL: "https://q.example.test", ClientID: "app", DefaultRole: identity.RoleMember, CreatedAt: time.Now()},
		{ID: "p", TenantID: primary, Kind: orgsso.KindOIDC, Enabled: true, IssuerURL: "https://p.example.test", ClientID: "app", DefaultRole: identity.RoleMember, CreatedAt: time.Now()},
	} {
		if err := f.providers.Create(ctx, p); err != nil {
			f.Fatal(err)
		}
		f.evidence.Catalog = append(f.evidence.Catalog, auth.ProviderFact{ID: p.ID, TeamID: p.TenantID, Kind: p.Kind, DefaultRole: p.DefaultRole})
	}
	for _, s := range []*Server{f.a, f.b} {
		s.orgSSO = f.providers
		s.registerOrgSSORoutes()
	}
	return other
}

func providerEdit(name string) string {
	return `{"enabled":true,"display_name":"edited","issuer_url":"https://` + name + `.example.test","client_id":"app"}`
}

func migratedProviderCases(t *testing.T, transport bool) {
	for _, test := range []string{"W148/OtherProvider", "W155/OwnProvider"} {
		policyScenario(t, test, false, "", func(f *policyFixture) {
			ctx := f.Context()
			other := test == "W148/OtherProvider"
			qTeam := providerWorld(f, other)
			uid := f.member.User.ID
			role := identity.OrgRoleAdmin
			if other {
				role = identity.OrgRoleOwner
			}
			// Model rows published before writer annotations existed. The first
			// grant is manual. Only the second team's grant came through q.
			must := func(err error) {
				f.Helper()
				if err != nil {
					f.Fatal(err)
				}
			}
			q := (orgsso.OrgSSOProvider{ID: "q"}).OIDCSlug()
			must(f.users.UpsertOIDCLink(ctx, identity.OIDCLink{UserID: uid, Provider: q, ProviderUserID: "linked", CreatedAt: time.Now(), SessionLineage: "old"}))
			primary, err := f.a.firstTeamInOrg(ctx, "ox")
			must(err)
			must(f.users.UpsertMembership(ctx, identity.Membership{UserID: uid, TeamID: primary, Role: identity.RoleAdmin}))
			if other {
				must(f.users.UpsertMembership(ctx, identity.Membership{UserID: uid, TeamID: qTeam, Role: identity.RoleMember, Source: identity.MembershipSourceOIDCSSO}))
			}
			must(f.users.UpsertOrgMembership(ctx, identity.OrgMembership{UserID: uid, OrgID: "ox", Role: role}))
			time.Sleep(time.Second)
			for _, s := range []*Server{f.a, f.b} {
				f.armRecords(s)
			}
			login, err := f.a.authSvc.Login(ctx, policyMemberEmail, fixturePassword, "ua", "ip")
			must(err)
			grant, err := f.users.GetOrgMembership(ctx, uid, "ox")
			must(err)
			if grant.Provenance == nil || !grant.Provenance.Anchors.Equal(mfa.Anchors{mfa.ProviderAnchor("ox", q)}) {
				f.Fatal("missing migrated grant source")
			}
			team, err := f.users.GetMembership(ctx, uid, primary)
			must(err)
			if team.Provenance == nil || len(team.Provenance.Anchors) != 0 {
				f.Fatal("unrelated credential projected onto team grant")
			}
			fresh := f.enrollAccount(login, false)
			armStoredRoutes(f)
			target, status := "q", 403
			if other {
				target, status = "p", 200
			}
			if !transport {
				id, err := f.a.signer.Verify(fresh.AccessToken)
				must(err)
				u, err := f.users.GetUser(ctx, uid)
				must(err)
				called := false
				_, err = f.b.authSvc.GrantMutation(auth.WithAdmission(ctx, u), id, auth.GrantChange{Kind: "update_provider", OrgID: "ox", OrgOnly: true, TeamID: primary, Provider: (orgsso.OrgSSOProvider{ID: target}).OIDCSlug()}, func(context.Context) error { called = true; return nil })
				if other {
					must(err)
				}
				if called != other || !other && !errors.Is(err, auth.ErrAdminThroughProvider) {
					f.Fatal("wrong authority at provider change")
				}
				return
			}
			path := branchProviders + "/" + target
			f.do(f.b, fresh.AccessToken, "PATCH", path, providerEdit(target), status)
			row, err := f.providers.Get(ctx, target)
			must(err)
			if (row.DisplayName == "edited") != other {
				f.Fatal("wrong stored provider edit")
			}
			if !other {
				f.do(f.a, f.admin.AccessToken, "PATCH", path, providerEdit(target), 200)
				row, err = f.providers.Get(ctx, target)
				must(err)
				if row.DisplayName != "edited" {
					f.Fatal("independent grant failed")
				}
			}
		})
	}
}

func providerActions(t *testing.T) {
	policyWitness(t, "W27/CrossProvider", func(f *policyFixture) {
		ctx := f.Context()
		providerWorld(f, false)
		google := oidc.ExternalUser{Provider: "google", Subject: "google-link", Email: "cross-provider@example.test", AuthTime: time.Now()}
		first, err := f.a.authSvc.LoginWithExternal(ctx, google, "ua", "ip")
		if err != nil {
			f.Fatal(err)
		}
		id, err := f.a.signer.Verify(first.AccessToken)
		if err != nil {
			f.Fatal(err)
		}
		q := oidc.ExternalUser{Provider: "oidc-org-q", Subject: "org-link", Email: google.Email, AuthTime: time.Now()}
		if _, err = f.a.authSvc.ConnectExternal(ctx, q, id.UserID, id.SessionLineage, id.SessionGeneration); err != nil {
			f.Fatal(err)
		}
		armStoredRoutes(f)
		login, err := f.a.authSvc.LoginWithExternalForOrg(ctx, q, "tx", "q", "ua", "ip")
		if err != nil || login.Restricted || login.ActiveTeamID != "tx" {
			f.Fatal("wrong organization opening")
		}
		f.do(f.b, login.AccessToken, "GET", policyMe, "", 200)
		f.do(f.b, login.AccessToken, "POST", stepUpBegin, "", 403)
		f.do(f.b, login.AccessToken, "DELETE", "/api/me/sso/links/google/google-link", "", 403)
		if _, err = f.a.authStore().GetOIDCLink(ctx, google.Provider, google.Subject); err != nil {
			f.Fatal("cross-provider proof removed link")
		}
	})
	policyWitness(t, "W24/ExcludeProvider", func(f *policyFixture) {
		ctx := f.Context()
		providerWorld(f, false)
		p := oidc.ExternalUser{Provider: "oidc-org-p", Subject: "owner", Email: "provider-admin@example.test", AuthTime: time.Now()}
		login, err := f.a.authSvc.LoginWithExternalForOrg(ctx, p, "tx", "p", "ua", "ip")
		if err != nil {
			f.Fatal(err)
		}
		seedOrgRow(f.T, f.a, login.User.ID, "ox", identity.OrgRoleOwner)
		f.admin = f.enrollAccount(f.admin, false)
		armStoredRoutes(f)
		f.do(f.b, login.AccessToken, "PATCH", branchProviders+"/p", providerEdit("p"), 403)
		f.do(f.a, login.AccessToken, "PATCH", branchProviders+"/q", providerEdit("q"), 200)
		f.do(f.a, f.admin.AccessToken, "PATCH", branchProviders+"/p", providerEdit("p"), 200)
	})
	policyWitness(t, "W46/Grace", func(f *policyFixture) {
		q, _ := branchFixture(f, false)
		f.do(f.a, q.AccessToken, "GET", policyPlatform, "", 200)
		f.do(f.b, q.AccessToken, "PUT", "/api/orgs/ox/price-feeds", priceFeedPutBody("fixture-price-source"), 403)
	})
	policyWitness(t, "W170/LiftConfigAge", func(f *policyFixture) {
		providerWorld(f, false)
		member, _ := storedPrimaryForAction(f)
		f.put(policyPlatform, `{"categories":{"sign_in_config":{"max_age_seconds":0}}}`)
		armed := f.mint(member.AccessToken, "tx")
		armStoredRoutes(f)
		f.do(f.b, armed.Token, "PATCH", branchProviders+"/q", providerEdit("q"), 200)
		f.do(f.b, armed.Token, "POST", stepUpBegin, "", 403)
	})
}

func storedPrimaryForAction(f *policyFixture) (auth.LoginResult, policyAnswers) {
	f.Helper()
	ctx := f.Context()
	p := oidc.ExternalUser{Provider: "oidc-org-p", Subject: "owner", Email: "provider-admin@example.test", AuthTime: time.Now()}
	login, err := f.a.authSvc.LoginWithExternalForOrg(ctx, p, "tx", "p", "ua", "ip")
	if err != nil {
		f.Fatal(err)
	}
	seedOrgRow(f.T, f.a, login.User.ID, "ox", identity.OrgRoleOwner)
	return f.firstEnrollment(f.b, login, false)
}
