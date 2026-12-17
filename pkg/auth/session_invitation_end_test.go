package auth

import (
	"context"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

// An invitation a session minted ends with the account's compromise
// response: a stolen session invites its thief's address into the victim's
// team as admin, the victim signs out everywhere, and the thief's accept is
// refused — and the invitation is gone, so an admin disable that follows
// has nothing left to end either.
func TestASessionMintedInvitationEndsWithSignOutEverywhere(t *testing.T) {
	ctx := context.Background()
	svc := newTestService(t, SignupInviteOnly)
	victim, _, err := svc.CreateUserAndPersonalTeam(ctx, "victim@example.com", "Victim", "correcthorse", false, identity.UserStatusActive)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.store.CreateOrg(ctx, identity.Org{ID: "o1", Name: "o1", Slug: "o1", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.store.CreateTeam(ctx, identity.Team{ID: "t1", Name: "t1", Slug: "t1", OrgID: "o1", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := svc.store.UpsertOrgMembership(ctx, identity.OrgMembership{UserID: victim.ID, OrgID: "o1", Role: identity.OrgRoleOwner, JoinedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := svc.store.UpsertMembership(ctx, identity.Membership{UserID: victim.ID, TeamID: "t1", Role: identity.RoleOwner, JoinedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	// The stolen session's mint (the route asked the chokepoint: a live session).
	tok, _, err := svc.CreateInvitation(mintVerdictCtx(ctx), InvitationRequest{TeamID: "t1", Email: "thief@example.net", Role: identity.RoleAdmin, InvitedBy: victim.ID})
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	// The compromise response alone.
	ended, err := svc.EndSessionsAndWhatTheyMinted(ctx, victim.ID, noPATs{})
	if err != nil {
		t.Fatal(err)
	}
	if ended.Invitations != 1 {
		t.Errorf("sign out everywhere ended %d pending invitation(s), want the session's 1", ended.Invitations)
	}
	thief, _, err := svc.CreateUserAndPersonalTeam(ctx, "thief@example.net", "Thief", "correcthorse", false, identity.UserStatusActive)
	if err != nil {
		t.Fatal(err)
	}
	mb, err := svc.AcceptInvitationForExistingUser(ctx, thief.ID, tok)
	if err == nil {
		t.Errorf("seated: the invitation a stolen session minted outlived sign out everywhere: %+v", mb)
	} else {
		t.Logf("refused: %v", err)
	}
}
