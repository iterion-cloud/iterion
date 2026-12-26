package auth

import (
	"context"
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
	return restrictedWorld(t, links, mfa.AAL2)
}

// restrictedWorld is lockedOutWorld with its org requiring minimum of every
// role.
func restrictedWorld(t *testing.T, links int, minimum mfa.Level) (*otpFixture, LoginResult, Identity) {
	t.Helper()
	f := newOTPFixture(t, memoryActPods, false)
	ctx := t.Context()
	requireOfEveryRole(t, f, mfa.PolicySpec{}, minimum)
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
// neither disconnect a link nor remove a factor at the account landing,
// and enrols a TOTP there, begin and finish, one past the cap. A second
// enrolment begun beside it does not finish (the first enrolment ends the
// session that began it), and holding the usable factor, the account is
// refused the next enrolment: the cap is passed by one at most.
func TestAnAccountThatMayOnlyEnrolEnrolsPastTheCredentialCap(t *testing.T) {
	f, res, id := lockedOutWorld(t, DefaultMaxAccountCredentials)
	ctx := accountLanding(t.Context())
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

// requireOfEveryRole puts f's org under a requirement of minimum for every
// role, with spec's other fields, and the platform grace to zero, so a
// sign-in that holds no second factor the org accepts is restricted.
func requireOfEveryRole(t *testing.T, f *otpFixture, spec mfa.PolicySpec, minimum mfa.Level) {
	t.Helper()
	spec.Roles = map[string]mfa.RoleRule{}
	for _, role := range []string{"org:owner", "org:admin", "org:member"} {
		spec.Roles[role] = mfa.RoleRule{Required: boolPtr(true), Minimum: minimum}
	}
	zero := int64(0)
	checkRecord(t, putPolicy(t, f.a, f.actor, mfa.PlatformScope(), mfa.PolicySpec{GraceSeconds: &zero}))
	checkRecord(t, putPolicy(t, f.a, f.actor, mfa.ScopeForOrg(f.u.DefaultOrgID), spec))
	armEnforcementNow(f.a)
	armEnforcementNow(f.b)
}

// relinkThroughSession writes the link of ext through id's session, at the
// link start's check, start and callback, as the settings flow does.
func relinkThroughSession(t *testing.T, s *Service, id Identity, ext oidc.ExternalUser) error {
	t.Helper()
	ctx := t.Context()
	if err := s.CheckCredentialRoom(ctx, id, ext.Provider); err != nil {
		return err
	}
	if s.StepUpArmed() {
		started, err := s.StartLink(ctx, id, ext.Provider)
		if err != nil {
			return err
		}
		ctx, err = s.ResumeLink(ctx, oidc.PendingAuth{LinkStart: started, Provider: ext.Provider, LinkUserID: id.UserID, LinkSessionLineage: id.SessionLineage, LinkSessionGeneration: id.SessionGeneration})
		if err != nil {
			return err
		}
	}
	w, err := s.ConnectExternal(ctx, ext, id.UserID, id.SessionLineage, id.SessionGeneration)
	if err == nil && !w.Created {
		return errors.New("the relink wrote no link")
	}
	return err
}

// The removed identities a restricted session may relink only accumulate:
// each removal no proof authorised appends one, and an owner provokes them
// at will by replaying its own retired refresh token. Under a cap of three,
// the account links eight identities one at a time, each removed by a
// replay; restricted, it relinks them all, and the relinks stop one past
// the cap, at the link start's check and at the callback's write alike. The
// account, which may only enrol, still enrols past them.
func TestRestrictedRelinksStopOnePastTheCredentialCap(t *testing.T) {
	const capped, removed = 3, 8
	f := newOTPFixture(t, memoryActPods, false)
	ctx := t.Context()
	a, b := f.a, f.b
	a.maxCredentials, b.maxCredentials = capped, capped
	a.refreshReuseGrace, b.refreshReuseGrace = 0, 0
	exts := make([]oidc.ExternalUser, removed)
	for i := range exts {
		res, err := a.Login(ctx, f.u.Email, challengeFixturePassword, "ua", "ip")
		checkRecord(t, err)
		id, err := a.signer.Verify(res.AccessToken)
		checkRecord(t, err)
		exts[i] = oidc.ExternalUser{Provider: "github", Subject: fmt.Sprintf("subject-%04d", i), Email: f.u.Email, AuthTime: *f.now}
		linkFixture(t, a, id, exts[i])
		_, err = a.Refresh(ctx, res.RefreshToken, "ua", "ip")
		checkRecord(t, err)
		*f.now = f.now.Add(10 * time.Millisecond)
		if _, err = a.Refresh(ctx, res.RefreshToken, "ua", "ip"); !errors.Is(err, ErrSessionRevoked) {
			t.Fatalf("fixture: the replay %d answered %v, want ErrSessionRevoked", i, err)
		}
		*f.now = f.now.Add(10 * time.Millisecond)
	}
	u, err := a.store.GetUser(ctx, f.u.ID)
	checkRecord(t, err)
	links, err := a.store.ListOIDCLinksByUser(ctx, f.u.ID)
	checkRecord(t, err)
	if len(links) != 0 || u.Provenance == nil || len(u.Provenance.Removed) != removed {
		t.Fatalf("fixture: %d links held, %v removed entries, want 0 and %d", len(links), u.Provenance, removed)
	}
	requireOfEveryRole(t, f, mfa.PolicySpec{}, mfa.AAL2)
	*f.now = f.now.Add(time.Minute)
	res, err := a.Login(ctx, f.u.Email, challengeFixturePassword, "ua", "ip")
	checkRecord(t, err)
	id, err := a.signer.Verify(res.AccessToken)
	checkRecord(t, err)
	if !res.Restricted {
		t.Fatal("fixture: the sign-in is not restricted")
	}
	written := 0
	for i, ext := range exts {
		ext.AuthTime = *f.now
		err := relinkThroughSession(t, a, id, ext)
		switch {
		case err == nil:
			written++
		case !errors.Is(err, ErrCredentialLimit):
			t.Fatalf("relink %d answered %v, want nil or ErrCredentialLimit", i, err)
		}
		*f.now = f.now.Add(10 * time.Millisecond)
	}
	links, err = a.store.ListOIDCLinksByUser(ctx, f.u.ID)
	checkRecord(t, err)
	if written != capped+1 || len(links) != capped+1 {
		t.Fatalf("the restricted session relinked %d of %d removed identities (%d links held) under a cap of %d, want %d", written, removed, len(links), capped, capped+1)
	}
	if err := a.CheckCredentialRoom(ctx, id, "github"); !errors.Is(err, ErrCredentialLimit) {
		t.Fatalf("the link start's check one past the cap answered %v, want ErrCredentialLimit", err)
	}
	// The callback's write holds the bound on its own: the link start's
	// check is not the only gate.
	ext := exts[removed-1]
	ext.AuthTime = *f.now
	cctx := ctx
	if a.StepUpArmed() {
		started, err := a.StartLink(ctx, id, ext.Provider)
		checkRecord(t, err)
		cctx, err = a.ResumeLink(ctx, oidc.PendingAuth{LinkStart: started, Provider: ext.Provider, LinkUserID: id.UserID, LinkSessionLineage: id.SessionLineage, LinkSessionGeneration: id.SessionGeneration})
		checkRecord(t, err)
	}
	if _, err := a.ConnectExternal(cctx, ext, id.UserID, id.SessionLineage, id.SessionGeneration); !errors.Is(err, ErrCredentialLimit) {
		t.Fatalf("the callback's relink one past the cap answered %v, want ErrCredentialLimit", err)
	}
	e, err := a.BeginTOTP(ctx, id, mfa.TransportPQ)
	if err != nil {
		t.Fatalf("the account that may only enrol, one past the cap, did not begin its enrolment: %v", err)
	}
	if _, err := a.FinishTOTP(ctx, id, e.ID, e.Ticket, authenticatorCode(t, e.URI, *f.now), mfa.TransportPQ, "ua", "ip"); err != nil {
		t.Fatalf("the account that may only enrol, one past the cap, did not finish its enrolment: %v", err)
	}
}

// accountLanding is the landing every /api/me/mfa/* route gives its
// request (pkg/server admitLanding): the account scope, whatever team or
// org the token names. The enrolment and removal tests below run there,
// as their routes do.
func accountLanding(ctx context.Context) context.Context {
	return WithLanding(ctx, mfa.AccountScope())
}

// orgRefusedWorld holds capped classical TOTPs, enrolled at a cap of
// capped, and links SSO links beside them; its org then requires aal2 and
// the PQ transport of every role, so its sign-in with a classical TOTP is
// restricted at the org and its teams. It returns the fixture, the first
// TOTP and that sign-in's session.
func orgRefusedWorld(t *testing.T, capped, links int) (*otpFixture, mfa.Enrollment, Identity) {
	t.Helper()
	f := newOTPFixture(t, memoryActPods, false)
	ctx := t.Context()
	a := f.a
	a.maxCredentials, f.b.maxCredentials = capped, capped
	res, err := a.Login(ctx, f.u.Email, challengeFixturePassword, "ua", "ip")
	checkRecord(t, err)
	id, err := a.signer.Verify(res.AccessToken)
	checkRecord(t, err)
	var first mfa.Enrollment
	for j := 0; j < capped; j++ {
		e, err := a.BeginTOTP(ctx, id, mfa.TransportClassical)
		checkRecord(t, err)
		r, err := a.FinishTOTP(ctx, id, e.ID, e.Ticket, authenticatorCode(t, e.URI, *f.now), mfa.TransportClassical, "ua", "ip")
		checkRecord(t, err)
		if j == 0 {
			first, id = e, sessionOf(t, a, r)
		}
		*f.now = f.now.Add(31 * time.Second)
	}
	for j := 0; j < links; j++ {
		checkRecord(t, a.store.UpsertOIDCLink(ctx, identity.OIDCLink{UserID: f.u.ID, Provider: "github", ProviderUserID: fmt.Sprintf("subject-%04d", j), Email: f.u.Email, CreatedAt: f.now.Add(-time.Hour)}))
	}
	requireOfEveryRole(t, f, mfa.PolicySpec{RequirePQTransport: boolPtr(true)}, mfa.AAL2)
	*f.now = f.now.Add(time.Minute)
	_, err = a.Login(ctx, f.u.Email, challengeFixturePassword, "ua", "ip")
	prompt := mustChallengeOnly(t, LoginResult{}, err, mfa.KindTOTP)
	*f.now = f.now.Add(31 * time.Second)
	res, err = a.VerifySecondFactor(ctx, prompt.Ticket, mfa.KindTOTP, first.ID, authenticatorCode(t, first.URI, *f.now), "ua", "ip")
	checkRecord(t, err)
	id, err = a.signer.Verify(res.AccessToken)
	checkRecord(t, err)
	if !res.Restricted || totpCount(t, a, f.u.ID) != capped {
		t.Fatalf("fixture: restricted %t, %d TOTPs", res.Restricted, totpCount(t, a, f.u.ID))
	}
	return f, first, id
}

// An account whose org refuses the second factors it holds is restricted
// at its sign-in, but not at the account landing: there the account is
// held to the org's minimum only, which its TOTPs meet under the
// platform's acceptance (ADR-191 Rule 9). Holding its cap of three
// classical TOTPs under an org that requires aal2 and the PQ transport,
// its enrolment is refused at the cap, and it frees a slot by removing a
// factor, which the cap then no longer refuses.
func TestAnAccountWhoseOrgRefusesItsFactorsFreesASlotAtTheCredentialCap(t *testing.T) {
	const capped = 3
	f, first, id := orgRefusedWorld(t, capped, 0)
	ctx := accountLanding(t.Context())
	a := f.a
	if _, v, err := a.StandingFor(ctx, id, mfa.EnrollFactor); err != nil || v.Restricted() {
		t.Fatalf("fixture: the session is restricted at the account landing (%v)", err)
	}
	if _, err := a.BeginTOTP(ctx, id, mfa.TransportPQ); !errors.Is(err, ErrCredentialLimit) {
		t.Fatalf("an enrolment at the cap answered %v, want ErrCredentialLimit", err)
	}
	if _, err := a.RemoveFactor(ctx, id, first.ID, "ua", "ip"); err != nil {
		t.Fatalf("the session could not remove a factor at the account landing: %v", err)
	}
	if n := totpCount(t, a, f.u.ID); n != capped-1 {
		t.Fatalf("%d TOTPs after the removal, want %d", n, capped-1)
	}
	if _, err := a.BeginTOTP(ctx, id, mfa.TransportPQ); errors.Is(err, ErrCredentialLimit) {
		t.Fatalf("an enrolment after the removal answered %v: the freed slot is still refused", err)
	}
}

// The enrolment exemption is the restricted session's: a full session at
// the cap, holding links and no second factor, may disconnect a link, so its
// enrolment is refused at the cap.
func TestAFullSessionAtTheCredentialCapIsRefusedItsEnrolment(t *testing.T) {
	a, _, _, u := memoryActPods(t)
	a.maxCredentials = 2
	id := signInForAct(t, a, u, challengeFixturePassword)
	for j := 0; j < 2; j++ {
		linkFixture(t, a, id, oidc.ExternalUser{Provider: "github", Subject: fmt.Sprintf("subject-%d", j), Email: u.Email})
	}
	if _, err := a.BeginTOTP(accountLanding(t.Context()), id, mfa.TransportPQ); !errors.Is(err, ErrCredentialLimit) {
		t.Fatalf("a full session at the cap began an enrolment: %v, want ErrCredentialLimit", err)
	}
}

// An account that may only enrol and is not enrolled enrols once, however
// far past the cap the links it held before the cap applied take it: under
// a cap of two, with four links and no second factor, its restricted
// session enrols a TOTP at the account landing (five held). A second
// enrolment begun beside the first does not finish, and once the account
// is enrolled its next sign-in, full, is refused the next enrolment.
func TestALegacyAccountPastTheCredentialCapEnrolsOnce(t *testing.T) {
	const capped, links = 2, 4
	f := newOTPFixture(t, memoryActPods, false)
	a := f.a
	a.maxCredentials, f.b.maxCredentials = capped, capped
	ctx := accountLanding(t.Context())
	requireOfEveryRole(t, f, mfa.PolicySpec{}, mfa.AAL2)
	for j := 0; j < links; j++ {
		checkRecord(t, a.store.UpsertOIDCLink(ctx, identity.OIDCLink{UserID: f.u.ID, Provider: "github", ProviderUserID: fmt.Sprintf("subject-%04d", j), Email: f.u.Email, CreatedAt: f.now.Add(-time.Hour)}))
	}
	*f.now = f.now.Add(time.Minute)
	res, err := a.Login(ctx, f.u.Email, challengeFixturePassword, "ua", "ip")
	checkRecord(t, err)
	id, err := a.signer.Verify(res.AccessToken)
	checkRecord(t, err)
	if !res.Restricted {
		t.Fatal("fixture: the sign-in is not restricted")
	}
	if err := a.UnlinkExternal(WithIdentity(ctx, id), f.u.ID, "github", "subject-0000"); !errors.Is(err, ErrRestricted) {
		t.Fatalf("fixture: the restricted session disconnected a link: %v", err)
	}
	e, err := a.BeginTOTP(ctx, id, mfa.TransportPQ)
	if err != nil {
		t.Fatalf("the enrolment of an account holding %d links under a cap of %d and no second factor did not start: %v", links, capped, err)
	}
	e2, err := a.BeginTOTP(ctx, id, mfa.TransportPQ)
	checkRecord(t, err)
	r, err := a.FinishTOTP(ctx, id, e.ID, e.Ticket, authenticatorCode(t, e.URI, *f.now), mfa.TransportPQ, "ua", "ip")
	if err != nil {
		t.Fatalf("the enrolment of an account holding %d links under a cap of %d and no second factor did not finish: %v", links, capped, err)
	}
	if _, err := a.FinishTOTP(ctx, id, e2.ID, e2.Ticket, authenticatorCode(t, e2.URI, *f.now), mfa.TransportPQ, "ua", "ip"); err == nil {
		t.Fatal("a second enrolment begun beside the first finished")
	}
	if n := totpCount(t, a, f.u.ID); n != 1 {
		t.Fatalf("%d TOTPs after the enrolments, want 1", n)
	}
	next := sessionOf(t, a, r)
	if _, v, err := a.StandingFor(ctx, next, mfa.EnrollFactor); err != nil || v.Restricted() {
		t.Fatalf("fixture: the session the enrolment minted is restricted (%v)", err)
	}
	if _, err := a.BeginTOTP(ctx, next, mfa.TransportPQ); !errors.Is(err, ErrCredentialLimit) {
		t.Fatalf("the enrolled account, %d past the cap, began another enrolment: %v, want ErrCredentialLimit", links+1-capped, err)
	}
}

// The exemption of an enrolled account passes the cap by a bounded
// amount. No /api/me/mfa/* route reaches it: there the account is held to
// its orgs' minima under the platform's acceptance, so an enrolled account
// restricted to "enrol" is not restricted at that landing (see
// TestAnAccountWhoseOrgRefusesItsFactorsFreesASlotAtTheCredentialCap). Its
// org's landing reaches it: the account of orgRefusedWorld, holding its
// cap of three TOTPs and as many links again as listed, enrols there at
// the cap and one past it, and is refused two past it.
func TestTheEnrolledExemptionStopsTwoPastTheCredentialCapAtAnOrgLanding(t *testing.T) {
	const capped = 3
	for _, tc := range []struct {
		links int
		want  error
	}{{0, nil}, {1, nil}, {2, ErrCredentialLimit}} {
		f, _, id := orgRefusedWorld(t, capped, tc.links)
		ctx := WithLanding(t.Context(), mfa.ScopeForOrg(f.u.DefaultOrgID))
		if _, v, err := f.a.StandingFor(ctx, id, mfa.EnrollFactor); err != nil || !v.Restricted() {
			t.Fatalf("fixture: %d links: the session is not restricted at its org (%v)", tc.links, err)
		}
		e, err := f.a.BeginTOTP(ctx, id, mfa.TransportPQ)
		if !errors.Is(err, tc.want) {
			t.Fatalf("an enrolled account that may only enrol, holding %d under a cap of %d, began its enrolment with %v, want %v", capped+tc.links, capped, err, tc.want)
		}
		if err != nil {
			continue
		}
		if _, err := f.a.FinishTOTP(ctx, id, e.ID, e.Ticket, authenticatorCode(t, e.URI, *f.now), mfa.TransportPQ, "ua", "ip"); err != nil {
			t.Fatalf("holding %d under a cap of %d, the begun enrolment did not finish: %v", capped+tc.links, capped, err)
		}
	}
}

// The enrolment exemption is the session's that may only enrol: a session
// restricted for another reason is refused its enrolment at the cap. Its org
// requires a phishing-resistant factor, which no TOTP meets: at the org's
// landing the restriction reads "no_method"; at the account landing, where
// no method the platform arms meets that requirement, the account is not
// held to it, so the session is not restricted there, is refused its
// enrolment at the cap and disconnects a link to free a slot.
func TestARestrictionOtherThanEnrolKeepsTheCredentialCap(t *testing.T) {
	f, res, id := restrictedWorld(t, DefaultMaxAccountCredentials, mfa.PhishingResistant)
	org := WithLanding(t.Context(), mfa.ScopeForOrg(f.u.DefaultOrgID))
	u, err := f.a.store.GetUser(org, f.u.ID)
	checkRecord(t, err)
	_, a, err := f.a.facts(org, u)
	checkRecord(t, err)
	r := mfa.Request{Account: a, Scope: mfa.ScopeForOrg(f.u.DefaultOrgID)}
	_, err = f.a.resolvePolicy(org, u, &r)
	checkRecord(t, err)
	reason := r.Policy.Restriction(a)
	if _, v, err := f.a.StandingFor(org, id, mfa.EnrollFactor); err != nil || !v.Restricted() || !res.Restricted || reason != "no_method" {
		t.Fatalf("fixture: restricted %t at the org (%v), reason %q, want no_method", res.Restricted, err, reason)
	}
	if _, err := f.a.BeginTOTP(org, id, mfa.TransportPQ); !errors.Is(err, ErrCredentialLimit) {
		t.Fatalf("a session restricted for %q at its org, at the cap, began an enrolment: %v, want ErrCredentialLimit", reason, err)
	}
	ctx := accountLanding(t.Context())
	if _, v, err := f.a.StandingFor(ctx, id, mfa.EnrollFactor); err != nil || v.Restricted() {
		t.Fatalf("fixture: the session is restricted at the account landing (%v)", err)
	}
	if _, err := f.a.BeginTOTP(ctx, id, mfa.TransportPQ); !errors.Is(err, ErrCredentialLimit) {
		t.Fatalf("at the account landing, at the cap, the session began an enrolment: %v, want ErrCredentialLimit", err)
	}
	if err := f.a.UnlinkExternal(WithIdentity(ctx, id), f.u.ID, "github", "subject-0000"); err != nil {
		t.Fatalf("at the account landing, the session could not disconnect a link: %v", err)
	}
}
