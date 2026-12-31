package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	iterauth "github.com/iterion-cloud/iterion/pkg/auth"
	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// cheapPasswordHash keeps the bootstrap tests fast; the reconcile reads the
// hasher's verdicts, not the cost.
var cheapPasswordHash = iterauth.PasswordHashConfig{MemoryKiB: 256, Time: 1, Threads: 1}

func testKeyRing(t *testing.T, current string) secrets.KeyedSealer {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	ring, err := secrets.NewKeyRingSealer(map[string][]byte{current: key}, current)
	if err != nil {
		t.Fatal(err)
	}
	return ring
}

func testJWTSigner(t *testing.T) *iterauth.JWTSigner {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	signer, err := iterauth.NewJWTSigner(base64.RawStdEncoding.EncodeToString(key), 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

// newBootstrapAuth is an auth service over store holding ring, the way the
// cloud server builds its own, with sealing armed when there is a ring.
func newBootstrapAuth(t *testing.T, store identity.Store, ring secrets.KeyedSealer) *iterauth.Service {
	t.Helper()
	svc := newUnarmedBootstrapAuth(t, store, ring)
	if ring != nil {
		if err := svc.ArmPasswordSealing(); err != nil {
			t.Fatal(err)
		}
	}
	return svc
}

// newUnarmedBootstrapAuth is newBootstrapAuth before the
// password-hash-sealing migration is applied: it writes unsealed hashes.
func newUnarmedBootstrapAuth(t *testing.T, store identity.Store, ring secrets.KeyedSealer) *iterauth.Service {
	t.Helper()
	svc, err := iterauth.NewService(iterauth.Config{
		Store: store, Sessions: iterauth.NewMemorySessionStore(), Signer: testJWTSigner(t),
		RefreshTTL: time.Hour, PasswordHash: cheapPasswordHash, PasswordSealer: ring,
	})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// busyAuth is the service whose hashing budget never frees: every
// verification answers ErrPasswordHashingBusy, as PasswordHasher.Verify
// does when the wait runs out.
type busyAuth struct{ *iterauth.Service }

func (busyAuth) ReviewPassword(context.Context, string, string, string) (bool, string, error) {
	return false, "", fmt.Errorf("verify: %w", iterauth.ErrPasswordHashingBusy)
}

// The declarative bootstrap reconcile is the one user writer in this binary,
// and the deliberate exception in the patch conversion: no precondition, so a
// DISABLED bootstrap admin is re-enabled by a restart — the documented
// recovery an operator who locked themselves out depends on. Each drift is
// named, and only it: a patch carrying a field that did not drift would, for
// instance, re-grant super-admin to an account the console had just demoted.
func TestBootstrapAdminDriftNamesOnlyWhatDrifted(t *testing.T) {
	ctx := context.Background()
	const declared = "declared-bootstrap-secret-1"
	const id = "bootstrap-admin"
	ring := testKeyRing(t, "k1")
	svc := newBootstrapAuth(t, identity.NewMemoryStore(), ring)
	aligned, err := svc.HashPassword(ctx, id, declared)
	if err != nil {
		t.Fatal(err)
	}
	other, err := svc.HashPassword(ctx, id, "a-password-nobody-declared")
	if err != nil {
		t.Fatal(err)
	}
	// Sealed under a key the ring no longer holds: the recovery after a
	// key loss.
	lost, err := newBootstrapAuth(t, identity.NewMemoryStore(), testKeyRing(t, "k0")).HashPassword(ctx, id, declared)
	if err != nil {
		t.Fatal(err)
	}
	// The declared password, stored unsealed by a server without a ring.
	legacy, err := newBootstrapAuth(t, identity.NewMemoryStore(), nil).HashPassword(ctx, id, declared)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name         string
		existing     identity.User
		wantSuper    bool
		wantStatus   identity.UserStatus // "" = the patch must not name it
		wantNewHash  bool
		wantRecovery bool
	}{
		{
			name:     "aligned: an idempotent restart writes nothing",
			existing: identity.User{ID: id, IsSuperAdmin: true, Status: identity.UserStatusActive, PasswordHash: aligned},
		},
		{
			name:      "the privilege was revoked",
			existing:  identity.User{ID: id, IsSuperAdmin: false, Status: identity.UserStatusActive, PasswordHash: aligned},
			wantSuper: true,
		},
		{
			name:       "the account was disabled: the documented re-enable",
			existing:   identity.User{ID: id, IsSuperAdmin: true, Status: identity.UserStatusDisabled, PasswordHash: aligned},
			wantStatus: identity.UserStatusActive,
		},
		{
			name:        "the stored credential is not the declared one",
			existing:    identity.User{ID: id, IsSuperAdmin: true, Status: identity.UserStatusActive, PasswordHash: other},
			wantNewHash: true,
		},
		{
			name:        "the declared password stored unsealed is sealed",
			existing:    identity.User{ID: id, IsSuperAdmin: true, Status: identity.UserStatusActive, PasswordHash: legacy},
			wantNewHash: true,
		},
		{
			name:         "the stored hash is sealed under a lost key: re-sealed",
			existing:     identity.User{ID: id, IsSuperAdmin: true, Status: identity.UserStatusActive, PasswordHash: lost},
			wantNewHash:  true,
			wantRecovery: true,
		},
		{
			name:        "everything drifted at once",
			existing:    identity.User{ID: id, IsSuperAdmin: false, Status: identity.UserStatusPendingPasswordChange, PasswordHash: ""},
			wantSuper:   true,
			wantStatus:  identity.UserStatusActive,
			wantNewHash: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			patch, drift, err := bootstrapAdminDrift(ctx, svc, tc.existing, declared)
			if err != nil {
				t.Fatalf("bootstrapAdminDrift: %v", err)
			}
			if len(patch.IfNotStatus) != 0 {
				t.Errorf("the reconcile must carry no precondition, got %v: a disabled admin could no longer recover", patch.IfNotStatus)
			}
			if tc.wantSuper != (patch.IsSuperAdmin != nil) {
				t.Errorf("is_super_admin named = %v, want %v", patch.IsSuperAdmin != nil, tc.wantSuper)
			} else if tc.wantSuper && !*patch.IsSuperAdmin {
				t.Error("the reconcile must grant the privilege, not revoke it")
			}
			if tc.wantStatus == "" {
				if patch.Status != nil {
					t.Errorf("status named as %q, want untouched", *patch.Status)
				}
			} else if patch.Status == nil || *patch.Status != tc.wantStatus {
				t.Errorf("status = %v, want %q", patch.Status, tc.wantStatus)
			}
			if drift.recovery != tc.wantRecovery {
				t.Errorf("recovery = %v (%q), want %v", drift.recovery, drift.reason, tc.wantRecovery)
			}
			if tc.wantNewHash != (patch.PasswordHash != nil) {
				t.Errorf("password_hash named = %v, want %v", patch.PasswordHash != nil, tc.wantNewHash)
			} else if tc.wantNewHash {
				if !strings.HasPrefix(*patch.PasswordHash, "$iterion-sealed$v=1$k1$") {
					t.Errorf("the reconciled hash %q is not sealed under the current key", *patch.PasswordHash)
				}
				if ok, rehash, verr := svc.VerifyPassword(ctx, id, declared, *patch.PasswordHash); verr != nil || !ok || rehash {
					t.Errorf("the reconciled hash does not answer to the declared secret as written today: ok %v rehash %v err %v", ok, rehash, verr)
				}
			}
			// Nothing else is this writer's: Name, the defaults, the lockout
			// and the login stamp all belong to other paths.
			if patch.Name != nil || patch.DefaultTeamID != nil || patch.DefaultOrgID != nil ||
				patch.GitHubOrgs != nil || patch.LastLoginAt != nil || patch.Lockout != nil {
				t.Errorf("the reconcile named a field it does not own: %+v", patch)
			}
			if patch.Empty() != (!tc.wantSuper && tc.wantStatus == "" && !tc.wantNewHash) {
				t.Errorf("Empty() = %v for %+v", patch.Empty(), patch)
			}
		})
	}
}

// patchCountingStore counts the writes the reconcile makes.
type patchCountingStore struct {
	identity.Store
	patches int
}

func (s *patchCountingStore) PatchUser(ctx context.Context, id string, p identity.UserPatch) (identity.User, error) {
	s.patches++
	return s.Store.PatchUser(ctx, id, p)
}

func bootstrapConfig(email, password string) iterconfig.Config {
	var cfg iterconfig.Config
	cfg.Auth.BootstrapAdminEmail = email
	cfg.Auth.BootstrapAdminPassword = password
	return cfg
}

// A boot that finds the bootstrap admin's hash sealed under a key the ring
// lost re-seals the declared password under the current key, and says why
// at warn: the stored row then answers to the declared password.
func TestBootstrapAdminReSealsAHashUnderALostKey(t *testing.T) {
	ctx := context.Background()
	const email, declared = "root@example.org", "declared-bootstrap-secret-1"
	mem := identity.NewMemoryStore()
	lost, err := newBootstrapAuth(t, identity.NewMemoryStore(), testKeyRing(t, "k0")).HashPassword(ctx, "root", declared)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.CreateUser(ctx, identity.User{ID: "root", Email: email, Status: identity.UserStatusActive, IsSuperAdmin: true, PasswordHash: lost}); err != nil {
		t.Fatal(err)
	}
	svc := newBootstrapAuth(t, mem, testKeyRing(t, "k1"))
	var logs strings.Builder
	if err := bootstrapAdmin(ctx, bootstrapConfig(email, declared), mem, svc, revokerOf(svc), false, iterlog.New(iterlog.LevelWarn, &logs)); err != nil {
		t.Fatalf("bootstrapAdmin: %v", err)
	}
	after, err := mem.GetUser(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if ok, _, err := svc.VerifyPassword(ctx, "root", declared, after.PasswordHash); err != nil || !ok {
		t.Fatalf("the re-sealed hash: ok %v err %v, want the declared password", ok, err)
	}
	if !strings.Contains(logs.String(), "sealed under the current secrets key") || !strings.Contains(logs.String(), "cannot be opened") {
		t.Fatalf("warn log = %q, want the re-seal and its reason", logs.String())
	}
}

// The reconcile's log says what it wrote: a hash written before sealing is
// armed is unsealed, and an admin that never had a password is given one,
// not "re-sealed".
func TestBootstrapAdminLogSaysWhatItWrote(t *testing.T) {
	ctx := context.Background()
	const email, declared = "root@example.org", "declared-bootstrap-secret-1"
	for _, tc := range []struct {
		name     string
		hash     func(t *testing.T) string
		armed    bool
		want     []string
		unwanted string
	}{
		{
			name: "a lost key before arming",
			hash: func(t *testing.T) string {
				h, err := newBootstrapAuth(t, identity.NewMemoryStore(), testKeyRing(t, "k0")).HashPassword(ctx, "root", declared)
				if err != nil {
					t.Fatal(err)
				}
				return h
			},
			want:     []string{"unsealed (password hash sealing is not armed)", "cannot be opened"},
			unwanted: "sealed under the current secrets key",
		},
		{
			name:     "no password, armed",
			hash:     func(*testing.T) string { return "" },
			armed:    true,
			want:     []string{"reconciled", "sealed under the current secrets key", "the account has no password"},
			unwanted: "rewritten",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mem := identity.NewMemoryStore()
			if _, err := mem.CreateUser(ctx, identity.User{ID: "root", Email: email, Status: identity.UserStatusActive, IsSuperAdmin: true, PasswordHash: tc.hash(t)}); err != nil {
				t.Fatal(err)
			}
			svc := newUnarmedBootstrapAuth(t, mem, testKeyRing(t, "k1"))
			if tc.armed {
				if err := svc.ArmPasswordSealing(); err != nil {
					t.Fatal(err)
				}
			}
			var logs strings.Builder
			if err := bootstrapAdmin(ctx, bootstrapConfig(email, declared), mem, svc, revokerOf(svc), false, iterlog.New(iterlog.LevelInfo, &logs)); err != nil {
				t.Fatalf("bootstrapAdmin: %v", err)
			}
			for _, w := range tc.want {
				if !strings.Contains(logs.String(), w) {
					t.Errorf("log %q, want %q", logs.String(), w)
				}
			}
			if strings.Contains(logs.String(), tc.unwanted) {
				t.Errorf("log %q says %q", logs.String(), tc.unwanted)
			}
		})
	}
}

// A verification that could not run (the hashing budget busy) is no
// verdict on the stored password: the boot fails and nothing is written.
func TestBootstrapAdminDoesNotRewriteOnATransientHashingFailure(t *testing.T) {
	ctx := context.Background()
	const email, declared = "root@example.org", "declared-bootstrap-secret-1"
	mem := identity.NewMemoryStore()
	svc := newBootstrapAuth(t, mem, testKeyRing(t, "k1"))
	hash, err := svc.HashPassword(ctx, "root", "a-password-nobody-declared")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.CreateUser(ctx, identity.User{ID: "root", Email: email, Status: identity.UserStatusDisabled, PasswordHash: hash}); err != nil {
		t.Fatal(err)
	}
	store := &patchCountingStore{Store: mem}
	err = bootstrapAdmin(ctx, bootstrapConfig(email, declared), store, busyAuth{svc}, revokerOf(svc), false, iterlog.Nop())
	if !errors.Is(err, iterauth.ErrPasswordHashingBusy) {
		t.Fatalf("bootstrapAdmin on a busy hasher = %v, want ErrPasswordHashingBusy", err)
	}
	if store.patches != 0 {
		t.Fatalf("bootstrapAdmin wrote %d patches on a transient failure, want none", store.patches)
	}
	after, err := mem.GetUser(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	if after.PasswordHash != hash || after.Status != identity.UserStatusDisabled {
		t.Fatalf("the stored admin moved: %+v", after)
	}
}

// Before sealing is armed the reconcile writes the declared password the
// way every other path does: unsealed. A stored unsealed hash of the
// declared password is aligned, nothing is written; once armed, the same
// row is re-sealed.
func TestBootstrapAdminBeforeArmingWritesUnsealed(t *testing.T) {
	ctx := context.Background()
	const declared = "declared-bootstrap-secret-1"
	const id = "bootstrap-admin"
	svc := newUnarmedBootstrapAuth(t, identity.NewMemoryStore(), testKeyRing(t, "k1"))
	other, err := svc.HashPassword(ctx, id, "a-password-nobody-declared")
	if err != nil {
		t.Fatal(err)
	}
	patch, _, err := bootstrapAdminDrift(ctx, svc, identity.User{ID: id, IsSuperAdmin: true, Status: identity.UserStatusActive, PasswordHash: other}, declared)
	if err != nil || patch.PasswordHash == nil {
		t.Fatalf("bootstrapAdminDrift on a mismatch: patch %+v, err %v; want the declared password", patch, err)
	}
	if !strings.HasPrefix(*patch.PasswordHash, "$argon2id$v=19$m=256,t=1,p=1$") {
		t.Fatalf("before arming the reconcile writes %q, want a bare PHC string", *patch.PasswordHash)
	}
	aligned := identity.User{ID: id, IsSuperAdmin: true, Status: identity.UserStatusActive, PasswordHash: *patch.PasswordHash}
	if patch, _, err := bootstrapAdminDrift(ctx, svc, aligned, declared); err != nil || !patch.Empty() {
		t.Fatalf("before arming an unsealed declared password: patch %+v, err %v; want nothing written", patch, err)
	}
	if err := svc.ArmPasswordSealing(); err != nil {
		t.Fatal(err)
	}
	patch, _, err = bootstrapAdminDrift(ctx, svc, aligned, declared)
	if err != nil || patch.PasswordHash == nil || !strings.HasPrefix(*patch.PasswordHash, "$iterion-sealed$v=1$k1$") {
		t.Fatalf("once armed: patch %+v, err %v; want the declared password re-sealed", patch, err)
	}
}

// A declared password whose stored hash is behind only on its seal (here,
// unsealed under a higher cost once sealing is armed) is sealed again at
// its own cost, not rehashed down to the configured one.
func TestBootstrapAdminReSealsAtTheHashsOwnCost(t *testing.T) {
	ctx := context.Background()
	const declared = "declared-bootstrap-secret-1"
	const id = "bootstrap-admin"
	strong, err := iterauth.NewService(iterauth.Config{
		Store: identity.NewMemoryStore(), Sessions: iterauth.NewMemorySessionStore(), Signer: testJWTSigner(t),
		RefreshTTL: time.Hour, PasswordHash: iterauth.PasswordHashConfig{MemoryKiB: 512, Time: 2, Threads: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := strong.HashPassword(ctx, id, declared)
	if err != nil {
		t.Fatal(err)
	}
	ring := testKeyRing(t, "k1")
	svc := newBootstrapAuth(t, identity.NewMemoryStore(), ring)
	patch, drift, err := bootstrapAdminDrift(ctx, svc, identity.User{ID: id, IsSuperAdmin: true, Status: identity.UserStatusActive, PasswordHash: stored}, declared)
	if err != nil || patch.PasswordHash == nil || drift.recovery {
		t.Fatalf("bootstrapAdminDrift = %+v, %+v, %v; want the hash sealed again", patch, drift, err)
	}
	o, err := iterauth.OpenSealedPasswordHash(ring, id, *patch.PasswordHash)
	if err != nil || o.Named != "k1" || !strings.HasPrefix(o.PHC, "$argon2id$v=19$m=512,t=2,p=1$") {
		t.Fatalf("the rewritten hash = %+v (%v), want it sealed under k1 at its own cost m=512,t=2", o, err)
	}
}

// A reconcile that INSTALLS the declared password (another one was stored)
// clears a brute-force lockout of the bootstrap admin and says so at warn;
// one that finds the declared password already in place leaves the lock
// standing — pod starts give a guesser no fresh attempts — and says so too.
func TestBootstrapAdminClearsALockoutOnlyWhenItInstallsThePassword(t *testing.T) {
	ctx := context.Background()
	const email, declared = "root@example.org", "declared-bootstrap-secret-1"
	for _, tc := range []struct {
		stored   string
		unsealed bool
		cleared  bool
		log      string
	}{
		{stored: "a-password-nobody-declared", cleared: true, log: "lockout cleared"},
		{stored: declared, log: "the lock stands"},
		// Only a reseal of the same password: no install.
		{stored: declared, unsealed: true, log: "the lock stands"},
	} {
		mem := identity.NewMemoryStore()
		ring := testKeyRing(t, "k1")
		svc := newBootstrapAuth(t, mem, ring)
		hasher := svc
		if tc.unsealed {
			hasher = newUnarmedBootstrapAuth(t, mem, ring)
		}
		hash, err := hasher.HashPassword(ctx, "root", tc.stored)
		if err != nil {
			t.Fatal(err)
		}
		until := time.Now().Add(time.Hour)
		if _, err := mem.CreateUser(ctx, identity.User{ID: "root", Email: email, Status: identity.UserStatusActive, IsSuperAdmin: true, PasswordHash: hash, FailedLogins: 7, LockedUntil: &until}); err != nil {
			t.Fatal(err)
		}
		var logs strings.Builder
		if err := bootstrapAdmin(ctx, bootstrapConfig(email, declared), mem, svc, revokerOf(svc), false, iterlog.New(iterlog.LevelWarn, &logs)); err != nil {
			t.Fatalf("bootstrapAdmin: %v", err)
		}
		after, err := mem.GetUser(ctx, "root")
		if err != nil {
			t.Fatal(err)
		}
		if cleared := after.FailedLogins == 0 && after.LockedUntil == nil; cleared != tc.cleared {
			t.Fatalf("stored %q: after the reconcile FailedLogins %d, locked until %v; want cleared %v", tc.stored, after.FailedLogins, after.LockedUntil, tc.cleared)
		}
		if !strings.Contains(logs.String(), tc.log) {
			t.Fatalf("stored %q: log %q, want %q said at warn", tc.stored, logs.String(), tc.log)
		}
	}
}

// The bootstrap follows the sign-in's rewrite rule: an unarmed server never
// replaces a sealed hash of the declared password with an unsealed one,
// even at a lower cost.
func TestBootstrapAdminNeverUnsealsASealedHash(t *testing.T) {
	ctx := context.Background()
	const declared = "declared-bootstrap-secret-1"
	const id = "bootstrap-admin"
	ring := testKeyRing(t, "k1")
	weak, err := iterauth.NewService(iterauth.Config{
		Store: identity.NewMemoryStore(), Sessions: iterauth.NewMemorySessionStore(), Signer: testJWTSigner(t),
		RefreshTTL: time.Hour, PasswordHash: iterauth.PasswordHashConfig{MemoryKiB: 128, Time: 1, Threads: 1}, PasswordSealer: ring,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := weak.ArmPasswordSealing(); err != nil {
		t.Fatal(err)
	}
	stored, err := weak.HashPassword(ctx, id, declared)
	if err != nil {
		t.Fatal(err)
	}
	unarmed := newUnarmedBootstrapAuth(t, identity.NewMemoryStore(), ring)
	patch, _, err := bootstrapAdminDrift(ctx, unarmed, identity.User{ID: id, IsSuperAdmin: true, Status: identity.UserStatusActive, PasswordHash: stored}, declared)
	if err != nil || patch.PasswordHash != nil {
		t.Fatalf("an unarmed reconcile of a sealed, lower-cost declared password: patch %+v (%v), want the hash left sealed", patch, err)
	}
}

// A pod that boots unarmed writes the bootstrap admin's declared password
// unsealed; once it arms, the reconcile runs again and seals it.
func TestBootstrapAdminIsReconciledAgainOnceThePodArms(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const email, declared = "root@example.org", "declared-bootstrap-secret-1"
	mem := identity.NewMemoryStore()
	svc := newUnarmedBootstrapAuth(t, mem, testKeyRing(t, "k1"))
	cfg := bootstrapConfig(email, declared)
	if err := bootstrapAdmin(ctx, cfg, mem, svc, revokerOf(svc), false, iterlog.Nop()); err != nil {
		t.Fatalf("bootstrapAdmin: %v", err)
	}
	stored := func() string {
		u, err := mem.GetUserByEmail(ctx, email)
		if err != nil {
			t.Fatal(err)
		}
		return u.PasswordHash
	}
	if h := stored(); !strings.HasPrefix(h, "$argon2id$") {
		t.Fatalf("an unarmed boot wrote %q, want the bare PHC string", h)
	}
	signal := newArmedSignal(svc)
	done := make(chan struct{})
	go func() {
		defer close(done)
		reconcileOnceArmed(ctx, signal.Armed(), func(ctx context.Context) error {
			return resealBootstrapAdmin(ctx, cfg, mem, svc, revokerOf(svc), false, iterlog.Nop())
		}, iterlog.Nop())
	}()
	if err := signal.ArmPasswordSealing(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the reconcile did not run once the pod armed")
	}
	if h := stored(); !strings.HasPrefix(h, "$iterion-sealed$v=1$k1$") {
		t.Fatalf("after the arming the declared password is stored as %.24q…, want it sealed under k1", h)
	}
}
