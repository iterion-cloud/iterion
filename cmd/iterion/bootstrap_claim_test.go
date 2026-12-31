package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	iterauth "github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/pat"
)

// An account that holds the declared bootstrap address — registered by
// anyone through open signup, which verifies no address — keeps nothing it
// minted once the reconcile grants it something: before the reconcile
// installs the declared password, grants super-admin or re-activates the
// account, every session and personal access token of the account is
// revoked (and said at warn). The declared password then signs in. Each
// grant alone triggers the revocation.
func TestTheBootstrapReconcileRevokesWhatAClaimedAccountMinted(t *testing.T) {
	const email, declared = "root@example.org", "declared-bootstrap-secret-1"
	for _, tc := range []struct {
		name       string
		registered string
		super      bool
		status     identity.UserStatus
		grant      string
	}{
		{"open signup claims the address", "the-registrants-password", false, identity.UserStatusActive, "installs the declared password, grants super-admin"},
		{"install only", "the-registrants-password", true, identity.UserStatusActive, "installs the declared password"},
		{"promote only", declared, false, identity.UserStatusActive, "grants super-admin"},
		{"re-activate only", declared, true, identity.UserStatusDisabled, "re-activates the account"},
	} {
		for _, st := range podStoreSets(t) {
			t.Run(st.name+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				svc, err := iterauth.NewService(iterauth.Config{
					Store: st.users, Sessions: st.sessions, Signer: testJWTSigner(t), RefreshTTL: time.Hour,
					SignupMode: iterauth.SignupOpen, PasswordHash: cheapPasswordHash, PasswordSealer: testKeyRing(t, "k1"),
				})
				if err != nil {
					t.Fatal(err)
				}
				var pats pat.Store = pat.NewMemoryStore()
				if st.db != nil {
					pats = pat.NewMongoStore(st.db)
				}
				if _, err := svc.Register(ctx, "someone@example.org", "someone-password-1", "", "", "ua", "ip"); err != nil {
					t.Fatal(err)
				}
				claimed, err := svc.Register(ctx, email, tc.registered, "", "", "ua", "ip")
				if err != nil {
					t.Fatal(err)
				}
				token := pat.Token{ID: "pat-1", UserID: claimed.User.ID, Name: "registrant", TokenHash: "hash-of-the-registrants-token", TokenLast4: "abcd", CreatedAt: time.Now().UTC()}
				if err := pats.Create(ctx, token); err != nil {
					t.Fatal(err)
				}
				patch := identity.UserPatch{IsSuperAdmin: &tc.super, Status: &tc.status}
				if _, err := st.users.PatchUser(ctx, claimed.User.ID, patch); err != nil {
					t.Fatal(err)
				}
				var logs lockedBuffer
				revoker := bootstrapAccountRevoker{auth: svc, pats: pats}
				if err := bootstrapAdmin(ctx, bootstrapConfig(email, declared), st.users, svc, revoker, false, iterlog.New(iterlog.LevelWarn, &logs)); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(logs.String(), "revoked before and after the reconcile "+tc.grant) {
					t.Fatalf("log %q, want the revocation said with what the reconcile grants (%s)", logs.String(), tc.grant)
				}
				if _, err := svc.Refresh(ctx, claimed.RefreshToken, "ua", "ip"); err == nil {
					t.Fatal("the registrant's refresh token still refreshes after the reconcile")
				}
				if got, err := pats.Get(ctx, token.ID); err != nil || got.RevokedAt == nil {
					t.Fatalf("the registrant's personal access token = %+v (%v), want it revoked", got, err)
				}
				if res, err := svc.Login(ctx, email, declared, "ua", "ip"); err != nil || !res.User.IsSuperAdmin {
					t.Fatalf("the declared password after the reconcile: %+v (%v), want a super-admin sign-in", res.User, fmt.Sprint(err))
				}
			})
		}
	}
}

// The armed re-check of a declared admin whose stored password is another
// one installs nothing — this pod's declaration may be one the operator
// rotated away since it booted — ends nothing the account minted, and says
// at warn that the next boot reconciles it.
func TestTheArmedRecheckInstallsNothingOverAMismatch(t *testing.T) {
	ctx := context.Background()
	const email, declared = "root@example.org", "declared-bootstrap-secret-1"
	mem := identity.NewMemoryStore()
	svc, err := iterauth.NewService(iterauth.Config{
		Store: mem, Sessions: iterauth.NewMemorySessionStore(), Signer: testJWTSigner(t), RefreshTTL: time.Hour,
		SignupMode: iterauth.SignupOpen, PasswordHash: cheapPasswordHash, PasswordSealer: testKeyRing(t, "k1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ArmPasswordSealing(); err != nil {
		t.Fatal(err)
	}
	claimed, err := svc.Register(ctx, email, "the-registrants-password", "", "", "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(time.Hour)
	if _, err := mem.PatchUser(ctx, claimed.User.ID, identity.UserPatch{Lockout: &identity.UserLockout{FailedLogins: 6, LockedUntil: &until}}); err != nil {
		t.Fatal(err)
	}
	pats := pat.NewMemoryStore()
	if err := pats.Create(ctx, pat.Token{ID: "pat-1", UserID: claimed.User.ID, Name: "registrant", TokenHash: "h", TokenLast4: "abcd", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	var logs lockedBuffer
	if err := resealBootstrapAdmin(ctx, bootstrapConfig(email, declared), mem, svc, bootstrapAccountRevoker{auth: svc, pats: pats}, false, iterlog.New(iterlog.LevelInfo, &logs)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "not reconciled now that sealing is armed: the stored password is not this pod's declared one") {
		t.Fatalf("log %q, want the mismatch left to the next boot, said at warn", logs.String())
	}
	if _, err := svc.Login(ctx, email, declared, "ua", "ip"); err == nil {
		t.Fatal("the armed re-check installed the declared password over a mismatch")
	}
	if got, _ := pats.Get(ctx, "pat-1"); got.RevokedAt != nil {
		t.Fatal("the armed re-check revoked the registrant's token: it installed nothing, so it ends nothing")
	}
}

// A leaked declared password (review A7): an intruder signs in as the
// bootstrap admin and links an SSO identity of its own — from its session,
// and one an SSO sign-in wrote. The documented rotation (a new declared
// password, a restart) installs the password and removes every SSO link of
// the account with its sessions: no SSO sign-in reaches the account
// afterwards, and the new declared password signs in.
func TestTheDocumentedRotationEndsTheIntrudersSSOLinks(t *testing.T) {
	const email = "root@example.org"
	for _, st := range podStoreSets(t) {
		t.Run(st.name, func(t *testing.T) {
			ctx := context.Background()
			svc, err := iterauth.NewService(iterauth.Config{
				Store: st.users, Sessions: st.sessions, Signer: testJWTSigner(t), RefreshTTL: time.Hour,
				SignupMode: iterauth.SignupOpen, PasswordHash: cheapPasswordHash, PasswordSealer: testKeyRing(t, "k1"),
			})
			if err != nil {
				t.Fatal(err)
			}
			revoker := bootstrapAccountRevoker{auth: svc, pats: pat.NewMemoryStore()}
			if err := bootstrapAdmin(ctx, bootstrapConfig(email, "the-leaked-declared-password"), st.users, svc, revoker, false, iterlog.Nop()); err != nil {
				t.Fatal(err)
			}
			intruder, err := svc.Login(ctx, email, "the-leaked-declared-password", "ua", "ip")
			if err != nil {
				t.Fatal(err)
			}
			github := oidc.ExternalUser{Provider: "github", Subject: "intruder-gh", Email: "intruder@example.net"}
			if _, err := svc.LinkExternalToUser(ctx, github, intruder.User.ID, "intruder-lineage", 0); err != nil {
				t.Fatal(err)
			}
			if err := st.users.UpsertOIDCLink(ctx, identity.OIDCLink{Provider: "oidc-org-prov1", ProviderUserID: "intruder-kc", UserID: intruder.User.ID, Email: email, CreatedAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			if res, err := svc.LoginWithExternal(ctx, github, "ua", "ip"); err != nil || res.User.ID != intruder.User.ID {
				t.Fatalf("before the rotation the intruder's SSO identity signs in: %+v (%v)", res.User, err)
			}
			if err := bootstrapAdmin(ctx, bootstrapConfig(email, "the-rotated-declared-password"), st.users, svc, revoker, false, iterlog.Nop()); err != nil {
				t.Fatal(err)
			}
			if links, err := svc.ListSSOLinks(ctx, intruder.User.ID); err != nil || len(links) != 0 {
				t.Fatalf("SSO links after the rotation = %+v (%v), want none", links, err)
			}
			if res, err := svc.LoginWithExternal(ctx, github, "ua", "ip"); err == nil && res.User.ID == intruder.User.ID {
				t.Fatal("the intruder's SSO identity still signs in to the bootstrap admin after the rotation")
			}
			if _, err := svc.Refresh(ctx, intruder.RefreshToken, "ua", "ip"); err == nil {
				t.Fatal("the intruder's session still refreshes after the rotation")
			}
			if _, err := svc.Login(ctx, email, "the-rotated-declared-password", "ua", "ip"); err != nil {
				t.Fatalf("the rotated declared password: %v", err)
			}
		})
	}
}

// signInBeforeGrant signs the account in with its old password right
// before the reconcile's grant lands — inside the window between the
// revocation before the write and the write.
type signInBeforeGrant struct {
	identity.Store
	signIn atomic.Pointer[func()]
}

func (w *signInBeforeGrant) PatchUser(ctx context.Context, id string, p identity.UserPatch) (identity.User, error) {
	if p.IsSuperAdmin != nil {
		if f := w.signIn.Swap(nil); f != nil {
			(*f)()
		}
	}
	return w.Store.PatchUser(ctx, id, p)
}

// A sign-in that lands between the revocation before the reconcile's grant
// and the grant (review A2) — and a stream of sign-ins racing the
// reconcile (A3) — keep no session: the grant is followed by a second
// revocation, the hash replaced first and the session generation raised
// after.
func TestNoSignInSurvivesTheReconcilesGrant(t *testing.T) {
	const email, declared, old = "root@example.org", "declared-bootstrap-secret-1", "a-password-before-the-declaration"
	for _, racing := range []bool{false, true} {
		name := "a sign-in hooked inside the window"
		if racing {
			name = "a stream of sign-ins racing the reconcile"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			w := &signInBeforeGrant{Store: identity.NewMemoryStore()}
			svc := newBootstrapAuth(t, w, testKeyRing(t, "k1"))
			if _, _, err := svc.CreateUserAndPersonalTeam(ctx, email, "Squatter", old, false, identity.UserStatusActive); err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var tokens []string
			keep := func() {
				if res, err := svc.Login(ctx, email, old, "ua", "ip"); err == nil {
					mu.Lock()
					tokens = append(tokens, res.RefreshToken)
					mu.Unlock()
				}
			}
			stop := make(chan struct{})
			var wg sync.WaitGroup
			if racing {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for {
						select {
						case <-stop:
							return
						default:
							keep()
						}
					}
				}()
			} else {
				w.signIn.Store(&keep)
			}
			if err := bootstrapAdmin(ctx, bootstrapConfig(email, declared), w, svc, revokerOf(svc), false, iterlog.Nop()); err != nil {
				t.Fatal(err)
			}
			close(stop)
			wg.Wait()
			mu.Lock()
			defer mu.Unlock()
			if !racing && len(tokens) == 0 {
				t.Fatal("the hooked sign-in did not sign in: the window was not exercised")
			}
			survivors := 0
			for _, tok := range tokens {
				if _, err := svc.Refresh(ctx, tok, "ua", "ip"); err == nil {
					survivors++
				}
			}
			if survivors != 0 {
				t.Fatalf("%d of %d sessions signed in around the reconcile still refresh, want none", survivors, len(tokens))
			}
		})
	}
}

// moveHashBeforeWrite replaces the account's hash right before the first
// write naming the hash it read — before every such write with always set:
// a concurrent sign-in's rewrite.
type moveHashBeforeWrite struct {
	identity.Store
	moved  atomic.Bool
	always atomic.Bool
	moves  atomic.Int64
	// rehash, when set, is the moved-to hash (a sign-in's rewrite of the
	// same password); otherwise an unreadable one.
	rehash func() string
}

func (w *moveHashBeforeWrite) PatchUser(ctx context.Context, id string, p identity.UserPatch) (identity.User, error) {
	if p.IfPasswordHash != nil && p.PasswordHash != nil && (w.always.Load() || w.moved.CompareAndSwap(false, true)) {
		other := fmt.Sprintf("$argon2id$v=19$m=256,t=1,p=1$c2FsdHNhbHRzYWx0$aGFzaGhhc2hoYXNoaGFzaA%d", w.moves.Add(1))
		if w.rehash != nil {
			other = w.rehash()
		}
		if _, err := w.Store.PatchUser(ctx, id, identity.UserPatch{PasswordHash: &other}); err != nil {
			return identity.User{}, err
		}
	}
	return w.Store.PatchUser(ctx, id, p)
}

// The armed re-check whose write loses its compare-and-set to a concurrent
// change — a sign-in's rewrite of the same, declared password — reads the
// account again and checks it again: a hash moved once is sealed on the
// second attempt; one that moves under every attempt leaves the re-check
// writing nothing, said at warn.
func TestTheArmedRecheckRetriesTheWriteAMovedHashLost(t *testing.T) {
	const declared = "declared-bootstrap-secret-1"
	for _, always := range []bool{false, true} {
		t.Run(fmt.Sprintf("moves-every-time=%v", always), func(t *testing.T) {
			ctx := context.Background()
			email := fmt.Sprintf("root-%v@example.org", always)
			w := &moveHashBeforeWrite{Store: identity.NewMemoryStore()}
			w.moved.Store(true) // the boot writes freely
			unarmed := newUnarmedBootstrapAuth(t, w, testKeyRing(t, "k1"))
			if err := bootstrapAdmin(ctx, bootstrapConfig(email, declared), w, unarmed, revokerOf(unarmed), false, iterlog.Nop()); err != nil {
				t.Fatal(err)
			}
			rehasher := newUnarmedBootstrapAuth(t, w, testKeyRing(t, "k1"))
			admin, err := w.GetUserByEmail(ctx, email)
			if err != nil {
				t.Fatal(err)
			}
			w.rehash = func() string {
				h, err := rehasher.HashPassword(ctx, admin.ID, declared)
				if err != nil {
					t.Error(err)
				}
				return h
			}
			if err := unarmed.ArmPasswordSealing(); err != nil {
				t.Fatal(err)
			}
			w.moved.Store(false)
			w.always.Store(always)
			var logs lockedBuffer
			if err := resealBootstrapAdmin(ctx, bootstrapConfig(email, declared), w, unarmed, revokerOf(unarmed), false, iterlog.New(iterlog.LevelWarn, &logs)); err != nil {
				t.Fatal(err)
			}
			_, err = unarmed.Login(ctx, email, declared, "ua", "ip")
			if always {
				if !strings.Contains(logs.String(), "nothing written") || w.moves.Load() < declaredWriteAttempts {
					t.Fatalf("log %q after %d moves, want the lost write said at warn after %d attempts", logs.String(), w.moves.Load(), declaredWriteAttempts)
				}
				return
			}
			stored, gerr := w.GetUserByEmail(ctx, email)
			if err != nil || gerr != nil || strings.Contains(logs.String(), "nothing written") || iterauth.IsUnsealedPasswordHash(stored.PasswordHash) {
				t.Fatalf("a hash moved once under the re-check: the declared password %v, log %q; want it sealed on the second attempt", err, logs.String())
			}
		})
	}
}

// installCounter counts the writes that install a password.
type installCounter struct {
	identity.Store
	installs atomic.Int64
}

func (w *installCounter) PatchUser(ctx context.Context, id string, p identity.UserPatch) (identity.User, error) {
	u, err := w.Store.PatchUser(ctx, id, p)
	if err == nil && p.PasswordHash != nil {
		w.installs.Add(1)
	}
	return u, err
}

// Two pods booting at once with a declared password to install do ONE
// install: the second takes the credential-change claim after the first,
// reads the account again, finds the declared password in place, and writes
// nothing.
func TestTwoPodsBootingAtOnceInstallOnce(t *testing.T) {
	ctx := context.Background()
	const email, declared = "root@example.org", "declared-bootstrap-secret-1"
	w := &installCounter{Store: identity.NewMemoryStore()}
	sessions := iterauth.NewMemorySessionStore()
	ring := testKeyRing(t, "k1")
	pod := func() *iterauth.Service {
		svc, err := iterauth.NewService(iterauth.Config{Store: w, Sessions: sessions, Signer: testJWTSigner(t), RefreshTTL: time.Hour, PasswordHash: cheapPasswordHash, PasswordSealer: ring})
		if err != nil {
			t.Fatal(err)
		}
		return svc
	}
	a, b := pod(), pod()
	if _, _, err := a.CreateUserAndPersonalTeam(ctx, email, "Root", "a-password-before-the-declaration", true, identity.UserStatusActive); err != nil {
		t.Fatal(err)
	}
	w.installs.Store(0)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, svc := range []*iterauth.Service{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = bootstrapAdmin(ctx, bootstrapConfig(email, declared), w, svc, revokerOf(svc), false, iterlog.Nop())
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("pod %d: %v", i, err)
		}
	}
	if n := w.installs.Load(); n != 1 {
		t.Fatalf("%d installs of the declared password by two pods booting at once, want one", n)
	}
	if _, err := a.Login(ctx, email, declared, "ua", "ip"); err != nil {
		t.Fatalf("the declared password after the boots: %v", err)
	}
}

// A pod that booted unarmed on the declared password the operator then
// rotated away, and arms after the rotation's pods installed the new one,
// does not install its stale declaration when it arms: the rotated
// password signs in, the leaked one does not.
func TestAPodOnARotatedAwayDeclarationInstallsNothingWhenItArms(t *testing.T) {
	ctx := context.Background()
	const email = "root@example.org"
	const leaked, rotated = "leaked-declared-secret-1", "rotated-declared-secret-2"
	mem := identity.NewMemoryStore()
	ring := testKeyRing(t, "k1")
	oldPod := newUnarmedBootstrapAuth(t, mem, ring)
	oldCfg := bootstrapConfig(email, leaked)
	if err := bootstrapAdmin(ctx, oldCfg, mem, oldPod, revokerOf(oldPod), false, iterlog.Nop()); err != nil {
		t.Fatal(err)
	}
	newPod := newUnarmedBootstrapAuth(t, mem, ring)
	newCfg := bootstrapConfig(email, rotated)
	if err := bootstrapAdmin(ctx, newCfg, mem, newPod, revokerOf(newPod), false, iterlog.Nop()); err != nil {
		t.Fatal(err)
	}
	for _, pod := range []struct {
		svc *iterauth.Service
		cfg iterconfig.Config
	}{{newPod, newCfg}, {oldPod, oldCfg}} {
		if err := pod.svc.ArmPasswordSealing(); err != nil {
			t.Fatal(err)
		}
		if err := resealBootstrapAdmin(ctx, pod.cfg, mem, pod.svc, revokerOf(pod.svc), false, iterlog.Nop()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := newPod.Login(ctx, email, leaked, "ua", "ip"); err == nil {
		t.Fatal("the rotated-away declared password signs in again: the stale pod installed it when it armed")
	}
	if _, err := newPod.Login(ctx, email, rotated, "ua", "ip"); err != nil {
		t.Fatalf("the rotated password after both pods armed: %v", err)
	}
}

// disableOnFreshRead disables and demotes the account on the second
// GetUserByEmail (the write's fresh read): an admin's disable landing
// between the boot's read and its write.
type disableOnFreshRead struct {
	identity.Store
	reads atomic.Int64
}

func (d *disableOnFreshRead) GetUserByEmail(ctx context.Context, email string) (identity.User, error) {
	u, err := d.Store.GetUserByEmail(ctx, email)
	if err == nil && d.reads.Add(1) == 2 {
		disabled, demoted := identity.UserStatusDisabled, false
		if u, err = d.PatchUser(ctx, u.ID, identity.UserPatch{Status: &disabled, IsSuperAdmin: &demoted}); err != nil {
			return identity.User{}, err
		}
	}
	return u, err
}

// countingRevoker counts the grants run under the revocation.
type countingRevoker struct {
	accountRevoker
	grants atomic.Int64
}

func (c *countingRevoker) GrantUnderRevocation(ctx context.Context, userID string, commit func(context.Context) error) (iterauth.GrantRevocation, error) {
	c.grants.Add(1)
	return c.accountRevoker.GrantUnderRevocation(ctx, userID, commit)
}

// A reconcile whose first read asks a re-seal only, and whose write's fresh
// read finds the account disabled and demoted since, re-activates and
// re-grants it under the revocation, never bare.
func TestAGrantFoundAtTheFreshReadRunsUnderTheRevocation(t *testing.T) {
	ctx := context.Background()
	const email, declared = "root@example.org", "declared-bootstrap-secret-1"
	mem := identity.NewMemoryStore()
	ring := testKeyRing(t, "k1")
	unarmed := newUnarmedBootstrapAuth(t, mem, ring)
	if err := bootstrapAdmin(ctx, bootstrapConfig(email, declared), mem, unarmed, revokerOf(unarmed), false, iterlog.Nop()); err != nil {
		t.Fatal(err)
	}
	armed := newBootstrapAuth(t, mem, ring)
	store := &disableOnFreshRead{Store: mem}
	rev := &countingRevoker{accountRevoker: revokerOf(armed)}
	if err := bootstrapAdmin(ctx, bootstrapConfig(email, declared), store, armed, rev, false, iterlog.Nop()); err != nil {
		t.Fatal(err)
	}
	u, err := mem.GetUserByEmail(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	if store.reads.Load() < 2 {
		t.Fatal("the write never read the account again: the window was not exercised")
	}
	if (u.Status == identity.UserStatusActive || u.IsSuperAdmin) && rev.grants.Load() == 0 {
		t.Fatalf("the boot re-activated (%s) / re-granted super-admin (%v) the account its fresh read found disabled and demoted, outside the revocation", u.Status, u.IsSuperAdmin)
	}
	if u.Status != identity.UserStatusActive || !u.IsSuperAdmin {
		t.Fatalf("after the boot: status %s, super-admin %v; want the declared admin reconciled", u.Status, u.IsSuperAdmin)
	}
}
