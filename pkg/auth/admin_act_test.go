package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

func adminActServices(t *testing.T) (a, b *Service, actor Identity, target identity.User) {
	t.Helper()
	ctx := t.Context()
	ring, err := secrets.NewKeyRingSealer(testKeyRing(t, "active"), "active")
	if err != nil {
		t.Fatal(err)
	}
	users, sessions := identity.NewMemoryStore(), NewMemorySessionStore()
	factors, acts := mfa.NewMemoryStore(), NewMemoryCredentialActs(nil, ring, 0, 0)
	signer := newTestService(t, SignupOpen).signer
	pod := func() *Service {
		r, err := NewRecords(factors, ring, acts, Backfill{Sessions: sessions}, mfa.Options{})
		if err != nil {
			t.Fatal(err)
		}
		s, err := NewService(Config{Store: users, Sessions: sessions, Records: r, Signer: signer, SignupMode: SignupOpen, RefreshTTL: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	a, b = pod(), pod()
	const address, pw = "admin-act@example.org", "synthetic fixture only"
	opened, err := a.Register(ctx, address, pw, "Admin", "", "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	actor, err = signer.Verify(opened.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	admin := true
	u, err := users.GetUser(ctx, actor.UserID)
	if err != nil {
		t.Fatal(err)
	}
	u.Provenance.SetPlatformRole(true, time.Now())
	if _, err = users.PatchUser(ctx, u.ID, identity.UserPatch{IsSuperAdmin: &admin, Provenance: u.Provenance}); err != nil {
		t.Fatal(err)
	}
	login, err := b.Login(ctx, address, pw, "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	actor, err = signer.Verify(login.AccessToken)
	if err != nil || !actor.IsSuperAdmin {
		t.Fatal("missing administrative session")
	}
	if _, err = a.Register(ctx, "target-act@example.org", pw, "Target", "", "ua", "ip"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, s := range []*Service{a, b} {
		if err = s.ArmRecords(ctx, now, map[string]bool{actor.UserID: true}); err != nil {
			t.Fatal(err)
		}
	}
	target, err = users.GetUserByEmail(ctx, "target-act@example.org")
	if err != nil {
		t.Fatal(err)
	}
	return
}

func TestAdminDisableAndReset_W2800_W2604(t *testing.T) {
	a, b, actor, u := adminActServices(t)
	ctx := t.Context()
	disabled := identity.UserStatusDisabled
	patch := identity.UserPatch{Status: &disabled}
	before, done, err := a.ChangeAccount(ctx, actor, u, patch)
	if err != nil || done || before.Status != disabled {
		t.Fatalf("disable: %v", err)
	}
	gen, err := a.sessions.SessionGeneration(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, done, err = b.ChangeAccount(ctx, actor, before, patch); err != nil || !done {
		t.Fatalf("repeated disable: %v", err)
	}
	after, err := a.store.GetUser(ctx, u.ID)
	if err != nil || after.StandingStamp != before.StandingStamp || after.Touch != before.Touch {
		t.Fatal("a repeated disable wrote the account")
	}
	if current, err := b.sessions.SessionGeneration(ctx, u.ID); err != nil || current != gen {
		t.Fatal("a repeated disable moved the generation")
	}
	key, err := WithActID(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	res, err := b.ResetAccount(key, actor, after)
	if err != nil || res.Replayed || res.Temporary == "" || res.User.Status != disabled || res.User.TokenFloor <= after.TokenFloor || !res.User.Provenance.Marked {
		t.Fatalf("reset in quarantine: %v", err)
	}
	replay, err := a.ResetAccount(key, actor, res.User)
	if err != nil || !replay.Replayed || replay.Temporary != "" {
		t.Fatalf("reset replay: %v", err)
	}
	if _, err = a.EraseUser(WithIdentity(key, actor), u.ID, EraseOptions{}); !errors.Is(err, ErrIdempotencyKeyMismatch) {
		t.Fatalf("same id for erasure: %v", err)
	}
	pending := identity.UserStatusPendingPasswordChange
	out, _, err := b.ChangeAccount(ctx, actor, res.User, identity.UserPatch{Status: &pending})
	if err != nil || out.Status != pending {
		t.Fatalf("resume: %v", err)
	}
}

func TestAdminErasureResumesAfterMark(t *testing.T) {
	a, b, actor, u := adminActServices(t)
	ctx, err := WithActID(WithIdentity(t.Context(), actor), "")
	if err != nil {
		t.Fatal(err)
	}
	stop := errors.New("stop before anonymization")
	partial, err := a.EraseUser(ctx, u.ID, EraseOptions{BeforeAnonymize: func(context.Context, identity.User) error { return stop }})
	if !errors.Is(err, stop) || !partial.Marked {
		t.Fatalf("mark: %v", err)
	}
	row, err := a.store.GetUser(ctx, u.ID)
	if err != nil || row.Status != identity.UserStatusErased || row.Email != u.Email || row.IsSuperAdmin || row.TokenRevocationFloor <= u.TokenRevocationFloor {
		t.Fatal("interruption lost erasure state")
	}
	if _, found, err := b.records.acts.history.lookup(ctx, ActID(ctx), true); err != nil || !found {
		t.Fatal("lost erasure id before cleanup")
	}
	cleaned := 0
	result, err := b.EraseUser(ctx, u.ID, EraseOptions{BeforeAnonymize: func(_ context.Context, row identity.User) error {
		cleaned++
		if row.Email != u.Email {
			t.Fatal("lost address before scrub")
		}
		return nil
	}})
	if err != nil || cleaned != 1 || !identity.IsErasedEmail(result.User.Email) {
		t.Fatalf("cleanup: %v", err)
	}
	if _, found, err := a.records.acts.history.lookup(ctx, ActID(ctx), true); err != nil || found {
		t.Fatal("erasure history survived")
	}
	final, err := a.EraseUser(ctx, u.ID, EraseOptions{})
	if err != nil || !final.AlreadyErased {
		t.Fatalf("terminal replay: %v", err)
	}
}
