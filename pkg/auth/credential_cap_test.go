package auth

import (
	"errors"
	"fmt"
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
	pre := signInForAct(t, a, u, challengeFixturePassword)
	linkFixture(t, a, pre, oidc.ExternalUser{Provider: "github", Subject: "one", Email: u.Email})
	checkRecord(t, a.CheckCredentialRoom(ctx, pre, "github"))
	_, first := enrollChallengeFixture(t, a, u)
	id := sessionOf(t, a, first)
	if err := a.CheckCredentialRoom(ctx, id, "github"); !errors.Is(err, ErrCredentialLimit) {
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

// lockedOutWorld is an account that may only enrol, at the default cap: its
// org requires aal2 of every role, it holds no second factor, and it holds
// links SSO links (rows written before the cap, or under a higher
// override). It returns the fixture and the session its password sign-in
// minted.
func lockedOutWorld(t *testing.T, links int) (*otpFixture, LoginResult, Identity) {
	t.Helper()
	f := newOTPFixture(t, memoryActPods, false)
	ctx := t.Context()
	spec := mfa.PolicySpec{Roles: map[string]mfa.RoleRule{}}
	for _, role := range []string{"org:owner", "org:admin", "org:member"} {
		spec.Roles[role] = mfa.RoleRule{Required: boolPtr(true), Minimum: mfa.AAL2}
	}
	zero := int64(0)
	checkRecord(t, putPolicy(t, f.a, f.actor, mfa.PlatformScope(), mfa.PolicySpec{GraceSeconds: &zero}))
	checkRecord(t, putPolicy(t, f.a, f.actor, mfa.ScopeForOrg(f.u.DefaultOrgID), spec))
	armEnforcementNow(f.a)
	armEnforcementNow(f.b)
	for j := 0; j < links; j++ {
		checkRecord(t, f.a.store.UpsertOIDCLink(ctx, identity.OIDCLink{UserID: f.u.ID, Provider: "github", ProviderUserID: fmt.Sprintf("subject-%04d", j), Email: f.u.Email, CreatedAt: f.now.Add(-time.Hour)}))
	}
	*f.now = f.now.Add(time.Minute)
	res, err := f.a.Login(ctx, f.u.Email, challengeFixturePassword, "ua", "ip")
	checkRecord(t, err)
	id, err := f.a.signer.Verify(res.AccessToken)
	checkRecord(t, err)
	return f, res, id
}

// The cap leaves an account that may only enrol a way out: at the default
// cap of 14, held as SSO links, the account signs in restricted, may
// neither disconnect a link nor remove a factor, and enrols a TOTP, begin
// and finish, one past the cap. A second enrolment begun beside it does not
// finish (the first enrolment ends the session that began it), and holding
// the usable factor, the account is refused the next enrolment: the cap is
// passed by one at most.
func TestAnAccountThatMayOnlyEnrolEnrolsPastTheCredentialCap(t *testing.T) {
	f, res, id := lockedOutWorld(t, DefaultMaxAccountCredentials)
	ctx := t.Context()
	if !res.Restricted || f.a.maxCredentials != DefaultMaxAccountCredentials {
		t.Fatalf("fixture: restricted %t, cap %d", res.Restricted, f.a.maxCredentials)
	}
	if err := f.a.UnlinkExternal(WithIdentity(ctx, id), f.u.ID, "github", "subject-0000"); !errors.Is(err, ErrRestricted) {
		t.Fatalf("the restricted session disconnected a link: %v", err)
	}
	if _, err := f.a.RemoveFactor(ctx, id, "nothing", "ua", "ip"); !errors.Is(err, ErrRestricted) {
		t.Fatalf("the restricted session reached a factor removal: %v", err)
	}
	e, err := f.a.BeginTOTP(ctx, id, mfa.TransportPQ)
	if err != nil {
		t.Fatalf("the enrolment of an account holding no usable second factor, at the cap, did not start: %v", err)
	}
	// A second enrolment begun beside the first one.
	e2, err := f.a.BeginTOTP(ctx, id, mfa.TransportClassical)
	checkRecord(t, err)
	r, err := f.a.FinishTOTP(ctx, id, e.ID, e.Ticket, authenticatorCode(t, e.URI, *f.now), mfa.TransportPQ, "ua", "ip")
	if err != nil {
		t.Fatalf("the enrolment of an account holding no usable second factor, at the cap, did not finish: %v", err)
	}
	_, err = f.a.FinishTOTP(ctx, id, e2.ID, e2.Ticket, authenticatorCode(t, e2.URI, *f.now), mfa.TransportClassical, "ua", "ip")
	if !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("a second enrolment past the cap answered %v, want ErrSessionRevoked", err)
	}
	if n := totpCount(t, f.a, f.u.ID); n != 1 {
		t.Fatalf("%d TOTPs after the enrolment, want 1", n)
	}
	next := sessionOf(t, f.a, r)
	if _, err := f.a.BeginTOTP(ctx, next, mfa.TransportPQ); !errors.Is(err, ErrCredentialLimit) {
		t.Fatalf("an account holding a usable second factor above the cap began an enrolment: %v, want ErrCredentialLimit", err)
	}
}

// The restricted relink of an identity a removal took restores it, at the
// cap: after an admin reset and a mail recovery, the restricted session
// starts and writes the relink of the removed identity while the account
// holds its cap of links, and still links no other subject.
func TestRestrictedRelinkPassesTheCredentialCap(t *testing.T) {
	a, b, admin, u := memoryActPods(t)
	ctx := t.Context()
	id := signInForAct(t, a, u, challengeFixturePassword)
	ext := oidc.ExternalUser{Provider: "github", Subject: "one", Email: u.Email}
	w := linkFixture(t, a, id, ext)
	checkRecord(t, b.UndoLinkWrite(ctx, w))
	u, err := b.store.GetUser(ctx, u.ID)
	checkRecord(t, err)
	reset, err := b.ResetAccount(ctx, admin, u)
	checkRecord(t, err)
	_, err = a.ChangePasswordPending(ctx, u.Email, reset.Temporary, replacementPassword, "ua", "ip")
	checkRecord(t, err)
	askReset(t, a, u)
	change, err := a.ConfirmPasswordReset(ctx, "synthetic", "mail-recovery-new", "ua", "ip")
	checkRecord(t, err)
	id, err = a.signer.Verify(change.AccessToken)
	checkRecord(t, err)
	if !change.Restricted || !a.MayProveRemovedLink(ctx, id, ext.Provider) {
		t.Fatal("fixture: the session may not prove the removed identity")
	}
	for j := 0; j < 2; j++ {
		checkRecord(t, a.store.UpsertOIDCLink(ctx, identity.OIDCLink{UserID: u.ID, Provider: "gitlab", ProviderUserID: fmt.Sprintf("legacy-%d", j), Email: u.Email, CreatedAt: time.Now().Add(-time.Hour)}))
	}
	a.maxCredentials, b.maxCredentials = 2, 2
	if err := a.CheckCredentialRoom(ctx, id, "gitlab"); !errors.Is(err, ErrCredentialLimit) {
		t.Fatalf("fixture: the account is not at its cap: %v", err)
	}
	if err := a.CheckCredentialRoom(ctx, id, ext.Provider); err != nil {
		t.Fatalf("the restricted relink's start at the cap answered %v", err)
	}
	other := ext
	other.Subject = "different"
	if _, err = a.ConnectExternal(ctx, other, id.UserID, id.SessionLineage, id.SessionGeneration); !errors.Is(err, ErrRestricted) {
		t.Fatalf("a different subject at the cap: %v, want ErrRestricted", err)
	}
	linkFixture(t, a, id, ext)
}
