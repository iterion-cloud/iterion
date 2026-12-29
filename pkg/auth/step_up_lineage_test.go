package auth

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// Keep the presented credential alive past the compiled proof age. Both
// pods use the same test clock and separate factor services.
func proofClock(t *testing.T, a, b *Service) *time.Time {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Millisecond)
	for _, s := range []*Service{a, b} {
		s.now = func() time.Time { return now }
		s.signer.accessTTL = 2 * time.Hour
		factors, err := mfa.NewService(s.records.store, s.records.acts.ring.(mfa.KeyRing), mfa.Options{Now: s.now, RecordsArmed: s.records.Armed})
		checkRecord(t, err)
		s.records.factors = factors
	}
	return &now
}

func enrollAction(id Identity) mfa.Action {
	return mfa.Action{Operation: "enroll-totp", Target: id.UserID, Scope: mfa.AccountScope(), Category: mfa.AccountSecurity, Use: mfa.Enroll}
}

func requireStep(t *testing.T, s *Service, id Identity, action mfa.Action, want mfa.Kind, links LinkCapabilities) mfa.Prompt {
	t.Helper()
	ctx, err := WithActID(t.Context(), "")
	checkRecord(t, err)
	_, err = s.PlanAction(ctx, id, action)
	bound, ok := StepUpAction(err)
	if !ok || !errors.Is(err, ErrStepUp) {
		t.Fatal("wanted a bound proof requirement")
	}
	step, err := s.IssueStepUp(ctx, id, bound, links)
	checkRecord(t, err)
	if step.Challenge == nil || step.ActID != ActID(ctx) || step.Scope != bound.Scope || step.Category != bound.Category ||
		!slices.Contains(step.Challenge.Methods, want) || step.Challenge.Ticket == "" || step.Challenge.ExpiresAt.After(id.ExpiresAt) {
		t.Fatal("missing eligible challenge or wrong destination, expiry or request id")
	}
	return *step.Challenge
}

func openedStep(t *testing.T, a *Service, u identity.User) (LoginResult, Identity) {
	t.Helper()
	res, err := a.Login(t.Context(), u.Email, challengeFixturePassword, "ua", "ip")
	checkRecord(t, err)
	id, err := a.signer.Verify(res.AccessToken)
	checkRecord(t, err)
	return res, id
}

func armProofs(now time.Time, pods ...*Service) {
	for _, s := range pods {
		s.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return now.Add(-time.Hour), now.Add(-time.Minute), true })
		s.SetStepUpObserver(func() (time.Time, time.Time, bool) { return now.Add(-time.Second), now, true })
	}
}

func TestStepUpLineage(t *testing.T) {
	t.Run("W125/LegacyLink", legacyProof)
	stepUpLineage(t, memoryActPods)
}

func TestMongoStepUpLineage(t *testing.T) { stepUpLineage(t, mongoActPods) }

func stepUpLineage(t *testing.T, pods atomicPods) {
	stepUpHistories(t, pods)
	t.Run("W114/LastCodeReceiptFromSuccessor", func(t *testing.T) {
		// A step-up answered with the last recovery code ends the caller's
		// lineage. The receipt is bound to the account and the ticket, never
		// to the retired lineage: the successor and a new sign-in presenting
		// the same act id both read it, and it shows no credential (§8,
		// Atomicity).
		a, b, _, u := pods(t)
		now := proofClock(t, a, b)
		offer, enrolled := enrollChallengeFixture(t, a, u)
		id, err := b.signer.Verify(enrolled.Session.AccessToken)
		checkRecord(t, err)
		ctx := t.Context()
		var key context.Context
		var ticket, code string
		var old Identity
		var successor Identity
		for i, c := range enrolled.Codes {
			*now = now.Add(16 * time.Minute)
			id.ExpiresAt = now.Add(time.Hour)
			p := requireStep(t, a, id, enrollAction(id), mfa.KindRecovery, nil)
			k, err := WithActID(ctx, "")
			checkRecord(t, err)
			out, err := b.VerifyStepUp(k, id, p.Ticket, mfa.KindRecovery, "", c, "ua", "ip")
			checkRecord(t, err)
			if i == len(enrolled.Codes)-1 {
				key, ticket, code, old = k, p.Ticket, c, id
				successor, err = a.signer.Verify(out.AccessToken)
				checkRecord(t, err)
				break
			}
			id, err = a.signer.Verify(out.AccessToken)
			checkRecord(t, err)
		}
		expectEnded(t, a, old)
		replay, err := a.VerifyStepUp(key, successor, ticket, mfa.KindRecovery, "", code, "ua", "ip")
		if err != nil || !replay.Replayed || replay.AccessToken != "" || replay.RefreshToken != "" {
			t.Fatalf("the successor's retry did not read the receipt: replayed=%v err=%v", replay.Replayed, err)
		}
		first, err := a.Login(ctx, u.Email, challengeFixturePassword, "ua", "ip")
		prompt := mustChallengeOnly(t, first, err, mfa.KindTOTP)
		*now = now.Add(time.Second)
		fresh, err := a.VerifySecondFactor(ctx, prompt.Ticket, mfa.KindTOTP, offer.ID, authenticatorCode(t, offer.URI, *now), "ua", "ip")
		checkRecord(t, err)
		renewed, err := a.signer.Verify(fresh.AccessToken)
		checkRecord(t, err)
		replay, err = b.VerifyStepUp(key, renewed, ticket, mfa.KindRecovery, "", code, "ua", "ip")
		if err != nil || !replay.Replayed || replay.AccessToken != "" {
			t.Fatalf("a new sign-in's retry did not read the receipt: replayed=%v err=%v", replay.Replayed, err)
		}
	})
	t.Run("W79/FirstEnrolment", func(t *testing.T) {
		for _, test := range []string{"password", "reset", "expired"} {
			t.Run(test, func(t *testing.T) {
				a, b, admin, u := pods(t)
				now := proofClock(t, a, b)
				ctx := t.Context()
				spec := mfa.PolicySpec{Categories: map[mfa.Category]mfa.CategoryRule{mfa.AccountSecurity: {Minimum: mfa.AAL2}}}
				_, err := a.PutMFAPolicy(policyRequest(t, a, admin), admin, mfa.PlatformScope(), mfa.PolicyChange{Policy: &spec})
				checkRecord(t, err)
				armProofs(*now, a, b)
				_, id := openedStep(t, a, u)
				if test == "reset" {
					reset := operatorReset(t, a, u)
					replaced, err := b.ChangePasswordPending(ctx, u.Email, reset.Temporary, replacementPassword, "ua", "ip")
					checkRecord(t, err)
					id, err = a.signer.Verify(replaced.AccessToken)
					checkRecord(t, err)
				}
				if test == "expired" {
					*now = now.Add(16 * time.Minute)
					if _, err := b.BeginTOTP(ctx, id, mfa.TransportPQ); !errors.Is(err, ErrStepUp) {
						t.Fatal("account minimum exception also ignored freshness")
					}
					return
				}
				next := completeEnrollment(t, b, id)
				if _, err := a.BeginTOTP(ctx, next, mfa.TransportPQ); err != nil {
					t.Fatal("newly verified held factor did not permit a second enrollment")
				}
				*now = now.Add(16 * time.Minute)
				if _, err := b.BeginTOTP(ctx, next, mfa.TransportPQ); !errors.Is(err, ErrStepUp) {
					t.Fatal("another enrollment reused an old held proof")
				}
			})
		}
	})
	t.Run("W58/Reuse", func(t *testing.T) {
		a, b, _, u := pods(t)
		now := proofClock(t, a, b)
		ctx := t.Context()
		old, id := openedStep(t, a, u)
		_, other := openedStep(t, b, u)
		if id.SessionGeneration != 0 {
			t.Fatal("fixture is not at generation zero")
		}
		own := oidc.ExternalUser{Provider: "google", Subject: "one", Email: u.Email}
		independent := oidc.ExternalUser{Provider: "github", Subject: "two", Email: u.Email}
		linkFixture(t, a, id, own)
		linkFixture(t, b, other, independent)
		// Give the unrelated link a proven history. A first-enrollment
		// move here would silently mark this second device's link.
		separate, err := a.store.GetOIDCLink(ctx, independent.Provider, independent.Subject)
		checkRecord(t, err)
		separate.Provenance.Credential.Unproven = false
		checkRecord(t, a.store.UpsertOIDCLink(ctx, separate))
		before := matrixProofs(t, a, id)
		*now = now.Add(16 * time.Minute)
		action := enrollAction(id)
		action.ExcludeProviders = []string{"fixture"}
		p := requireStep(t, a, id, action, mfa.KindPassword, nil)
		bound, err := b.records.factors.BindingFor(ctx, p.Ticket, false)
		checkRecord(t, err)
		bound.Step.Action.ExcludeProviders[0] = "changed"
		stored, err := a.records.factors.BindingFor(ctx, p.Ticket, false)
		if err != nil || stored.Step.Action.ExcludeProviders[0] != "fixture" {
			t.Fatal("mutable challenge action")
		}
		if _, _, err := b.stepSnapshot(ctx, other, stored); !errors.Is(err, mfa.ErrExpiredChallenge) {
			t.Fatal("step snapshot followed a different lineage")
		}
		stored.Step.MaximumAge++
		if _, _, err := b.stepSnapshot(ctx, id, stored); !errors.Is(err, mfa.ErrExpiredChallenge) {
			t.Fatal("step snapshot accepted another lifetime")
		}
		if res, err := b.VerifySecondFactor(ctx, p.Ticket, mfa.KindPassword, "password", challengeFixturePassword, "ua", "ip"); err == nil || res.AccessToken != "" {
			t.Fatal("step answered as an opening")
		}
		for _, wrong := range []Identity{other, {UserID: id.UserID, SessionLineage: id.SessionLineage, SessionGeneration: 1, Credential: CredentialAccessToken, ExpiresAt: id.ExpiresAt},
			{UserID: id.UserID, SessionLineage: id.SessionLineage, Credential: CredentialPAT, ExpiresAt: id.ExpiresAt}} {
			if res, err := b.VerifyStepUp(ctx, wrong, p.Ticket, mfa.KindPassword, "password", challengeFixturePassword, "ua", "ip"); err == nil || res.AccessToken != "" {
				t.Fatal("another credential answered the challenge")
			}
		}
		prior, err := a.store.GetUser(ctx, u.ID)
		checkRecord(t, err)
		res, err := b.VerifyStepUp(ctx, id, p.Ticket, mfa.KindPassword, "password", challengeFixturePassword, "ua", "ip")
		checkRecord(t, err)
		next, err := a.signer.Verify(res.AccessToken)
		checkRecord(t, err)
		after, err := b.store.GetUser(ctx, u.ID)
		checkRecord(t, err)
		if after.Touch != prior.Touch+1 || after.StandingStamp != prior.StandingStamp || after.CredentialVersion != prior.CredentialVersion ||
			after.ProtectionVersion != prior.ProtectionVersion || !reflect.DeepEqual(after.GrantVersions, prior.GrantVersions) {
			t.Fatal("replacement must touch only, without advancing authority or credentials")
		}
		if res.Restricted || next.SessionLineage == id.SessionLineage || next.SessionGeneration != id.SessionGeneration || next.UserID != id.UserID {
			t.Fatal("wrong successor")
		}
		afterProofs := matrixProofs(t, b, next)
		if len(afterProofs) != len(before)+1 || !reflect.DeepEqual(before, afterProofs[:len(before)]) ||
			afterProofs[len(before)].Challenge != 2 || afterProofs[len(before)].Opening || !afterProofs[len(before)].At.Equal(*now) {
			t.Fatal("old proofs changed, disappeared or inherited a timestamp")
		}
		if _, err = a.PlanAction(ctx, next, action); err != nil {
			t.Fatal("same action did not pass under new root")
		}
		if res, err := a.VerifyStepUp(ctx, id, p.Ticket, mfa.KindPassword, "password", challengeFixturePassword, "ua", "ip"); err == nil || res.AccessToken != "" {
			t.Fatal("replayed challenge")
		}
		retired, err := b.sessionByHash(ctx, HashRefreshToken(old.RefreshToken))
		checkRecord(t, err)
		recorded, err := a.sessions.SessionRevoked(ctx, retired)
		if err != nil || !recorded || retired.RevokedAt == nil {
			t.Fatal("replacement must record revocation and end existing sessions before refresh")
		}
		if res, err := a.Refresh(ctx, old.RefreshToken, "ua", "ip"); err == nil || res.AccessToken != "" {
			t.Fatal("retired credential refreshed")
		}
		expectEnded(t, a, id)
		for _, live := range []Identity{next, other} {
			if _, err := b.CheckStanding(ctx, live); err != nil {
				t.Fatal("replacement revoked a different session")
			}
		}
		for _, pair := range []struct {
			ext  oidc.ExternalUser
			root string
		}{{own, next.SessionLineage}, {independent, other.SessionLineage}} {
			link, err := b.store.GetOIDCLink(ctx, pair.ext.Provider, pair.ext.Subject)
			if err == nil && pair.ext.Provider == independent.Provider && !reflect.DeepEqual(link.Provenance, separate.Provenance) {
				t.Fatal("replacement changed another session's link history")
			}
			if err != nil || !link.Bound() || link.SessionLineage != pair.root || link.WriterGeneration != id.SessionGeneration {
				t.Fatal("wrong link transfer or retired copy removed a transferred link")
			}
		}
	})
	t.Run("W2208/ReplacedCopy", func(t *testing.T) {
		a, b, _, u := pods(t)
		now := proofClock(t, a, b)
		offer, enrolled := enrollChallengeFixture(t, a, u)
		id, err := a.signer.Verify(enrolled.Session.AccessToken)
		checkRecord(t, err)
		ctx := t.Context()
		*now = now.Add(16 * time.Minute)
		p := requireStep(t, a, id, enrollAction(id), mfa.KindTOTP, nil)
		q := requireStep(t, b, id, enrollAction(id), mfa.KindTOTP, nil)
		code := authenticatorCode(t, offer.URI, *now)
		out, err := b.VerifyStepUp(ctx, id, p.Ticket, mfa.KindTOTP, offer.ID, code, "ua", "ip")
		checkRecord(t, err)
		next, err := a.signer.Verify(out.AccessToken)
		checkRecord(t, err)
		if _, err := b.BeginTOTP(ctx, id, mfa.TransportPQ); err == nil {
			t.Fatal("retired copy enrolled")
		}
		if _, err := a.BeginTOTP(ctx, next, mfa.TransportPQ); err != nil {
			t.Fatal("fresh session cannot enroll")
		}
		if out, err := a.VerifyStepUp(ctx, id, q.Ticket, mfa.KindRecovery, "", enrolled.Codes[0], "ua", "ip"); err == nil || out.AccessToken != "" {
			t.Fatal("a second ticket escaped replacement")
		}
		existing, err := b.records.store.Recovery(ctx, u.ID)
		if err != nil || len(existing.Digests) != len(enrolled.Codes) {
			t.Fatal("losing answer consumed a code")
		}
	})
	t.Run("W114/ConsumeOnce", func(t *testing.T) {
		a, b, _, u := pods(t)
		now := proofClock(t, a, b)
		_, enrolled := enrollChallengeFixture(t, a, u)
		id, err := b.signer.Verify(enrolled.Session.AccessToken)
		checkRecord(t, err)
		ctx := t.Context()
		first, err := b.store.GetUser(ctx, u.ID)
		checkRecord(t, err)
		for i, code := range enrolled.Codes {
			*now = now.Add(16 * time.Minute)
			// A refreshed bearer preserves the immutable proof timestamps.
			id.ExpiresAt = now.Add(time.Hour)
			p := requireStep(t, a, id, enrollAction(id), mfa.KindRecovery, nil)
			key, err := WithActID(ctx, "")
			checkRecord(t, err)
			accept := func(s *Service) (LoginResult, error) {
				return s.VerifyStepUp(key, id, p.Ticket, mfa.KindRecovery, "", code, "ua", "ip")
			}
			out, err := accept(b)
			checkRecord(t, err)
			user, err := a.store.GetUser(ctx, u.ID)
			checkRecord(t, err)
			batch, err := a.records.store.Recovery(ctx, u.ID)
			checkRecord(t, err)
			if len(batch.Digests) != len(enrolled.Codes)-i-1 {
				t.Fatal("code count did not decrease exactly once")
			}
			final := i == len(enrolled.Codes)-1
			replay, err := accept(a)
			if replay.AccessToken != "" || replay.RefreshToken != "" || replay.Replayed != final || (err == nil) != final {
				t.Fatal("wrong answer on duplicate code")
			}
			if final {
				if user.CredentialVersion != first.CredentialVersion+1 || user.ProtectionVersion != first.ProtectionVersion+1 {
					t.Fatal("missing final-code act")
				}
				if replay, err := b.VerifySecondFactor(key, p.Ticket, mfa.KindRecovery, "", code, "ua", "ip"); err == nil || replay.Replayed {
					t.Fatal("opening replay read a step receipt")
				}
			} else if user.CredentialVersion != first.CredentialVersion || user.ProtectionVersion != first.ProtectionVersion {
				t.Fatal("non-final use advanced a version")
			}
			id, err = a.signer.Verify(out.AccessToken)
			checkRecord(t, err)
		}
	})
	t.Run("Pair", func(t *testing.T) {
		a, b, owner, u := pods(t)
		ctx := t.Context()
		now := proofClock(t, a, b)
		u = promoteForPolicy(t, a, owner, u)
		offer, enrolled := enrollChallengeFixture(t, a, u)
		id, err := b.signer.Verify(enrolled.Session.AccessToken)
		checkRecord(t, err)
		armProofs(*now, a, b)
		*now = now.Add(16 * time.Minute)
		action := mfa.Action{Operation: "fixture-platform", Target: owner.UserID, Scope: mfa.PlatformScope(), Category: mfa.Platform}
		ask := requireStep(t, a, id, action, mfa.KindPassword, nil)
		original, err := a.records.factors.BindingFor(ctx, ask.Ticket, false)
		checkRecord(t, err)
		*now = now.Add(time.Second)
		res, err := b.VerifyStepUp(ctx, id, ask.Ticket, mfa.KindPassword, "password", challengeFixturePassword, "ua", "ip")
		var next *StepContinuation
		if !errors.As(err, &next) || res.AccessToken != "" || res.RefreshToken != "" || next.Prompt.Challenge == nil || next.Prompt.ActID != original.Step.ActID {
			t.Fatal("primary alone produced a session or dropped the starter")
		}
		q := next.Prompt.Challenge
		if !q.ExpiresAt.Equal(ask.ExpiresAt) || q.Ticket == ask.Ticket || !slices.Equal(q.Methods, []mfa.Kind{mfa.KindTOTP}) {
			t.Fatal("continuation extended the original deadline, reused a ticket or included an ineligible factor")
		}
		if _, err := a.records.factors.BindingFor(ctx, ask.Ticket, false); !errors.Is(err, mfa.ErrExpiredChallenge) {
			t.Fatal("original ticket remained usable")
		}
		if _, err := b.CheckStanding(ctx, id); err != nil {
			t.Fatal("first answer retired a session")
		}
		*now = now.Add(time.Second)
		res, err = a.VerifyStepUp(ctx, id, q.Ticket, mfa.KindTOTP, offer.ID, authenticatorCode(t, offer.URI, *now), "ua", "ip")
		checkRecord(t, err)
		successor, err := b.signer.Verify(res.AccessToken)
		checkRecord(t, err)
		expectEnded(t, b, id)
		proofs := matrixProofs(t, a, successor)
		if len(proofs) < 4 || proofs[len(proofs)-2].Method != mfa.KindPassword || proofs[len(proofs)-1].Method != mfa.KindTOTP ||
			proofs[len(proofs)-1].Challenge != proofs[len(proofs)-2].Challenge || proofs[len(proofs)-1].At.Sub(proofs[len(proofs)-2].At) != time.Second {
			t.Fatal("fresh pair did not retain both verification times in one challenge")
		}
		if _, err := b.PlanAction(ctx, successor, action); err != nil {
			t.Fatal("completed proof did not meet the action")
		}
	})
	t.Run("W63/ChallengeAnchors", func(t *testing.T) {
		a, b, _, u := pods(t)
		now := proofClock(t, a, b)
		offer, _ := enrollChallengeFixture(t, a, u)
		*now = now.Add(time.Minute)
		ctx := t.Context()
		res, err := b.Login(ctx, u.Email, challengeFixturePassword, "ua", "ip")
		prompt := mustChallengeOnly(t, res, err, mfa.KindTOTP)
		opened, err := a.VerifySecondFactor(ctx, prompt.Ticket, mfa.KindTOTP, offer.ID, authenticatorCode(t, offer.URI, *now), "ua", "ip")
		checkRecord(t, err)
		id, err := a.signer.Verify(opened.AccessToken)
		checkRecord(t, err)
		ext := oidc.ExternalUser{Provider: "google", Subject: "auto", Email: u.Email}
		a.trustedAutoLinkProviders = map[string]struct{}{"google": {}}
		res, err = a.LoginWithExternal(ctx, ext, "ua", "ip")
		mustChallengeOnly(t, res, err, mfa.KindTOTP)
		_, r, err := b.presentationRequest(ctx, id, mfa.AccountScope(), mfa.Check)
		checkRecord(t, err)
		link, err := findCredential(r.Account, identity.LinkCredentialID(ext.Provider, ext.Subject))
		checkRecord(t, err)
		if !link.Anchors.Contains(mfa.Mail) || len(r.Carried.Proofs) != 2 || r.Carried.Proofs[0].Method != mfa.KindPassword ||
			r.Carried.Proofs[1].Method != mfa.KindTOTP {
			t.Fatal("not the auto-link on the password and authenticator session")
		}
		// Membership already has a held proof. The public route must not
		// offer this mail-bound link. Exercise the verified proof directly
		// at Rule 5, where the model submits it anyway.
		proof, err := b.linkProof(link, r.Account.IdPTrust[link.ID], ext, *now)
		checkRecord(t, err)
		r.Use, r.Category, r.Verified = mfa.StepUp, mfa.Members, []mfa.Proof{proof}
		d := mfa.Evaluate(r)
		latest := d.Verdict.Assurance().Latest()
		if !d.ReplaceRoot || !d.Verdict.Authority().Met || len(d.Changes) != 0 || len(latest) != 1 || latest[0].FactorID != link.ID || !latest[0].Anchors.Contains(mfa.Mail) {
			t.Fatal("a carried proof re-anchored the verified auto-link")
		}
		r.Verified = append(r.Verified, r.Carried.Proofs[1])
		pair := mfa.Evaluate(r)
		if !pair.ReplaceRoot || len(pair.Changes) != 1 || pair.Changes[0].ID != link.ID || len(pair.Changes[0].After) != 0 {
			t.Fatal("an authenticator in the same challenge did not narrow the link")
		}
	})
}

func TestStepUpUnboundPair(t *testing.T)      { stepUpUnboundPair(t, memoryActPods) }
func TestMongoStepUpUnboundPair(t *testing.T) { stepUpUnboundPair(t, mongoActPods) }

func stepUpUnboundPair(t *testing.T, pods atomicPods) {
	r := newStandingRoster(t, pods)
	a, b := r.a, r.b
	ctx := t.Context()
	now := proofClock(t, a, b)
	// Start with an authenticator enrolled through p. Then make an
	// independent password available, leaving the held proof anchored.
	anchor := r.anchor("p")
	passwordAnchors := func(anchors mfa.Anchors) {
		t.Helper()
		row := standingAccount(t, a, r.owner.UserID)
		p := row.Provenance.Clone()
		p.Password.Anchors = anchors
		_, err := b.store.PatchUser(ctx, row.ID, identity.UserPatch{Provenance: p})
		checkRecord(t, err)
	}
	passwordAnchors(anchor)
	armProofs(*now, a, b)
	ext := oidc.ExternalUser{Provider: standingSlug("p"), Subject: "pair", Email: r.owner.Email, AuthTime: *now}
	linkFixture(t, b, r.owner, ext)
	opened, err := a.LoginWithExternal(ctx, ext, "ua", "ip")
	checkRecord(t, err)
	initial, err := b.signer.Verify(opened.AccessToken)
	checkRecord(t, err)
	id, _, uri := enrollForRemoval(t, a, initial)
	passwordAnchors(mfa.Anchors{})
	*now = now.Add(16 * time.Minute)
	action := enrollAction(id)
	var req mfa.Request
	err = b.policyRead(ctx, func(tx context.Context) error {
		var err error
		_, req, _, _, err = b.actionRequest(tx, id, action)
		return err
	})
	checkRecord(t, err)
	if len(req.Policy.Binding) != 0 || !req.Account.Enrolled() || len(req.Account.AccountTrust()) != 0 {
		t.Fatal("expected an enrolled account without a binding or provider trust")
	}
	factors, err := a.ListFactors(ctx, id)
	checkRecord(t, err)
	var factor string
	for _, c := range factors {
		if c.Method == mfa.KindTOTP && c.Anchors.Equal(anchor) {
			factor = c.ID
		}
	}
	if factor == "" {
		t.Fatal("missing anchored authenticator")
	}
	challenge := requireStep(t, b, id, action, mfa.KindPassword, nil)
	out, err := a.VerifyStepUp(ctx, id, challenge.Ticket, mfa.KindPassword, "password", challengeFixturePassword, "ua", "ip")
	var continuation *StepContinuation
	if !errors.As(err, &continuation) || out.AccessToken != "" || continuation.Prompt.Challenge == nil {
		t.Fatal("primary did not continue the challenge")
	}
	pending := continuation.Prompt.Challenge
	out, err = b.VerifyStepUp(ctx, id, pending.Ticket, mfa.KindTOTP, factor, confirmBootEnrollment(t, uri, *now), "ua", "ip")
	checkRecord(t, err)
	next, err := a.signer.Verify(out.AccessToken)
	checkRecord(t, err)
	expectEnded(t, a, id)
	proofs := matrixProofs(t, b, next)
	n := len(proofs)
	if n < 4 || proofs[n-1].FactorID != factor || proofs[n-2].Method != mfa.KindPassword || proofs[n-1].Challenge != proofs[n-2].Challenge || len(proofs[n-1].Anchors) != 0 || !proofs[n-3].Anchors.Equal(anchor) {
		t.Fatal("wrong fresh pair or carried proof changed")
	}
	_, err = a.PlanAction(ctx, next, action)
	checkRecord(t, err)
	factors, err = a.ListFactors(ctx, next)
	checkRecord(t, err)
	for _, c := range factors {
		if c.ID == factor && len(c.Anchors) == 0 {
			return
		}
	}
	t.Fatal("missing re-anchored authenticator")
}

func TestStepUpSelection(t *testing.T)      { stepUpSelection(t, memoryActPods) }
func TestMongoStepUpSelection(t *testing.T) { stepUpSelection(t, mongoActPods) }

func stepUpSelection(t *testing.T, pods atomicPods) {
	for _, name := range []string{"teamless", "org-admin", "org-admin-team-deleted", "direct", "demoted"} {
		t.Run(name, func(t *testing.T) {
			a, b, _, u := pods(t)
			ctx := t.Context()
			now := proofClock(t, a, b)
			org, err := a.store.CreateOrg(ctx, identity.Org{ID: "org-other", Name: "Other", Slug: "other"})
			checkRecord(t, err)
			team, err := a.store.CreateTeam(ctx, identity.Team{ID: "team-other", Name: "Product", Slug: "product", OrgID: org.ID})
			checkRecord(t, err)
			membership := identity.OrgMembership{UserID: u.ID, OrgID: org.ID, Role: identity.OrgRoleMember}
			if name == "org-admin" || name == "demoted" || name == "org-admin-team-deleted" {
				membership.Role = identity.OrgRoleAdmin
			}
			checkRecord(t, a.store.UpsertOrgMembership(ctx, membership))
			if name == "direct" || name == "org-admin-team-deleted" {
				checkRecord(t, a.store.UpsertMembership(ctx, identity.Membership{UserID: u.ID, TeamID: team.ID, Role: identity.RoleMember}))
			}
			armProofs(*now, a, b)
			_, id := openedStep(t, a, u)
			switched, err := a.SwitchOrg(ctx, id, org.ID)
			checkRecord(t, err)
			actor, err := b.signer.Verify(switched.AccessToken)
			checkRecord(t, err)
			if actor.OrgID != org.ID || actor.OrgRole != membership.Role || name == "teamless" && actor.TeamID != "" || name != "teamless" && actor.TeamID != team.ID {
				t.Fatal("incorrect initial selection")
			}
			*now = now.Add(16 * time.Minute)
			prompt := requireStep(t, a, actor, enrollAction(actor), mfa.KindPassword, nil)
			wantTeam, wantRole := actor.TeamID, actor.Role
			if name == "demoted" {
				membership.Role = identity.OrgRoleMember
				checkRecord(t, b.store.UpsertOrgMembership(ctx, membership))
				wantTeam, wantRole = "", ""
			}
			if name == "org-admin-team-deleted" {
				// The org administrator's selected team disappears while the
				// challenge is outstanding: the replacement keeps the org and
				// drops the team, as for a member.
				checkRecord(t, b.store.DeleteMembership(ctx, u.ID, team.ID))
				checkRecord(t, b.store.DeleteTeam(ctx, team.ID))
				wantTeam, wantRole = "", ""
			}
			// The first access credential still names the same lineage. Its
			// selection must not override the challenge's original selection.
			out, err := b.VerifyStepUp(ctx, id, prompt.Ticket, mfa.KindPassword, "password", challengeFixturePassword, "ua", "ip")
			checkRecord(t, err)
			next, err := a.signer.Verify(out.AccessToken)
			checkRecord(t, err)
			expectEnded(t, a, actor)
			_, err = a.PlanAction(ctx, next, enrollAction(next))
			checkRecord(t, err)
			if next.OrgID != org.ID || next.TeamID != wantTeam || next.OrgRole != membership.Role || next.Role != wantRole {
				t.Fatal("replacement changed selection or kept a lost grant")
			}
		})
	}
}

func TestStepUpEnrollBinding(t *testing.T)      { stepUpEnrollBinding(t, memoryActPods) }
func TestMongoStepUpEnrollBinding(t *testing.T) { stepUpEnrollBinding(t, mongoActPods) }

func stepUpEnrollBinding(t *testing.T, pods atomicPods) {
	r := newStandingRoster(t, pods)
	a, b := r.a, r.b
	ctx := t.Context()
	now := proofClock(t, a, b)
	owner, _, uri := enrollForRemoval(t, a, r.owner)
	ext := oidc.ExternalUser{Provider: standingSlug("p"), Subject: "binding", Email: r.owner.Email, AuthTime: *now}
	linkFixture(t, b, owner, ext)
	org, err := a.store.CreateOrg(ctx, identity.Org{ID: "org-other", Name: "Other", Slug: "other"})
	checkRecord(t, err)
	team, err := a.store.CreateTeam(ctx, identity.Team{ID: "team-other", Name: "Product", Slug: "product", OrgID: org.ID})
	checkRecord(t, err)
	checkRecord(t, a.store.UpsertOrgMembership(ctx, identity.OrgMembership{UserID: owner.UserID, OrgID: org.ID, Role: identity.OrgRoleMember}))
	checkRecord(t, a.store.UpsertMembership(ctx, identity.Membership{UserID: owner.UserID, TeamID: team.ID, Role: identity.RoleMember}))
	*now = now.Add(time.Minute)
	result, err := a.LoginWithExternal(ctx, ext, "ua", "ip")
	p := mustChallengeOnly(t, result, err, mfa.KindTOTP)
	result, err = b.VerifySecondFactor(ctx, p.Ticket, mfa.KindTOTP, "", confirmBootEnrollment(t, uri, *now), "ua", "ip")
	checkRecord(t, err)
	actor, err := a.signer.Verify(result.AccessToken)
	checkRecord(t, err)
	switched, err := b.SwitchTeam(ctx, actor, team.ID)
	checkRecord(t, err)
	actor, err = a.signer.Verify(switched.AccessToken)
	checkRecord(t, err)
	spec := policyRequirement("team:member", mfa.AAL2)
	zero := int64(0)
	spec.GraceSeconds = &zero
	_, err = a.PutMFAPolicy(policyRequest(t, a, r.admin), r.admin, mfa.PlatformScope(), mfa.PolicyChange{Policy: &spec})
	checkRecord(t, err)
	armProofs(*now, a, b)
	*now = now.Add(16 * time.Minute)
	blocked := func(id Identity) {
		t.Helper()
		if _, _, err := b.StandingAt(ctx, id, mfa.AccountScope(), ""); !errors.Is(err, ErrStepUp) {
			t.Fatal("normal account access must still owe the binding")
		}
	}
	blocked(actor)
	prompt := requireStep(t, a, actor, enrollAction(actor), mfa.KindTOTP, nil)
	if slices.Contains(prompt.Methods, mfa.KindPassword) {
		t.Error("enrollment requested a primary for a binding it ignores")
	}

	out, err := b.VerifyStepUp(ctx, actor, prompt.Ticket, mfa.KindTOTP, "", confirmBootEnrollment(t, uri, *now), "ua", "ip")
	if errors.Is(err, ErrStepUp) {
		t.Fatal("verified enrollment proof was blocked by the outstanding binding")
	}
	checkRecord(t, err)
	next, err := a.signer.Verify(out.AccessToken)
	checkRecord(t, err)
	if !out.Restricted || next.TeamID != "" || next.OrgID != "" {
		t.Fatal("pending binding leaked an unrestricted or scoped replacement")
	}
	expectEnded(t, a, actor)
	blocked(next)
	_, err = b.BeginTOTP(ctx, next, mfa.TransportPQ)
	checkRecord(t, err)
}
