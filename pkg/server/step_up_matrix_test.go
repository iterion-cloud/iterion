package server

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/mfatest"
)

func TestStepUpSessionMatrix(t *testing.T) {
	policyWitness(t, "DesktopChange", func(f *policyFixture) {
		ctx := f.Context()
		f.selectTeam("ty")
		id, err := f.a.signer.Verify(f.member.AccessToken)
		if err != nil {
			f.Fatal("missing account")
		}
		ext := oidc.ExternalUser{Provider: "google", Subject: "matrix-desktop", Email: f.member.User.Email}
		if _, err = f.a.authSvc.ConnectExternal(ctx, ext, id.UserID, id.SessionLineage, id.SessionGeneration); err != nil {
			f.Fatal("cannot link the desktop account")
		}
		f.put(policyPlatform, `{"grace_seconds":0,"roles":{"super_admin":{"required":false}}}`)
		armStoredRoutes(f)
		for _, tighten := range []bool{false, true} {
			d, err := f.a.authSvc.LoginWithExternalDesktop(ctx, ext, "ua", "ip")
			if err != nil || d.Primary == nil || d.PreferredTeamID != "ty" || d.UserID != id.UserID {
				f.Fatal("wrong desktop handoff")
			}
			if tighten {
				f.put(policyY, policyRequire)
			}
			got, err := f.b.authSvc.RedeemDesktopLogin(ctx, d, "ua", "ip")
			if err != nil || got.Restricted != tighten || got.ActiveTeamID != "ty" || got.User.ID != id.UserID || got.RefreshToken == "" {
				f.Fatal("desktop redemption ignored the live policy")
			}
			status := 200
			if tighten {
				status = 403
			}
			f.do(f.a, got.AccessToken, "GET", policyReadY, "", status)
			f.do(f.a, got.AccessToken, "GET", policyReadX, "", 200)
		}
	})
	policyWitness(t, "FirstGrant", func(f *policyFixture) {
		ctx := f.Context()
		f.selectTeam("tx")
		f.put(policyPlatform, `{"grace_seconds":0,"roles":{"super_admin":{"required":false}}}`)
		f.put(policyY, policyRequire)
		armStoredRoutes(f)
		login := f.signIn("tx", "", "", false)
		// Drop the exact default and any personal grant. A later permissive
		// team ensures that only selecting the first remaining grant can win.
		grants, err := f.users.ListMembershipsByUser(ctx, login.User.ID)
		if err != nil {
			f.Fatal("cannot read grants")
		}
		for _, g := range grants {
			if g.TeamID != "ty" {
				if err := f.users.DeleteMembership(ctx, login.User.ID, g.TeamID); err != nil {
					f.Fatal("cannot remove grant")
				}
			}
		}
		time.Sleep(time.Second)
		seedTeamInOrg(f.T, f.a, "later", "ox")
		seedTeamGrant(f.T, f.a, login.User.ID, "later", identity.RoleMember)
		u, err := f.users.GetUser(ctx, login.User.ID)
		if err != nil || u.DefaultTeamID != "tx" {
			f.Fatal("missing stale default")
		}
		fresh, err := f.b.authSvc.Refresh(ctx, login.RefreshToken, "ua", "ip")
		if err != nil || !fresh.Restricted || fresh.ActiveTeamID != "ty" || fresh.User.ID != u.ID || fresh.RefreshToken == "" {
			f.Fatal("renewal ignored its first remaining grant")
		}
		f.do(f.a, fresh.AccessToken, "GET", policyReadY, "", 403)
		f.do(f.a, fresh.AccessToken, "GET", "/api/teams/later/members", "", 200)
	})
	policyWitness(t, "Standalone", func(f *policyFixture) {
		seedTeamInOrg(f.T, f.a, "solo", "")
		seedTeamGrant(f.T, f.a, f.member.User.ID, "solo", identity.RoleMember)
		seedTeamGrant(f.T, f.a, f.admin.User.ID, "solo", identity.RoleAdmin)
		f.put(policyPlatform, `{"grace_seconds":0,"roles":{"super_admin":{"required":false}}}`)
		armStoredRoutes(f)
		f.do(f.a, f.member.AccessToken, "GET", "/api/teams/solo/members", "", 200)
		f.put("/api/teams/solo/mfa/policy", policyRequire)
		f.code(f.do(f.b, f.member.AccessToken, "GET", "/api/teams/solo/members", "", 403), "restricted_session")
		f.do(f.b, f.member.AccessToken, "GET", policyReadX, "", 200)
	})

	policyWitness(t, "W79/RestrictedPassword", func(f *policyFixture) {
		f.selectTeam("ty")
		f.put(policyPlatform, `{"grace_seconds":0,"categories":{"account_security":{"minimum":"aal2"}}}`)
		f.put(policyY, policyRequire)
		armStoredRoutes(f)
		login := f.signIn("ty", "", "", true)
		f.do(f.b, login.AccessToken, "GET", policyReadY, "", 403)
		e := policyResult[beginFactorResponse](f.T, f.do(f.a, login.AccessToken, "POST", stepUpBegin, "", 200))
		body, err := json.Marshal(enrollFactorRequest{ID: e.ID, Ticket: e.Ticket, Code: mfatest.Code(f.T, e.URI, time.Now())})
		if err != nil {
			f.Fatal("cannot encode enrollment")
		}
		got := policyResult[factorResponse](f.T, f.do(f.b, login.AccessToken, "POST", "/api/me/mfa/totp/finish", string(body), 200))
		if got.Restricted == nil || *got.Restricted || got.AccessToken == "" || len(got.Codes) == 0 {
			f.Fatal("first enrollment did not authorize the replacement")
		}
		f.do(f.a, got.AccessToken, "GET", policyReadY, "", 200)
		f.do(f.a, login.AccessToken, "GET", policyMe, "", 401)
	})
	policyWitness(t, "W79/BindingProof", func(f *policyFixture) {
		f.selectTeam("ty")
		// The earlier proof stops counting while another enrolled
		// authenticator remains eligible to meet the new requirement.
		f.enroll(true)
		_, current := f.addTOTP(f.b, f.member, false, mfa.TransportClassical)
		f.put(policyPlatform, `{"grace_seconds":0,"broken":["symmetric_legacy"],"categories":{"account_security":{"minimum":"aal2"}}}`)
		f.put(policyY, policyRequire)
		armStoredRoutes(f)
		time.Sleep(time.Minute)
		access := f.member.AccessToken
		f.code(f.do(f.a, access, "GET", "/api/me/mfa", "", 403), "step_up_required")
		pending := policyResult[stepUpResponse](f.T, f.do(f.b, access, "POST", stepUpBegin, "", 403))
		if pending.ErrorCode != "step_up_required" || pending.Challenge == nil || pending.Category != mfa.AccountSecurity || pending.ProofKind != "held" {
			f.Fatal("enrollment did not request a fresh held proof")
		}
		f.do(f.b, access, "GET", "/api/me/mfa", "", 403)
		var choices int
		for _, c := range pending.Challenge.Factors {
			if c.Kind == mfa.KindTOTP {
				choices++
			}
		}
		if choices != 1 {
			f.Fatal("expected only the still-eligible authenticator")
		}
		answer := stepBody(f.T, *pending.Challenge, mfa.KindTOTP, current())
		got := policyResult[AuthSessionResponse](f.T, f.do(f.a, access, "POST", stepUpVerify, answer, 200))
		if got.Restricted || got.User.ID != f.member.User.ID || got.AccessToken == "" {
			f.Fatal("verified factor did not restore account access")
		}
		f.do(f.b, got.AccessToken, "GET", "/api/me/mfa", "", 200)
		f.do(f.b, got.AccessToken, "POST", stepUpBegin, "", 200)
		f.do(f.b, access, "GET", policyMe, "", 401)
	})
}
