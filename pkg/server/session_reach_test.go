package server

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/mfatest"
)

const mePath = "/api/auth/me"

func (f *policyFixture) me(access string, headers ...string) AuthMeResponse {
	f.Helper()
	return policyResult[AuthMeResponse](f.T, f.do(f.b, access, "GET", mePath, "", 200, headers...))
}

// teams names the teams of the tree, and of the organizations without one.
func (me AuthMeResponse) teams() string {
	var out []string
	for _, o := range me.Orgs {
		if len(o.Teams) == 0 {
			out = append(out, o.OrgID)
		}
		for _, t := range o.Teams {
			if t.TeamID == "tx" || t.TeamID == "ty" {
				out = append(out, t.TeamID)
			} else {
				out = append(out, "own")
			}
		}
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

// standsAt checks a session that works in team while the account level
// restricts it (ADR-191 W01), and what each level then answers.
func (f *policyFixture) standsAt(access, team, tree string) {
	f.Helper()
	me := f.me(access)
	if me.Restricted || !me.AccountRestricted || me.ActiveTeam != team || me.ActiveRole != "member" || me.ExpiresAt == "" || me.teams() != tree {
		f.Fatalf("the profile reads %+v, tree %q", me, me.teams())
	}
	f.do(f.a, access, "GET", "/api/teams/"+team+"/members", "", 200)
	refusal := policyResult[restrictedSessionResponse](f.T, f.do(f.a, access, "GET", "/api/me/sso/links", "", 403))
	if refusal.ErrorCode != "restricted_session" || refusal.Scope != "account" {
		f.Fatalf("the account level refused with %+v", refusal)
	}
	if info := policyResult[mfa.Guidance](f.T, f.do(f.b, access, "GET", policyMe, "", 200)); info.Reason != "enrol" {
		f.Fatalf("the guidance explains %q", info.Reason)
	}
}

// enrolsTOTP adds access's first authenticator over HTTP, begun on one pod and
// finished on the other, and answers the session that replaces it.
func (f *policyFixture) enrolsTOTP(access string) string {
	f.Helper()
	e := policyResult[beginFactorResponse](f.T, f.do(f.a, access, "POST", stepUpBegin, "", 200))
	body, err := json.Marshal(enrollFactorRequest{ID: e.ID, Ticket: e.Ticket, Code: mfatest.Code(f.T, e.URI, time.Now())})
	if err != nil {
		f.Fatal(err)
	}
	done := policyResult[factorResponse](f.T, f.do(f.b, access, "POST", "/api/me/mfa/totp/finish", string(body), 200))
	if done.Restricted == nil || *done.Restricted || done.AccessToken == "" {
		f.Fatalf("the enrolment answered %+v", done)
	}
	return done.AccessToken
}

// TestProfileOfASessionFullInItsTeam: a session that stands in its team and
// not at the account level keeps its organizations, and learns that only the
// account's own acts wait for a factor.
func TestProfileOfASessionFullInItsTeam(t *testing.T) {
	emailOTPWitness(t, "EmailOTP", func(f *policyFixture, mailer *recordingMailer) {
		prompt := f.memberChallenge()
		f.do(f.b, "", "POST", emailOTPSend, sendBody(prompt.Ticket), 202)
		session := policyResult[AuthSessionResponse](f.T, f.do(f.a, "", "POST", "/api/auth/mfa/verify", stepBody(f.T, prompt, mfa.KindEmailOTP, lastCode(f, mailer)), 200))
		if session.Restricted {
			f.Fatal("the sign-in is restricted in its team")
		}
		f.standsAt(session.AccessToken, "ty", "own,tx,ty")
		// A token of that session reads its profile: the CLI resolves its
		// team there.
		token := f.mint(session.AccessToken, "ty").Token
		if me := f.me(token); me.Restricted || me.AccountRestricted || me.ActiveTeam != "ty" {
			f.Fatalf("the token's profile reads %+v", me)
		}
		// The factor it asks for counts at once, the mailbox's code aside.
		next := f.enrolsTOTP(session.AccessToken)
		if me := f.me(next); me.Restricted || me.AccountRestricted || me.ActiveTeam != "ty" {
			f.Fatalf("once enrolled, the profile reads %+v", me)
		}
		f.do(f.a, next, "GET", "/api/me/sso/links", "", 200)
	})
	trustRoute(t, "TrustedProvider", func(w *trustRoutes) {
		w.on()
		w.connects(w.member)
		w.selectTeam("tx")
		w.put(policyPlatform, policyBody(w.get(policyPlatform).Revision, `{"grace_seconds":0,"roles":{"super_admin":{"required":false}}}`), 200)
		w.policyFixture.put("/api/orgs/ox/mfa/policy", policyOrgRequire)
		rec := w.trustRecord(w.key)
		login, err := w.a.authSvc.LoginWithExternal(w.Context(), oidc.ExternalUser{
			Provider: providerSlugP, Subject: w.member.User.ID, Email: policyMemberEmail, AuthTime: time.Now(),
			Proof: &oidc.IDProof{Subject: w.member.User.ID, Issuer: rec.Binding.Issuer, Binding: rec.Binding, AMR: []string{"hwk", "pin"}, ExchangeHTTPS: true,
				Key:        oidc.VerifiedKey{Alg: "PS384", RSABits: 3072, KeyID: "k", Use: "sig", JWKSURL: rec.Binding.JWKS},
				Generation: oidc.TrustGeneration{Key: string(w.key), Epoch: rec.Epoch}},
		}, "ua", "ip")
		if err != nil || login.Restricted {
			w.Fatalf("the sign-in through the trusted provider: %v, restricted %t", err, login.Restricted)
		}
		w.standsAt(login.AccessToken, "tx", "own,tx,ty")
	})
}

// TestProfileOfASessionRestrictedInItsTeam: the profile names the restriction
// the sign-in named, and only the teams the session can leave for.
func TestProfileOfASessionRestrictedInItsTeam(t *testing.T) {
	const open = `{"grace_seconds":0,"roles":{"super_admin":{"required":false}}}`
	policyWitness(t, "OpenElsewhere", func(f *policyFixture) {
		f.selectTeam("ty")
		f.put(policyPlatform, open)
		f.put(policyY, policyRequire)
		f.arm()
		login := f.signIn("ty", "", "", true)
		me := f.me(login.AccessToken)
		if !me.Restricted || !me.AccountRestricted || me.ActiveTeam != "" || me.ActiveOrg != "" || me.ActiveRole != "" || me.SessionLineage == "" || me.ExpiresAt == "" || me.teams() != "own,tx" {
			f.Fatalf("the profile reads %+v, tree %q", me, me.teams())
		}
		refusal := policyResult[restrictedSessionResponse](f.T, f.do(f.a, login.AccessToken, "GET", policyReadY, "", 403))
		if refusal.ErrorCode != "restricted_session" || refusal.Scope != "" {
			f.Fatalf("the team refused with %+v", refusal)
		}
		f.do(f.a, login.AccessToken, "POST", "/api/auth/me/team/ty", "", 403)
		next := policyResult[AuthSessionResponse](f.T, f.do(f.a, login.AccessToken, "POST", "/api/auth/me/team/tx", "", 200))
		f.standsAt(next.AccessToken, "tx", "own,tx,ty")
		// The header selects the scope the answer describes, as it does for
		// every other request.
		if me := f.me(next.AccessToken, tenantScopeHeader, "ty"); !me.Restricted {
			f.Fatalf("the profile at ty reads %+v", me)
		}
	})
	policyWitness(t, "OrgsWithoutTeam", func(f *policyFixture) {
		for _, org := range []string{"open", "closed"} {
			seedOrg(f.T, f.a, org, "org-"+org)
			seedOrgRow(f.T, f.a, f.member.User.ID, org, identity.OrgRoleMember)
			seedOrgRow(f.T, f.a, f.admin.User.ID, org, identity.OrgRoleAdmin)
		}
		f.selectTeam("ty")
		f.put(policyPlatform, open)
		f.put(policyY, policyRequire)
		f.put("/api/orgs/closed/mfa/policy", policyOrgRequire)
		f.arm()
		login := f.signIn("ty", "", "", true)
		if me := f.me(login.AccessToken); me.teams() != "open,own,tx" {
			f.Fatalf("the tree reads %q", me.teams())
		}
		f.do(f.a, login.AccessToken, "POST", "/api/auth/me/org/closed", "", 403)
		f.do(f.a, login.AccessToken, "POST", "/api/auth/me/org/open", "", 200)
	})
	policyWitness(t, "ClosedEverywhere", func(f *policyFixture) {
		f.selectTeam("ty")
		f.put(policyPlatform, `{"grace_seconds":0,"roles":{"super_admin":{"required":false},"org:member":{"required":true,"minimum":"aal2"},"org:owner":{"required":true,"minimum":"aal2"},"team:member":{"required":true,"minimum":"aal2"},"team:owner":{"required":true,"minimum":"aal2"}}}`)
		f.arm()
		if me := f.me(f.signIn("ty", "", "", true).AccessToken); !me.Restricted || !me.AccountRestricted || me.Orgs == nil || len(me.Orgs) != 0 {
			f.Fatalf("the profile reads %+v", me)
		}
	})
	// An organization narrows what the account level accepts: the session is
	// restricted there alone, and the guidance explains that restriction.
	policyWitness(t, "AccountStands", func(f *policyFixture) {
		answers := f.enroll(true)
		f.withoutRecovery()
		f.selectTeam("ty")
		f.put(policyPlatform, open)
		f.put(policyY, policyWithdraw)
		f.arm()
		time.Sleep(time.Minute)
		login := f.signIn("ty", mfa.KindTOTP, answers.totp(), true)
		if me := f.me(login.AccessToken); !me.Restricted || me.AccountRestricted || me.teams() != "own,tx" {
			f.Fatalf("the profile reads %+v, tree %q", me, me.teams())
		}
		if info := policyResult[mfa.Guidance](f.T, f.do(f.b, login.AccessToken, "GET", policyMe, "", 200)); info.Reason != "enrol" {
			f.Fatalf("the guidance explains %q", info.Reason)
		}
	})
}

// TestOpenTreeLeavesOutWhatCannotBeJudged: an organization the store could not
// read is nowhere to go.
func TestOpenTreeLeavesOutWhatCannotBeJudged(t *testing.T) {
	tree := []OrgTreeView{{OrgID: "unreadable", Unavailable: true, Teams: []MembershipView{}}, {OrgID: "bare", Teams: []MembershipView{}}}
	if scopes := treeScopes(tree); len(scopes) != 1 || scopes[0] != mfa.ScopeForOrg("bare") {
		t.Fatalf("judged %+v", scopes)
	}
	if got := openTree(tree, auth.SessionReach{}); len(got) != 1 || got[0].OrgID != "bare" {
		t.Fatalf("left %+v", got)
	}
}

// TestProfileWithoutItsTeam: an account whose team or organization is gone
// still reads its profile.
func TestProfileWithoutItsTeam(t *testing.T) {
	for name, gone := range map[string]auth.Identity{
		"Team":            {TeamID: "gone", OrgID: "oy"},
		"TeamAndOrg":      {TeamID: "gone", OrgID: "gone"},
		"NoTeam":          {OrgID: "oy"},
		"NoTeamNorAnyOrg": {},
	} {
		policyWitness(t, name, func(f *policyFixture) {
			want := mfa.AccountScope()
			if gone.OrgID == "oy" {
				want = mfa.ScopeForOrg("oy")
			}
			if got, err := f.a.authSvc.ProfileLanding(f.Context(), gone); err != nil || got != want {
				f.Fatalf("landed at %+v, %v, want %+v", got, err, want)
			}
		})
	}
	policyWitness(t, "OverHTTP", func(f *policyFixture) {
		f.selectTeam("ty")
		login := f.signIn("ty", "", "", false)
		if err := f.users.DeleteTeam(f.Context(), "ty"); err != nil {
			f.Fatal(err)
		}
		if me := f.me(login.AccessToken); me.User.ID != f.member.User.ID || me.teams() != "own,oy,tx" {
			f.Fatalf("the profile reads %+v, tree %q", me, me.teams())
		}
	})
}
