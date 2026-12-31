package auth_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/pat"
)

// Each standalone admission read shares the coordinator with a transaction
// on another pod. The read's own budget expires well before the commit.
func TestMemoryAdmissionDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		coord := credentialtx.NewMemory()
		users := identity.NewMemoryStoreWithCoordinator(coord)
		sessions := auth.NewMemorySessionStoreWithCoordinator(coord)
		factors := mfa.NewMemoryStore(coord)
		pats := pat.NewMemoryStoreWithCoordinator(coord)
		resets := auth.NewMemoryPasswordResetStoreWithCoordinator(coord)
		changes := auth.NewMemoryEmailChangeStoreWithCoordinator(coord)
		for _, tc := range []struct {
			name string
			read func(context.Context) error
		}{
			{"user", func(ctx context.Context) error { _, err := users.GetUser(ctx, "member"); return err }},
			{"team", func(ctx context.Context) error { _, err := users.GetTeam(ctx, "team"); return err }},
			{"team membership", func(ctx context.Context) error { _, err := users.GetMembership(ctx, "member", "team"); return err }},
			{"org membership", func(ctx context.Context) error { _, err := users.GetOrgMembership(ctx, "member", "org"); return err }},
			{"link", func(ctx context.Context) error { _, err := users.GetOIDCLink(ctx, "provider", "external"); return err }},
			{"generation", func(ctx context.Context) error { _, err := sessions.SessionGeneration(ctx, "member"); return err }},
			{"revocation", func(ctx context.Context) error {
				_, err := sessions.SessionRevoked(ctx, auth.Session{UserID: "member"})
				return err
			}},
			{"clock", func(ctx context.Context) error { _, err := sessions.Now(ctx); return err }},
			{"claim", func(ctx context.Context) error {
				_, err := sessions.ClaimCredentialChange(ctx, "member", "holder", time.Minute)
				return err
			}},
			{"factors", func(ctx context.Context) error { _, err := factors.Factors(ctx, "member"); return err }},
			{"recovery", func(ctx context.Context) error { _, err := factors.Recovery(ctx, "member"); return err }},
			{"PAT", func(ctx context.Context) error { _, err := pats.Get(ctx, "personal"); return err }},
			{"password reset", func(ctx context.Context) error { _, err := resets.GetByTokenHash(ctx, "reset"); return err }},
			{"address change", func(ctx context.Context) error { _, err := changes.GetByTokenHash(ctx, "change"); return err }},
		} {
			locked := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				done <- coord.Run(t.Context(), func(context.Context) error {
					close(locked)
					time.Sleep(10 * time.Second)
					return nil
				})
			}()
			<-locked
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			start := time.Now()
			err := tc.read(ctx)
			elapsed := time.Since(start)
			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if !errors.Is(err, context.DeadlineExceeded) || elapsed != time.Second {
				t.Errorf("%s took %v for a one-second budget, err=%v", tc.name, elapsed, err)
			}
		}
	})
}

func TestCanceledMemoryWriteLeavesTheStoreAvailable(t *testing.T) {
	store := identity.NewMemoryStoreWithCoordinator(credentialtx.NewMemory())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	user := identity.User{ID: "member", Email: "member@example.test"}
	if _, err := store.CreateUser(ctx, user); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled write returned %v", err)
	}
	fresh, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	if _, err := store.CreateUser(fresh, user); err != nil {
		t.Fatalf("a canceled write left data or a held lock: %v", err)
	}
}
