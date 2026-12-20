package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/auth/wsticket"
	"github.com/iterion-cloud/iterion/pkg/credpool"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/pat"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

func TestPolicyRequests(t *testing.T) {
	policyWitness(t, "W120/HatchUnknown", func(f *policyFixture) {
		f.selectTeam("ty")
		f.put(policyPlatform, `{"grace_seconds":1,"roles":{"super_admin":{"required":false}}}`)
		f.put(policyOrg, policyOrgRequire)
		f.arm()
		f.do(f.a, f.member.AccessToken, "GET", policyReadY, "", 200)
		f.known = false
		time.Sleep(time.Second)
		for _, req := range [][2]string{
			{"GET", policyMe}, {"GET", policyReadY}, {"GET", inventoryPath}, {"PUT", policyPlatform},
			{"POST", "/api/auth/login"}, {"POST", "/api/auth/mfa/verify"}, {"POST", "/api/auth/refresh"},
			{"POST", "/api/auth/desktop/exchange"}, {"POST", "/api/auth/password/reset/confirm"},
		} {
			f.code(f.do(f.a, f.admin.AccessToken, req[0], req[1], "", 503), "mfa_state_unknown")
		}
		f.known = true
		f.signIn("ty", "", "", true)
		f.do(f.b, f.member.AccessToken, "GET", policyReadY, "", 403)
		if !f.get(policyPlatform).Armed {
			f.Fatal("known observation did not restore enforced service")
		}
	})
	policyWitness(t, "W168/PollFreshness", func(f *policyFixture) {
		f.arm()
		key := f.mint(f.member.AccessToken, "tx")
		f.access(key.Token, policyReadX, 200)
		f.known = false
		f.code(f.do(f.b, key.Token, "GET", policyReadX, "", 503), "mfa_state_unknown")
		actor, err := f.b.signer.Verify(f.member.AccessToken)
		if err != nil {
			f.Fatal("invalid fixture login")
		}
		if _, err = f.b.checkStanding(f.Context(), actor); !errors.Is(err, auth.ErrMFAUnknown) || transientStandingError(err) {
			f.Fatal("unknown enforcement did not close the socket")
		}
		f.known = true
		f.access(key.Token, policyReadX, 200)
	})
	policyWitness(t, "W130/VoluntaryPAT", func(f *policyFixture) {
		key := f.mint(f.member.AccessToken, "tx")
		f.access(key.Token, policyReadX, 200)
		if f.get(policyPlatform).Armed {
			f.Fatal("unexpected enforcement")
		}
	})
	pinAndDefault(t, false)
	policyWitness(t, "W48/BreakRechecksEveryUse", func(f *policyFixture) {
		f.selectTeam("tx")
		answers := f.enroll(true)
		f.withoutRecovery()
		time.Sleep(time.Minute)
		f.member = f.signIn("tx", mfa.KindTOTP, answers.totp(), false)
		key := f.mint(f.member.AccessToken, "tx")
		f.access(key.Token, policyReadX, 200)
		f.put(policyPlatform, `{"broken":["symmetric_legacy"]}`)
		f.access(key.Token, policyReadX, 403)
		f.auditCount("mfa.pat_refused", key.PAT.ID, 1)
		f.code(f.do(f.b, f.member.AccessToken, "GET", policyReadX, "", 403), "restricted_session")
		fresh, err := f.a.authSvc.Login(f.Context(), policyMemberEmail, fixturePassword, "ua", "ip")
		if err != nil || !fresh.Restricted || fresh.ActiveTeamID != "tx" {
			f.Fatal("new login was not restricted on break")
		}
		renewed, err := f.b.authSvc.Refresh(f.Context(), f.member.RefreshToken, "ua", "ip")
		if err != nil || !renewed.Restricted || renewed.ActiveTeamID != "tx" {
			f.Fatal("refresh did not honor the break")
		}
	})
	for _, withdrawal := range []string{"hold", "classes", "break"} {
		policyWitness(t, "W98/VoluntaryBeforeArm/"+withdrawal, func(f *policyFixture) {
			f.selectTeam("tx")
			answers := f.enroll(true)
			f.withoutRecovery()
			time.Sleep(time.Minute)
			f.member = f.signIn("tx", mfa.KindTOTP, answers.totp(), false)
			key := f.mint(f.member.AccessToken, "tx")
			f.put(policyPlatform, `{"grace_seconds":5}`)
			if withdrawal != "break" {
				if withdrawal == "classes" {
					f.put(policyPlatform, `{"grace_seconds":5,"classes":["symmetric","pq","interim"]}`)
				} else {
					f.put(policyPlatform, `{"grace_seconds":5,"totp_algorithms":["SHA512"]}`)
				}
				f.access(key.Token, policyReadX, 200)
				f.do(f.a, f.member.AccessToken, "GET", policyReadX, "", 200)
				time.Sleep(5 * time.Second)
			} else {
				f.put(policyPlatform, `{"grace_seconds":5,"broken":["symmetric_legacy"]}`)
			}
			f.access(key.Token, policyReadX, 403)
			f.code(f.do(f.a, f.member.AccessToken, "GET", policyReadX, "", 403), "restricted_session")
			f.signIn("tx", "", "", true)
			if f.get(policyPlatform).Armed {
				f.Fatal("enforcement unexpectedly armed")
			}
		})
	}
	policyWitness(t, "W165/PreArmTransport", func(f *policyFixture) {
		f.selectTeam("tx")
		answers := f.enroll(false)
		time.Sleep(time.Minute)
		f.member = f.signIn("tx", mfa.KindTOTP, answers.totp(), false)
		key := f.mint(f.member.AccessToken, "tx")
		f.put(policyPlatform, `{"require_pq_transport":true}`)
		f.access(key.Token, policyReadX, 200)
		f.do(f.a, f.member.AccessToken, "GET", policyReadX, "", 200)
		f.code(f.do(f.b, f.member.AccessToken, "POST", "/api/me/mfa/totp/begin", "{}", 403, "X-Forwarded-TLS-Group", "SecP384r1MLKEM1024"), "mfa_policy_not_met")
		f.code(f.do(f.a, f.member.AccessToken, "POST", "/api/me/mfa/recovery", "{}", 403), "mfa_policy_not_met")
		time.Sleep(time.Minute)
		totp := f.signIn("tx", mfa.KindTOTP, answers.totp(), false)
		f.signIn("tx", mfa.KindRecovery, answers.recovery, false)
		f.addTOTP(f.b, totp, false, mfa.TransportPQ)
		actor, err := f.a.signer.Verify(totp.AccessToken)
		if err != nil {
			f.Fatal("missing login on the old factor")
		}
		rows, err := f.b.authSvc.ListFactors(f.Context(), actor)
		if err != nil || !slices.ContainsFunc(rows, func(c mfa.Credential) bool { return c.Method == mfa.KindTOTP && c.Transport == mfa.TransportPQ }) {
			f.Fatal("the held TOTP did not authorize a new PQ enrollment")
		}
	})
	policyWitness(t, "W165/PreArmTransport/NoReplacement", func(f *policyFixture) {
		f.selectTeam("tx")
		f.enroll(false)
		f.withoutRecovery()
		f.put(policyPlatform, `{"grace_seconds":5}`)
		f.put(policyPlatform, `{"grace_seconds":5,"require_pq_transport":true}`)
		f.challenge()
		time.Sleep(5 * time.Second)
		f.signIn("tx", "", "", true)
	})
	for _, filter := range []string{"transport", "algorithm", "transport-at-activation"} {
		policyWitness(t, "W195/FirstArmedUse/"+filter, func(f *policyFixture) {
			f.selectTeam("ty")
			answers := f.enroll(filter == "algorithm")
			time.Sleep(time.Minute)
			f.member = f.signIn("ty", mfa.KindTOTP, answers.totp(), false)
			f.put(policyPlatform, `{"grace_seconds":10}`)
			f.put(policyOrg, policyOrgRequire)
			key := f.mint(f.member.AccessToken, "ty")
			if filter != "algorithm" {
				f.put(policyOrg, `{"roles":{"org:member":{"required":true}},"require_pq_transport":true}`)
			} else {
				f.put(policyOrg, `{"roles":{"org:member":{"required":true}},"totp_algorithms":["SHA512"]}`)
			}
			time.Sleep(9 * time.Second)
			claim := time.Now()
			if filter == "transport-at-activation" {
				// Only a hold that ended strictly before activation earns
				// fresh grace. Expiry at activation binds immediately.
				f.access(key.Token, policyReadY, 200)
				f.do(f.b, f.member.AccessToken, "GET", policyReadY, "", 200)
				time.Sleep(time.Second)
				f.claim, f.armed = claim, time.Now()
				f.access(key.Token, policyReadY, 403)
				f.code(f.do(f.b, f.member.AccessToken, "GET", policyReadY, "", 403), "restricted_session")
				return
			}
			time.Sleep(2 * time.Second)
			f.access(key.Token, policyReadY, 200)
			f.claim, f.armed = claim, time.Now()
			time.Sleep(2 * time.Second)
			f.access(key.Token, policyReadY, 200)
			f.do(f.b, f.member.AccessToken, "GET", policyReadY, "", 200)
			time.Sleep(9 * time.Second)
			f.access(key.Token, policyReadY, 200)
			f.do(f.b, f.member.AccessToken, "GET", policyReadY, "", 200)
			time.Sleep(time.Second)
			f.access(key.Token, policyReadY, 403)
			f.code(f.do(f.b, f.member.AccessToken, "GET", policyReadY, "", 403), "restricted_session")
		})
	}
	for _, test := range []string{"W22/FrozenUse", "W52/FrozenBeforeDuringAfter", "W171/ExistingMinimum", "W76/EnforcementOnly"} {
		policyWitness(t, test, func(f *policyFixture) {
			old := f.mint(f.member.AccessToken, "tx")
			f.enroll(true)
			f.do(f.b, f.member.AccessToken, "POST", "/api/me/tokens/"+old.PAT.ID+"/enable", "", 200)
			current := f.mint(f.member.AccessToken, "tx")
			f.put(policyPlatform, `{"grace_seconds":4}`)
			f.put(policyX, policyRequire)
			f.arm()
			f.access(old.Token, policyReadX, 403)
			f.access(current.Token, policyReadX, 200)
			if test == "W171/ExistingMinimum" {
				f.put(policyX, `{"roles":{"team:member":{"required":true,"minimum":"phishing_resistant"}}}`)
			} else {
				f.put(policyX, policyWithdraw)
			}
			f.access(old.Token, policyReadX, 403)
			f.access(current.Token, policyReadX, 200)
			time.Sleep(4 * time.Second)
			f.access(old.Token, policyReadX, 403)
			f.access(current.Token, policyReadX, 403)
		})
	}

	// A still-held factor has to satisfy the old floor throughout the
	// hold, including for a new password sign-in across replicas.
	policyWitness(t, "W52/FrozenBeforeDuringAfter/Login", func(f *policyFixture) {
		f.selectTeam("tx")
		old := f.mint(f.member.AccessToken, "tx")
		answers := f.enroll(true)
		f.withoutRecovery()
		f.do(f.b, f.member.AccessToken, "POST", "/api/me/tokens/"+old.PAT.ID+"/enable", "", 200)
		time.Sleep(time.Minute)
		f.put(policyPlatform, `{"grace_seconds":5}`)
		f.put("/api/orgs/ox/mfa/policy", policyOrgRequire)
		f.arm()
		f.access(old.Token, policyReadX, 403)
		f.put(policyPlatform, `{"grace_seconds":5,"classes":["symmetric","pq","interim"]}`)
		f.access(old.Token, policyReadX, 403)
		f.signIn("tx", mfa.KindTOTP, answers.totp(), false)
		time.Sleep(5 * time.Second)
		f.access(old.Token, policyReadX, 403)
		f.signIn("tx", "", "", true)
	})
	policyWitness(t, "W171/ExistingMinimum/Login", func(f *policyFixture) {
		f.selectTeam("ty")
		old := f.mint(f.member.AccessToken, "ty")
		answers := f.enroll(false)
		f.do(f.b, f.member.AccessToken, "POST", "/api/me/tokens/"+old.PAT.ID+"/enable", "", 200)
		time.Sleep(time.Minute)
		f.put(policyOrg, policyOrgRequire)
		f.arm()
		// Still in the general grace, but the account already meets aal2.
		f.access(old.Token, policyReadY, 403)
		f.do(f.b, f.member.AccessToken, "GET", policyReadY, "", 200)
		f.put(policyOrg, `{"roles":{"org:member":{"required":true,"minimum":"phishing_resistant"}}}`)
		f.access(old.Token, policyReadY, 403)
		f.signIn("ty", mfa.KindTOTP, answers.totp(), false)
	})
	for _, when := range []string{"before", "after"} {
		policyWitness(t, "W150/BreakDuringGrace/"+when, func(f *policyFixture) {
			f.selectTeam("ty")
			f.put(policyPlatform, `{"grace_seconds":10}`)
			f.put(policyOrg, policyOrgRequire)
			if when == "after" {
				f.arm()
			}
			session := f.signIn("ty", "", "", false)
			unenrolled := f.mint(session.AccessToken, "ty")
			f.access(unenrolled.Token, policyReadY, 200)
			time.Sleep(time.Second)
			f.put(policyPlatform, `{"grace_seconds":10,"broken":["symmetric_legacy"]}`)
			if when == "before" {
				time.Sleep(time.Second)
				f.arm()
			}
			f.access(unenrolled.Token, policyReadY, 200)
			f.do(f.a, session.AccessToken, "GET", policyReadY, "", 200)
			// The first armed evaluation was at activation in both cases.
			// The break must neither shorten nor restart that deadline.
			due := f.armed.Add(10 * time.Second)
			info := policyResult[mfa.Guidance](f.T, f.do(f.a, session.AccessToken, "GET", policyMe, "", 200))
			if !slices.ContainsFunc(info.Warnings, func(w mfa.Warning) bool {
				return w.Scope == "org:oy" && w.Minimum == mfa.AAL2 && w.Deadline.Equal(due)
			}) {
				f.Fatal("the break changed the unenrolled member's deadline")
			}
			time.Sleep(time.Until(due) - time.Second)
			f.access(unenrolled.Token, policyReadY, 200)
			f.do(f.a, session.AccessToken, "GET", policyReadY, "", 200)
			time.Sleep(time.Second)
			f.access(unenrolled.Token, policyReadY, 403)
			f.code(f.do(f.a, session.AccessToken, "GET", policyReadY, "", 403), "restricted_session")
		})
	}
	policyWitness(t, "W150/BreakDuringGrace/PreviouslyMet", func(f *policyFixture) {
		f.selectTeam("ty")
		answers := f.enroll(true)
		time.Sleep(time.Minute)
		f.put(policyOrg, policyOrgRequire)
		f.arm()
		full := f.signIn("ty", mfa.KindTOTP, answers.totp(), false)
		f.do(f.a, full.AccessToken, "GET", policyReadY, "", 200)
		time.Sleep(time.Second)
		f.put(policyPlatform, `{"broken":["symmetric_legacy"]}`)
		restricted := f.signIn("ty", mfa.KindRecovery, answers.recovery, true)
		f.code(f.do(f.a, restricted.AccessToken, "GET", policyReadY, "", 403), "restricted_session")
	})
	for _, test := range []string{"W137/FirstEnrolmentFloors", "W215/FloorSurvivesLegacyEnable", "W243/FloorBeforeRegeneration"} {
		policyWitness(t, test, func(f *policyFixture) {
			before := f.member
			a, b := f.mint(before.AccessToken, "tx"), f.mint(before.AccessToken, "ty")
			saved, err := f.a.pats.Get(f.Context(), a.PAT.ID)
			if err != nil {
				f.Fatal(err)
			}
			f.enroll(false)
			f.do(f.b, before.AccessToken, "GET", policyReadX, "", 401)
			if _, err = f.a.authSvc.Refresh(f.Context(), before.RefreshToken, "ua", "ip"); err == nil {
				f.Fatal("old refresh survived first enrollment")
			}
			for _, key := range []patCreatedView{a, b} {
				f.do(f.b, key.Token, "GET", policyMe, "", 401)
			}
			path := "/api/me/tokens/" + a.PAT.ID
			if err = f.a.pats.Enable(f.Context(), a.PAT.ID); err != nil {
				f.Fatal(err)
			}
			f.do(f.b, a.Token, "GET", policyReadX, "", 401)
			f.code(f.do(f.b, f.member.AccessToken, "POST", path+"/regenerate", "{}", 409), "pat_disabled")
			f.do(f.b, f.member.AccessToken, "POST", path+"/enable", "", 200)
			ready, err := f.a.pats.Get(f.Context(), a.PAT.ID)
			if err != nil || saved.TokenFloor >= ready.TokenFloor || !reflect.DeepEqual(saved.Assurance, ready.Assurance) {
				f.Fatal("re-enable changed proof or failed to raise floor")
			}
			f.access(a.Token, policyReadX, 200)
			f.do(f.b, b.Token, "GET", policyReadY, "", 401)
			replacement := policyResult[patCreatedView](f.T, f.do(f.a, f.member.AccessToken, "POST", path+"/regenerate", "{}", 201))
			renewed, err := f.a.pats.Get(f.Context(), replacement.PAT.ID)
			if err != nil || renewed.TeamID != "tx" || renewed.Assurance == nil || reflect.DeepEqual(saved.Assurance, renewed.Assurance) {
				f.Fatal("regeneration did not freeze the new proof and keep the pin")
			}
			f.do(f.b, a.Token, "GET", policyReadX, "", 401)
			f.access(replacement.Token, policyReadX, 200)
		})
	}
	policyWitness(t, "W105/ExistingPin", func(f *policyFixture) {
		key := f.mint(f.member.AccessToken, "tx")
		f.put(policyPlatform, `{"grace_seconds":0,"roles":{"super_admin":{"required":false}}}`)
		f.put(policyX, policyRequire)
		f.arm()
		for _, op := range []string{"enable", "regenerate"} {
			f.code(f.do(f.b, f.member.AccessToken, "POST", "/api/me/tokens/"+key.PAT.ID+"/"+op, "{}", 403, tenantScopeHeader, "ty"), "restricted_session")
		}
	})
	for _, test := range []string{"W124/PinlessAuthority", "W160/PinlessWithFloor"} {
		policyWitness(t, test, func(f *policyFixture) {
			f.arm()
			key := f.mint(f.admin.AccessToken, "")
			path := "/api/me/tokens/" + key.PAT.ID
			f.do(f.a, f.admin.AccessToken, "POST", path+"/disable", "", 200)
			f.do(f.b, key.Token, "GET", policyReadX, "", 401)
			f.do(f.a, f.admin.AccessToken, "POST", path+"/enable", "", 200)
			f.access(key.Token, policyReadX, 200)
			no := false
			if _, err := f.a.authStore().PatchUser(f.Context(), f.admin.User.ID, identity.UserPatch{IsSuperAdmin: &no}); err != nil {
				f.Fatal(err)
			}
			f.do(f.b, f.admin.AccessToken, "POST", path+"/enable", "", 403)
		})
	}
	policyWitness(t, "W35/RenewAtNewDefault", func(f *policyFixture) {
		second, err := f.b.authSvc.Login(f.Context(), policyMemberEmail, fixturePassword, "ua", "ip")
		if err != nil {
			f.Fatal(err)
		}
		f.do(f.b, second.AccessToken, "POST", "/api/auth/me/team/ty", "", 200)
		f.put(policyPlatform, `{"grace_seconds":0,"roles":{"super_admin":{"required":false}}}`)
		f.put(policyY, policyRequire)
		f.arm()
		result, err := f.a.authSvc.Refresh(f.Context(), f.member.RefreshToken, "ua", "ip")
		if err != nil || !result.Restricted || result.ActiveTeamID != "ty" {
			f.Fatal("renewal ignored the current default")
		}
		f.do(f.a, result.AccessToken, "GET", policyReadX, "", 200)
		f.do(f.b, result.AccessToken, "GET", policyReadY, "", 403)
	})
	policyWitness(t, "W104/PersonalKeyLanding", func(f *policyFixture) {
		f.put(policyPlatform, `{"grace_seconds":0,"roles":{"super_admin":{"required":false}}}`)
		f.put(policyY, policyRequire)
		f.arm()
		member := f.member.AccessToken
		f.do(f.b, member, "GET", "/api/me/api-keys", "", 200, tenantScopeHeader, "tx")
		f.do(f.b, member, "GET", "/api/me/api-keys", "", 403, tenantScopeHeader, "ty")
		f.do(f.b, member, "POST", "/api/me/api-keys", "{}", 400, tenantScopeHeader, "tx")
		f.code(f.do(f.b, member, "POST", "/api/me/api-keys", "{}", 403, tenantScopeHeader, "ty"), "restricted_session")
		for _, team := range []string{"tx", "ty"} {
			row := secrets.ApiKey{ID: "by-" + team, ScopeTeamID: team, ScopeUserID: f.member.User.ID, Name: "test", Provider: secrets.ProviderAnthropic}
			if err := f.a.apiKeys.Create(f.Context(), row); err != nil {
				f.Fatal(err)
			}
		}
		f.do(f.b, member, "DELETE", "/api/me/api-keys/by-ty", "", 403, tenantScopeHeader, "tx")
		f.do(f.a, member, "DELETE", "/api/me/api-keys/by-tx", "", 204, tenantScopeHeader, "ty")
	})
	policyWitness(t, "W122/ResourceLanding", func(f *policyFixture) {
		session := policyResult[AuthSessionResponse](f.T, f.do(f.b, f.member.AccessToken, "POST", "/api/auth/me/team/ty", "", 200))
		f.put(policyPlatform, `{"grace_seconds":0,"roles":{"super_admin":{"required":false}}}`)
		f.put(policyY, policyRequire)
		f.arm()
		f.do(f.a, session.AccessToken, "GET", policyReadX, "", 200, tenantScopeHeader, "ty")
		f.do(f.a, session.AccessToken, "GET", policyReadY, "", 403, tenantScopeHeader, "tx")
		f.do(f.b, session.AccessToken, "GET", "/api/me/api-keys", "", 200, tenantScopeHeader, "tx")
		f.do(f.b, session.AccessToken, "GET", "/api/me/api-keys", "", 403)
		f.do(f.a, session.AccessToken, "POST", "/api/auth/me/team/tx", "", 200)
		for _, pair := range [][2]string{{"tx", "ty"}, {"ty", "tx"}} {
			r := httptest.NewRequestWithContext(f.Context(), "GET", "/api/runs?team_id="+pair[0], nil)
			r.Header.Set(tenantScopeHeader, pair[1])
			r.Header.Set("Authorization", "Bearer "+session.AccessToken)
			w := httptest.NewRecorder()
			f.b.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got, _, ok := f.b.resolveTenantScope(w, r)
				if !ok || got != pair[0] {
					f.Fatal("query lost precedence")
				}
				w.WriteHeader(204)
			})).ServeHTTP(w, r)
			if (pair[0] == "tx" && w.Code != 204) || (pair[0] == "ty" && w.Code != 403) {
				f.Fatalf("query landing %s status %d", pair[0], w.Code)
			}
		}
	})
	policyWitness(t, "W123/SwitchWithoutGrant", func(f *policyFixture) {
		seedTeamInOrg(f.T, f.a, "standalone", "")
		f.arm()
		switched := policyResult[AuthSessionResponse](f.T, f.do(f.b, f.admin.AccessToken, "POST", "/api/auth/me/team/standalone", "", 200))
		id, err := f.a.signer.Verify(switched.AccessToken)
		if err != nil || id.TeamID != "standalone" || id.Role != "" {
			f.Fatal("ungranted switch manufactured a team role")
		}
	})
	for _, when := range []string{"before", "after"} {
		policyWitness(t, "W123/SwitchWithoutGrant/Unpinned/"+when, func(f *policyFixture) {
			seedTeamInOrg(f.T, f.a, "standalone", "")
			f.arm()
			var key patCreatedView
			if when == "before" {
				key = f.mint(f.admin.AccessToken, "")
				f.access(key.Token, policyPlatform, 200)
			}
			f.do(f.b, f.admin.AccessToken, "POST", "/api/auth/me/team/standalone", "", 200)
			if when == "after" {
				key = f.mint(f.admin.AccessToken, "")
			}
			id, err := f.a.identityFromPAT(f.Context(), key.Token)
			if err != nil || id.TeamID != "standalone" || id.Role != "" || id.TeamPin != "" {
				f.Fatal("the unpinned PAT did not follow the default without a role")
			}
			f.access(key.Token, policyPlatform, 200)
		})
	}
	policyWitness(t, "W123/SwitchWithoutGrant/ExplicitPin", func(f *policyFixture) {
		seedTeamInOrg(f.T, f.a, "standalone", "")
		f.arm()
		f.do(f.b, f.admin.AccessToken, "POST", "/api/me/tokens", `{"name":"test","team_id":"standalone"}`, 403)
	})
	policyWitness(t, "MissingParent", func(f *policyFixture) {
		seedTeamInOrg(f.T, f.a, "orphan", "missing")
		f.arm()
		f.do(f.b, f.admin.AccessToken, "POST", "/api/auth/me/team/orphan", "", 404)
		u, err := f.a.authStore().GetUser(f.Context(), f.admin.User.ID)
		if err != nil || u.DefaultTeamID == "orphan" {
			f.Fatal("orphan stored as the default")
		}
	})
	policyWitness(t, "W260/RestrictedRelink", func(f *policyFixture) {
		f.put(policyPlatform, `{"grace_seconds":0,"roles":{"super_admin":{"required":false}}}`)
		f.put(policyY, policyRequire)
		f.arm()
		info := policyResult[mfa.Guidance](f.T, f.do(f.b, f.member.AccessToken, "GET", policyMe, "", 200))
		if !info.Armed || info.UserID != f.member.User.ID || info.Reason == "" || !slices.Contains(info.AllowedTOTP, mfa.SHA512) {
			f.Fatal("guidance unavailable to restricted user")
		}
		f.do(f.a, f.member.AccessToken, "GET", "/api/me/sso/links", "", 403)
		f.do(f.a, f.member.AccessToken, "GET", "/api/auth/me", "", 200)
	})
	policyWitness(t, "PledgeOwner", func(f *policyFixture) {
		pools, pledges := credpool.NewMemoryPoolStore(), credpool.NewMemoryPledgeStore()
		if err := pools.Upsert(f.Context(), credpool.Pool{ID: "pool-y", OrgID: "oy", Enabled: true}); err != nil {
			f.Fatal(err)
		}
		twoKeyPledges(f.T, pledges, f.member.User.ID, "pool-y", "anthropic", "fixture")
		s := f.b
		s.credPoolPools, s.credPoolPledges, s.credPoolLedger = pools, pledges, credpool.NewMemoryLedger()
		s.oauthStore = secrets.NewMemoryOAuthStore()
		s.registerCredPoolRoutes()
		f.put(policyPlatform, `{"grace_seconds":0,"roles":{"super_admin":{"required":false}}}`)
		f.put(policyOrg, `{"roles":{"org:member":{"required":true}}}`)
		f.do(s, f.member.AccessToken, "GET", "/api/me/pool", "", 200)
		f.arm()
		f.do(s, f.member.AccessToken, "GET", "/api/me/pool", "", 403)
		f.do(s, f.member.AccessToken, "PUT", "/api/me/pool/api_key/anthropic", "{}", 403, tenantScopeHeader, "ty")
	})
	policyWitness(t, "SocketLanding", func(f *policyFixture) {
		f.a.wsTickets = wsticket.NewMemoryStore(time.Minute)
		key := f.mint(f.member.AccessToken, "ty")
		ticket := policyResult[struct {
			Ticket string `json:"ticket"`
		}](f.T, f.do(f.a, key.Token, "POST", "/api/ws/ticket", "", 200))
		if ticket.Ticket == "" {
			f.Fatal("missing ticket")
		}
		path := "/api/ws?ticket=" + url.QueryEscape(ticket.Ticket)
		r := httptest.NewRequestWithContext(f.Context(), "GET", path, nil)
		id, ok, err := f.a.wsTicketIdentity(r)
		if err != nil || !ok || id.MintedBy != auth.CredentialPAT {
			f.Fatal("ticket lost its PAT origin")
		}
		if _, err = f.b.checkStanding(f.Context(), id); err != nil {
			f.Fatal(err)
		}
		f.put(policyPlatform, `{"grace_seconds":0,"roles":{"super_admin":{"required":false}}}`)
		f.put(policyY, policyRequire)
		f.arm()
		if _, err = f.b.checkStanding(f.Context(), id); !errors.Is(err, auth.ErrPATPolicy) {
			f.Fatal("idle PAT socket survived a binding requirement")
		}
		if _, _, err = f.b.socketGrant(f.Context(), id, "ty", identity.RoleMember); !errors.Is(err, auth.ErrPATPolicy) {
			f.Fatal("frame ignored current run policy")
		}
	})

	policyWitness(t, "W240/LiftedPlatformAge", func(f *policyFixture) {
		f.put(policyPlatform, `{"categories":{"platform":{"max_age_seconds":0}}}`)
		f.enroll(false)
		key := f.mint(f.admin.AccessToken, "")
		f.do(f.b, key.Token, "GET", policyPlatform, "", 200)
		grant := "/api/admin/users/" + f.member.User.ID
		f.do(f.b, key.Token, "PATCH", grant, `{"is_super_admin":true}`, 403)
		f.do(f.a, key.Token, "POST", grant+"/reset-password", "", 403)
		f.do(f.a, f.admin.AccessToken, "PATCH", grant, `{"is_super_admin":true}`, 200)
		for _, body := range []string{`{"is_super_admin":false}`, `{"email":"new@example.test"}`, `{"status":"disabled"}`, `{"status":"pending_password_change"}`} {
			f.do(f.b, key.Token, "PATCH", grant, body, 403)
		}
		f.do(f.b, key.Token, "POST", grant+"/erase", "", 403)
		f.do(f.a, key.Token, "POST", grant+"/sessions/revoke-all", "", 403)
	})
	for _, test := range []string{"W71/BranchTrust", "W102/InHandlerBranch"} {
		policyWitness(t, test, func(f *policyFixture) {
			f.arm()
			seedTeamInOrg(f.T, f.a, "no-grant", "")
			f.do(f.b, f.admin.AccessToken, "GET", "/api/teams/no-grant/members", "", 200)
			// This team has no membership or parent grant. The permission
			// comes exclusively from current platform authority.
			f.do(f.a, f.admin.AccessToken, "GET", "/api/teams/no-grant/mfa/policy", "", 200)
			no := false
			if _, err := f.a.authStore().PatchUser(f.Context(), f.admin.User.ID, identity.UserPatch{IsSuperAdmin: &no}); err != nil {
				f.Fatal(err)
			}
			f.do(f.b, f.admin.AccessToken, "GET", "/api/teams/no-grant/mfa/policy", "", 403)
			f.do(f.b, f.admin.AccessToken, "GET", policyX, "", 200)
		})
	}
	policyWitness(t, "W229/UnboundRole", func(f *policyFixture) {
		f.arm()
		yes := true
		if _, err := f.a.authStore().PatchUser(f.Context(), f.member.User.ID, identity.UserPatch{IsSuperAdmin: &yes}); err != nil {
			f.Fatal(err)
		}
		user, err := f.b.authSvc.Login(f.Context(), policyMemberEmail, fixturePassword, "ua", "ip")
		if err != nil {
			f.Fatal(err)
		}
		if user.User.IsSuperAdmin {
			f.Fatal("the unbound flag appeared on the signed-in account")
		}
		f.do(f.b, user.AccessToken, "PUT", policyPlatform, policyBody(0, `{"roles":{"super_admin":{"required":false}}}`), 403)
		f.do(f.a, user.AccessToken, "PUT", "/api/admin/users/"+f.admin.User.ID+"/mfa/exemption", "{}", 403)
	})
	policyScenario(t, "W239/UnprovenInGrace", false, "", func(f *policyFixture) {
		actor, err := f.a.signer.Verify(f.admin.AccessToken)
		if err != nil {
			f.Fatal("invalid administrator credential")
		}
		ext := oidc.ExternalUser{Provider: "google", Subject: "external", Name: "external", Email: fixtureEmail}
		if _, err = f.a.authSvc.LinkExternalToUser(f.Context(), ext, actor.UserID, actor.SessionLineage, actor.SessionGeneration); err != nil {
			f.Fatal(err)
		}
		unproven, err := f.b.authSvc.LoginWithExternal(f.Context(), ext, "ua", "ip")
		if err != nil {
			f.Fatal(err)
		}
		f.armRecords(f.a)
		f.armRecords(f.b)
		f.arm()
		f.do(f.a, unproven.AccessToken, "PUT", policyPlatform, policyBody(0, `{"roles":{"super_admin":{"required":false}}}`), 403)
		f.do(f.a, unproven.AccessToken, "POST", "/api/me/mfa/totp/begin", "{}", 403)
	})
	policyScenario(t, "W1707/ResetFloorIndependent", false, "", func(f *policyFixture) {
		f.armRecords(f.a)
		// Mint on A after enrolment so a refusal cannot be attributed
		// to enrolment itself. B has not observed records activation.
		f.member = f.enrollThrough(f.a, f.member, false)
		key := f.mint(f.member.AccessToken, "tx")
		f.access(key.Token, policyReadX, 200)
		admin, err := f.a.signer.Verify(f.admin.AccessToken)
		if err != nil {
			f.Fatal("invalid administrator session")
		}
		target, err := f.a.authStore().GetUser(f.Context(), f.member.User.ID)
		if err != nil {
			f.Fatal(err)
		}
		reset, err := f.a.authSvc.ResetAccount(f.Context(), admin, target)
		if err != nil {
			f.Fatal(err)
		}
		rotated, err := f.a.authSvc.ChangePasswordPending(f.Context(), policyMemberEmail, reset.Temporary, "another-test-password", "ua", "ip")
		if err != nil {
			f.Fatal(err)
		}
		f.do(f.b, rotated.AccessToken, "GET", policyReadX, "", 200)
		f.do(f.b, key.Token, "GET", policyReadX, "", 401)
	})
	for _, test := range []string{"W1803/MarkedPAT", "W1300/MarkingBeforeGrace"} {
		policyScenario(t, test, false, fixtureEmail, func(f *policyFixture) {
			ctx := f.Context()
			actor, err := f.a.signer.Verify(f.admin.AccessToken)
			if err != nil {
				f.Fatal("invalid administrator session")
			}
			ext := oidc.ExternalUser{Provider: "google", Subject: "external", Name: "external", Email: fixtureEmail}
			if _, err = f.a.authSvc.LinkExternalToUser(ctx, ext, actor.UserID, actor.SessionLineage, actor.SessionGeneration); err != nil {
				f.Fatal(err)
			}
			unproven, err := f.b.authSvc.LoginWithExternal(ctx, ext, "ua", "ip")
			if err != nil {
				f.Fatal(err)
			}
			old, hash, last, fp, err := pat.MintToken()
			if err != nil {
				f.Fatal("fixture credential")
			}
			if err = f.a.pats.Create(ctx, pat.Token{ID: "before-records", Name: "legacy", UserID: actor.UserID, CreatedAt: time.Now(), TokenHash: hash, TokenLast4: last, Fingerprint: fp}); err != nil {
				f.Fatal("fixture row")
			}
			current := f.mint(f.admin.AccessToken, "")
			f.access(old, policyReadX, 200)
			f.armRecords(f.b)
			f.armRecords(f.a)
			f.arm()
			f.do(f.b, old, "GET", policyReadX, "", 403)
			f.access(current.Token, policyReadX, 200)
			f.do(f.a, unproven.AccessToken, "POST", "/api/me/tokens", `{"name":"blocked"}`, 403)
		})
	}

}

func pinAndDefault(t *testing.T, armed bool) {
	policyWitness(t, "W23/PinAndDefault/SSO", func(f *policyFixture) {
		ctx := f.Context()
		if err := f.providers.Create(ctx, orgsso.OrgSSOProvider{ID: "q", TenantID: "tx", Kind: orgsso.KindOIDC, Enabled: true, IssuerURL: "https://sso.example.test", ClientID: "iterion", DefaultRole: identity.RoleMember, CreatedAt: time.Now()}); err != nil {
			f.Fatal(err)
		}
		f.evidence.Catalog = []auth.ProviderFact{{ID: "q", TeamID: "tx", Kind: orgsso.KindOIDC, DefaultRole: identity.RoleMember}}
		ext := oidc.ExternalUser{Provider: "oidc-org-q", Subject: "external", Name: "external", Email: "sso-only@example.test"}
		member, err := f.a.authSvc.LoginWithExternalForOrg(ctx, ext, "tx", "q", "ua", "ip")
		if err != nil {
			f.Fatal(err)
		}
		seedTeamGrant(f.T, f.a, member.User.ID, "ty", identity.RoleMember)
		seedOrgRow(f.T, f.a, member.User.ID, "oy", identity.OrgRoleMember)
		member, answers := f.firstEnrollment(f.b, member, false)
		time.Sleep(time.Minute)
		initial, err := f.a.authSvc.LoginWithExternalForOrg(ctx, ext, "tx", "q", "ua", "ip")
		confirmed := f.answer(initial, err, mfa.KindTOTP, answers.totp())
		if confirmed.Restricted || confirmed.User.ID != member.User.ID || confirmed.ActiveTeamID != "tx" {
			f.Fatal("the SSO-only login with its TOTP did not land fully in X")
		}
		member = confirmed
		f.put(policyPlatform, `{"grace_seconds":0,"roles":{"super_admin":{"required":false}}}`)
		f.put(policyX, policyRequire)
		f.put(policyY, policyRequire)
		f.arm()
		if armed {
			armStoredRoutes(f)
		}
		key := f.mint(member.AccessToken, "tx")
		f.access(key.Token, policyReadX, 200)
		f.do(f.b, key.Token, "GET", policyReadY, "", 403)
		f.do(f.b, member.AccessToken, "POST", "/api/me/tokens", `{"name":"declined","team_id":"ty"}`, 403)
	})
	policyWitness(t, "W23/PinAndDefault/Platform", func(f *policyFixture) {
		f.do(f.a, f.admin.AccessToken, "POST", "/api/auth/me/team/tx", "", 200)
		admin, answers := f.firstEnrollment(f.b, f.admin, true)
		time.Sleep(time.Minute)
		initial, err := f.a.authSvc.Login(f.Context(), fixtureEmail, fixturePassword, "ua", "ip")
		f.admin = f.answer(initial, err, mfa.KindTOTP, answers.totp())
		if f.admin.Restricted || f.admin.User.ID != admin.User.ID || f.admin.ActiveTeamID != "tx" {
			f.Fatal("the initial administrator login did not land fully in the optional team")
		}
		f.put(policyPlatform, `{"grace_seconds":2}`)
		f.put(policyOrg, `{"roles":{"org:admin":{"required":true,"minimum":"aal2"}},"classes":["symmetric","pq","interim"]}`)
		key := f.mint(f.admin.AccessToken, "")
		before, err := f.a.pats.Get(f.Context(), key.PAT.ID)
		if err != nil || before.Assurance == nil {
			f.Fatal("missing proof")
		}
		f.access(key.Token, "/api/me/api-keys", 200)
		f.do(f.b, f.admin.AccessToken, "POST", "/api/auth/me/team/ty", "", 200)
		f.access(key.Token, "/api/me/api-keys", 200)
		f.arm()
		if armed {
			armStoredRoutes(f)
		}
		f.access(key.Token, "/api/me/api-keys", 200)
		time.Sleep(2 * time.Second)
		f.access(key.Token, "/api/me/api-keys", 403)
		// The same unpinned PAT follows its default back to the optional
		// team. Neither the clock nor its frozen proof changes here.
		f.do(f.b, f.admin.AccessToken, "POST", "/api/auth/me/team/tx", "", 200)
		f.access(key.Token, "/api/me/api-keys", 200)
		after, err := f.a.pats.Get(f.Context(), key.PAT.ID)
		if err != nil || !reflect.DeepEqual(before.Assurance, after.Assurance) || after.TeamID != "" {
			f.Fatal("default switch changed PAT proof or pin")
		}
	})
}
