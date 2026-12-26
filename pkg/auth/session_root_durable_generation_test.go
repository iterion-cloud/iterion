package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// electingSessions sends every session-store operation to the member that is
// primary when the operation is sent, as the driver selects a server per
// operation. The embedded store is the primary. committed is the member
// holding what a majority holds, which a durable read answers from. elect
// names the member that takes over right after the next generation read, of
// either kind: the primary that answered it is lost before the caller's
// next operation, with whatever it had not replicated.
type electingSessions struct {
	SessionStore
	committed SessionStore
	elect     SessionStore
}

func (e *electingSessions) afterRead() {
	if e.elect != nil {
		e.SessionStore, e.elect = e.elect, nil
	}
}

func (e *electingSessions) SessionGeneration(ctx context.Context, userID string) (int64, error) {
	defer e.afterRead()
	return e.SessionStore.SessionGeneration(ctx, userID)
}

func (e *electingSessions) DurableSessionGeneration(ctx context.Context, userID string) (int64, error) {
	defer e.afterRead()
	return e.committed.DurableSessionGeneration(ctx, userID)
}

const (
	electionEmail    = "owner@example.org"
	electionPassword = "a-known-password-123"
)

type electionFixture struct {
	svc     *Service
	router  *electingSessions
	replica *MemorySessionStore
	userID  string
}

// newElectionFixture registers one account, copies what has replicated
// (everything so far) to the other member, then runs the owner's sign-out
// everywhere on the primary alone: the raise is applied there, no majority
// holds it, and the next generation read is followed by an election that
// loses it.
func newElectionFixture(t *testing.T) *electionFixture {
	t.Helper()
	ctx := context.Background()
	old := NewMemorySessionStore()
	f := &electionFixture{router: &electingSessions{SessionStore: old}}
	svc, err := NewService(Config{Store: identity.NewMemoryStore(), Sessions: f.router, Signer: newTestSigner(t), SignupMode: SignupOpen, RefreshTTL: time.Hour, Resets: NewMemoryPasswordResetStore()})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	f.svc = svc
	reg, err := svc.Register(ctx, electionEmail, electionPassword, "", "", "owner-laptop", "ip")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	f.userID = reg.User.ID
	f.replica = old.clone()
	f.router.committed = f.replica
	end, err := svc.EndSessionsAndWhatTheyMinted(ctx, f.userID, nil)
	if err != nil || !end.Raised {
		t.Fatalf("the sign-out everywhere on the primary: %+v, %v", end, err)
	}
	svc.WaitRevocationPasses()
	if g, _ := old.SessionGeneration(ctx, f.userID); g != 1 {
		t.Fatalf("the primary's generation = %d, want the unreplicated raise 1", g)
	}
	f.router.elect = f.replica
	return f
}

// signOutEverywhereOnTheElected runs the owner's sign-out everywhere again,
// after the election: the first one was lost with the old primary.
func (f *electionFixture) signOutEverywhereOnTheElected(t *testing.T) {
	t.Helper()
	if f.router.SessionStore != SessionStore(f.replica) {
		t.Fatal("the election did not happen during the sign-in")
	}
	end, err := f.svc.EndSessionsAndWhatTheyMinted(context.Background(), f.userID, nil)
	if err != nil || !end.Raised {
		t.Fatalf("the sign-out everywhere after the election: %+v, %v", end, err)
	}
	f.svc.WaitRevocationPasses()
}

// A sign-in whose generation read lands on a primary that an election then
// loses, with a raise no majority held, names its root with the generation
// a majority holds: the owner's sign-out everywhere on the elected member
// covers it. Named with the primary's local read, the root sat above the
// account's generation, and the raise that replaced the lost one reused its
// number, so the session outlived the sign-out everywhere.
//
// Mutant: NewSessionRoot back on SessionGeneration → the root is born under
// generation 1 and the refresh, the team switch and the standing check
// still answer.
func TestARootIsNamedWithTheGenerationAMajorityHolds(t *testing.T) {
	ctx := context.Background()
	f := newElectionFixture(t)
	login, err := f.svc.Login(ctx, electionEmail, electionPassword, "attacker", "ip")
	if err != nil {
		t.Fatalf("Login across the election: %v", err)
	}
	root, err := f.replica.GetSessionByTokenHash(ctx, HashRefreshToken(login.RefreshToken))
	if err != nil {
		t.Fatalf("the root on the elected member: %v", err)
	}
	if root.Generation != 0 {
		t.Errorf("the root is born under generation %d, want the 0 a majority holds", root.Generation)
	}
	f.signOutEverywhereOnTheElected(t)
	access := presentedAccess(t, f.svc, login.AccessToken)
	if _, err := f.svc.CheckStanding(ctx, access); !errors.Is(err, ErrSessionRevoked) {
		t.Errorf("the standing check after the sign-out everywhere: %v, want ErrSessionRevoked", err)
	}
	if _, err := f.svc.SwitchTeam(ctx, access, login.ActiveTeamID); !errors.Is(err, ErrSessionRevoked) {
		t.Errorf("the team switch after the sign-out everywhere: %v, want ErrSessionRevoked", err)
	}
	if _, err := f.svc.Refresh(ctx, login.RefreshToken, "attacker", "ip"); err == nil {
		t.Error("the refresh after the sign-out everywhere succeeded")
	}
}

// A desktop SSO ticket rests its root between the IdP callback, which names
// it, and the redemption, which writes it. Named across an election with the
// generation a majority holds, the ticket is refused once the owner signs out
// everywhere on the elected member.
//
// Mutant: NewSessionRoot back on SessionGeneration → the ticket names
// generation 1 and is redeemed after the sign-out everywhere.
func TestADesktopTicketIsNamedWithTheGenerationAMajorityHolds(t *testing.T) {
	ctx := context.Background()
	f := newElectionFixture(t)
	ext := oidc.ExternalUser{Provider: "corp", Subject: "subject-1", Email: electionEmail}
	// A link an SSO sign-in wrote itself carries no session lineage, so a
	// sign-out everywhere keeps it.
	if err := f.svc.store.UpsertOIDCLink(ctx, identity.OIDCLink{Provider: ext.Provider, ProviderUserID: ext.Subject, UserID: f.userID, Email: electionEmail, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	d, err := f.svc.LoginWithExternalDesktop(ctx, ext, "desktop", "ip")
	if err != nil {
		t.Fatalf("the callback across the election: %v", err)
	}
	if d.Root.Generation != 0 {
		t.Errorf("the ticket names generation %d, want the 0 a majority holds", d.Root.Generation)
	}
	f.signOutEverywhereOnTheElected(t)
	if _, err := f.svc.RedeemDesktopLogin(ctx, d, "desktop", "ip"); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("the redemption after the sign-out everywhere: %v, want ErrSessionRevoked", err)
	}
}
