package main

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	iterauth "github.com/iterion-cloud/iterion/pkg/auth"
	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/pat"
)

// Capture only synthetic inputs at the test boundary. Never recover them
// from a diagnostic or include the captured buffer in a failure report.
type observeBootstrap struct {
	bootstrapAdminAuth
	created, reissued, account string
}

func (o *observeBootstrap) CreateUserAndPersonalTeam(ctx context.Context, email, name, password string, admin bool, status identity.UserStatus) (identity.User, identity.Team, error) {
	u, team, err := o.bootstrapAdminAuth.CreateUserAndPersonalTeam(ctx, email, name, password, admin, status)
	o.created, o.account = password, u.ID
	return u, team, err
}

func (o *observeBootstrap) HashPassword(ctx context.Context, id, pw string) (string, error) {
	o.reissued, o.account = pw, id
	return o.bootstrapAdminAuth.HashPassword(ctx, id, pw)
}

func (o *observeBootstrap) issued(t *testing.T, logs string) string {
	t.Helper()
	event, pw := "created", o.created
	if o.reissued != "" {
		event, pw = "re-issued", o.reissued
	}
	if pw == "" || o.account == "" || !strings.Contains(logs, "BOOTSTRAP temporary password "+event+" account_id="+o.account) {
		t.Fatal("missing temporary issuance event or account id")
	}
	if strings.Contains(logs, "temp_password=") || strings.Contains(logs, pw) || (o.created != "" && strings.Contains(logs, o.created)) {
		t.Fatal("temporary credential in bootstrap diagnostic")
	}
	return pw
}

// Once a pod arms, the bootstrap admin's stored hash is sealed again and
// nothing else changes: a temporary password issued at boot keeps working
// across two pods arming, a live lock stands, and an admin the console
// disabled and demoted stays so.
func TestTheArmedRerunOnlyReseals(t *testing.T) {
	ctx := context.Background()
	const email = "root@example.org"
	sealedNow := func(t *testing.T, mem identity.Store) identity.User {
		t.Helper()
		u, err := mem.GetUserByEmail(ctx, email)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(u.PasswordHash, "$iterion-sealed$v=1$k1$") {
			t.Fatalf("after the arming the stored hash is %.24q…, want it sealed under k1", u.PasswordHash)
		}
		return u
	}
	arm := func(t *testing.T, mem identity.Store, cfg iterconfig.Config, pods ...*iterauth.Service) {
		t.Helper()
		for _, pod := range pods {
			if err := pod.ArmPasswordSealing(); err != nil {
				t.Fatal(err)
			}
			if err := resealBootstrapAdmin(ctx, cfg, mem, pod, revokerOf(pod), false, iterlog.Nop()); err != nil {
				t.Fatalf("the armed rerun: %v", err)
			}
		}
	}

	t.Run("a temporary password keeps working on two pods", func(t *testing.T) {
		mem := identity.NewMemoryStore()
		ring := testKeyRing(t, "k1")
		a, b := newUnarmedBootstrapAuth(t, mem, ring), newUnarmedBootstrapAuth(t, mem, ring)
		cfg := bootstrapConfig(email, "")
		var logs lockedBuffer
		observer := &observeBootstrap{bootstrapAdminAuth: a}
		if err := bootstrapAdmin(ctx, cfg, mem, observer, revokerOf(a), false, iterlog.New(iterlog.LevelWarn, &logs)); err != nil {
			t.Fatal(err)
		}
		t1 := observer.issued(t, logs.String())
		arm(t, mem, cfg, a, b)
		sealedNow(t, mem)
		if _, err := b.Login(ctx, email, t1, "ua", "ip"); !errors.Is(err, iterauth.ErrPasswordChangeRequired) {
			t.Fatalf("the temporary password issued at boot, after both pods armed: %v, want it still the account's (password change required)", err)
		}
	})

	t.Run("a live lock stands", func(t *testing.T) {
		mem := identity.NewMemoryStore()
		svc := newUnarmedBootstrapAuth(t, mem, testKeyRing(t, "k1"))
		cfg := bootstrapConfig(email, "declared-bootstrap-secret-1")
		if err := bootstrapAdmin(ctx, cfg, mem, svc, revokerOf(svc), false, iterlog.Nop()); err != nil {
			t.Fatal(err)
		}
		admin, err := mem.GetUserByEmail(ctx, email)
		if err != nil {
			t.Fatal(err)
		}
		until := time.Now().Add(time.Hour)
		if _, err := mem.PatchUser(ctx, admin.ID, identity.UserPatch{Lockout: &identity.UserLockout{FailedLogins: 7, LockedUntil: &until}}); err != nil {
			t.Fatal(err)
		}
		arm(t, mem, cfg, svc)
		if u := sealedNow(t, mem); u.FailedLogins != 7 || u.LockedUntil == nil || !u.LockedUntil.After(time.Now()) {
			t.Fatalf("after the arming: FailedLogins %d, locked until %v; want the lock standing", u.FailedLogins, u.LockedUntil)
		}
	})

	t.Run("a disabled and demoted admin stays so", func(t *testing.T) {
		mem := identity.NewMemoryStore()
		svc := newUnarmedBootstrapAuth(t, mem, testKeyRing(t, "k1"))
		cfg := bootstrapConfig(email, "declared-bootstrap-secret-1")
		if err := bootstrapAdmin(ctx, cfg, mem, svc, revokerOf(svc), false, iterlog.Nop()); err != nil {
			t.Fatal(err)
		}
		admin, err := mem.GetUserByEmail(ctx, email)
		if err != nil {
			t.Fatal(err)
		}
		disabled, demoted := identity.UserStatusDisabled, false
		if _, err := mem.PatchUser(ctx, admin.ID, identity.UserPatch{Status: &disabled, IsSuperAdmin: &demoted}); err != nil {
			t.Fatal(err)
		}
		arm(t, mem, cfg, svc)
		if u := sealedNow(t, mem); u.Status != identity.UserStatusDisabled || u.IsSuperAdmin {
			t.Fatalf("after the arming: status %s, super-admin %v; want it disabled and demoted as the console left it", u.Status, u.IsSuperAdmin)
		}
	})
}

// rotationHoldsTheClaim runs reissue while the admin's rotation holds the
// account's credential-change claim, right before the rotation's commit
// (the write that activates the account): reissue reads the pending
// account, then waits on the claim the rotation holds.
type rotationHoldsTheClaim struct {
	identity.Store
	reissue atomic.Pointer[func()]
	read    chan struct{}
	reading atomic.Bool
}

func (w *rotationHoldsTheClaim) GetUserByEmail(ctx context.Context, email string) (identity.User, error) {
	u, err := w.Store.GetUserByEmail(ctx, email)
	if w.reading.CompareAndSwap(true, false) {
		close(w.read)
	}
	return u, err
}

func (w *rotationHoldsTheClaim) PatchUser(ctx context.Context, id string, p identity.UserPatch) (identity.User, error) {
	if p.Status != nil && *p.Status == identity.UserStatusActive && p.PasswordHash != nil {
		if f := w.reissue.Swap(nil); f != nil {
			w.reading.Store(true)
			go (*f)()
			<-w.read
			time.Sleep(200 * time.Millisecond) // the re-issue reaches the claim
		}
	}
	return w.Store.PatchUser(ctx, id, p)
}

// A boot that re-issues the pending admin's temporary password while the
// admin rotates it waits on the account's credential-change claim the
// rotation holds, then loses its write to the rotation: the admin keeps the
// password it chose, the re-issued one is never installed (the
// lost write said at warn), and no temporary password opens a session.
func TestARotationRacingTheReissueWins(t *testing.T) {
	ctx := context.Background()
	const email, chosen = "root@example.org", "the-admins-chosen-password-1"
	w := &rotationHoldsTheClaim{Store: identity.NewMemoryStore(), read: make(chan struct{})}
	svc := newBootstrapAuth(t, w, testKeyRing(t, "k1"))
	cfg := bootstrapConfig(email, "")
	var first lockedBuffer
	observer := &observeBootstrap{bootstrapAdminAuth: svc}
	if err := bootstrapAdmin(ctx, cfg, w, observer, revokerOf(svc), false, iterlog.New(iterlog.LevelWarn, &first)); err != nil {
		t.Fatal(err)
	}
	t1 := observer.issued(t, first.String())
	var second lockedBuffer
	boot := make(chan error, 1)
	reissue := func() {
		boot <- bootstrapAdmin(ctx, cfg, w, svc, revokerOf(svc), false, iterlog.New(iterlog.LevelInfo, &second))
	}
	w.reissue.Store(&reissue)
	if _, err := svc.ChangePasswordPending(ctx, email, t1, chosen, "ua", "ip"); err != nil {
		t.Fatalf("the rotation: %v", err)
	}
	select {
	case err := <-boot:
		if err != nil {
			t.Fatalf("the boot that raced the rotation: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the boot that raced the rotation did not finish")
	}
	if strings.Contains(second.String(), "BOOTSTRAP temporary password") || strings.Contains(second.String(), "temp_password=") || !strings.Contains(second.String(), "nothing was re-issued") {
		t.Fatal("the losing boot must report only the lost write")
	}
	if _, err := svc.Login(ctx, email, chosen, "ua", "ip"); err != nil {
		t.Fatalf("the admin's chosen password: %v, want it to sign in", err)
	}
	if res, err := svc.Login(ctx, email, t1, "ua", "ip"); err == nil || res.AccessToken != "" {
		t.Fatalf("the temporary password issued at the first boot opened a session (%v)", err)
	}
}

// A bootstrap admin locked by failed guesses gets a re-issued temporary
// password at boot that clears the lockout — said at warn — and rotates at
// once.
func TestAReissueAtBootClearsTheLockout(t *testing.T) {
	for _, st := range podStoreSets(t) {
		t.Run(st.name, func(t *testing.T) {
			ctx := context.Background()
			const email, chosen = "root@example.org", "the-admins-chosen-password-1"
			svc, err := iterauth.NewService(iterauth.Config{
				Store: st.users, Sessions: st.sessions, Signer: testJWTSigner(t), RefreshTTL: time.Hour,
				PasswordHash: cheapPasswordHash, PasswordSealer: testKeyRing(t, "k1"),
			})
			if err != nil {
				t.Fatal(err)
			}
			cfg := bootstrapConfig(email, "")
			if err := bootstrapAdmin(ctx, cfg, st.users, svc, revokerOf(svc), false, iterlog.Nop()); err != nil {
				t.Fatal(err)
			}
			admin, err := st.users.GetUserByEmail(ctx, email)
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < iterauth.LockoutThreshold; i++ {
				if _, err := st.users.RecordFailedLogin(ctx, admin.ID, iterauth.LockoutThreshold, time.Now().UTC().Add(iterauth.LockoutDuration)); err != nil {
					t.Fatal(err)
				}
			}
			var logs lockedBuffer
			observer := &observeBootstrap{bootstrapAdminAuth: svc}
			if err := bootstrapAdmin(ctx, cfg, st.users, observer, revokerOf(svc), false, iterlog.New(iterlog.LevelWarn, &logs)); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(logs.String(), "was locked") {
				t.Fatal("missing cleared lockout warning")
			}
			if !strings.Contains(logs.String(), "personal access token(s), 0 SSO link(s) and 0 pending invitation(s) a session created revoked before and after the reconcile re-issues its temporary password") {
				t.Fatal("missing revocation event")
			}
			if _, err := svc.ChangePasswordPending(ctx, email, observer.issued(t, logs.String()), chosen, "ua", "ip"); err != nil {
				t.Fatalf("the re-issued temporary password of a locked admin: %v, want the rotation", err)
			}
		})
	}
}

// A declared bootstrap password without the bootstrap email is ignored —
// and the boot says so at warn, since it is the documented recovery.
func TestABootstrapPasswordWithoutItsEmailIsWarnedAbout(t *testing.T) {
	ctx := context.Background()
	mem := identity.NewMemoryStore()
	svc := newBootstrapAuth(t, mem, testKeyRing(t, "k1"))
	var logs lockedBuffer
	if err := bootstrapAdmin(ctx, bootstrapConfig("", "declared-bootstrap-secret-1"), mem, svc, revokerOf(svc), false, iterlog.New(iterlog.LevelWarn, &logs)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "ITERION_BOOTSTRAP_ADMIN_PASSWORD is set without ITERION_BOOTSTRAP_ADMIN_EMAIL") {
		t.Fatalf("log %q, want the ignored declared password said at warn", logs.String())
	}
	if n, err := mem.UserCount(ctx); err != nil || n != 0 {
		t.Fatalf("%d users (%v), want none created", n, err)
	}
}

// A pending bootstrap admin that stores no password (an SSO account set
// pending) gets a re-issued temporary password at boot on both stores —
// the re-issue's "no password read" precondition matching what each store
// keeps for none — and that password rotates.
func TestAPendingAdminWithNoPasswordIsReissuedOnEveryStore(t *testing.T) {
	for _, st := range podStoreSets(t) {
		t.Run(st.name, func(t *testing.T) {
			ctx := context.Background()
			const email = "root@example.org"
			svc, err := iterauth.NewService(iterauth.Config{
				Store: st.users, Sessions: st.sessions, Signer: testJWTSigner(t), RefreshTTL: time.Hour,
				PasswordHash: cheapPasswordHash, PasswordSealer: testKeyRing(t, "k1"),
			})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC().Truncate(time.Millisecond)
			if _, err := st.users.CreateUser(ctx, identity.User{ID: "sso-admin", Email: email, Status: identity.UserStatusPendingPasswordChange, IsSuperAdmin: true, CreatedAt: now, UpdatedAt: now}); err != nil {
				t.Fatal(err)
			}
			var logs lockedBuffer
			observer := &observeBootstrap{bootstrapAdminAuth: svc}
			if err := bootstrapAdmin(ctx, bootstrapConfig(email, ""), st.users, observer, revokerOf(svc), false, iterlog.New(iterlog.LevelWarn, &logs)); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.ChangePasswordPending(ctx, email, observer.issued(t, logs.String()), "the-admins-chosen-password-1", "ua", "ip"); err != nil {
				t.Fatalf("the temporary password re-issued to an admin with none: %v, want the rotation", err)
			}
		})
	}
}

// A declared bootstrap email that names no account, on a users collection
// that is not empty: with a declared password the admin is created (the
// address is reserved, so the account the declaration names is the
// operator's); without one, nothing is created and the boot says what to
// declare.
func TestADeclaredEmailNamingNoAccount(t *testing.T) {
	ctx := context.Background()
	for _, declared := range []string{"declared-bootstrap-secret-1", ""} {
		mem := identity.NewMemoryStore()
		svc := newBootstrapAuth(t, mem, testKeyRing(t, "k1"))
		now := time.Now().UTC()
		if _, err := mem.CreateUser(ctx, identity.User{ID: "someone", Email: "someone@example.org", Status: identity.UserStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		var logs lockedBuffer
		if err := bootstrapAdmin(ctx, bootstrapConfig("root@example.org", declared), mem, svc, revokerOf(svc), false, iterlog.New(iterlog.LevelInfo, &logs)); err != nil {
			t.Fatal(err)
		}
		u, err := mem.GetUserByEmail(ctx, "root@example.org")
		if declared != "" {
			if err != nil || !u.IsSuperAdmin || u.Status != identity.UserStatusActive {
				t.Fatalf("with a declared password: %+v (%v), want the active super-admin created", u, err)
			}
			if _, err := svc.Login(ctx, "root@example.org", declared, "ua", "ip"); err != nil {
				t.Fatalf("the declared password: %v", err)
			}
			continue
		}
		if !errors.Is(err, identity.ErrNotFound) {
			t.Fatalf("without a declared password: an account exists (%v), want none", err)
		}
		if !strings.Contains(logs.String(), "declare ITERION_BOOTSTRAP_ADMIN_PASSWORD to create it") {
			t.Fatalf("log %q, want what to declare said at warn", logs.String())
		}
	}
}

// revokerOf is the server's account revoker over svc's sessions and a
// personal access token store of its own.
func revokerOf(svc *iterauth.Service) bootstrapAccountRevoker {
	return bootstrapAccountRevoker{auth: svc, pats: pat.NewMemoryStore()}
}
