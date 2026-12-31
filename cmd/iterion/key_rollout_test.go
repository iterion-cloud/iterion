package main

import (
	"context"
	"strings"
	"testing"
	"time"

	iterauth "github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// waitForStored waits until the account's stored hash satisfies ok, or
// fails after a deadline.
func waitForStored(t *testing.T, ctx context.Context, users identity.Store, email string, ok func(string) bool, what string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		u, err := users.GetUserByEmail(ctx, email)
		if err != nil {
			t.Fatal(err)
		}
		if ok(u.PasswordHash) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the stored hash of %s is %.24q…, want %s", email, u.PasswordHash, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A key replaced outright under a full-surge rollout (review p8): the new
// pods boot on ITERION_SECRETS_KEYS="new=K3" while the old ones still run
// on the bare K1, the bootstrap admin declared. A new pod, unarmed while
// the old fleet is live, writes the declared password unsealed. The old
// pods' sign-in reseal asks the agreement at the write — the new pods hold
// no "default" — and seals nothing under the key being replaced. Once the
// old pods stop, the new pods arm, re-check the declared password, and
// seal it under new: the admin signs in. And when the stored hash is sealed
// under the replaced key all the same, the armed re-check installs the
// declared password again.
func TestAKeyReplacedOutrightUnderARolloutKeepsTheDeclaredAdmin(t *testing.T) {
	const email, declared = "ops@example.org", "declared-admin-password-1"
	for _, sealedUnderOld := range []bool{false, true} {
		name := "the admin signs in on an old pod meanwhile"
		if sealedUnderOld {
			name = "the hash ends sealed under the replaced key"
		}
		// Each case its own deployments (memory, and Mongo when set).
		for _, st := range podStoreSets(t) {
			t.Run(st.name+"/"+name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				ledger := migrate.NewFSLedger(t.TempDir())
				recordApplied(t, ledger)
				k1, k3 := randomKey(t), randomKey(t)
				oldEnv := bootstrapConfig(email, declared)
				oldEnv.Auth.SecretsKey = k1
				newEnv := bootstrapConfig(email, declared)
				newEnv.Auth.SecretsKeys, newEnv.Auth.SecretsKeyID = "new="+k3, "new"
				var old, fresh []*iterauth.Service
				var oldStops, newStops []func(context.Context)
				for range 2 {
					svc, stop, err := bootPod(t, ctx, st, ledger, oldEnv)
					if err != nil {
						t.Fatal(err)
					}
					old, oldStops = append(old, svc), append(oldStops, stop)
				}
				for range 2 {
					svc, stop, err := bootPod(t, ctx, st, ledger, newEnv)
					if err != nil {
						t.Fatalf("a new pod during the rollout: %v", err)
					}
					if svc.PasswordSealingArmed() {
						t.Fatal("a new pod armed while the old fleet, without its key, is live")
					}
					fresh, newStops = append(fresh, svc), append(newStops, stop)
				}
				defer func() {
					for _, stop := range newStops {
						stop(ctx)
					}
				}()
				waitForStored(t, ctx, st.users, email, iterauth.IsUnsealedPasswordHash, "the declared password written unsealed by an unarmed new pod")
				if !sealedUnderOld {
					if _, err := old[0].Login(ctx, email, declared, "ua", "ip"); err != nil {
						t.Fatalf("the admin on an old pod during the rollout: %v", err)
					}
					if u, _ := st.users.GetUserByEmail(ctx, email); !iterauth.IsUnsealedPasswordHash(u.PasswordHash) {
						t.Fatalf("an old pod's sign-in sealed the admin's hash (%.24q…) while the new fleet does not hold its key", u.PasswordHash)
					}
				} else {
					oldRing, err := secrets.NewKeyRingFromConfig(k1, "", "")
					if err != nil {
						t.Fatal(err)
					}
					admin, err := st.users.GetUserByEmail(ctx, email)
					if err != nil {
						t.Fatal(err)
					}
					underOld, err := iterauth.SealPasswordHash(oldRing, admin.ID, admin.PasswordHash)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := st.users.PatchUser(ctx, admin.ID, identity.UserPatch{PasswordHash: &underOld}); err != nil {
						t.Fatal(err)
					}
				}
				for _, stop := range oldStops {
					stop(ctx)
				}
				if sealedUnderOld {
					// Arming installs nothing: a hash no key of the new ring
					// opens waits for a boot, which reconciles the declared
					// password (the restart that follows the rollout).
					for _, svc := range fresh {
						waitArmed(t, svc)
					}
					svc, stop, err := bootPod(t, ctx, st, ledger, newEnv)
					if err != nil {
						t.Fatalf("a restarted new pod: %v", err)
					}
					fresh, newStops = append(fresh, svc), append(newStops, stop)
				}
				waitForStored(t, ctx, st.users, email, func(h string) bool { return strings.HasPrefix(h, "$iterion-sealed$v=1$new$") }, "the declared password sealed under new once the new pods arm (and, for a hash no new key opens, the next boot)")
				if _, err := fresh[1].Login(ctx, email, declared, "ua", "ip"); err != nil {
					t.Fatalf("the admin after the rollout: %v", err)
				}
			})
		}
	}
}

// A key replaced outright with the documented Recreate rollout (review p3):
// every old pod stops before a new one starts, so no password written during
// the rollout is sealed under the key being replaced — a registration and a
// password change right after it sign in, and so does the declared admin.
func TestAKeyReplacedOutrightWithARecreateRolloutLosesNoNewPassword(t *testing.T) {
	const email, declared = "ops@example.org", "declared-admin-password-1"
	for _, st := range podStoreSets(t) {
		t.Run(st.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ledger := migrate.NewFSLedger(t.TempDir())
			recordApplied(t, ledger)
			oldEnv := bootstrapConfig(email, declared)
			oldEnv.Auth.SecretsKey = randomKey(t)
			newEnv := bootstrapConfig(email, declared)
			newEnv.Auth.SecretsKeys, newEnv.Auth.SecretsKeyID = "new="+randomKey(t), "new"
			var oldStops []func(context.Context)
			for range 2 {
				_, stop, err := bootPod(t, ctx, st, ledger, oldEnv)
				if err != nil {
					t.Fatal(err)
				}
				oldStops = append(oldStops, stop)
			}
			// Recreate: every old pod gone, then the new ones.
			for _, stop := range oldStops {
				stop(ctx)
			}
			var pods []*iterauth.Service
			for range 2 {
				svc, stop, err := bootPod(t, ctx, st, ledger, newEnv)
				if err != nil {
					t.Fatal(err)
				}
				defer stop(ctx)
				if !svc.PasswordSealingArmed() {
					t.Fatal("a new pod of a Recreate rollout did not arm at boot")
				}
				pods = append(pods, svc)
			}
			if _, _, err := pods[0].CreateUserAndPersonalTeam(ctx, "new@example.org", "new", "password-of-new-1", false, identity.UserStatusActive); err != nil {
				t.Fatal(err)
			}
			u, err := st.users.GetUserByEmail(ctx, "new@example.org")
			if err != nil || !strings.HasPrefix(u.PasswordHash, "$iterion-sealed$v=1$new$") {
				t.Fatalf("a registration after the rollout is stored as %.24q… (%v), want it sealed under new", u.PasswordHash, err)
			}
			if _, err := pods[1].ChangePassword(ctx, u.ID, "password-of-new-1", "password-of-new-2", "ua", "ip"); err != nil {
				t.Fatal(err)
			}
			signInAll(t, ctx, pods[1], map[string]string{email: declared, "new@example.org": "password-of-new-2"}, "after the Recreate rollout")
		})
	}
}

// waitArmed waits until svc arms password hash sealing.
func waitArmed(t *testing.T, svc *iterauth.Service) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !svc.PasswordSealingArmed() {
		if time.Now().After(deadline) {
			t.Fatal("the pod never armed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
