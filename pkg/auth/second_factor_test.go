package auth

import (
	"context"

	"errors"

	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/mfatest"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

func authenticatorCode(t *testing.T, uri string, now time.Time) string {
	t.Helper()
	return mfatest.Code(t, uri, now)
}

func TestTwoReplicaEnrollment(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	ring, err := secrets.NewKeyRingSealer(testKeyRing(t, "active"), "active")
	if err != nil {
		t.Fatal(err)
	}
	users := identity.NewMemoryStore()
	sessions := NewMemorySessionStore()
	factors := mfa.NewMemoryStore()
	acts := NewMemoryCredentialActs(nil, ring, 0, 0)
	now := time.Now().UTC().Truncate(time.Millisecond)
	clock := func() time.Time { return now }
	signer := newTestService(t, SignupOpen).signer
	pod := func() *Service {
		records, err := NewRecords(factors, ring, acts, Backfill{Sessions: sessions, Now: clock}, mfa.Options{Now: clock})
		if err != nil {
			t.Fatal(err)
		}
		s, err := NewService(Config{Store: users, Sessions: sessions, Records: records, Signer: signer, SignupMode: SignupOpen, RefreshTTL: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		s.now = clock
		return s
	}
	a, b := pod(), pod()
	const address, pw = "mfa-test@example.org", "synthetic fixture only"
	opened, err := a.Register(ctx, address, pw, "Fixture", "", "ua", "ip")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	id, err := signer.Verify(opened.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.BeginTOTP(ctx, id, mfa.TransportClassical); !errors.Is(err, mfa.ErrRecordsDormant) {
		t.Fatal("dormant enrollment")
	}
	for _, s := range []*Service{a, b} {
		if err := s.ArmRecords(ctx, now, map[string]bool{}); err != nil {
			t.Fatal(err)
		}
	}
	e, err := a.BeginTOTP(ctx, id, mfa.TransportClassical)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	act, err := WithActID(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	result, err := b.FinishTOTP(act, id, e.ID, e.Ticket, authenticatorCode(t, e.URI, now), mfa.TransportClassical, "ua", "ip")
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	if len(result.Codes) == 0 || result.Session == nil || result.Session.AccessToken == "" || result.Session.Restricted {
		t.Fatal("missing recovery codes or replacement session")
	}
	if _, err := a.CheckStanding(ctx, id); err == nil {
		t.Fatal("old session still stands")
	}
	if _, err := a.FinishTOTP(act, id, e.ID, e.Ticket, "", mfa.TransportClassical, "ua", "ip"); err == nil {
		t.Fatal("ended lineage queried history")
	}
	current, err := signer.Verify(result.Session.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	again, err := a.FinishTOTP(act, current, e.ID, e.Ticket, "", mfa.TransportClassical, "ua", "ip")
	if err != nil || !again.Replayed || again.Session != nil || len(again.Codes) != 0 {
		t.Fatalf("replay: %v", err)
	}
	login := func() mfa.Prompt {
		res, err := a.Login(ctx, address, pw, "ua", "ip")
		var challenge *ChallengeError
		if !errors.As(err, &challenge) || res.AccessToken != "" || res.RefreshToken != "" {
			t.Fatalf("expected challenge only: %v", err)
		}
		return challenge.Prompt
	}
	challenge := login()
	now = now.Add(30 * time.Second)
	code := authenticatorCode(t, e.URI, now)
	next, err := b.VerifySecondFactor(ctx, challenge.Ticket, mfa.KindTOTP, e.ID, code, "ua", "ip")
	if err != nil || next.AccessToken == "" || next.Restricted {
		t.Fatalf("TOTP answer: %v", err)
	}
	if _, err = a.VerifySecondFactor(ctx, challenge.Ticket, mfa.KindTOTP, e.ID, code, "ua", "ip"); err == nil {
		t.Fatal("replayed challenge")
	}
	if _, err = a.VerifySecondFactor(ctx, login().Ticket, mfa.KindTOTP, e.ID, code, "ua", "ip"); err == nil {
		t.Fatal("repeated TOTP step")
	}
	rotated, err := a.Refresh(ctx, next.RefreshToken, "ua", "ip")
	if err != nil || rotated.Restricted || rotated.AccessToken == "" {
		t.Fatalf("renew: %v", err)
	}
	prompt := login()
	recovered, err := b.VerifySecondFactor(ctx, prompt.Ticket, mfa.KindRecovery, "", result.Codes[0], "ua", "ip")
	if err != nil || recovered.AccessToken == "" {
		t.Fatalf("recovery: %v", err)
	}
	if _, err = a.VerifySecondFactor(ctx, login().Ticket, mfa.KindRecovery, "", result.Codes[0], "ua", "ip"); err == nil {
		t.Fatal("repeated recovery code")
	}
}
