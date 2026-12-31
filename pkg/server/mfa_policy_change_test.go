package server

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

func TestPolicyChanges(t *testing.T) {
	policyWitness(t, "StrictEditAndBinding", func(f *policyFixture) {
		admin := f.admin.AccessToken
		old := f.get(policyPlatform)
		if old.Scope != "platform" || old.Revision != 0 || old.Armed {
			f.Fatal("unexpected initial policy")
		}
		for _, raw := range []string{
			`{}`, `{"policy":{}}`, `{"revision":null,"policy":{}}`, `{"revision":0}`, `{"revision":0,"policy":null}`,
			`{"revision":0,"policy":{},"scope":"platform"}`, `{"revision":0,"policy":{}} {}`,
			`{"revision":0,"policy":{"roles":{"super_admin":{"required":true,"required":false}}}}`,
			`{"revision":0,"policy":{"effective":{}}}`, `{"revision":0,"Revision":0,"policy":{}}`,
			`{"revision":0,"policy":{"categories":{"unknown":{}}}}`, `{"revision":0,"policy":{"grace_seconds":-1}}`,
		} {
			f.code(f.do(f.a, admin, "PUT", policyPlatform, raw, 400), "mfa_policy_invalid")
		}
		for _, name := range []string{expectedActorHeader, expectedLineageHeader} {
			for _, method := range []string{"GET", "PUT"} {
				f.code(f.do(f.a, admin, method, policyPlatform, policyBody(0, `{}`), 409, name, "other"), "session_changed")
			}
		}
		f.do(f.b, f.member.AccessToken, "GET", policyY, "", 403)
		f.do(f.b, f.member.AccessToken, "GET", policyPlatform, "", 403)
		f.do(f.b, f.member.AccessToken, "GET", policyOrg, "", 403)
		if f.get(policyPlatform).Revision != 0 {
			f.Fatal("a refused edit advanced the policy")
		}
	})
	policyWitness(t, "LostAcknowledgement", func(f *policyFixture) {
		const key = "1234567890abcdef1234567890abcdef"
		before := policyBody(0, `{"grace_seconds":900}`)
		write := func(body string, status int) mfa.PolicyView {
			w := f.do(f.b, f.admin.AccessToken, "PUT", policyPlatform, body, status, "Idempotency-Key", key)
			if w.Header().Get("Idempotency-Key") != key {
				f.Fatal("missing act header")
			}
			return policyResult[mfa.PolicyView](f.T, w)
		}
		write(before, 200)
		f.code(f.do(f.a, f.admin.AccessToken, "PUT", policyPlatform, before, 409), "mfa_policy_conflict")
		current := f.put(policyPlatform, `{"grace_seconds":600}`)
		replay := write(before, 200)
		if replay.Revision != current.Revision || *replay.Policy.GraceSeconds != 600 {
			f.Fatal("replay disclosed an obsolete revision")
		}
		write(policyBody(0, `{}`), 422)
		f.auditCount("mfa.policy_changed", "platform", 2)
	})
	policyWitness(t, "SelfRestrict", func(f *policyFixture) {
		f.put(policyPlatform, `{"grace_seconds":0,"roles":{"super_admin":{"required":false}}}`)
		f.arm()
		result := f.do(f.b, f.admin.AccessToken, "PUT", policyPlatform, policyBody(1, `{"grace_seconds":0,"roles":{"super_admin":{"required":true}}}`), 200)
		if receipt := policyResult[map[string]any](f.T, result); len(receipt) != 2 || receipt["revision"] != float64(2) || receipt["scope"] != "platform" {
			f.Fatal("response does not identify committed revision")
		}
		f.auditCount("mfa.policy_changed", "platform", 2)
		f.do(f.a, f.admin.AccessToken, "GET", policyPlatform, "", 403)
		f.admin = f.enrollAccount(f.admin, false)
		if f.get(policyPlatform).Revision != 2 {
			f.Fatal("did not commit")
		}
	})
	policyWitness(t, "W62/MaskedOrgEdit", func(f *policyFixture) {
		key := f.mint(f.admin.AccessToken, "ty").Token
		f.put(policyPlatform, policyRequire)
		if parents := f.get(policyY).AncestorRevisions; !maps.Equal(parents, map[string]int64{"platform": 1, "org:oy": 0}) {
			f.Fatal("team read omitted parent revisions")
		}
		f.do(f.b, key, "PUT", policyOrg, policyBody(0, policyRequire), 200)
		f.code(f.do(f.a, key, "PUT", policyOrg, policyBody(1, `{}`), 403), "step_up_required")
		if f.get(policyOrg).Revision != 1 {
			f.Fatal("local rule disappeared")
		}
	})
	policyWitness(t, "W62/OrgEditByPAT", func(f *policyFixture) {
		key := f.mint(f.admin.AccessToken, "ty").Token
		f.do(f.b, key, "PUT", policyOrg, policyBody(0, policyRequire), 200)
		w := f.do(f.a, key, "PUT", policyOrg, policyBody(1, `{}`), 403)
		f.code(w, "step_up_required")
		if f.get(policyOrg).Revision != 1 {
			f.Fatal("PAT relaxed policy")
		}
	})
	policyWitness(t, "W135/ExemptionBoundary", func(f *policyFixture) {
		f.put(policyPlatform, `{"grace_seconds":1}`)
		f.selectTeam("ty")
		f.put(policyOrg, policyOrgRequire)
		f.arm()
		member := f.member.AccessToken
		f.do(f.a, member, "GET", policyReadY, "", 200)
		time.Sleep(time.Second)
		f.do(f.b, member, "GET", policyReadY, "", 403)
		// The first enforcement deadline also applies to the administrator.
		// Its designated enrollment route stays available.
		f.admin = f.enrollAccount(f.admin, false)
		admin := f.admin.AccessToken
		path := "/api/admin/users/" + f.member.User.ID + "/mfa/exemption"
		grant := func(revision int64, expiration time.Time) string {
			return fmt.Sprintf(`{"revision":%d,"expires_at":%q,"reason":"temporary access"}`, revision, expiration.Format(time.RFC3339Nano))
		}
		f.do(f.b, admin, "PUT", path, grant(0, time.Now()), 400)
		body := grant(0, time.Now().Add(2*time.Second))
		f.do(f.a, admin, "PUT", "/api/admin/users/"+f.admin.User.ID+"/mfa/exemption", body, 403)
		f.do(f.a, admin, "PUT", path, body, 200)
		f.do(f.b, member, "GET", policyReadY, "", 200)
		f.do(f.b, member, "GET", policyY, "", 403)
		f.signIn("ty", "", "", false)
		time.Sleep(2 * time.Second)
		if policyResult[mfa.ExemptionView](f.T, f.do(f.a, admin, "GET", path, "", 200)).Active {
			f.Fatal("exemption still active at equality")
		}
		f.do(f.b, member, "GET", policyReadY, "", 403)
		f.signIn("ty", "", "", true)
		f.do(f.a, admin, "PUT", path, grant(1, time.Now().Add(time.Hour)), 200)
		f.do(f.b, admin, "DELETE", path+"?revision=1", "", 409)
		f.do(f.b, admin, "DELETE", path+"?revision=2", "", 204)
		f.do(f.b, member, "GET", policyReadY, "", 403)
		f.auditCount("mfa.exemption_granted", f.member.User.ID, 2)
		f.auditCount("mfa.exemption_revoked", f.member.User.ID, 1)
	})
	policyWitness(t, "W135/ExemptionBoundary/Platform", func(f *policyFixture) {
		f.selectTeam("tx")
		f.admin = f.enrollAccount(f.admin, false)
		admin := f.admin.AccessToken
		user := "/api/admin/users/" + f.member.User.ID
		f.do(f.a, admin, "PATCH", user, `{"is_super_admin":true}`, 200)
		before := f.signIn("tx", "", "", false)
		f.do(f.b, before.AccessToken, "GET", policyPlatform, "", 200)
		f.put(policyPlatform, `{"grace_seconds":0}`)
		f.arm()
		path := user + "/mfa/exemption"
		grant := fmt.Sprintf(`{"revision":0,"expires_at":%q,"reason":"temporary access"}`, time.Now().Add(time.Hour).Format(time.RFC3339Nano))
		f.do(f.a, admin, "PUT", path, grant, 200)
		if !policyResult[mfa.ExemptionView](f.T, f.do(f.b, admin, "GET", path, "", 200)).Active {
			f.Fatal("the target administrator was not exempt")
		}
		exempt := f.signIn("tx", "", "", true)
		if !exempt.User.IsSuperAdmin {
			f.Fatal("the target lost platform authority")
		}
		f.code(f.do(f.b, exempt.AccessToken, "GET", policyPlatform, "", 403), "restricted_session")
		f.auditCount("mfa.exemption_granted", f.member.User.ID, 1)
	})
	policyWitness(t, "W135/ExemptionBoundary/Voluntary", func(f *policyFixture) {
		f.selectTeam("ty")
		f.enroll(false)
		f.put(policyOrg, policyOrgRequire)
		f.arm()
		admin := f.admin.AccessToken
		path := "/api/admin/users/" + f.member.User.ID + "/mfa/exemption"
		grant := fmt.Sprintf(`{"revision":0,"expires_at":%q,"reason":"temporary access"}`, time.Now().Add(time.Hour).Format(time.RFC3339Nano))
		key := f.mint(admin, "")
		f.code(f.do(f.b, key.Token, "PUT", path, grant, 403), "step_up_required")
		f.do(f.a, admin, "PUT", path, grant, 200)
		f.challenge()
		time.Sleep(11 * time.Minute)
		f.code(f.do(f.a, admin, "DELETE", path+"?revision=1", "", 403), "step_up_required")
		if !policyResult[mfa.ExemptionView](f.T, f.do(f.b, admin, "GET", path, "", 200)).Active {
			f.Fatal("stale proof revoked the exemption")
		}
	})
	policyWitness(t, "W194/LowerBreakRejected", func(f *policyFixture) {
		f.selectTeam("ty")
		answers := f.enroll(true)
		time.Sleep(time.Minute)
		f.put(policyOrg, policyOrgRequire)
		f.arm()
		f.do(f.a, f.member.AccessToken, "GET", policyReadY, "", 200)
		guidance := func() mfa.Guidance {
			return policyResult[mfa.Guidance](f.T, f.do(f.b, f.member.AccessToken, "GET", policyMe, "", 200))
		}
		previous, before := f.get(policyOrg), guidance()
		f.code(f.do(f.a, f.admin.AccessToken, "PUT", policyOrg, policyBody(previous.Revision, `{"roles":{"org:member":{"required":true,"minimum":"aal2"}},"broken":["symmetric_legacy"]}`), 400), "mfa_policy_invalid")
		if !reflect.DeepEqual(f.get(policyOrg), previous) || !reflect.DeepEqual(guidance(), before) {
			f.Fatal("lower-level break affected the policy, holds or deadline warnings")
		}
		f.do(f.a, f.member.AccessToken, "GET", policyReadY, "", 200)
		f.signIn("ty", mfa.KindTOTP, answers.totp(), false)
	})
	for _, w := range []struct {
		name, path string
		want       int
	}{
		{"W30/VoluntaryChallenge", policyPlatform, 200}, {"W115/RequiredAlwaysChallenges", policyY, 400},
		{"W136/RiskFieldScope", policyOrg, 400}, {"W166/RiskNotShipped", policyPlatform, 200},
	} {
		policyWitness(t, w.name, func(f *policyFixture) {
			f.enroll(false)
			f.do(f.a, f.admin.AccessToken, "PUT", w.path, policyBody(0, `{"mode":"on_risk"}`), w.want)
			wantMode := "every_login"
			if w.want == 200 {
				wantMode = "on_risk"
			}
			if f.get(w.path).Effective.Mode != wantMode {
				f.Fatal("unexpected mode")
			}
			if w.name == "W115/RequiredAlwaysChallenges" {
				// Password login must itself land in the requiring org,
				// including while other members are still within grace.
				f.do(f.a, f.member.AccessToken, "POST", "/api/auth/me/team/ty", "", 200)
				user, err := f.b.authStore().GetUser(f.Context(), f.member.User.ID)
				if err != nil || user.DefaultTeamID != "ty" || user.DefaultOrgID != "oy" {
					f.Fatal("the challenge would not land in Y")
				}
				f.put(policyPlatform, `{"grace_seconds":1,"roles":{"super_admin":{"required":false}}}`)
				f.put(policyOrg, `{"roles":{"org:member":{"required":true,"minimum":"aal2"}}}`)
			} else {
				f.put(policyY, policyRequire)
			}
			f.arm()
			if w.want == 200 {
				// Under on_risk with no risk signal and no requirement at the
				// landing scope, the password alone completes (W30, W166).
				res, err := f.b.authSvc.Login(f.Context(), policyMemberEmail, fixturePassword, "ua", "ip")
				if err != nil || res.AccessToken == "" {
					f.Fatalf("on_risk without a signal did not complete: %v", err)
				}
			} else {
				f.challenge()
			}
			f.do(f.b, f.member.AccessToken, "GET", policyReadY, "", 200)
			if w.name == "W115/RequiredAlwaysChallenges" {
				// Even when a held TOTP cannot satisfy the new binding
				// minimum, opening still owes that challenge before it
				// may return a restricted session.
				f.put(policyOrg, `{"roles":{"org:member":{"required":true,"minimum":"phishing_resistant"}}}`)
				f.do(f.b, f.member.AccessToken, "GET", policyReadY, "", 200)
				time.Sleep(time.Second)
				f.do(f.b, f.member.AccessToken, "GET", policyReadY, "", 403)
				f.challenge()
			}
		})
	}
	for _, c := range []struct {
		name     string
		category mfa.Category
	}{
		{"W170/ConfigAgeLift", mfa.SignInConfig}, {"W3004/AutomationAgeLift", mfa.Credentials},
	} {
		policyWitness(t, c.name, func(f *policyFixture) {
			key := f.mint(f.admin.AccessToken, "").Token
			raw := fmt.Sprintf(`{"categories":{%q:{"max_age_seconds":0}}}`, c.category)
			f.code(f.do(f.a, key, "PUT", policyPlatform, policyBody(0, raw), 403), "step_up_required")
			view := f.put(policyPlatform, raw)
			age := view.Effective.Categories[c.category].MaxAgeSeconds
			if age == nil || *age != 0 || len(view.Warnings) == 0 {
				f.Fatal("age removal absent or silent")
			}
			f.code(f.do(f.a, key, "PUT", policyPlatform, policyBody(view.Revision, `{"roles":{"super_admin":{"required":false}}}`), 403), "step_up_required")
			f.auditCount("mfa.policy_changed", "platform", 1)
		})
	}
	policyWitness(t, "W248/GuardPlatform", func(f *policyFixture) {
		for _, raw := range []string{
			`{"roles":{"super_admin":{"required":true,"minimum":"phishing_resistant"}}}`,
			`{"primaries":["link"]}`,
			`{"methods":[]}`,
		} {
			f.code(f.do(f.b, f.admin.AccessToken, "PUT", policyPlatform, policyBody(0, raw), 403), "mfa_policy_not_met")
		}
		v := f.put(policyPlatform, `{"roles":{"super_admin":{"required":true,"minimum":"aal2"}}}`)
		if v.Effective.Roles["super_admin"].Minimum != mfa.AAL2 {
			f.Fatal("attainable policy not retained")
		}
	})
	policyWitness(t, "W290/StalePolicyEditor", func(f *policyFixture) {
		f.arm()
		f.put(policyPlatform, `{"remember_seconds":120}`)
		time.Sleep(11 * time.Minute)
		for _, raw := range []string{
			`{"roles":{"super_admin":{"required":false}}}`,
			`{"remember_seconds":121}`, `{"remember_seconds":120,"categories":{"credentials":{"max_age_seconds":0}}}`,
			`{"remember_seconds":120,"broken":["symmetric_legacy"]}`,
		} {
			f.code(f.do(f.a, f.admin.AccessToken, "PUT", policyPlatform, policyBody(1, raw), 403), "step_up_required")
		}
		v := f.put(policyPlatform, `{"remember_seconds":60}`)
		if !slices.Contains(v.Effective.Methods, mfa.KindTOTP) {
			f.Fatal("tighter policy lost an inherited method")
		}
		// Disabling remember_seconds is a tightening: the stale editor may
		// write it without a fresh proof.
		disabled := f.put(policyPlatform, `{}`)
		if disabled.Effective.RememberSeconds != nil {
			f.Fatal("disabling remember_seconds kept the previous duration")
		}
	})

	policyWitness(t, "W203/StaleReset", func(f *policyFixture) {
		f.enroll(false)
		time.Sleep(11 * time.Minute)
		path := "/api/admin/users/" + f.member.User.ID + "/reset-password"
		f.code(f.do(f.b, f.admin.AccessToken, "POST", path, "", 403), "step_up_required")
		current, err := f.a.authSvc.Login(f.Context(), fixtureEmail, fixturePassword, "ua", "ip")
		if err != nil {
			f.Fatal(err)
		}
		f.do(f.b, current.AccessToken, "POST", path, "", 200)
	})
	policyScenario(t, "W222/AdminBeforeArming", false, "", func(f *policyFixture) {
		grant := "/api/admin/users/" + f.member.User.ID
		f.do(f.a, f.admin.AccessToken, "PATCH", grant, `{"is_super_admin":true}`, 200)
		time.Sleep(11 * time.Minute)
		for _, s := range []*Server{f.a, f.b} {
			f.code(f.do(s, f.admin.AccessToken, "PATCH", grant, `{"is_super_admin":false}`, 403), "step_up_required")
			f.armRecords(s)
			f.code(f.do(s, f.admin.AccessToken, "PATCH", grant, `{"status":"disabled"}`, 403), "step_up_required")
		}
	})

}

// The platform's allowance of the email OTP waits for mfa-idp-trust-armed:
// until the pod reads the step armed it answers its own code, and while the
// step's state is unknown the pod answers the unknown state (ADR-191 §9).
// It pins the HTTP mapping on the memory fixture; the refusal and that
// nothing commits are pinned on both stores by pkg/auth's
// TestEmailOTPAllowanceAwaitsIdPTrustStep (Memory, Mongo).
func TestPolicyEmailOTPAllowanceAwaitsTheStep(t *testing.T) {
	const allow = `{"methods":["totp","recovery","email_otp"]}`
	policyWitness(t, "EmailOTPNotArmed", func(f *policyFixture) {
		f.code(f.do(f.a, f.admin.AccessToken, "PUT", policyPlatform, policyBody(0, allow), 403), "email_otp_not_armed")
		f.a.authSvc.SetIdPTrustObserver(func() (time.Time, time.Time, bool) { return time.Time{}, time.Time{}, false })
		f.code(f.do(f.a, f.admin.AccessToken, "PUT", policyPlatform, policyBody(0, allow), 503), "mfa_state_unknown")
		if view := f.get(policyPlatform); view.Revision != 0 || slices.Contains(view.Effective.Methods, mfa.KindEmailOTP) {
			f.Fatal("a refused allowance committed")
		}
	})
}
