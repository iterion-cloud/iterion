package main

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync/atomic"
	"testing"
	"time"

	iterauth "github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// costPod is one pod's auth service over the deployment's stores at the
// given password hash cost.
func costPod(t *testing.T, st podStores, cost iterauth.PasswordHashConfig) *iterauth.Service {
	t.Helper()
	svc, err := iterauth.NewService(iterauth.Config{
		Store: st.users, Sessions: st.sessions, Signer: testJWTSigner(t), RefreshTTL: time.Hour,
		SignupMode: iterauth.SignupInviteOnly, PasswordHash: cost, PasswordSealer: testKeyRing(t, "k1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// signInBeforeInstall runs the armed sign-in once, right before the first
// write of the declared password the reconcile conditions on the hash it
// read.
type signInBeforeInstall struct {
	identity.Store
	signIn atomic.Pointer[func()]
}

func (w *signInBeforeInstall) PatchUser(ctx context.Context, id string, p identity.UserPatch) (identity.User, error) {
	if p.IfPasswordHash != nil && p.PasswordHash != nil {
		if f := w.signIn.Swap(nil); f != nil {
			(*f)()
		}
	}
	return w.Store.PatchUser(ctx, id, p)
}

// A rotation of the declared password whose write races a sign-in with the
// leaked one — the sign-in's rewrite of a hash behind the configured cost
// lands between the reconcile's read and its write (D) — still applies: the
// write reads the account again and installs the rotated password, the
// leaked one is refused, and the sign-in's session does not stand. Both
// stores.
func TestARotationRacingASignInsRewriteApplies(t *testing.T) {
	const leaked, rotated = "the-leaked-declared-password", "the-rotated-declared-password"
	higher := iterauth.PasswordHashConfig{MemoryKiB: 512, Time: 1, Threads: 1}
	for _, st := range podStoreSets(t) {
		t.Run(st.name, func(t *testing.T) {
			ctx := context.Background()
			root := fmt.Sprintf("root-d-%d@example.org", time.Now().UnixNano())
			old := costPod(t, st, cheapPasswordHash)
			if err := bootstrapAdmin(ctx, bootstrapConfig(root, leaked), st.users, old, revokerOf(old), false, iterlog.Nop()); err != nil {
				t.Fatal(err)
			}
			upgraded := costPod(t, st, higher)
			w := &signInBeforeInstall{Store: st.users}
			var intruder iterauth.LoginResult
			var intruderErr error
			signIn := func() { intruder, intruderErr = upgraded.Login(ctx, root, leaked, "ua", "ip") }
			w.signIn.Store(&signIn)
			if err := bootstrapAdmin(ctx, bootstrapConfig(root, rotated), w, upgraded, revokerOf(upgraded), false, iterlog.Nop()); err != nil {
				t.Fatalf("the rotation boot: %v", err)
			}
			if intruderErr != nil {
				t.Fatalf("the sign-in with the leaked password in the window: %v, want it signed in (the window exercised)", intruderErr)
			}
			if _, err := upgraded.Login(ctx, root, leaked, "ua", "ip"); err == nil {
				t.Fatal("the leaked password still signs in after the rotation: the rotation was not applied")
			}
			if _, err := upgraded.Login(ctx, root, rotated, "ua", "ip"); err != nil {
				t.Fatalf("the rotated password: %v", err)
			}
			if _, err := upgraded.Refresh(ctx, intruder.RefreshToken, "ua", "ip"); err == nil {
				t.Fatal("the sign-in made with the leaked password during the rotation still refreshes")
			}
		})
	}
}

// One sign-in with the leaked password at a uniform instant within the
// rotation boot, per round (D2): the rotation applies in every round, and
// no such sign-in keeps a session. Both stores, 40 rounds.
func TestARotationAppliesWhateverInstantASignInLands(t *testing.T) {
	const leaked, rotated = "the-leaked-declared-password", "the-rotated-declared-password"
	oldCost := iterauth.PasswordHashConfig{MemoryKiB: 8 * 1024, Time: 1, Threads: 1}
	newCost := iterauth.PasswordHashConfig{MemoryKiB: 16 * 1024, Time: 2, Threads: 1}
	const rounds = 40
	for _, st := range podStoreSets(t) {
		t.Run(st.name, func(t *testing.T) {
			ctx := context.Background()
			var boot time.Duration
			notApplied, standing, signedIn := 0, 0, 0
			for round := 0; round <= rounds; round++ {
				root := fmt.Sprintf("root-d2-%d-%d@example.org", time.Now().UnixNano(), round)
				old := costPod(t, st, oldCost)
				if err := bootstrapAdmin(ctx, bootstrapConfig(root, leaked), st.users, old, revokerOf(old), false, iterlog.Nop()); err != nil {
					t.Fatal(err)
				}
				upgraded := costPod(t, st, newCost)
				if round == 0 {
					start := time.Now()
					if err := bootstrapAdmin(ctx, bootstrapConfig(root, rotated), st.users, upgraded, revokerOf(upgraded), false, iterlog.Nop()); err != nil {
						t.Fatal(err)
					}
					boot = time.Since(start)
					continue
				}
				delay := time.Duration(rand.Int64N(int64(boot) + 1))
				var intruder iterauth.LoginResult
				var intruderErr error
				done := make(chan struct{})
				go func() {
					defer close(done)
					time.Sleep(delay)
					intruder, intruderErr = upgraded.Login(ctx, root, leaked, "ua", "ip")
				}()
				err := bootstrapAdmin(ctx, bootstrapConfig(root, rotated), st.users, upgraded, revokerOf(upgraded), false, iterlog.Nop())
				<-done
				if err != nil {
					t.Fatalf("round %d: the rotation boot: %v", round, err)
				}
				if _, err := upgraded.Login(ctx, root, leaked, "ua", "ip"); err == nil {
					notApplied++
				}
				if intruderErr == nil {
					signedIn++
					if _, err := upgraded.Refresh(ctx, intruder.RefreshToken, "ua", "ip"); err == nil {
						standing++
					}
				}
			}
			if notApplied != 0 || standing != 0 {
				t.Fatalf("over %d rounds (boot %s, %d sign-ins landed): the rotation not applied in %d, the sign-in's session standing in %d; want none", rounds, boot, signedIn, notApplied, standing)
			}
		})
	}
}
