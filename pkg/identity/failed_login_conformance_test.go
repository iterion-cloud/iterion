package identity

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
)

// runFailedLoginSuite is RecordFailedLogin's contract: one increment per
// call, the lock set by the call that reaches the threshold, concurrent
// failures all counted, an erased account not counted.
func runFailedLoginSuite(t *testing.T, s Store) {
	ctx := context.Background()
	now := time.Now().UTC()
	lockUntil := now.Add(15 * time.Minute).Truncate(time.Millisecond)
	if _, err := s.CreateUser(ctx, User{ID: "u1", Email: "u1@example.org", Status: UserStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}

	u, err := s.RecordFailedLogin(ctx, "u1", 5, lockUntil)
	if err != nil || u.FailedLogins != 1 || u.LockedUntil != nil {
		t.Fatalf("first failure = %+v (%v), want 1 and no lock", u, err)
	}

	const n = 24
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.RecordFailedLogin(ctx, "u1", 5, lockUntil); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("a concurrent failure: %v", err)
	}
	got, err := s.GetUser(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	if got.FailedLogins != n+1 {
		t.Fatalf("after %d concurrent failures: FailedLogins %d, want %d (every failure counted)", n, got.FailedLogins, n+1)
	}
	if got.LockedUntil == nil || !got.LockedUntil.Equal(lockUntil) {
		t.Fatalf("locked_until = %v, want %v", got.LockedUntil, lockUntil)
	}

	if _, err := s.RecordFailedLogin(ctx, "nobody", 5, lockUntil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an unknown account: %v, want ErrNotFound", err)
	}
	if _, err := s.MarkUserErased(ctx, "u1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordFailedLogin(ctx, "u1", 5, lockUntil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an erased account: %v, want ErrNotFound", err)
	}
}

func TestMemoryStore_FailedLogin(t *testing.T) {
	runFailedLoginSuite(t, NewMemoryStore())
	runLockPreconditionSuite(t, NewMemoryStore())
}

// runLockPreconditionSuite is UserPatch.IfNotLockedAt's contract: a row
// locked past the instant refuses the write (ErrUserLocked) and stays as it
// was; a lock at or before it, or none, admits it.
func runLockPreconditionSuite(t *testing.T, s Store) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	until := now.Add(10 * time.Minute)
	if _, err := s.CreateUser(ctx, User{ID: "lk1", Email: "lk1@example.org", Status: UserStatusActive, FailedLogins: 5, LockedUntil: &until, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateUser(ctx, User{ID: "lk2", Email: "lk2@example.org", Status: UserStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	clear := &UserLockout{}
	at := now
	if _, err := s.PatchUser(ctx, "lk1", UserPatch{Lockout: clear, LastLoginAt: &at, IfNotLockedAt: &at}); !errors.Is(err, ErrUserLocked) {
		t.Fatalf("a locked row under IfNotLockedAt(now): %v, want ErrUserLocked", err)
	}
	got, err := s.GetUser(ctx, "lk1")
	if err != nil || got.FailedLogins != 5 || got.LockedUntil == nil || got.LastLoginAt != nil {
		t.Fatalf("the refused write moved the row: %+v (%v)", got, err)
	}
	later := until.Add(time.Second)
	if _, err := s.PatchUser(ctx, "lk1", UserPatch{Lockout: clear, IfNotLockedAt: &later}); err != nil {
		t.Fatalf("a lock expired at the instant: %v, want the write", err)
	}
	if _, err := s.PatchUser(ctx, "lk2", UserPatch{LastLoginAt: &at, IfNotLockedAt: &at}); err != nil {
		t.Fatalf("an unlocked row: %v, want the write", err)
	}
	runEmptyPasswordPreconditionSuite(t, s)
}

// runEmptyPasswordPreconditionSuite: IfPasswordHash naming no password
// matches a row that stores none — whatever the store keeps for it — and
// refuses a row that stores one.
func runEmptyPasswordPreconditionSuite(t *testing.T, s Store) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	if _, err := s.CreateUser(ctx, User{ID: "np1", Email: "np1@example.org", Status: UserStatusPendingPasswordChange, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	none, set := "", "$argon2id$v=19$m=256,t=1,p=1$c2FsdHNhbHRzYWx0$aGFzaGhhc2hoYXNoaGFzaA"
	if _, err := s.PatchUser(ctx, "np1", UserPatch{PasswordHash: &set, IfPasswordHash: &none}); err != nil {
		t.Fatalf("IfPasswordHash \"\" on a row with no password: %v, want the write", err)
	}
	if got, err := s.GetUser(ctx, "np1"); err != nil || got.PasswordHash != set {
		t.Fatalf("after the write: %+v (%v)", got, err)
	}
	if _, err := s.PatchUser(ctx, "np1", UserPatch{PasswordHash: &none, IfPasswordHash: &none}); !errors.Is(err, ErrUserPasswordChanged) {
		t.Fatalf("IfPasswordHash \"\" on a row with a password: %v, want ErrUserPasswordChanged", err)
	}
}

// TestMongoStore_FailedLogin runs the suite against a real Mongo, gated on
// ITERION_TEST_MONGO_URI like its siblings.
func TestMongoStore_FailedLogin(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping Mongo identity failed-login suite")
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatalf("mongo connect: %v", err)
	}
	nonce := make([]byte, 4)
	_, _ = rand.Read(nonce)
	db := client.Database("iterion_identity_failed_login_" + hex.EncodeToString(nonce))
	t.Cleanup(func() {
		drop, dropCancel := mongotest.TeardownCtx()
		defer dropCancel()
		_ = db.Drop(drop)
		_ = client.Disconnect(drop)
	})
	st := NewMongoStore(db)
	if err := st.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	runFailedLoginSuite(t, st)
	runLockPreconditionSuite(t, st)
}
