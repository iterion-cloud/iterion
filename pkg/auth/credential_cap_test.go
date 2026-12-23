package auth

import (
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// totpCount counts the account's stored TOTPs.
func totpCount(t *testing.T, s *Service, userID string) int {
	t.Helper()
	creds, err := s.records.factors.Credentials(t.Context(), userID)
	checkRecord(t, err)
	n := 0
	for _, c := range creds {
		if c.Method == mfa.KindTOTP {
			n++
		}
	}
	return n
}

// enrolAnother enrols one more TOTP through id's session, at the
// enrolment's own begin and finish.
func enrolAnother(t *testing.T, s *Service, id Identity) error {
	t.Helper()
	ctx := t.Context()
	e, err := s.BeginTOTP(ctx, id, mfa.TransportClassical)
	if err != nil {
		return err
	}
	_, err = s.FinishTOTP(ctx, id, e.ID, e.Ticket, authenticatorCode(t, e.URI, time.Now()), mfa.TransportClassical, "ua", "ip")
	return err
}

// sessionOf verifies the access token a factor change minted.
func sessionOf(t *testing.T, s *Service, r FactorResult) Identity {
	t.Helper()
	if r.Session == nil {
		t.Fatal("the enrolment minted no session")
	}
	id, err := s.signer.Verify(r.Session.AccessToken)
	checkRecord(t, err)
	return id
}

// The cap holds the second factors an account enrols: under a cap of
// three, the first enrolment (which also issues the recovery batch, beside
// the cap) and two more succeed, and the fourth is refused at its begin
// with ErrCredentialLimit; the TOTPs held stay. A finish whose begin had
// room is refused when another enrolment took the last place meanwhile.
func TestTOTPEnrolmentStopsAtTheCredentialCap(t *testing.T) {
	a, _, _, u := memoryActPods(t)
	a.maxCredentials = 3
	_, first := enrollChallengeFixture(t, a, u)
	id := sessionOf(t, a, first)
	checkRecord(t, enrolAnother(t, a, id))
	ctx := t.Context()
	// Two begins while one place is left: the first finish takes it.
	e1, err := a.BeginTOTP(ctx, id, mfa.TransportClassical)
	checkRecord(t, err)
	e2, err := a.BeginTOTP(ctx, id, mfa.TransportPQ)
	checkRecord(t, err)
	if _, err := a.FinishTOTP(ctx, id, e1.ID, e1.Ticket, authenticatorCode(t, e1.URI, time.Now()), mfa.TransportClassical, "ua", "ip"); err != nil {
		t.Fatalf("the third TOTP, at the cap's last place, was refused: %v", err)
	}
	if n := totpCount(t, a, u.ID); n != 3 {
		t.Fatalf("fixture: %d TOTPs, want 3", n)
	}
	if _, err := a.FinishTOTP(ctx, id, e2.ID, e2.Ticket, authenticatorCode(t, e2.URI, time.Now()), mfa.TransportPQ, "ua", "ip"); !errors.Is(err, ErrCredentialLimit) {
		t.Fatalf("a finish past the cap answered %v, want ErrCredentialLimit", err)
	}
	if _, err := a.BeginTOTP(ctx, id, mfa.TransportClassical); !errors.Is(err, ErrCredentialLimit) {
		t.Fatalf("a begin at the cap answered %v, want ErrCredentialLimit", err)
	}
	if n := totpCount(t, a, u.ID); n != 3 {
		t.Fatalf("%d TOTPs after the refusals, want the 3 held", n)
	}
}

// An account above its cap (the cap lowered under what it holds) keeps
// every credential and still signs in with them; it adds none.
func TestAccountAboveTheCredentialCapKeepsItsCredentials(t *testing.T) {
	a, _, _, u := memoryActPods(t)
	_, first := enrollChallengeFixture(t, a, u)
	id := sessionOf(t, a, first)
	checkRecord(t, enrolAnother(t, a, id))
	checkRecord(t, enrolAnother(t, a, id))
	a.maxCredentials = 1
	if err := enrolAnother(t, a, id); !errors.Is(err, ErrCredentialLimit) {
		t.Fatalf("an enrolment above the cap answered %v, want ErrCredentialLimit", err)
	}
	if n := totpCount(t, a, u.ID); n != 3 {
		t.Fatalf("%d TOTPs, want the 3 held before the cap was lowered", n)
	}
	_, err := a.Login(t.Context(), u.Email, challengeFixturePassword, "ua", "ip")
	prompt := mustChallengeOnly(t, LoginResult{}, err, mfa.KindTOTP)
	totps := 0
	for _, c := range prompt.Factors {
		if c.Kind == mfa.KindTOTP {
			totps++
		}
	}
	if totps != 3 {
		t.Fatalf("the sign-in offers %d TOTPs, want the 3 held", totps)
	}
}

// SSO links and second factors share one cap: under a cap of two, a link
// and a TOTP fill it, and both a third credential's link and its TOTP
// enrolment are refused; the link start's check refuses too, and no link
// row is written.
func TestLinksAndFactorsShareTheCredentialCap(t *testing.T) {
	a, _, _, u := memoryActPods(t)
	a.maxCredentials = 2
	ctx := t.Context()
	linkFixture(t, a, signInForAct(t, a, u, challengeFixturePassword), oidc.ExternalUser{Provider: "github", Subject: "one", Email: u.Email})
	checkRecord(t, a.CheckCredentialRoom(ctx, u.ID))
	_, first := enrollChallengeFixture(t, a, u)
	id := sessionOf(t, a, first)
	if err := a.CheckCredentialRoom(ctx, u.ID); !errors.Is(err, ErrCredentialLimit) {
		t.Fatalf("the link start's check at the cap answered %v, want ErrCredentialLimit", err)
	}
	if err := enrolAnother(t, a, id); !errors.Is(err, ErrCredentialLimit) {
		t.Fatalf("a TOTP past the cap answered %v, want ErrCredentialLimit", err)
	}
	two := oidc.ExternalUser{Provider: "github", Subject: "two", Email: u.Email}
	if a.StepUpArmed() {
		p := pendingAccountLink(t, a, id, two.Provider)
		var err error
		ctx, err = a.ResumeLink(ctx, p)
		checkRecord(t, err)
	}
	if _, err := a.ConnectExternal(ctx, two, id.UserID, id.SessionLineage, id.SessionGeneration); !errors.Is(err, ErrCredentialLimit) {
		t.Fatalf("a link past the cap answered %v, want ErrCredentialLimit", err)
	}
	if _, err := a.store.GetOIDCLink(t.Context(), two.Provider, two.Subject); !errors.Is(err, identity.ErrNotFound) {
		t.Fatalf("the refused link left a row: %v", err)
	}
}

// The cap is the configured one: 0 takes DefaultMaxAccountCredentials, a
// positive value replaces it, a negative one is refused.
func TestCredentialCapConfiguration(t *testing.T) {
	base, _, _, _ := memoryActPods(t)
	cfg := Config{Store: base.store, Sessions: base.sessions, Signer: base.signer}
	for _, tc := range []struct {
		set, want int
	}{{0, DefaultMaxAccountCredentials}, {5, 5}, {DefaultMaxAccountCredentials + 6, DefaultMaxAccountCredentials + 6}} {
		cfg.MaxAccountCredentials = tc.set
		s, err := NewService(cfg)
		checkRecord(t, err)
		if s.maxCredentials != tc.want {
			t.Fatalf("MaxAccountCredentials %d: the cap is %d, want %d", tc.set, s.maxCredentials, tc.want)
		}
	}
	cfg.MaxAccountCredentials = -1
	if _, err := NewService(cfg); err == nil {
		t.Fatal("a negative cap was accepted")
	}
	if DefaultMaxAccountCredentials < 10 {
		t.Fatalf("the default cap %d leaves fewer than ten second factors", DefaultMaxAccountCredentials)
	}
}
