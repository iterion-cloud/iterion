package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	iterauth "github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/passwordseal"
	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/secrets/keyagreement"
)

func randomKey(t *testing.T) string {
	t.Helper()
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(k)
}

// keyCheck is the documented check of a candidate key against its pin,
// without booting a server: the report of iterion migrate password-hashes
// on Mongo (passwordseal.Reseal, report mode), the same comparison
// (keyagreement.CheckPins) on the memory stores.
func keyCheck(t *testing.T, ctx context.Context, st podStores, cfg iterconfig.Config) (passwordseal.ResealReport, error) {
	t.Helper()
	ring, err := secrets.NewKeyRingFromConfig(cfg.Auth.SecretsKey, cfg.Auth.SecretsKeys, cfg.Auth.SecretsKeyID)
	if err != nil {
		t.Fatal(err)
	}
	if st.db != nil {
		return passwordseal.Reseal(ctx, st.db, ring, passwordseal.ResealOptions{Compat: compiledEpoch()})
	}
	return passwordseal.ResealReport{}, keyagreement.CheckPins(ctx, st.keys, ring.(keyagreement.Ring), false)
}

// signInAll signs every account in with its password on svc.
func signInAll(t *testing.T, ctx context.Context, svc *iterauth.Service, accounts map[string]string, when string) {
	t.Helper()
	for email, pw := range accounts {
		if _, err := svc.Login(ctx, email, pw, "ua", "ip"); err != nil {
			t.Fatalf("%s: %s signs in: %v", when, email, err)
		}
	}
}

// The lost-key procedure, replayed (review s7): the Secret is lost while
// the fleet runs on the bare K1. Its first step reads the key back from a
// running pod, before anything restarts; the report checks it against the
// pin — a wrong candidate is refused naming the id — and the fleet
// restarted on the recovered key loses no password.
func TestTheLostKeyIsReadBackFromARunningPodFirst(t *testing.T) {
	for _, st := range podStoreSets(t) {
		t.Run(st.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ledger := migrate.NewFSLedger(t.TempDir())
			recordApplied(t, ledger)
			running := bootstrapConfig("ops@example.org", "declared-admin-password-1")
			running.Auth.SecretsKey = randomKey(t)
			accounts := map[string]string{"ops@example.org": "declared-admin-password-1", "u0@example.org": "password-of-u0"}
			var stops []func(context.Context)
			var pods []*iterauth.Service
			for range 2 {
				svc, stop, err := bootPod(t, ctx, st, ledger, running)
				if err != nil {
					t.Fatal(err)
				}
				pods, stops = append(pods, svc), append(stops, stop)
			}
			if _, _, err := pods[0].CreateUserAndPersonalTeam(ctx, "u0@example.org", "u0", accounts["u0@example.org"], false, identity.UserStatusActive); err != nil {
				t.Fatal(err)
			}
			// The Secret is lost; a running pod's environment still holds the
			// key: read back (printenv), checked against the pin.
			recovered := bootstrapConfig("ops@example.org", "declared-admin-password-1")
			recovered.Auth.SecretsKey = running.Auth.SecretsKey
			if _, err := keyCheck(t, ctx, st, recovered); err != nil {
				t.Fatalf("the key read back from the running pod against its pin: %v, want a match", err)
			}
			wrong := recovered
			wrong.Auth.SecretsKey = randomKey(t)
			if _, err := keyCheck(t, ctx, st, wrong); !errors.Is(err, keyagreement.ErrPinMismatch) || !strings.Contains(err.Error(), `"default"`) {
				t.Fatalf("a wrong candidate against the pin: %v, want the mismatch naming default", err)
			}
			// Put back into the Secret, then the rolling restart.
			for i := range pods {
				stops[i](ctx)
				svc, stop, err := bootPod(t, ctx, st, ledger, recovered)
				if err != nil {
					t.Fatalf("pod %d on the recovered key: %v", i, err)
				}
				defer stop(ctx)
				pods[i] = svc
			}
			signInAll(t, ctx, pods[1], accounts, "after the restart on the recovered key")
		})
	}
}

// The recovery from a mistyped key id, replayed with the documented ring
// literally (reviews s8, p1, p1b): a fleet whose current key is default
// rotates to k2 with a mistyped key, which gets pinned — left non-current
// (§8 step 1), or made current and sealing (§8 step 2). The recovery adds
// the intended key under k3 to the ring AS IT STANDS
// ("<every id=key the servers hold now>,<new id>=<intended key>", the
// current id unchanged), switches the current key to k3, seals everything
// again under k3, and retires the old ids. Every account signs in at every
// step, a sign-in during each rolling restart included, and k2's pin stays.
func TestAMistypedKeyIDIsRecoveredWithTheDocumentedRing(t *testing.T) {
	for _, mistypedCurrent := range []bool{false, true} {
		name := "mistyped k2 not current"
		if mistypedCurrent {
			name = "mistyped k2 current"
		}
		for _, st := range podStoreSets(t) {
			t.Run(st.name+"/"+name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				ledger := migrate.NewFSLedger(t.TempDir())
				recordApplied(t, ledger)
				k1, typo, intended := randomKey(t), randomKey(t), randomKey(t)
				env := func(ring, current string) iterconfig.Config {
					cfg := bootstrapConfig("", "")
					cfg.Auth.SecretsKeys, cfg.Auth.SecretsKeyID = ring, current
					return cfg
				}
				accounts := map[string]string{"u0@example.org": "password-of-u0", "u1@example.org": "password-of-u1"}
				pods := make([]*iterauth.Service, 2)
				stops := make([]func(context.Context), 2)
				roll := func(cfg iterconfig.Config, when string) {
					t.Helper()
					for i := range pods {
						if stops[i] != nil {
							stops[i](ctx)
						}
						svc, stop, err := bootPod(t, ctx, st, ledger, cfg)
						if err != nil {
							t.Fatalf("%s: pod %d: %v", when, i, err)
						}
						pods[i], stops[i] = svc, stop
						if i == 0 {
							signInAll(t, ctx, pods[1], accounts, when+", on the pod not yet restarted")
						}
					}
					signInAll(t, ctx, pods[1], accounts, when)
				}
				defer func() {
					for _, stop := range stops {
						stop(ctx)
					}
				}()
				for i := range pods {
					svc, stop, err := bootPod(t, ctx, st, ledger, env("default="+k1, "default"))
					if err != nil {
						t.Fatal(err)
					}
					pods[i], stops[i] = svc, stop
				}
				for email, pw := range accounts {
					if _, _, err := pods[0].CreateUserAndPersonalTeam(ctx, email, email, pw, false, identity.UserStatusActive); err != nil {
						t.Fatal(err)
					}
				}
				// §8 step 1 with a mistyped k2; step 2 when it becomes current.
				asItStands, current := "default="+k1+",k2="+typo, "default"
				roll(env(asItStands, current), "§8 step 1 with the mistyped k2")
				if mistypedCurrent {
					current = "k2"
					roll(env(asItStands, current), "§8 step 2 onto the mistyped k2")
					if _, _, err := pods[1].CreateUserAndPersonalTeam(ctx, "u2@example.org", "u2", "password-of-u2", false, identity.UserStatusActive); err != nil {
						t.Fatal(err)
					}
					accounts["u2@example.org"] = "password-of-u2"
				}
				// The documented step 2: the ring as it stands plus the new id,
				// the current id unchanged; then the switch to k3.
				documented := asItStands + ",k3=" + intended
				roll(env(documented, current), "the intended key added as k3")
				roll(env(documented, "k3"), "k3 made current")
				if st.db != nil {
					ring, err := secrets.NewKeyRingFromConfig("", documented, "k3")
					if err != nil {
						t.Fatal(err)
					}
					rep, err := passwordseal.Reseal(ctx, st.db, ring, passwordseal.ResealOptions{Apply: true, SealUnsealed: true, Compat: compiledEpoch()})
					if err != nil || rep.After == nil || rep.After.ByKey["k2"] != 0 || rep.After.ByKey["default"] != 0 || len(rep.After.Unopenable) != 0 {
						t.Fatalf("the re-seal under k3 failed or left older records (error=%t, after=%t)", err != nil, rep.After != nil)
					}
				}
				// Retire the old ids (the hashes; no BYOK/OAuth record here).
				roll(env("k3="+intended, "k3"), "default and k2 retired")
				retired, err := secrets.NewKeyRingFromConfig("", "k2="+typo, "k2")
				if err != nil {
					t.Fatal(err)
				}
				if err := keyagreement.CheckPins(ctx, st.keys, retired.(keyagreement.Ring), false); err != nil {
					t.Fatalf("k2's pin after its retirement: %v, want it standing on the mistyped key", err)
				}
			})
		}
	}
}
