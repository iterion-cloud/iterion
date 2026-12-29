package auth

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// Match the synthetic account created by adminActServices. Only these
// fixtures know the plaintext and authenticator enrollment.
const challengeFixturePassword = "synthetic fixture only"

func enrollChallengeFixture(t *testing.T, s *Service, u identity.User) (mfa.Enrollment, FactorResult) {
	t.Helper()
	ctx := t.Context()
	session, err := s.Login(ctx, u.Email, challengeFixturePassword, "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.signer.Verify(session.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	e, err := s.BeginTOTP(ctx, id, mfa.TransportClassical)
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.FinishTOTP(ctx, id, e.ID, e.Ticket, authenticatorCode(t, e.URI, time.Now()), mfa.TransportClassical, "ua", "ip")
	if err != nil || len(result.Codes) != 10 || result.Session == nil {
		t.Fatalf("fixture enrollment: %v", err)
	}
	return e, result
}

func mustChallengeOnly(t *testing.T, result LoginResult, err error, want mfa.Kind) mfa.Prompt {
	t.Helper()
	var ask *ChallengeError
	if !errors.As(err, &ask) || !slices.Contains(ask.Prompt.Methods, want) || ask.Prompt.Ticket == "" || result.AccessToken != "" || result.RefreshToken != "" || result.User.ID != "" {
		t.Fatalf("expected %s challenge without a session: %v", want, err)
	}
	return ask.Prompt
}

type challengeHistory struct {
	actHistory
	fail  error
	calls int
}

func (h *challengeHistory) insert(ctx context.Context, r actRecord) error {
	h.calls++
	if h.fail != nil {
		err := h.fail
		h.fail = nil
		return err
	}
	return h.actHistory.insert(ctx, r)
}

func TestFinalRecoveryCodeTransaction(t *testing.T) {
	ctx := t.Context()
	a, b, _, target := adminActServices(t)
	e, result := enrollChallengeFixture(t, a, target)
	id, err := a.signer.Verify(result.Session.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.RemoveFactor(ctx, id, e.ID, "ua", "ip"); err != nil {
		t.Fatal(err)
	}
	challenge := func() mfa.Prompt {
		session, err := a.Login(ctx, target.Email, challengeFixturePassword, "ua", "ip")
		return mustChallengeOnly(t, session, err, mfa.KindRecovery)
	}
	account := func() identity.User {
		u, err := a.store.GetUser(ctx, target.ID)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	before := account()
	for i, code := range result.Codes[:len(result.Codes)-1] {
		prompt := challenge()
		opened, err := b.VerifySecondFactor(ctx, prompt.Ticket, mfa.KindRecovery, "", code, "ua", "ip")
		if err != nil || opened.AccessToken == "" || opened.Replayed {
			t.Fatalf("non-terminal answer %d: %v", i, err)
		}
	}
	if next := account(); next.CredentialVersion != before.CredentialVersion || next.ProtectionVersion != before.ProtectionVersion {
		t.Fatal("ordinary use became a credential act")
	}
	one, other := challenge(), challenge()
	finalCode := result.Codes[len(result.Codes)-1]
	key, err := WithActID(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	answer := func(s *Service, ticket string) (LoginResult, error) {
		return s.VerifySecondFactor(key, ticket, mfa.KindRecovery, "", finalCode, "ua", "ip")
	}
	history := &challengeHistory{actHistory: a.records.acts.history, fail: ErrCredentialNotDurable}
	a.records.acts.history = history
	if r, err := answer(a, one.Ticket); !errors.Is(err, ErrCredentialNotDurable) || r.AccessToken != "" || r.RefreshToken != "" || r.Replayed {
		t.Fatal("released credentials on aborted history insert")
	}
	batch, err := a.records.store.Recovery(ctx, target.ID)
	if err != nil || len(batch.Digests) != 1 || account().CredentialVersion != before.CredentialVersion {
		t.Fatal("aborted final-code act modified account or batch")
	}
	history.fail = ErrCredentialConflict
	r, err := answer(b, one.Ticket)
	if err != nil || r.AccessToken == "" || r.Replayed || history.calls != 3 {
		t.Fatalf("last code not committed after write conflict: %v", err)
	}
	after := account()
	if after.CredentialVersion != before.CredentialVersion+1 || after.ProtectionVersion != before.ProtectionVersion+1 || before.Provenance.Sticky || after.Provenance.Sticky {
		t.Fatal("W808: final answer must advance both versions without adding unearned protection")
	}
	if batch, err = a.records.store.Recovery(ctx, target.ID); err != nil || batch.ID != "" {
		t.Fatal("terminal batch survived")
	}
	local := &testHistory{actHistory: history, localOnly: true}
	b.records.acts.history = local
	if r, err = answer(a, one.Ticket); !errors.Is(err, ErrCredentialNotDurable) || r.Replayed || r.AccessToken != "" {
		t.Fatal("local receipt treated as durable")
	}
	local.localOnly = false
	r, err = answer(b, one.Ticket)
	if err != nil || !r.Replayed || r.AccessToken != "" || r.RefreshToken != "" || r.User.ID != "" || history.calls != 3 {
		t.Fatal("durable replay must answer a receipt only")
	}
	if r, err = answer(a, other.Ticket); !errors.Is(err, ErrIdempotencyKeyMismatch) || r.Replayed {
		t.Fatalf("receipt crossed unrelated challenges: %v", err)
	}
	if r, err = b.VerifySecondFactor(key, one.Ticket, mfa.KindRecovery, "other", finalCode, "ua", "ip"); !errors.Is(err, ErrIdempotencyKeyMismatch) || r.Replayed {
		t.Fatal("receipt crossed factors")
	}
	if r, err = b.VerifySecondFactor(ctx, one.Ticket, mfa.KindRecovery, "", finalCode, "ua", "ip"); err == nil || r.AccessToken != "" {
		t.Fatal("consumed ticket opened twice")
	}
	if account().CredentialVersion != after.CredentialVersion {
		t.Fatal("replay bumped credential version")
	}
}

func markSSOFixture(t *testing.T, s *Service, u identity.User) identity.OIDCLink {
	t.Helper()
	ctx := t.Context()
	u, err := s.store.GetUser(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	link := identity.OIDCLink{UserID: u.ID, Provider: "github", ProviderUserID: "test-subject", CreatedAt: time.Now().UTC().Truncate(time.Millisecond)}
	link.Provenance = link.BindLink(mfa.Credential{Version: 1, Anchors: mfa.Anchors{mfa.Mail}, Unproven: true}, link.CreatedAt)
	if err = s.store.UpsertOIDCLink(ctx, link); err != nil {
		t.Fatal(err)
	}
	u.Provenance.RecordLink(link, link.CreatedAt, 0)
	u.Provenance.Marked, u.Provenance.Password.Designated = true, true
	if _, err = s.store.PatchUser(ctx, u.ID, identity.UserPatch{Provenance: u.Provenance}); err != nil {
		t.Fatal(err)
	}
	return link
}

func ssoChallenge(t *testing.T, s *Service, link identity.OIDCLink) mfa.Prompt {
	t.Helper()
	ctx := t.Context()
	root, err := NewSessionRoot(ctx, s.sessions, link.UserID)
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.store.GetUser(ctx, link.UserID)
	if err != nil {
		t.Fatal(err)
	}
	lc, err := s.prepareLogin(ctx, u, "")
	if err != nil {
		t.Fatal(err)
	}
	proof, err := s.primary(ctx, u, link.Provenance.Credential.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.opening(ctx, lc, root, proof)
	return mustChallengeOnly(t, LoginResult{}, err, mfa.KindPassword)
}

func TestSSOChallengePassword(t *testing.T) {
	ctx := t.Context()
	a, b, _, u := adminActServices(t)
	link := markSSOFixture(t, a, u)
	check := func(s *Service, ticket, password string) (LoginResult, error) {
		return s.VerifySecondFactor(ctx, ticket, mfa.KindPassword, "password", password, "ua", "ip")
	}
	prompt := ssoChallenge(t, a, link)
	if _, err := b.VerifySecondFactor(ctx, prompt.Ticket, mfa.KindTOTP, "password", "123456", "ua", "ip"); !errors.Is(err, mfa.ErrBadCode) {
		t.Fatal("accepted method outside offer")
	}
	if r, err := check(b, prompt.Ticket, "incorrect"); !errors.Is(err, ErrInvalidCredentials) || r.AccessToken != "" {
		t.Fatalf("wrong password answered %v", err)
	}
	if r, err := check(b, prompt.Ticket, challengeFixturePassword); err != nil || r.AccessToken == "" || r.Restricted {
		t.Fatalf("password beside SSO proof: %v", err)
	}
	if r, err := check(a, prompt.Ticket, challengeFixturePassword); err == nil || r.AccessToken != "" {
		t.Fatal("replayed SSO password challenge")
	}
	prompt = ssoChallenge(t, a, link)
	if err := a.store.DeleteOIDCLink(ctx, link.Provider, link.ProviderUserID); err != nil {
		t.Fatal(err)
	}
	if r, err := check(b, prompt.Ticket, challengeFixturePassword); err == nil || r.AccessToken != "" {
		t.Fatal("removed link still opened a session")
	}
}

func TestSSOChallengeContinuation(t *testing.T) {
	a, b, _, u := adminActServices(t)
	checkSSOContinuation(t, a, b, u)
}
func checkSSOContinuation(t *testing.T, a, b *Service, u identity.User) {
	t.Helper()
	ctx := t.Context()
	_, enrolled := enrollChallengeFixture(t, a, u)
	link := markSSOFixture(t, a, u)
	prompt := ssoChallenge(t, a, link)
	before, err := b.records.factors.BindingFor(ctx, prompt.Ticket, false)
	if err != nil {
		t.Fatal(err)
	}
	r, err := b.VerifySecondFactor(ctx, prompt.Ticket, mfa.KindPassword, "password", challengeFixturePassword, "ua", "ip")
	next := mustChallengeOnly(t, r, err, mfa.KindRecovery)
	if next.Ticket == prompt.Ticket || next.ExpiresAt.After(prompt.ExpiresAt) || slices.Contains(next.Methods, mfa.KindPassword) {
		t.Fatal("continuation reset deadline or kept password option")
	}
	if _, err = a.records.factors.BindingFor(ctx, prompt.Ticket, false); !errors.Is(err, mfa.ErrExpiredChallenge) {
		t.Fatal("the previous challenge still stands")
	}
	bound, err := a.records.factors.BindingFor(ctx, next.Ticket, false)
	if err != nil || bound.Password == nil || bound.Password.FactorID != "password" || bound.Root != before.Root || bound.Generation != before.Generation || bound.Scope != before.Scope || bound.Primary.FactorID != before.Primary.FactorID {
		t.Fatal("continuation lost its proof or destination")
	}
	r, err = a.VerifySecondFactor(ctx, next.Ticket, mfa.KindRecovery, "", enrolled.Codes[0], "ua", "ip")
	if err != nil || r.AccessToken == "" || r.Restricted {
		t.Fatalf("continued proof failed: %v", err)
	}
	id, err := a.signer.Verify(r.AccessToken)
	if err != nil || id.SessionLineage != before.Root {
		t.Fatal("opened a different root")
	}
}
