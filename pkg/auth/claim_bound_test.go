package auth

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

// gatePATs blocks its blockAt-th call until its context ends: the store a
// grant's pass after the write meets hung.
type gatePATs struct {
	mu        sync.Mutex
	calls     int
	blockAt   int
	blocked   chan struct{}
	cancelled chan struct{}
}

func (g *gatePATs) RevokeAllByUser(ctx context.Context, _ string, _ time.Time) (int64, error) {
	g.mu.Lock()
	g.calls++
	n := g.calls
	g.mu.Unlock()
	if n != g.blockAt {
		return 0, nil
	}
	close(g.blocked)
	<-ctx.Done()
	close(g.cancelled)
	return 0, ctx.Err()
}

// A grant's work under the account's credential-change claim — the pass
// after its write and that pass's retries included — ends at the claim's
// bound: it runs detached from the caller's cancellation, never past the
// deadline the claim holds, so a later change that takes the claim once it
// lapsed cannot have its fresh session ended by the earlier grant.
func TestAGrantEndsItsWorkAtItsClaimsBound(t *testing.T) {
	saved := credentialChangeBound
	credentialChangeBound = 300 * time.Millisecond
	t.Cleanup(func() { credentialChangeBound = saved })
	ctx := context.Background()
	users := identity.NewMemoryStore()
	svc, err := NewService(Config{
		Store: users, Sessions: NewMemorySessionStore(), Signer: proofTestSigner(t), SignupMode: SignupInviteOnly,
		RefreshTTL: time.Hour, Mailer: &captureMailer{}, PublicURL: "https://iterion.invalid", EmailChanges: NewMemoryEmailChangeStore(),
	})
	if err != nil {
		t.Fatal(err)
	}
	u, _, err := svc.CreateUserAndPersonalTeam(ctx, "admin@example.org", "Admin", "the-right-password-1", true, identity.UserStatusActive)
	if err != nil {
		t.Fatal(err)
	}
	pats := &gatePATs{blockAt: 3, blocked: make(chan struct{}), cancelled: make(chan struct{})}
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := svc.GrantUnderRevocation(ctx, u.ID, pats, func(context.Context) error { return nil })
		done <- err
	}()
	select {
	case <-pats.blocked:
	case err := <-done:
		t.Fatalf("the grant returned before its pass after the write: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the grant never reached its pass after the write")
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a grant whose pass after the write hung past the claim's bound answered nil")
		}
		if elapsed := time.Since(start); elapsed > credentialChangeBound+2*time.Second {
			t.Fatalf("the grant ended %s after it started, want within the claim's bound %s (and no retry pause past it)", elapsed, credentialChangeBound)
		}
	case <-time.After(credentialChangeBound + 5*time.Second):
		t.Fatalf("the grant still ran %s after it started, past the claim's bound %s", time.Since(start), credentialChangeBound)
	}
	select {
	case <-pats.cancelled:
	default:
		t.Fatal("the hung pass was never cancelled")
	}
}

// detachedWithin keeps the caller's deadline when it comes first — a
// refresh reuse's 15 s, a claim's bound — and its own bound otherwise; it
// drops the caller's cancellation.
func TestDetachedWithinKeepsTheCallersDeadline(t *testing.T) {
	parent, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	ctx, dcancel := detachedWithin(parent, time.Minute)
	defer dcancel()
	if d, ok := ctx.Deadline(); !ok || time.Until(d) > time.Second {
		t.Fatalf("deadline %v (%v), want the caller's, 50 ms away", d, ok)
	}
	canceled, ccancel := context.WithCancel(context.Background())
	ccancel()
	ctx2, d2cancel := detachedWithin(canceled, time.Minute)
	defer d2cancel()
	if ctx2.Err() != nil {
		t.Fatalf("a canceled caller's context ended the detached one: %v", ctx2.Err())
	}
	if d, ok := ctx2.Deadline(); !ok || time.Until(d) < 50*time.Second {
		t.Fatalf("deadline %v (%v), want its own minute", d, ok)
	}
}
