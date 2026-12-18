package auth

import (
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// W123 includes a later binding policy. This is the slice-one contract
// on the real grant rows, the platform branch and both signed results.
func TestSessionMatrix_W123(t *testing.T) {
	a, b, id, _ := memoryActPods(t)
	ctx := t.Context()
	org, err := a.store.CreateOrg(ctx, identity.Org{ID: "outside-org", Slug: "outside", Name: "Outside"})
	checkRecord(t, err)
	team, err := a.store.CreateTeam(ctx, identity.Team{ID: "outside-team", OrgID: org.ID, Name: "Outside", Slug: "outside"})
	checkRecord(t, err)
	for _, kind := range []string{"team", "org"} {
		t.Run(kind, func(t *testing.T) {
			switchTo := func(actor Identity) (SwitchResult, error) {
				if kind == "team" {
					return a.SwitchTeam(ctx, actor, team.ID)
				}
				return a.SwitchOrg(ctx, actor, org.ID)
			}
			next, e := switchTo(id)
			checkRecord(t, e)
			got, e := b.signer.Verify(next.AccessToken)
			checkRecord(t, e)
			if got.OrgID != org.ID || got.TeamID != team.ID || got.Role != "" || got.OrgRole != "" || !got.IsSuperAdmin {
				t.Fatal("platform step-in signed a grant it did not read")
			}
			lacking := id
			lacking.IsSuperAdmin = false
			if denied, e := switchTo(lacking); e == nil || denied.AccessToken != "" {
				t.Fatal("pre-promotion credential took platform branch")
			}
		})
	}
}

func checkSessionMatrix(t *testing.T, s *Service, result LoginResult, err error, want string) Identity {
	t.Helper()
	if want == "none" {
		if err == nil || result.AccessToken != "" || result.RefreshToken != "" {
			t.Fatal("refusal created a credential")
		}
		return Identity{}
	}
	if err != nil || result.AccessToken == "" || result.RefreshToken == "" || result.Restricted != (want == "restricted") {
		t.Fatalf("want %s, restricted %v, error %v", want, result.Restricted, err)
	}
	id, e := s.signer.Verify(result.AccessToken)
	checkRecord(t, e)
	live, found, e := s.sessions.LiveLineageSession(t.Context(), id.UserID, id.SessionLineage)
	if e != nil || !found || live.Assurance == nil || live.Generation != id.SessionGeneration || len(live.Assurance.Proofs) == 0 {
		t.Fatal("lineage is missing its proof")
	}
	_, e = s.CheckStanding(t.Context(), id)
	if want == "restricted" {
		if !errors.Is(e, ErrRestricted) {
			t.Fatalf("unrestricted use: %v", e)
		}
		if _, v, e := s.StandingFor(t.Context(), id, mfa.ReadOwnProfile); e != nil || !v.Restricted() {
			t.Fatal("restricted profile unavailable")
		}
	} else {
		checkRecord(t, e)
	}
	return id
}

func TestSessionMatrix(t *testing.T) {
	for _, want := range []string{"none", "restricted", "full"} {
		t.Run(want, func(t *testing.T) {
			a, b, admin, u := memoryActPods(t)
			ctx := t.Context()
			ext := oidc.ExternalUser{Provider: "google", Subject: "matrix", Email: u.Email}
			id := signInForAct(t, a, u, challengeFixturePassword)
			linkFixture(t, a, id, ext)
			password := challengeFixturePassword
			if want == "restricted" {
				live, e := a.store.GetUser(ctx, u.ID)
				checkRecord(t, e)
				reset, e := a.ResetAccount(ctx, admin, live)
				checkRecord(t, e)
				rotated, e := a.ChangePasswordPending(ctx, u.Email, reset.Temporary, replacementPassword, "ua", "ip")
				checkSessionMatrix(t, b, rotated, e, "full")
				askReset(t, a, u)
				password = "mailed-new-password"
				resetSession, e := b.ConfirmPasswordReset(ctx, "synthetic", password, "ua", "ip")
				checkSessionMatrix(t, a, resetSession, e, "restricted")
			}
			if want == "none" {
				password = "not-the-account-password"
				ext.Subject = ""
			}
			session, err := a.Login(ctx, u.Email, password, "ua", "ip")
			t.Run("password", func(t *testing.T) { checkSessionMatrix(t, b, session, err, want) })
			t.Run("sso", func(t *testing.T) {
				result, e := b.LoginWithExternal(ctx, ext, "ua", "ip")
				checkSessionMatrix(t, a, result, e, want)
			})
			t.Run("desktop", func(t *testing.T) {
				d, e := a.LoginWithExternalDesktop(ctx, ext, "ua", "ip")
				if want == "none" {
					if e == nil || d.UserID != "" {
						t.Fatal("failed handoff carried an account")
					}
				} else {
					checkRecord(t, e)
					if _, live, e := a.sessions.LiveLineageSession(ctx, u.ID, d.Root.ID); e != nil || live {
						t.Fatal("session issued before redemption")
					}
				}
				result, e := b.RedeemDesktopLogin(ctx, d, "ua", "ip")
				checkSessionMatrix(t, a, result, e, want)
			})
			if session.AccessToken != "" {
				id, err = a.signer.Verify(session.AccessToken)
				checkRecord(t, err)
			} else {
				id = Identity{}
			}
			t.Run("refresh", func(t *testing.T) {
				first, e := a.Refresh(ctx, session.RefreshToken, "ua", "ip")
				checkSessionMatrix(t, b, first, e, want)
				second, e := b.Refresh(ctx, session.RefreshToken, "ua", "ip")
				checkSessionMatrix(t, a, second, e, want)
				if first.RefreshToken != second.RefreshToken {
					t.Fatal("retry forked the lineage")
				}
			})

			for _, op := range []string{"team", "org", "websocket", "invitation", "personal", "link"} {
				t.Run(op, func(t *testing.T) {
					var e error
					var result SwitchResult
					switch op {
					case "org":
						result, e = a.SwitchOrg(ctx, id, u.DefaultOrgID)
					case "team":
						result, e = a.SwitchTeam(ctx, id, u.DefaultTeamID)
					default:
						mint := map[string]Mint{"websocket": MintWSTicket, "invitation": MintEmailedInvitation, "personal": MintPAT, "link": MintSSOLink}[op]
						_, e = a.CheckDerivation(ctx, id, mint)
					}
					if (e == nil) != (want == "full") {
						t.Fatalf("expected %s standing, got %v", want, e)
					}
					if op != "org" && op != "team" {
						return
					}
					if want != "full" {
						if result.AccessToken != "" {
							t.Fatal("refusal signed an access credential")
						}
						return
					}
					scoped, e := b.signer.Verify(result.AccessToken)
					checkRecord(t, e)
					if scoped.SessionLineage != id.SessionLineage || scoped.SessionGeneration != id.SessionGeneration || scoped.TeamID != u.DefaultTeamID || scoped.OrgID != u.DefaultOrgID || scoped.ExpiresAt.After(id.ExpiresAt) {
						t.Fatal("scope or lineage drifted")
					}
				})
			}
		})
	}
}

// Exercise the first mint without using a login to build the fixture.
// A missing gate must fail at the response assertion, even if the signer
// or store also refuses to use an empty verdict.
func TestSessionMatrixPrimary(t *testing.T) {
	s, u := passwordFixture(t, true)
	for _, test := range []struct{ password, outcome string }{
		{"wrong", "none"}, {initialPassword, "full"},
	} {
		t.Run(test.outcome, func(t *testing.T) {
			result, err := s.Login(t.Context(), u.Email, test.password, "ua", "ip")
			checkSessionMatrix(t, s, result, err, test.outcome)
		})
	}
}
