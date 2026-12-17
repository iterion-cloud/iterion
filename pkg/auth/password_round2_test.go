package auth

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// complementHog fills the budget the moment a proof's first computation
// runs, leaving only what that computation holds: once it releases, the
// complement of a wrong password (the legacy cost, heavier) cannot get its
// share and answers busy — after the comparison has already failed.
type complementHog struct {
	h    *PasswordHasher
	held int64
}

func (g *complementHog) install(h *PasswordHasher) {
	g.h = h
	h.onDerive = func(p argonParams) {
		if g.held != 0 {
			return
		}
		g.held = int64(h.budgetKiB - argonWeight(p))
		if err := h.budget.Acquire(context.Background(), g.held); err != nil {
			panic(err)
		}
	}
}

// release frees what the hog took for the attempt that just ended.
func (g *complementHog) release() {
	if g.held != 0 {
		g.h.budget.Release(g.held)
		g.held = 0
	}
}

// A wrong password whose comparison failed before the rest of its work met
// a busy budget is answered busy, like any request under that load — and
// still counted: the account locks after LockoutThreshold such guesses,
// through the sign-in and through an authenticated password proof alike.
func TestAFailedProofCountsWhenTheRestOfItsWorkIsBusy(t *testing.T) {
	for _, path := range []string{"login", "password change"} {
		t.Run(path, func(t *testing.T) {
			ctx := context.Background()
			f := newRehashFixture(t)
			cost := currentHashConfig
			cost.BudgetKiB, cost.Wait = MinPasswordHashBudgetKiB, 10*time.Millisecond
			svc := f.service(t, cost, f.ring, nil)
			if svc.passwords.legacy == svc.passwords.params || argonWeight(svc.passwords.legacy) <= argonWeight(legacyHashConfigParams()) {
				t.Fatalf("the complement %+v must outweigh the stored hash's cost for the hog to make it busy", svc.passwords.legacy)
			}
			g := &complementHog{}
			g.install(svc.passwords)
			id := f.user.User.ID
			for i := 0; i < LockoutThreshold; i++ {
				var err error
				if path == "login" {
					_, err = svc.Login(ctx, rehashEmail, "a-wrong-guess", "ua", "ip")
				} else {
					_, err = svc.ChangePassword(ctx, id, "a-wrong-guess", "a-new-password-9", "ua", "ip")
				}
				g.release()
				if !errors.Is(err, ErrPasswordHashingBusy) || errors.Is(err, ErrInvalidCredentials) {
					t.Fatalf("guess %d: %v, want ErrPasswordHashingBusy and no credential refusal (the answer is unchanged)", i, err)
				}
				// The audit keeps the wrong guess.
				if r, _ := ReasonOf(err); i == 0 && r != ReasonBadPassword {
					t.Fatalf("guess %d: reason %q, want bad_password", i, r)
				}
			}
			u, err := f.store.Store.GetUser(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if u.FailedLogins < LockoutThreshold || !passwordProofLocked(time.Now(), u) {
				t.Fatalf("after %d wrong guesses answered busy: FailedLogins %d, locked %v; want the account locked", LockoutThreshold, u.FailedLogins, passwordProofLocked(time.Now(), u))
			}
		})
	}
}

// legacyHashConfigParams is the cost the rehash fixture registers its
// account under.
func legacyHashConfigParams() argonParams {
	return argonParams{memoryKiB: legacyHashConfig.MemoryKiB, time: legacyHashConfig.Time, threads: legacyHashConfig.Threads}
}

// The forced rotation's commit re-reads the account under its claim: a
// hash another replica rewrote for the same temporary password carries the
// rotation on; a hash replaced by another password refuses it.
func TestChangePasswordPendingAfterTheHashMoved(t *testing.T) {
	for _, tc := range []struct {
		name    string
		moved   string
		refused bool
	}{
		{name: "the same temporary password rewritten", moved: "temporary-password-1"},
		{name: "another password meanwhile", moved: "another-password-7", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newRehashFixture(t)
			svc := f.service(t, currentHashConfig, f.ring, nil)
			u, _, err := svc.CreateUserAndPersonalTeam(ctx, "pending@example.org", "Pending", "temporary-password-1", false, identity.UserStatusPendingPasswordChange)
			if err != nil {
				t.Fatal(err)
			}
			var movedTo string
			f.store.beforeGetUser = func(id string, call int) {
				if id != u.ID || call != 1 {
					return
				}
				h, err := svc.HashPassword(ctx, u.ID, tc.moved)
				if err != nil {
					t.Errorf("hash: %v", err)
					return
				}
				if _, err := f.store.Store.PatchUser(ctx, u.ID, identity.UserPatch{PasswordHash: &h}); err != nil {
					t.Errorf("move the hash: %v", err)
				}
				movedTo = h
			}
			_, err = svc.ChangePasswordPending(ctx, "pending@example.org", "temporary-password-1", "the-new-password-8", "ua", "ip")
			if movedTo == "" {
				t.Fatal("the hash never moved: the rotation did not re-read the account")
			}
			after, gerr := f.store.Store.GetUser(ctx, u.ID)
			if gerr != nil {
				t.Fatal(gerr)
			}
			if tc.refused {
				if r, _ := ReasonOf(err); !errors.Is(err, ErrInvalidCredentials) || r != ReasonCredentialReplaced {
					t.Fatalf("a rotation after another password landed: %v, want credential_replaced", err)
				}
				if after.PasswordHash != movedTo {
					t.Fatal("the refused rotation wrote over the moved hash")
				}
				return
			}
			if err != nil {
				t.Fatalf("a rotation after the same temporary password was rewritten: %v", err)
			}
			if ok, _, err := svc.VerifyPassword(ctx, u.ID, "the-new-password-8", after.PasswordHash); err != nil || !ok {
				t.Fatalf("the new password is not stored: ok %v, err %v", ok, err)
			}
		})
	}
}

// A hash whose cost is not lower than configured but whose seal is behind
// (unsealed once armed, under an old key) is sealed under the current key
// at its OWN cost: a sign-in never rehashes a stronger hash down. Where
// the seal of an unsealed hash is written, the sign-in says so at warn;
// where it is not, it does not.
func TestLoginReSealsABehindHashAtItsOwnCost(t *testing.T) {
	ctx := context.Background()
	strong := argonParams{memoryKiB: 512, time: 4, threads: 1}
	material := testKeyRing(t, "k1", "k2")
	underK1, rotated := sealerOver(t, material, "k1"), sealerOver(t, material, "k2")
	for _, tc := range []struct {
		name     string
		stored   func(t *testing.T, id string) string
		unsealed bool
	}{
		{
			name: "unsealed once armed",
			stored: func(t *testing.T, _ string) string {
				h, err := hashPHC(rehashPassword, strong)
				if err != nil {
					t.Fatal(err)
				}
				return h
			},
			unsealed: true,
		},
		{
			name: "sealed under an old key",
			stored: func(t *testing.T, id string) string {
				h, err := hashPHC(rehashPassword, strong)
				if err != nil {
					t.Fatal(err)
				}
				old, err := SealPasswordHash(underK1, id, h)
				if err != nil {
					t.Fatal(err)
				}
				return old
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRehashFixture(t)
			id := f.user.User.ID
			stored := tc.stored(t, id)
			if _, err := f.store.Store.PatchUser(ctx, id, identity.UserPatch{PasswordHash: &stored}); err != nil {
				t.Fatal(err)
			}
			// The ring rotated: k1 stays, k2 is current.
			var logs bytes.Buffer
			svc := f.service(t, PasswordHashConfig{MemoryKiB: 256, Time: 1, Threads: 1}, rotated, iterlog.New(iterlog.LevelWarn, &logs))
			if _, err := svc.Login(ctx, rehashEmail, rehashPassword, "ua", "ip"); err != nil {
				t.Fatalf("login: %v", err)
			}
			got := f.stored(t)
			o, err := OpenSealedPasswordHash(rotated, id, got)
			if err != nil || o.Named != "k2" {
				t.Fatalf("after the login the account holds %q (%+v, %v), want it sealed under k2", got, o, err)
			}
			if !strings.HasPrefix(o.PHC, "$argon2id$v=19$m=512,t=4,p=1$") {
				t.Fatalf("the re-sealed hash is %q, want its own cost m=512,t=4 kept", o.PHC)
			}
			warned := strings.Contains(logs.String(), "sealed at this sign-in")
			if warned != tc.unsealed || (warned && !strings.Contains(logs.String(), id)) {
				t.Fatalf("warn log %q: want the seal of an unsealed hash said, with the user id, and nothing else", logs.String())
			}
		})
	}
}

// An unsealed hash whose seal cannot be written (the seal fails) is not
// said to be sealed.
func TestUnsealedHashWarnOnlyWhenTheSealIsWritten(t *testing.T) {
	ctx := context.Background()
	f := newRehashFixture(t)
	var logs bytes.Buffer
	svc := f.service(t, legacyHashConfig, failingSealer{f.ring}, iterlog.New(iterlog.LevelWarn, &logs))
	if _, err := svc.Login(ctx, rehashEmail, rehashPassword, "ua", "ip"); err != nil {
		t.Fatalf("login: %v", err)
	}
	if strings.Contains(logs.String(), "sealed at this sign-in") {
		t.Fatalf("warn log %q says a seal that was never written", logs.String())
	}
}
