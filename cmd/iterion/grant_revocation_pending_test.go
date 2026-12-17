package main

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	iterauth "github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/pat"
)

// raiseFails fails every generation raise while failing is set: the store
// a grant's pass after its commit meets down (or the pod killed right
// after the commit: nothing after it runs either).
type raiseFails struct {
	iterauth.SessionStore
	failing atomic.Bool
}

func (r *raiseFails) RecordAccountRevocation(ctx context.Context, userID string, at time.Time, floorLinks bool) (int64, error) {
	if r.failing.Load() {
		return 0, errors.New("the session store is down")
	}
	return r.SessionStore.RecordAccountRevocation(ctx, userID, at, floorLinks)
}

// windowRevoker runs inWindow inside the grant, right before its commit:
// after the pass before it (its raise landed), before the write.
type windowRevoker struct {
	svc      *iterauth.Service
	pats     iterauth.PATRevoker
	inWindow func()
}

func (w windowRevoker) GrantUnderRevocation(ctx context.Context, userID string, commit func(context.Context) error) (iterauth.GrantRevocation, error) {
	return w.svc.GrantUnderRevocation(ctx, userID, w.pats, func(ctx context.Context) error {
		w.inWindow()
		return commit(ctx)
	})
}

// A grant whose pass after the commit did not complete is run again by the
// next boot: the grant's write marked the account (GrantRevocationPending),
// and the reconcile revokes what a marked account minted, so a session
// signed in with the LEAKED declared password between the grant's first
// raise and its commit does not outlive the rotation the operator made to
// cut it off. The failed boot tells the operator to sign the account out
// everywhere.
func TestAGrantWhosePassAfterFailedIsRunAgainAtTheNextBoot(t *testing.T) {
	ctx := context.Background()
	const email, leaked, rotated = "root@example.org", "leaked-declared-secret-1", "rotated-declared-secret-2"
	mem := identity.NewMemoryStore()
	sessions := &raiseFails{SessionStore: iterauth.NewMemorySessionStore()}
	signer := testJWTSigner(t)
	svc, err := iterauth.NewService(iterauth.Config{
		Store: mem, Sessions: sessions, Signer: signer,
		RefreshTTL: time.Hour, PasswordHash: cheapPasswordHash, PasswordSealer: testKeyRing(t, "k1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	var logs strings.Builder
	logger := iterlog.New(iterlog.LevelInfo, &logs)
	// Boot 1: the declared admin, under the password that later leaks.
	if err := bootstrapAdmin(ctx, bootstrapConfig(email, leaked), mem, svc, revokerOf(svc), false, logger); err != nil {
		t.Fatalf("boot 1: %v", err)
	}
	// Boot 2, rotated declaration: the holder of the leaked password signs
	// in again inside the grant, between its first raise and its commit; the
	// store fails once the commit landed.
	var attacker iterauth.LoginResult
	var loginErr error
	w := windowRevoker{svc: svc, pats: pat.NewMemoryStore(), inWindow: func() {
		attacker, loginErr = svc.Login(ctx, email, leaked, "attacker", "203.0.113.9")
		sessions.failing.Store(true)
	}}
	err = bootstrapAdmin(ctx, bootstrapConfig(email, rotated), mem, svc, w, false, logger)
	sessions.failing.Store(false)
	if loginErr != nil {
		t.Fatalf("the leaked password inside the window: %v", loginErr)
	}
	t.Logf("boot 2 answered: %v", err)
	if err == nil {
		t.Fatal("boot 2 succeeded: the pass after the commit was expected to fail")
	}
	if !strings.Contains(err.Error(), "sign the account out everywhere") {
		t.Errorf("boot 2's refusal %q does not tell the operator to sign the account out everywhere", err)
	}
	if u, gerr := mem.GetUserByEmail(ctx, email); gerr != nil || u.GrantRevocationPending == "" {
		t.Errorf("after boot 2 the account's revocation pending mark = %q (%v), want set", u.GrantRevocationPending, gerr)
	}
	// Boot 3: a plain restart.
	logs.Reset()
	if err := bootstrapAdmin(ctx, bootstrapConfig(email, rotated), mem, svc, revokerOf(svc), false, logger); err != nil {
		t.Fatalf("boot 3: %v", err)
	}
	t.Logf("boot 3 log: %q", strings.TrimSpace(logs.String()))
	svc.WaitRevocationPasses()
	id, err := signer.Verify(attacker.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CheckStanding(ctx, id); err == nil {
		t.Errorf("OUTLIVES: the session signed in with the leaked declared password stands after the rotation's boots (boot 2 failed after its commit, boot 3 revoked nothing)")
	}
	if res, err := svc.Refresh(ctx, attacker.RefreshToken, "attacker", "203.0.113.9"); err == nil {
		t.Errorf("OUTLIVES: the leaked password's refresh token still rotates (new session %s)", res.User.ID)
	}
	if u, gerr := mem.GetUserByEmail(ctx, email); gerr != nil || u.GrantRevocationPending != "" {
		t.Errorf("after boot 3 the account's revocation pending mark = %q (%v), want cleared", u.GrantRevocationPending, gerr)
	}
}

// lostAnswer applies the next patch once armed and answers it as failed:
// the write landed, its answer was lost (a primary step-down, the commit's
// 40 s bound firing on the reply).
type lostAnswer struct {
	identity.Store
	armed atomic.Bool
}

func (l *lostAnswer) PatchUser(ctx context.Context, id string, p identity.UserPatch) (identity.User, error) {
	u, err := l.Store.PatchUser(ctx, id, p)
	if err == nil && l.armed.CompareAndSwap(true, false) {
		return identity.User{}, errors.New("connection reset after the write was applied")
	}
	return u, err
}

// A grant whose commit answers an error after its write landed (the
// lost-commit class commitUnconfirmed covers for a password change) still
// runs its pass after the commit: a session signed in with the LEAKED
// declared password inside the grant ends with it.
func TestAGrantWhoseCommitAnswerWasLostRunsItsPassAfter(t *testing.T) {
	ctx := context.Background()
	const email, leaked, rotated = "root@example.org", "leaked-declared-secret-1", "rotated-declared-secret-2"
	mem := identity.NewMemoryStore()
	signer := testJWTSigner(t)
	svc, err := iterauth.NewService(iterauth.Config{
		Store: mem, Sessions: iterauth.NewMemorySessionStore(), Signer: signer,
		RefreshTTL: time.Hour, PasswordHash: cheapPasswordHash, PasswordSealer: testKeyRing(t, "k1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	var logs strings.Builder
	logger := iterlog.New(iterlog.LevelInfo, &logs)
	if err := bootstrapAdmin(ctx, bootstrapConfig(email, leaked), mem, svc, revokerOf(svc), false, logger); err != nil {
		t.Fatalf("boot 1: %v", err)
	}
	lossy := &lostAnswer{Store: mem}
	var attacker iterauth.LoginResult
	var loginErr error
	w := windowRevoker{svc: svc, pats: pat.NewMemoryStore(), inWindow: func() {
		attacker, loginErr = svc.Login(ctx, email, leaked, "attacker", "203.0.113.9")
		lossy.armed.Store(true)
	}}
	err = bootstrapAdmin(ctx, bootstrapConfig(email, rotated), lossy, svc, w, false, logger)
	if loginErr != nil {
		t.Fatalf("the leaked password inside the window: %v", loginErr)
	}
	t.Logf("boot 2 answered: %v", err)
	svc.WaitRevocationPasses()
	if id, verr := signer.Verify(attacker.AccessToken); verr != nil {
		t.Fatal(verr)
	} else if _, serr := svc.CheckStanding(ctx, id); serr == nil {
		t.Errorf("OUTLIVES boot 2: the session signed in with the leaked declared password stands once the grant whose answer was lost returned: its pass after the commit did not run")
	}
	if u, gerr := mem.GetUserByEmail(ctx, email); gerr == nil {
		if ok, _, _ := svc.VerifyPassword(ctx, u.ID, rotated, u.PasswordHash); !ok {
			t.Fatal("the rotated password did not land: the test's premise fails")
		}
	}
	logs.Reset()
	if err := bootstrapAdmin(ctx, bootstrapConfig(email, rotated), mem, svc, revokerOf(svc), false, logger); err != nil {
		t.Fatalf("boot 3: %v", err)
	}
	t.Logf("boot 3 log: %q", strings.TrimSpace(logs.String()))
	svc.WaitRevocationPasses()
	id, err := signer.Verify(attacker.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CheckStanding(ctx, id); err == nil {
		t.Errorf("OUTLIVES: the session signed in with the leaked declared password stands after the next boot")
	}
}

// lateClear runs before, once, ahead of the first clear of a grant's
// revocation mark that passes through it: the pod whose grant finished its
// pass after the write, released the claim, and is delayed before its clear.
type lateClear struct {
	identity.Store
	once   atomic.Bool
	before func()
}

func (l *lateClear) PatchUser(ctx context.Context, id string, p identity.UserPatch) (identity.User, error) {
	if p.GrantRevocationPending != nil && *p.GrantRevocationPending == "" && l.once.CompareAndSwap(false, true) {
		l.before()
	}
	return l.Store.PatchUser(ctx, id, p)
}

// Two pods reconcile the declared admin at once, as a rollout does. Pod A's
// grant completes its revocation, releases the claim, and is delayed
// before it clears its mark; pod B takes the claim, writes its own grant and
// mark — A's password, leaked, signs in inside B's grant — and its pass
// after the write fails. A's late clear erases only its own mark: B's
// survives, and the next boot revokes again — the session signed in inside
// B's grant ends then. Both stores.
func TestAnEarlierGrantsLateClearLeavesALaterGrantsMark(t *testing.T) {
	for _, set := range podStoreSets(t) {
		t.Run(set.name, func(t *testing.T) {
			ctx := context.Background()
			const email, first, rotatedA, rotatedB = "root@example.org", "first-declared-secret-1", "rotated-declared-secret-2", "rotated-declared-secret-3"
			sessions := &raiseFails{SessionStore: set.sessions}
			signer := testJWTSigner(t)
			svc, err := iterauth.NewService(iterauth.Config{
				Store: set.users, Sessions: sessions, Signer: signer,
				RefreshTTL: time.Hour, PasswordHash: cheapPasswordHash, PasswordSealer: testKeyRing(t, "k1"),
			})
			if err != nil {
				t.Fatal(err)
			}
			var logs lockedBuffer
			logger := iterlog.New(iterlog.LevelInfo, &logs)
			if err := bootstrapAdmin(ctx, bootstrapConfig(email, first), set.users, svc, revokerOf(svc), false, logger); err != nil {
				t.Fatalf("boot 0: %v", err)
			}
			var attacker iterauth.LoginResult
			var loginErr, bootB error
			var markB string
			// Pod B: its grant's window lets the leaked password sign in, then
			// the session store fails its pass after the write.
			podB := windowRevoker{svc: svc, pats: pat.NewMemoryStore(), inWindow: func() {
				attacker, loginErr = svc.Login(ctx, email, rotatedA, "attacker", "203.0.113.9")
				sessions.failing.Store(true)
			}}
			a := &lateClear{Store: set.users, before: func() {
				bootB = bootstrapAdmin(ctx, bootstrapConfig(email, rotatedB), set.users, svc, podB, false, logger)
				sessions.failing.Store(false)
				u, err := set.users.GetUserByEmail(ctx, email)
				if err != nil {
					t.Fatal(err)
				}
				markB = u.GrantRevocationPending
			}}
			if err := bootstrapAdmin(ctx, bootstrapConfig(email, rotatedA), a, svc, revokerOf(svc), false, logger); err != nil {
				t.Fatalf("pod A: %v", err)
			}
			if loginErr != nil {
				t.Fatalf("A's password, leaked, inside B's grant: %v", loginErr)
			}
			if bootB == nil || markB == "" {
				t.Fatalf("pod B: %v, mark %q — want its pass after the write failed, its mark left", bootB, markB)
			}
			if u, err := set.users.GetUserByEmail(ctx, email); err != nil || u.GrantRevocationPending != markB {
				t.Fatalf("after A's late clear the mark is %q (%v), want B's %q: A erased a mark it did not set", u.GrantRevocationPending, err, markB)
			}
			// The next boot finds B's mark and revokes again.
			if err := bootstrapAdmin(ctx, bootstrapConfig(email, rotatedB), set.users, svc, revokerOf(svc), false, logger); err != nil {
				t.Fatalf("the next boot: %v", err)
			}
			svc.WaitRevocationPasses()
			id, err := signer.Verify(attacker.AccessToken)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.CheckStanding(ctx, id); err == nil {
				t.Errorf("the session signed in with A's leaked password inside B's grant stands after the next boot")
			}
			if u, err := set.users.GetUserByEmail(ctx, email); err != nil || u.GrantRevocationPending != "" {
				t.Errorf("after the next boot the mark is %q (%v), want cleared", u.GrantRevocationPending, err)
			}
		})
	}
}
