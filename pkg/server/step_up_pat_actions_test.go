package server

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

func patActionCases(t *testing.T) {
	activationCases(t)
	t.Run("W23/PinSelection", func(t *testing.T) { pinAndDefault(t, true) })
	for _, platform := range []bool{false, true} {
		name := "Member"
		if platform {
			name = "Admin"
		}
		policyWitness(t, "W135/Exemption/"+name, func(f *policyFixture) {
			f.selectTeam("ty")
			f.admin = f.enrollAccount(f.admin, false)
			admin := f.admin.AccessToken
			user := "/api/admin/users/" + f.member.User.ID
			if platform {
				f.do(f.a, admin, "PATCH", user, `{"is_super_admin":true}`, 200)
			}
			f.put(policyPlatform, `{"grace_seconds":0,"categories":{"credentials":{"minimum":"aal2"}}}`)
			f.put(policyOrg, policyOrgRequire)
			armStoredRoutes(f)
			grant := fmt.Sprintf(`{"revision":0,"expires_at":%q,"reason":"temporary access"}`, time.Now().Add(time.Hour).Format(time.RFC3339Nano))
			f.do(f.b, admin, "PUT", user+"/mfa/exemption", grant, 200)
			login := f.signIn("ty", "", "", platform)
			if platform {
				f.code(f.do(f.b, login.AccessToken, "GET", policyPlatform, "", 403), "restricted_session")
				return
			}
			f.do(f.b, login.AccessToken, "GET", policyReadY, "", 200)
			f.code(f.do(f.a, login.AccessToken, "POST", "/api/me/api-keys", storedKeyBody, 403, tenantScopeHeader, "ty"), "step_up_required")
		})
	}
	policyWitness(t, "W22/PinAndAges", func(f *policyFixture) {
		// The two credentials differ in their frozen assurance, not their grants.
		seedTeamGrant(f.T, f.a, f.member.User.ID, "tx", identity.RoleAdmin)
		seedOrgRow(f.T, f.a, f.member.User.ID, "ox", identity.OrgRoleAdmin)
		old := f.mint(f.member.AccessToken, "tx")
		f.enroll(false)
		f.do(f.b, f.member.AccessToken, "POST", "/api/me/tokens/"+old.PAT.ID+"/enable", "", 200)
		current := f.mint(f.member.AccessToken, "tx")
		f.put(policyX, `{"roles":{"team:admin":{"required":true,"minimum":"aal2"}}}`)
		armStoredRoutes(f)
		f.access(old.Token, policyReadX, 403)
		f.access(current.Token, policyReadX, 200)
		pat := auth.Identity{UserID: f.member.User.ID, Credential: auth.CredentialPAT, CredentialID: current.PAT.ID, TeamPin: "tx", OrgPin: "ox"}
		for _, action := range []mfa.Action{
			{Operation: "account", Target: pat.UserID, Scope: mfa.AccountScope(), Category: mfa.AccountSecurity},
			{Operation: "policies", Target: "ox", Scope: mfa.ScopeForOrg("ox"), Category: mfa.SignInConfig, Grant: mfa.ManageOrg},
			{Operation: "stored", Target: "tx", Scope: mfa.ScopeForTeam("ox", "tx"), Category: mfa.Credentials, Grant: mfa.Manage},
		} {
			if _, err := f.b.authSvc.PlanAction(f.Context(), pat, action); !errors.Is(err, auth.ErrPATPolicy) {
				f.Fatal("a recent frozen proof met an aged category")
			}
		}
		admin := f.mint(f.admin.AccessToken, "tx")
		platform := auth.Identity{UserID: f.admin.User.ID, IsSuperAdmin: true, Credential: auth.CredentialPAT, CredentialID: admin.PAT.ID, TeamPin: "tx", OrgPin: "ox"}
		if _, err := f.b.authSvc.PlanAction(f.Context(), platform, mfa.Action{Operation: "global", Target: "platform", Scope: mfa.PlatformScope(), Category: mfa.Platform}); !errors.Is(err, auth.ErrPATPolicy) {
			f.Fatal("a recent pinned proof met a platform maximum age")
		}
		f.do(f.b, current.Token, "POST", "/api/me/secrets", storedGenericBody, 403)
		f.do(f.b, current.Token, "PUT", "/api/orgs/ox/mfa/policy", policyBody(0, policyRequire), 403)
		f.do(f.b, current.Token, "POST", stepUpBegin, "", 403)
		f.do(f.b, current.Token, "POST", "/api/teams/tx/invitations", `{"email":"new-mate@example.test","role":"member"}`, 200)
	})
	policyWitness(t, "W62/PolicyAge", func(f *policyFixture) {
		key := f.mint(f.admin.AccessToken, "ty").Token
		armStoredRoutes(f)
		f.do(f.a, key, "PUT", policyOrg, policyBody(0, policyRequire), 403)
		if f.get(policyOrg).Revision != 0 {
			f.Fatal("pinned PAT tightened a protected policy")
		}
		f.put(policyOrg, policyRequire)
		f.do(f.b, key, "PUT", policyOrg, policyBody(1, `{}`), 403)
		if f.get(policyOrg).Revision != 1 {
			f.Fatal("PAT relaxed policy")
		}
	})
	policyWitness(t, "W124/PlatformMint", func(f *policyFixture) {
		q, _ := branchFixture(f, false)
		f.do(f.b, q.AccessToken, "POST", "/api/me/tokens", `{"name":"unscoped"}`, 403)
		unpinned := f.mint(f.admin.AccessToken, "")
		path := "/api/me/tokens/" + unpinned.PAT.ID
		f.do(f.b, f.admin.AccessToken, "POST", path+"/disable", "", 200)
		no := false
		if _, err := f.b.authStore().PatchUser(f.Context(), f.admin.User.ID, identity.UserPatch{IsSuperAdmin: &no}); err != nil {
			f.Fatal(err)
		}
		login, err := f.a.authSvc.Login(f.Context(), fixtureEmail, fixturePassword, "ua", "ip")
		if err != nil {
			f.Fatal(err)
		}
		f.do(f.a, login.AccessToken, "POST", path+"/enable", "", 403)
	})
	for _, test := range []string{"W137/FirstFloor", "W243/ReenableThenRenew"} {
		policyWitness(t, test, func(f *policyFixture) {
			ctx := f.Context()
			thief, err := f.b.authSvc.Login(ctx, policyMemberEmail, fixturePassword, "ua", "ip")
			if err != nil {
				f.Fatal(err)
			}
			stolen, owner := f.mint(thief.AccessToken, "ty"), f.mint(f.member.AccessToken, "tx")
			saved, err := f.b.pats.Get(ctx, owner.PAT.ID)
			if err != nil {
				f.Fatal(err)
			}
			f.put(policyX, `{"categories":{"credentials":{"max_age_seconds":300}}}`)
			proofs := f.enroll(false)
			armStoredRoutes(f)
			f.do(f.a, thief.AccessToken, "GET", policyMe, "", 401)
			if _, err = f.a.authSvc.Refresh(ctx, thief.RefreshToken, "ua", "ip"); err == nil {
				f.Fatal("old session refreshed")
			}
			f.do(f.b, stolen.Token, "GET", policyMe, "", 401)
			path := "/api/me/tokens/" + owner.PAT.ID
			f.do(f.a, f.member.AccessToken, "POST", path+"/regenerate", "{}", 409)
			time.Sleep(6 * time.Minute)
			w := f.do(f.b, f.member.AccessToken, "POST", path+"/enable", "", 403)
			step := policyResult[stepUpResponse](f.T, w)
			if step.Category != mfa.Credentials || step.Scope.TeamID != "tx" || step.Challenge == nil {
				f.Fatal("missing proof at the original pin")
			}
			signed := policyResult[AuthSessionResponse](f.T, f.do(f.a, f.member.AccessToken, "POST", stepUpVerify, stepBody(f.T, *step.Challenge, mfa.KindTOTP, proofs.totp()), 200))
			f.do(f.b, signed.AccessToken, "POST", path+"/enable", "", 200, "Idempotency-Key", step.ActID)
			live, err := f.a.pats.Get(ctx, owner.PAT.ID)
			if err != nil || live.TokenFloor <= saved.TokenFloor || !reflect.DeepEqual(live.Assurance, saved.Assurance) {
				f.Fatal("re-enable changed proof or missed the floor")
			}
			f.access(owner.Token, policyReadX, 200)
			f.do(f.a, stolen.Token, "GET", policyMe, "", 401)
			next := policyResult[patCreatedView](f.T, f.do(f.a, signed.AccessToken, "POST", path+"/regenerate", "{}", 201))
			f.do(f.b, owner.Token, "GET", policyMe, "", 401)
			if next.PAT.TeamID != "tx" {
				f.Fatal("regeneration lost pin")
			}
			f.access(next.Token, policyReadX, 200)
		})
	}
	policyWitness(t, "W240/LiftPlatformAge", func(f *policyFixture) {
		f.put(policyPlatform, `{"categories":{"platform":{"max_age_seconds":0}}}`)
		f.enroll(false)
		key := f.mint(f.admin.AccessToken, "").Token
		for _, s := range []*Server{f.a, f.b} {
			s.orgSSO = f.providers
			s.registerOrgSSORoutes()
		}
		armStoredRoutes(f)
		f.do(f.b, key, "POST", branchProviders, branchGitHub, 200)
		grant := "/api/admin/users/" + f.member.User.ID
		f.do(f.a, key, "PATCH", grant, `{"is_super_admin":true}`, 403)
		f.do(f.a, key, "POST", grant+"/reset-password", "", 403)
		f.do(f.b, f.admin.AccessToken, "PATCH", grant, `{"is_super_admin":true}`, 200)
		for _, body := range []string{`{"is_super_admin":false}`, `{"email":"new@example.test"}`, `{"status":"disabled"}`, `{"status":"pending_password_change"}`} {
			f.do(f.a, key, "PATCH", grant, body, 403)
		}
		f.do(f.b, key, "POST", grant+"/erase", "", 403)
		f.do(f.b, f.admin.AccessToken, "PATCH", grant, `{"status":"disabled"}`, 200)
		f.do(f.a, key, "PATCH", grant, `{"status":"active"}`, 403)
	})
	policyWitness(t, "W290/DormantExceptions", func(f *policyFixture) {
		f.put(policyPlatform, `{"grace_seconds":720,"remember_seconds":120}`)
		f.arm()
		// Grace runs from the account's first evaluation after enforcement.
		f.get(policyPlatform)
		time.Sleep(11 * time.Minute)
		for _, raw := range []string{`{"roles":{"super_admin":{"required":false}}}`, `{"categories":{"platform":{"max_age_seconds":0}}}`, `{"broken":["symmetric"]}`} {
			f.code(f.do(f.a, f.admin.AccessToken, "PUT", policyPlatform, policyBody(1, raw), 403), "step_up_required")
		}
		f.put(policyPlatform, `{"grace_seconds":720,"remember_seconds":120,"categories":{"credentials":{"max_age_seconds":60}}}`)
		armStoredRoutes(f)
		time.Sleep(61 * time.Second)
		f.do(f.b, f.admin.AccessToken, "GET", policyPlatform, "", 403)
	})
}

func activationCases(t *testing.T) {
	policyWitness(t, "W61/BeforeBoth", func(f *policyFixture) {
		token := f.mint(f.member.AccessToken, "tx")
		f.do(f.b, token.Token, "POST", "/api/me/api-keys", storedKeyBody, 200, tenantScopeHeader, "tx")
	})
	policyWitness(t, "W76/BetweenSteps", func(f *policyFixture) {
		prior := f.mint(f.member.AccessToken, "tx")
		f.enroll(false)
		f.do(f.b, f.member.AccessToken, "POST", "/api/me/tokens/"+prior.PAT.ID+"/enable", "", 200)
		current := f.mint(f.member.AccessToken, "tx")
		f.put(policyX, policyRequire)
		f.arm()
		f.do(f.b, prior.Token, "POST", "/api/me/api-keys", storedKeyBody, 403, tenantScopeHeader, "tx")
		f.do(f.a, current.Token, "POST", "/api/me/api-keys", storedKeyBody, 200, tenantScopeHeader, "tx")
		f.do(f.a, current.Token, "POST", "/api/me/sessions/revoke-all", "", 204)
		f.do(f.b, current.Token, "GET", policyMe, "", 401)
	})
	policyWitness(t, "W105/PinAndMinimum", func(f *policyFixture) {
		tok := f.mint(f.member.AccessToken, "tx")
		f.put(policyX, `{"categories":{"credentials":{"minimum":"aal2"}}}`)
		armStoredRoutes(f)
		path := "/api/me/tokens/" + tok.PAT.ID
		for _, op := range []string{"enable", "regenerate"} {
			denial := policyResult[stepUpResponse](f.T, f.do(f.a, f.member.AccessToken, "POST", path+"/"+op, "{}", 403, tenantScopeHeader, "ty"))
			if denial.Scope.TeamID != "tx" || denial.Category != mfa.Credentials {
				f.Fatal("minimum did not follow the pinned row")
			}
		}
		f.enroll(false)
		f.do(f.b, f.member.AccessToken, "POST", path+"/enable", "", 200, tenantScopeHeader, "ty")
		next := policyResult[patCreatedView](f.T, f.do(f.a, f.member.AccessToken, "POST", path+"/regenerate", "{}", 201, tenantScopeHeader, "ty"))
		if next.PAT.TeamID != "tx" {
			f.Fatal("regeneration moved the pin")
		}
	})
	policyWitness(t, "W96/AlwaysProtected", func(f *policyFixture) {
		proofs := f.enroll(false)
		login := f.member
		pat := f.mint(login.AccessToken, "tx")
		id, err := f.a.signer.Verify(login.AccessToken)
		if err != nil {
			f.Fatal(err)
		}
		factors, err := f.b.authSvc.ListFactors(f.Context(), id)
		if err != nil {
			f.Fatal(err)
		}
		var factor string
		for _, c := range factors {
			if c.Method == mfa.KindTOTP {
				factor = c.ID
			}
		}
		if factor == "" {
			f.Fatal("missing TOTP")
		}
		path := "/api/me/mfa/factors/" + factor
		time.Sleep(16 * time.Minute)
		stale, err := f.b.authSvc.Refresh(f.Context(), login.RefreshToken, "ua", "ip")
		if err != nil {
			f.Fatal(err)
		}
		f.do(f.a, pat.Token, "DELETE", path, "", 403)
		f.do(f.b, pat.Token, "POST", "/api/me/mfa/recovery", "", 403)
		f.do(f.b, stale.AccessToken, "POST", stepUpBegin, "", 403)
		denial := policyResult[stepUpResponse](f.T, f.do(f.a, stale.AccessToken, "DELETE", path, "", 403))
		if denial.Challenge == nil {
			f.Fatal("no held proof offered")
		}
		signed := policyResult[AuthSessionResponse](f.T, f.do(f.b, stale.AccessToken, "POST", stepUpVerify, stepBody(f.T, *denial.Challenge, mfa.KindTOTP, proofs.totp()), 200))
		f.do(f.a, signed.AccessToken, "DELETE", path, "", 200)
	})
}
