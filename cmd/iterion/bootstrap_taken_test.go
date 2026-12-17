package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	iterauth "github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// takenPod is one pod's auth service over the deployment's stores.
func takenPod(t *testing.T, st podStores, mode iterauth.SignupMode) *iterauth.Service {
	t.Helper()
	svc, err := iterauth.NewService(iterauth.Config{
		Store: st.users, Sessions: st.sessions, Signer: testJWTSigner(t), RefreshTTL: time.Hour,
		SignupMode: mode, PasswordHash: cheapPasswordHash, PasswordSealer: testKeyRing(t, "k1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// moveAddress moves account u to the address to, as a platform admin does
// from the console: the old address goes to its history.
func moveAddress(t *testing.T, st podStores, svc *iterauth.Service, u identity.User, to string) {
	t.Helper()
	patch, err := svc.PrepareEmailChangeByAdmin(context.Background(), u, to)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.users.PatchUser(context.Background(), u.ID, patch); err != nil {
		t.Fatal(err)
	}
}

// A declared address no account bears but one holds in its address history
// — the admin moved while undeclared (A1), an account that left it (A2) —
// does not stop the boot: the creation the store refuses is answered by a
// warning naming the holder, at every boot, and nothing is created. Both
// stores.
func TestADeclaredAddressHeldInAnAccountsHistoryKeepsTheBoot(t *testing.T) {
	const declared = "declared-bootstrap-secret-1"
	for _, st := range podStoreSets(t) {
		for _, tc := range []struct {
			name  string
			setup func(t *testing.T, svc *iterauth.Service, addr string) identity.User
		}{
			{"A1-the-admin-moved", func(t *testing.T, svc *iterauth.Service, addr string) identity.User {
				if err := bootstrapAdmin(context.Background(), bootstrapConfig(addr, declared), st.users, svc, revokerOf(svc), false, iterlog.Nop()); err != nil {
					t.Fatal(err)
				}
				admin, err := st.users.GetUserByEmail(context.Background(), addr)
				if err != nil {
					t.Fatal(err)
				}
				moveAddress(t, st, svc, admin, "ops-"+addr)
				return admin
			}},
			{"A2-an-account-left-it", func(t *testing.T, svc *iterauth.Service, addr string) identity.User {
				u, _, err := svc.CreateUserAndPersonalTeam(context.Background(), addr, "Squat", "a-long-enough-password-1", false, identity.UserStatusActive)
				if err != nil {
					t.Fatal(err)
				}
				moveAddress(t, st, svc, u, "elsewhere-"+addr)
				return u
			}},
		} {
			t.Run(st.name+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				addr := fmt.Sprintf("root-%s-%d@example.org", tc.name, time.Now().UnixNano())
				svc := takenPod(t, st, iterauth.SignupInviteOnly)
				holder := tc.setup(t, svc, addr)
				before, err := st.users.UserCount(ctx)
				if err != nil {
					t.Fatal(err)
				}
				for boot := 1; boot <= 2; boot++ {
					var logs lockedBuffer
					pod := takenPod(t, st, iterauth.SignupInviteOnly)
					if err := bootstrapAdmin(ctx, bootstrapConfig(addr, declared), st.users, pod, revokerOf(pod), false, iterlog.New(iterlog.LevelWarn, &logs)); err != nil {
						t.Fatalf("boot %d declaring an address held in an account's history: %v, want it to boot", boot, err)
					}
					if got := logs.String(); !strings.Contains(got, "holds it in its address history") || !strings.Contains(got, holder.ID) {
						t.Fatalf("boot %d logged %q, want a warning naming the holder %s", boot, got, holder.ID)
					}
				}
				if after, err := st.users.UserCount(ctx); err != nil || after != before {
					t.Fatalf("users %d -> %d (%v): the boots created an account", before, after, err)
				}
			})
		}
	}
}

// Two pods booting at once with a declared admin to create, the users
// collection not empty (A3): both boot, one creates the admin and the other
// reconciles the account it finds, and the declared password signs in.
// Both stores, over rounds.
func TestTwoPodsCreatingTheDeclaredAdminAtOnceBothBoot(t *testing.T) {
	const declared = "declared-bootstrap-secret-1"
	for _, st := range podStoreSets(t) {
		t.Run(st.name, func(t *testing.T) {
			ctx := context.Background()
			seed := takenPod(t, st, iterauth.SignupInviteOnly)
			if _, _, err := seed.CreateUserAndPersonalTeam(ctx, fmt.Sprintf("someone-%d@example.org", time.Now().UnixNano()), "Someone", "a-long-enough-password-1", false, identity.UserStatusActive); err != nil {
				t.Fatal(err)
			}
			for round := 0; round < 10; round++ {
				addr := fmt.Sprintf("root-a3-%d-%d@example.org", time.Now().UnixNano(), round)
				pods := []*iterauth.Service{takenPod(t, st, iterauth.SignupInviteOnly), takenPod(t, st, iterauth.SignupInviteOnly)}
				errs := make([]error, 2)
				start := make(chan struct{})
				var wg sync.WaitGroup
				for i, pod := range pods {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						errs[i] = bootstrapAdmin(ctx, bootstrapConfig(addr, declared), st.users, pod, revokerOf(pod), false, iterlog.Nop())
					}()
				}
				close(start)
				wg.Wait()
				for i, err := range errs {
					if err != nil {
						t.Fatalf("round %d: pod %d failed its boot: %v", round, i, err)
					}
				}
				if _, err := pods[0].Login(ctx, addr, declared, "ua", "ip"); err != nil {
					t.Fatalf("round %d: the declared password after the boots: %v", round, err)
				}
			}
		})
	}
}

// readBeforeCreate answers its first misses reads of an address as no
// account: the pod read it before another pod's creation landed.
type readBeforeCreate struct {
	identity.Store
	misses atomic.Int32
}

func missing(store identity.Store, misses int32) *readBeforeCreate {
	r := &readBeforeCreate{Store: store}
	r.misses.Store(misses)
	return r
}

func (r *readBeforeCreate) GetUserByEmail(ctx context.Context, email string) (identity.User, error) {
	if r.misses.Add(-1) >= 0 {
		return identity.User{}, identity.ErrNotFound
	}
	return r.Store.GetUserByEmail(ctx, email)
}

// A pod that read the declared address before another pod created the
// admin — the other pod on the previous secret, mid-rollout — reconciles
// the account it then finds, whether its creation answers that account
// (the provisioning read it) or is refused by the store (the provisioning
// read nothing either, identity.ErrEmailAlreadyTaken): its declared
// password is installed, and nothing is said about an address history.
// Both stores.
func TestAPodThatLostTheCreationReconcilesTheAdmin(t *testing.T) {
	for _, st := range podStoreSets(t) {
		for _, tc := range []struct {
			name   string
			misses int32
		}{{"the-creation-answers-the-account", 1}, {"the-store-refuses-the-creation", 2}} {
			t.Run(st.name+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				addr := fmt.Sprintf("root-lost-%d@example.org", time.Now().UnixNano())
				first := takenPod(t, st, iterauth.SignupInviteOnly)
				if err := bootstrapAdmin(ctx, bootstrapConfig(addr, "the-previous-secret-1"), st.users, first, revokerOf(first), false, iterlog.Nop()); err != nil {
					t.Fatal(err)
				}
				store := missing(st.users, tc.misses)
				late := takenPod(t, podStores{name: st.name, users: store, sessions: st.sessions}, iterauth.SignupInviteOnly)
				var logs lockedBuffer
				if err := bootstrapAdmin(ctx, bootstrapConfig(addr, "the-current-secret-2"), store, late, revokerOf(late), false, iterlog.New(iterlog.LevelInfo, &logs)); err != nil {
					t.Fatalf("the pod that lost the creation: %v, want it to boot", err)
				}
				if left := store.misses.Load(); left > 0 {
					t.Fatalf("%d reads left to miss: the test did not put the pod where it loses the creation", left)
				}
				if strings.Contains(logs.String(), "address history") {
					t.Fatalf("the pod that lost the creation logged %q: the account the other pod created is no history holder", logs.String())
				}
				if _, err := first.Login(ctx, addr, "the-current-secret-2", "ua", "ip"); err != nil {
					t.Fatalf("the current declared password after the late pod's boot: %v, want it reconciled (log %q)", err, logs.String())
				}
			})
		}
	}
}

// emptyBeforeCreate is readBeforeCreate whose first count is zero too: the
// pod read an empty users collection before another pod's creation landed.
type emptyBeforeCreate struct {
	*readBeforeCreate
	counted sync.Once
}

func (e *emptyBeforeCreate) UserCount(ctx context.Context) (int64, error) {
	first := false
	e.counted.Do(func() { first = true })
	if first {
		return 0, nil
	}
	return e.Store.UserCount(ctx)
}

// Two pods creating the admin of an empty users collection with no
// declared password: the pod whose creation answers the other pod's
// account prints a temporary password that is the account's — re-issued —
// never one it did not store. Both stores.
func TestAPodThatLostTheTemporaryCreationPrintsTheAccountsPassword(t *testing.T) {
	for _, st := range podStoreSets(t) {
		t.Run(st.name, func(t *testing.T) {
			ctx := context.Background()
			addr := fmt.Sprintf("root-temp-%d@example.org", time.Now().UnixNano())
			first := takenPod(t, st, iterauth.SignupInviteOnly)
			if _, _, err := first.CreateUserAndPersonalTeam(ctx, addr, "Bootstrap admin", "the-other-pods-temporary-1", true, identity.UserStatusPendingPasswordChange); err != nil {
				t.Fatal(err)
			}
			late := takenPod(t, st, iterauth.SignupInviteOnly)
			var logs lockedBuffer
			store := &emptyBeforeCreate{readBeforeCreate: missing(st.users, 1)}
			if err := bootstrapAdmin(ctx, bootstrapConfig(addr, ""), store, late, revokerOf(late), false, iterlog.New(iterlog.LevelWarn, &logs)); err != nil {
				t.Fatalf("the pod that lost the creation: %v, want it to boot", err)
			}
			printed := lastTempPassword(t, logs.String())
			if _, err := late.Login(ctx, addr, printed, "ua", "ip"); !errors.Is(err, iterauth.ErrPasswordChangeRequired) {
				t.Fatalf("the temporary password the late pod printed: %v, want it the account's (password change required); log %q", err, logs.String())
			}
		})
	}
}

// The declared admin's reconcile removes every SSO identity of the account
// (the grant), the one it signed up with included: it may, because the
// account leaves the reconcile with the declared password — a password-less
// account is never left without its sign-up identity (the guard
// UnlinkExternal holds, auth.ErrLastSSOIdentity). Both stores.
func TestTheReconcileLeavesNoPasswordlessAccountWithoutItsSignUpIdentity(t *testing.T) {
	const declared = "declared-bootstrap-secret-1"
	for _, st := range podStoreSets(t) {
		t.Run(st.name, func(t *testing.T) {
			ctx := context.Background()
			addr := fmt.Sprintf("root-sso-%d@example.org", time.Now().UnixNano())
			pod := takenPod(t, st, iterauth.SignupInviteOnly)
			u, _, err := pod.CreateUserAndPersonalTeam(ctx, addr, "Root", "a-temporary-password-1", true, identity.UserStatusActive)
			if err != nil {
				t.Fatal(err)
			}
			none := ""
			if _, err := st.users.PatchUser(ctx, u.ID, identity.UserPatch{PasswordHash: &none}); err != nil {
				t.Fatal(err)
			}
			if err := st.users.UpsertOIDCLink(ctx, identity.OIDCLink{Provider: "github", ProviderUserID: "signup-" + u.ID, UserID: u.ID, CreatedAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			if err := bootstrapAdmin(ctx, bootstrapConfig(addr, declared), st.users, pod, revokerOf(pod), false, iterlog.Nop()); err != nil {
				t.Fatal(err)
			}
			after, err := st.users.GetUser(ctx, u.ID)
			if err != nil {
				t.Fatal(err)
			}
			links, err := st.users.ListOIDCLinksByUser(ctx, u.ID)
			if err != nil {
				t.Fatal(err)
			}
			if after.PasswordHash == "" && len(links) == 0 {
				t.Fatal("the reconcile left a password-less account without its sign-up identity")
			}
			if _, err := pod.Login(ctx, addr, declared, "ua", "ip"); err != nil {
				t.Fatalf("the declared password after the reconcile: %v", err)
			}
		})
	}
}

// declaringPod is takenPod with the bootstrap admin's address declared, as
// a server booted with ITERION_BOOTSTRAP_ADMIN_EMAIL reserves it.
func declaringPod(t *testing.T, st podStores, declared string) *iterauth.Service {
	t.Helper()
	svc, err := iterauth.NewService(iterauth.Config{
		Store: st.users, Sessions: st.sessions, Signer: testJWTSigner(t), RefreshTTL: time.Hour,
		SignupMode: iterauth.SignupInviteOnly, PasswordHash: cheapPasswordHash, PasswordSealer: testKeyRing(t, "k1"),
		BootstrapAdminEmail: declared,
	})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// The documented recovery of a declared address an account holds in its
// history (cloud-admin.md §3): moving the account back while the address is
// declared is refused (the address is reserved); remove the declaration,
// restart, move the account back, declare again, restart — the account is
// the declared admin again, under the declared password. Both stores.
func TestTheHistoryHeldAddressRecoverySequence(t *testing.T) {
	const declared = "declared-bootstrap-secret-1"
	for _, st := range podStoreSets(t) {
		t.Run(st.name, func(t *testing.T) {
			ctx := context.Background()
			root := fmt.Sprintf("root-recover-%d@example.org", time.Now().UnixNano())
			pod := declaringPod(t, st, root)
			if err := bootstrapAdmin(ctx, bootstrapConfig(root, declared), st.users, pod, revokerOf(pod), false, iterlog.Nop()); err != nil {
				t.Fatal(err)
			}
			admin, err := st.users.GetUserByEmail(ctx, root)
			if err != nil {
				t.Fatal(err)
			}
			undeclared := takenPod(t, st, iterauth.SignupInviteOnly)
			moveAddress(t, st, undeclared, admin, "ops-"+root)
			// Declared again: the boot warns, and moving the account back
			// while the address is declared is refused.
			pod = declaringPod(t, st, root)
			if err := bootstrapAdmin(ctx, bootstrapConfig(root, declared), st.users, pod, revokerOf(pod), false, iterlog.Nop()); err != nil {
				t.Fatal(err)
			}
			moved, err := st.users.GetUser(ctx, admin.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := pod.PrepareEmailChangeByAdmin(ctx, moved, root); !errors.Is(err, iterauth.ErrEmailDeclaredByOperator) {
				t.Fatalf("moving the account back while the address is declared: %v, want it refused", err)
			}
			// The sequence: no declaration, a restart, the move back, the
			// declaration again, a restart.
			undeclared = takenPod(t, st, iterauth.SignupInviteOnly)
			if err := bootstrapAdmin(ctx, bootstrapConfig("", ""), st.users, undeclared, revokerOf(undeclared), false, iterlog.Nop()); err != nil {
				t.Fatal(err)
			}
			moveAddress(t, st, undeclared, moved, root)
			pod = declaringPod(t, st, root)
			if err := bootstrapAdmin(ctx, bootstrapConfig(root, "the-recovered-secret-2"), st.users, pod, revokerOf(pod), false, iterlog.Nop()); err != nil {
				t.Fatal(err)
			}
			res, err := pod.Login(ctx, root, "the-recovered-secret-2", "ua", "ip")
			if err != nil || res.User.ID != admin.ID {
				t.Fatalf("the declared admin after the recovery: %+v (%v), want the account the address belonged to", res.User, err)
			}
		})
	}
}
