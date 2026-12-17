package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// The address the operator declared for the bootstrap admin is refused on
// every path that creates an account — open signup, an invitation, an SSO
// and an org-SSO first sign-in — with ErrEmailDeclaredByOperator, audited
// as declared_address: nobody registers it for the next boot to promote,
// and no account is created.
func TestEveryCreationPathRefusesTheDeclaredAddress(t *testing.T) {
	const declared = "Root@Example.org"
	ctx := context.Background()
	refusedAs := func(t *testing.T, svc *Service, err, as error) {
		t.Helper()
		if reason, _ := ReasonOf(err); !errors.Is(err, as) || reason != ReasonDeclaredAddress {
			t.Fatalf("a new account under the declared address: %v, want %v audited as declared_address", err, as)
		}
		if _, err := svc.store.GetUserByEmail(ctx, "root@example.org"); !errors.Is(err, identity.ErrNotFound) {
			t.Fatalf("an account exists under the declared address (%v)", err)
		}
	}
	refusedDeclared := func(t *testing.T, svc *Service, err error) {
		t.Helper()
		refusedAs(t, svc, err, ErrEmailDeclaredByOperator)
	}
	// A registration under the declared address answers exactly as one under
	// a taken address: the same sentinel (so the same status) and the same
	// body.
	answeredAsTaken := func(t *testing.T, svc *Service, declaredErr, takenErr error) {
		t.Helper()
		refusedAs(t, svc, declaredErr, identity.ErrEmailAlreadyTaken)
		if !errors.Is(takenErr, identity.ErrEmailAlreadyTaken) || declaredErr.Error() != takenErr.Error() {
			t.Fatalf("declared address answered %q, a taken one %q: want the same answer", declaredErr, takenErr)
		}
	}
	t.Run("open signup", func(t *testing.T) {
		svc := newTestService(t, SignupOpen)
		svc.bootstrapAdminEmail = identity.NormalizeEmail(declared)
		if _, err := svc.Register(ctx, "taken@example.org", "the-first-password-1", "", "", "ua", "ip"); err != nil {
			t.Fatal(err)
		}
		_, taken := svc.Register(ctx, "taken@example.org", "the-registrants-password", "", "", "ua", "ip")
		_, err := svc.Register(ctx, declared, "the-registrants-password", "", "", "ua", "ip")
		answeredAsTaken(t, svc, err, taken)
	})
	t.Run("invitation", func(t *testing.T) {
		f := newOrgTeamFixture(t)
		f.svc.bootstrapAdminEmail = identity.NormalizeEmail(declared)
		// A bad token answers 404 whatever the address.
		_, badDeclared := f.svc.Register(ctx, declared, "the-registrants-password", "", "iit_not-a-token", "ua", "ip")
		_, badOther := f.svc.Register(ctx, "someone@example.org", "the-registrants-password", "", "iit_not-a-token", "ua", "ip")
		if !errors.Is(badDeclared, ErrInvitationNotFound) || !errors.Is(badOther, ErrInvitationNotFound) || badDeclared.Error() != badOther.Error() {
			t.Fatalf("a bad token: declared %v, other %v; want the same not-found answer", badDeclared, badOther)
		}
		tok, _, err := f.svc.CreateInvitation(mintVerdictCtx(ctx), InvitationRequest{TeamID: "team-x", Email: "root@example.org", Role: identity.RoleMember, InvitedBy: f.inviter.ID})
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.svc.Register(ctx, declared, "the-registrants-password", "", tok, "ua", "ip")
		if _, _, cerr := f.svc.CreateUserAndPersonalTeam(ctx, "taken-invitee@example.org", "Taken", "correcthorse", false, identity.UserStatusActive); cerr != nil {
			t.Fatal(cerr)
		}
		tok2, _, terr := f.svc.CreateInvitation(mintVerdictCtx(ctx), InvitationRequest{TeamID: "team-x", Email: "taken-invitee@example.org", Role: identity.RoleMember, InvitedBy: f.inviter.ID})
		if terr != nil {
			t.Fatal(terr)
		}
		_, taken := f.svc.Register(ctx, "taken-invitee@example.org", "the-registrants-password", "", tok2, "ua", "ip")
		answeredAsTaken(t, f.svc, err, taken)
	})
	t.Run("SSO first sign-in", func(t *testing.T) {
		svc := newTestService(t, SignupOpen)
		svc.bootstrapAdminEmail = identity.NormalizeEmail(declared)
		_, err := svc.LoginWithExternal(ctx, oidc.ExternalUser{Provider: "google", Subject: "g-1", Email: declared, Name: "Root"}, "ua", "ip")
		refusedDeclared(t, svc, err)
	})
	t.Run("org-SSO first sign-in", func(t *testing.T) {
		svc, teamID := orgServiceFixture(t, identity.RoleMember)
		svc.bootstrapAdminEmail = identity.NormalizeEmail(declared)
		_, err := svc.LoginWithExternalForOrg(ctx, oidc.ExternalUser{Provider: "oidc-org-prov1", Subject: "kc-root", Email: declared, Name: "Root"}, teamID, "prov1", "ua", "ip")
		refusedDeclared(t, svc, err)
	})
}
