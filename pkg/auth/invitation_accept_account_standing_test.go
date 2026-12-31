package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

// AcceptInvitationForExistingUser acts on the acceptee's own account: one no
// session may continue on accepts nothing, whatever credential the caller
// verified, and the invitation stays unspent.
func TestAcceptInvitationForExistingUserRefusesAnAccountNoSessionMayContinueOn(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		status identity.UserStatus
		want   error
	}{
		{identity.UserStatusDisabled, ErrAccountDisabled},
		{identity.UserStatusPendingPasswordChange, ErrSessionRevoked},
	} {
		t.Run(string(tc.status), func(t *testing.T) {
			svc := newTestService(t, SignupInviteOnly)
			admin, _, err := svc.CreateUserAndPersonalTeam(ctx, "admin@example.com", "Admin", "correcthorse", true, identity.UserStatusActive)
			if err != nil {
				t.Fatalf("bootstrap admin: %v", err)
			}
			if _, err := svc.store.CreateOrg(ctx, identity.Org{ID: "o1", Name: "o1", Slug: "o1", CreatedAt: time.Now()}); err != nil {
				t.Fatalf("create org: %v", err)
			}
			if _, err := svc.store.CreateTeam(ctx, identity.Team{ID: "t1", Name: "t1", Slug: "t1", OrgID: "o1", CreatedAt: time.Now()}); err != nil {
				t.Fatalf("create team: %v", err)
			}
			tok, _, err := svc.CreateInvitation(mintVerdictCtx(ctx), InvitationRequest{TeamID: "t1", Email: "invitee@example.com", Role: identity.RoleMember, InvitedBy: admin.ID})
			if err != nil {
				t.Fatalf("CreateInvitation: %v", err)
			}
			invitee, _, err := svc.CreateUserAndPersonalTeam(ctx, "invitee@example.com", "Invitee", "correcthorse", false, identity.UserStatusActive)
			if err != nil {
				t.Fatalf("create invitee: %v", err)
			}
			status := tc.status
			if _, err := svc.store.PatchUser(ctx, invitee.ID, identity.UserPatch{Status: &status}); err != nil {
				t.Fatalf("set the invitee %s: %v", tc.status, err)
			}
			if _, err := svc.AcceptInvitationForExistingUser(ctx, invitee.ID, tok); !errors.Is(err, tc.want) {
				t.Fatalf("AcceptInvitationForExistingUser for a %s account: %v, want %v", tc.status, err, tc.want)
			}
			if mb, err := svc.store.GetMembership(ctx, invitee.ID, "t1"); err == nil {
				t.Errorf("the refused accept wrote a membership %+v", mb)
			}
			inv, err := svc.store.GetInvitationByTokenHash(ctx, hashInvitationToken(tok))
			if err != nil {
				t.Fatalf("read the invitation back: %v", err)
			}
			if inv.AcceptedAt != nil {
				t.Errorf("the refused accept spent the invitation (accepted at %v)", inv.AcceptedAt)
			}
		})
	}
}
