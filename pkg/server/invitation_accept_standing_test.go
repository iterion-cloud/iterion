package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// POST /api/auth/invitations/accept is a public path (isPublicPath), so the
// identity middleware never runs on it: its handler verifies the bearer
// itself and must ask it what the middleware asks every access token
// (accessTokenStanding). A token the middleware refuses everywhere else
// accepts nothing here either, and a token that stands still accepts.
func TestInvitationAcceptRefusesAnAccessTokenThatNoLongerStands(t *testing.T) {
	type ending struct {
		name   string
		bearer func(t *testing.T, f *derivationFixture) string
	}
	var endings []ending
	for _, rv := range revocationsOf {
		endings = append(endings, ending{rv.name, func(t *testing.T, f *derivationFixture) string {
			rv.revoke(t, f)
			return f.user.AccessToken
		}})
	}
	endings = append(endings,
		ending{"its session rows deleted", func(t *testing.T, f *derivationFixture) string {
			if _, err := f.sessions.DeleteAccountSessions(context.Background(), f.user.User.ID); err != nil {
				t.Fatal(err)
			}
			return f.user.AccessToken
		}},
		ending{"a token naming no session", func(t *testing.T, f *derivationFixture) string {
			tok, _, err := f.s.signer.IssueAccess(auth.Identity{UserID: f.user.User.ID, Email: fixtureEmail})
			if err != nil {
				t.Fatal(err)
			}
			return tok
		}},
		ending{"its account disabled", func(t *testing.T, f *derivationFixture) string {
			disabled := identity.UserStatusDisabled
			if _, err := f.s.authStore().PatchUser(context.Background(), f.user.User.ID, identity.UserPatch{Status: &disabled}); err != nil {
				t.Fatal(err)
			}
			return f.user.AccessToken
		}},
	)
	seedInvitation := func(t *testing.T, f *derivationFixture) string {
		t.Helper()
		ctx := context.Background()
		if _, err := f.s.authStore().CreateTeam(ctx, identity.Team{ID: "t-invite", OrgID: "o1", Name: "Invite", Slug: "t-invite", CreatedAt: time.Now()}); err != nil {
			t.Fatalf("seed the team: %v", err)
		}
		invite, _, err := f.svc.CreateInvitation(testMintVerdictContext(ctx), auth.InvitationRequest{
			TeamID: "t-invite", Email: fixtureEmail, Role: identity.RoleMember, InvitedBy: "someone-else",
		})
		if err != nil {
			t.Fatalf("CreateInvitation: %v", err)
		}
		return invite
	}
	for _, e := range endings {
		t.Run(e.name, func(t *testing.T) {
			f := newDerivationFixture(t)
			invite := seedInvitation(t, f)
			bearer := e.bearer(t, f)
			// Control: the identity middleware refuses this bearer on an
			// ordinary authenticated route.
			if code := f.meStatus(t, bearer); code != http.StatusUnauthorized {
				t.Fatalf("control: GET /api/auth/me with it = %d, want 401", code)
			}
			code, _, body := f.call(t, http.MethodPost, "/api/auth/invitations/accept", bearer, `{"token":"`+invite+`"}`)
			if code != http.StatusUnauthorized {
				t.Errorf("POST /api/auth/invitations/accept with it = %d %s, want 401", code, body)
			}
			if _, err := f.s.authStore().GetMembership(context.Background(), f.user.User.ID, "t-invite"); err == nil {
				t.Errorf("the refused credential wrote a membership in t-invite")
			}
		})
	}
	t.Run("a token that stands accepts", func(t *testing.T) {
		f := newDerivationFixture(t)
		invite := seedInvitation(t, f)
		code, _, body := f.call(t, http.MethodPost, "/api/auth/invitations/accept", f.user.AccessToken, `{"token":"`+invite+`"}`)
		if code != http.StatusOK {
			t.Fatalf("POST /api/auth/invitations/accept with a live token = %d %s, want 200", code, body)
		}
		if _, err := f.s.authStore().GetMembership(context.Background(), f.user.User.ID, "t-invite"); err != nil {
			t.Errorf("the accepted invitation wrote no membership: %v", err)
		}
	})
}
