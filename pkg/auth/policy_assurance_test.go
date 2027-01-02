package auth

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/mfatest"
	"github.com/iterion-cloud/iterion/pkg/migrate"
)

func (w *policyWorld) carry(n int, dest mfa.Scope, use mfa.Use, category mfa.Category, a mfa.Assurance, pat bool) mfa.Decision {
	w.advance(n)
	p, _ := w.snap.ResolveFor(&w.line, w.facts, dest, category, policyDay(n), w.armed)
	return mfa.Evaluate(mfa.Request{AccountID: "user", Root: "login", Scope: dest, Now: policyDay(n), Account: w.facts.Account, Policy: p, Use: use, RecordsArmed: true, Category: category, Carried: a, PAT: pat})
}

func (w *policyWorld) removeTOTP(n int, dest mfa.Scope) {
	w.t.Helper()
	open := w.opening(n, dest, 0, 1)
	if open.Outcome != mfa.Full {
		w.t.Fatal("removal did not start in a full session")
	}
	at := policyDay(n)
	p, _ := w.snap.ResolveFor(&w.line, w.facts, mfa.AccountScope(), mfa.AccountSecurity, at, w.armed)
	before := w.facts
	d := mfa.Evaluate(mfa.Request{
		AccountID: "user", Root: "login", Scope: mfa.AccountScope(), Now: at,
		Account: before.Account, Policy: p, RecordsArmed: true, Use: mfa.StepUp,
		Carried: open.Verdict.Assurance(), Act: mfa.RemoveFactor,
	})
	if d.Outcome != mfa.Full || !d.Verdict.Authority().Untainted() {
		w.t.Fatal("removal did not meet account security")
	}
	w.facts.Account = before.Account.AfterRemoval(before.Account.Credentials[1], d.Verdict.Authority())
	w.snap.ApplyLoss(&w.line, before, w.facts, at, mfa.ProvedRemoval)
}

func (w *policyWorld) enrollTOTP(n int, a mfa.Assurance) int {
	w.t.Helper()
	account := mfa.AccountScope()
	v := w.carry(n, account, mfa.Enroll, mfa.AccountSecurity, a, false).Verdict
	p, _ := w.resolve(n, account)
	seed := policyTOTP(mfa.SHA512)
	seed.ID, seed.Transport = "replacement", mfa.TransportPQ
	if !v.Authority().Met || len(v.Authority().Proofs) == 0 || !p.CanEnrol(seed.Proof(policyDay(n))) {
		w.t.Fatal("no way to enroll the replacement")
	}
	batch := policyCodes()
	seed.Anchors = mfa.ProofAnchors(v.Authority().Proofs)
	batch.Anchors = seed.Anchors
	w.facts.Account = w.facts.Account.AfterEnrollment(seed, batch)
	return len(w.facts.Account.Credentials) - 1
}

// The login service first presents the primary. With no held answer it
// returns the restricted session without ever issuing a second challenge.
// A proof obtained just before expiry is still fresh at the boundary.
func (w *policyWorld) expiredTOTP(dest mfa.Scope) {
	w.t.Helper()
	at := policyDay(7).Add(-time.Second)
	w.snap.Replay(&w.line, w.facts, at, w.armed)
	w.snap.Changes = nil
	p, _ := w.snap.ResolveFor(&w.line, w.facts, dest, "", at, w.armed)
	creds := w.facts.Account.Credentials
	r := mfa.Request{
		AccountID: "user", Root: "login", Scope: dest, Now: at,
		Account: w.facts.Account, Policy: p, Use: mfa.Open, RecordsArmed: true,
		Verified: []mfa.Proof{creds[0].Proof(at), creds[1].Proof(at)},
	}
	before := mfa.Evaluate(r)
	if before.Outcome != mfa.Full {
		w.t.Fatal("lost the hold before expiry")
	}
	a := before.Verdict.Assurance()
	r.Use, r.Scope, r.Category, r.Verified, r.Carried = mfa.Enroll, mfa.AccountScope(), mfa.AccountSecurity, nil, a
	r.Policy, _ = w.snap.ResolveFor(&w.line, w.facts, r.Scope, r.Category, at, w.armed)
	if !mfa.Evaluate(r).Verdict.Authority().Met {
		w.t.Fatal("withdrawn factor did not authorize enrollment before expiry")
	}
	login := w.opening(7, dest, 0)
	if login.Outcome != mfa.Restricted || len(login.Candidates) != 0 || len(login.Verdict.Assurance().Proofs) != 1 {
		w.t.Fatal("a withdrawn factor still answered the login challenge")
	}
	if w.carry(7, dest, mfa.Check, "", a, false).Outcome != mfa.Restricted ||
		w.carry(7, r.Scope, mfa.Enroll, r.Category, a, false).Verdict.Authority().Met {
		w.t.Fatal("fresh assurance outlived its withdrawal hold")
	}
	// Present the withdrawn proof afresh on the restricted lineage too.
	r.Now = policyDay(7)
	r.Policy, _ = w.snap.ResolveFor(&w.line, w.facts, r.Scope, r.Category, r.Now, w.armed)
	r.Carried, r.Verified = login.Verdict.Assurance(), []mfa.Proof{creds[1].Proof(r.Now)}
	if mfa.Evaluate(r).Verdict.Authority().Met {
		w.t.Fatal("new proof of an expired factor authorized enrollment")
	}
}

// Start with a real legacy authenticator and batch. Apply Y's class
// refusal only afterwards, with no grace. The session keeps its proofs.
func legacyMemberOfY(t *testing.T) (*Service, identity.User, Identity, []string) {
	t.Helper()
	ctx := t.Context()
	s, _, admin, u := memoryActPods(t)
	id := signInForAct(t, s, u, challengeFixturePassword)
	var res FactorResult
	var err error
	// A confirmation can match both algorithms. Retry only that case
	// with a new synthetic enrollment, never the ambiguous answer.
	for range 4 {
		e, beginErr := s.BeginTOTP(ctx, id, mfa.TransportPQ)
		checkRecord(t, beginErr)
		res, err = s.FinishTOTP(ctx, id, e.ID, e.Ticket, mfatest.LegacyCode(t, e.URI, s.now()), mfa.TransportPQ, "ua", "ip")
		if !errors.Is(err, mfa.ErrAmbiguousCode) {
			break
		}
	}
	checkRecord(t, err)
	if !res.Downgraded || res.Session == nil || len(res.Codes) < 2 {
		t.Fatal("missing legacy factor or recovery codes")
	}
	id, err = s.signer.Verify(res.Session.AccessToken)
	checkRecord(t, err)
	_, err = s.store.CreateOrg(ctx, identity.Org{ID: "Y", Slug: "org-y", Name: "Y"})
	checkRecord(t, err)
	checkRecord(t, s.store.UpsertOrgMembership(ctx, identity.OrgMembership{UserID: u.ID, OrgID: "Y", Role: identity.OrgRoleMember}))
	zero := int64(0)
	top := mfa.PolicySpec{GraceSeconds: &zero}
	_, err = s.PutMFAPolicy(policyRequest(t, s, admin), admin, mfa.PlatformScope(), mfa.PolicyChange{Policy: &top})
	checkRecord(t, err)
	rule := policyRequirement("org:member", mfa.AAL2)
	rule.Classes = []mfa.Class{mfa.Symmetric}
	_, err = s.PutMFAPolicy(policyRequest(t, s, admin), admin, mfa.ScopeForOrg("Y"), mfa.PolicyChange{Policy: &rule})
	checkRecord(t, err)
	armPolicyClock(t, s)
	return s, u, id, res.Codes
}

func TestPolicyAssurance(t *testing.T) {
	x, y, z, l := mfa.ScopeForOrg("X"), mfa.ScopeForOrg("Y"), mfa.ScopeForOrg("Z"), mfa.ScopeForOrg("L")
	account, platform := mfa.AccountScope(), mfa.PlatformScope()
	member := func() mfa.PolicySpec { return policyRequirement("org:member", mfa.AAL2) }
	resistant := func() mfa.PolicySpec { return policyRequirement("org:member", mfa.PhishingResistant) }
	legacy := func() mfa.Credential { return policyTOTP(mfa.SHA1) }
	seed := func() mfa.Credential { return policyTOTP(mfa.SHA512) }
	pq := func() mfa.PolicySpec { p := member(); yes := true; p.RequirePQTransport = &yes; return p }
	narrowed := func() mfa.PolicySpec { p := member(); p.TOTPAlgorithms = []string{mfa.SHA512}; return p }
	withdrawn := func() mfa.PolicySpec { return mfa.PolicySpec{Classes: []mfa.Class{mfa.Symmetric}} }
	qOnly := func(t *testing.T) *policyWorld {
		w := newPolicyWorld(t, seed())
		anchor := mfa.ProviderAnchor("Y", "q")
		w.facts.Account.Providers = mfa.Anchors{anchor}
		w.facts.Account.Credentials[0] = mfa.Credential{ID: "q", Method: mfa.KindLink, Version: 1, Level: mfa.AAL1, Provider: "q", ProviderAnchor: anchor, Anchors: mfa.Anchors{anchor}}
		w.facts.Account.Credentials[1].Anchors = mfa.Anchors{anchor}
		return w
	}
	t.Run("W03/OpeningWithoutAuthTime", func(t *testing.T) {
		w := newPolicyWorld(t)
		w.facts.Admin = true
		w.facts.Account.Credentials[0] = mfa.Credential{ID: "google", Method: mfa.KindLink, Version: 1, Level: mfa.AAL1, Provider: "google", Anchors: mfa.Anchors{}}
		w.save(0, y, member())
		w.resolve(0, account)
		w.check(7, y, mfa.Restricted)
		d := w.opening(7, account, 0)
		if d.Outcome != mfa.Restricted {
			t.Fatal("overdue administrator admitted")
		}
		a := d.Verdict.Assurance()
		if len(a.Proofs) != 1 || a.Proofs[0].AssertedTime || !a.Proofs[0].Opening || len(a.Proofs[0].Anchors) != 0 {
			t.Fatal("unexpected opening proof for Google")
		}
		if w.carry(7, platform, mfa.StepUp, mfa.Platform, a, false).Verdict.Authority().Met {
			t.Fatal("callback supplied authentication time")
		}
		expired := a.Clone()
		expired.Proofs[0].At = expired.Proofs[0].At.Add(-15*time.Minute - time.Second)
		if w.carry(7, account, mfa.Enroll, mfa.AccountSecurity, expired, false).Verdict.Authority().Met {
			t.Fatal("stale callback proved first enrollment")
		}
		i := w.enrollTOTP(7, a)
		for _, dest := range []mfa.Scope{y, platform} {
			done := w.opening(8, dest, 0, i)
			if done.Outcome != mfa.Full || len(mfa.ProofAnchors(done.Verdict.Assurance().Proofs)) != 0 {
				t.Fatal("deployment identity introduced a tenant anchor or failed to meet the requirement")
			}
		}
	})
	t.Run("W38/ReplaceDuringHold", func(t *testing.T) {
		for _, spec := range []mfa.PolicySpec{withdrawn(), narrowed()} {
			holder := func() *policyWorld {
				w := newPolicyWorld(t, legacy())
				w.member("X", "member")
				w.save(-1, x, member())
				w.save(0, platform, spec)
				return w
			}
			w := holder()
			challenge := w.opening(1, x, 0)
			if challenge.Outcome != mfa.ChallengeRequired || !slices.Equal(challenge.Candidates, []string{"otp"}) {
				t.Fatal("withdrawal skipped voluntary challenge")
			}
			held := w.opening(1, x, 0, 1)
			if held.Outcome != mfa.Full {
				t.Fatal("withdrawal lost existing holder")
			}
			proof := w.carry(1, account, mfa.Enroll, mfa.AccountSecurity, held.Verdict.Assurance(), false).Verdict.Authority()
			if !proof.Untainted() || !slices.ContainsFunc(proof.Proofs, func(p mfa.Proof) bool { return p.FactorID == "otp" && p.Method == mfa.KindTOTP }) {
				t.Fatal("replacement did not use the untainted held TOTP")
			}
			i := w.enrollTOTP(1, held.Verdict.Assurance())
			if len(w.facts.Account.Credentials[i].Anchors) != 0 || w.opening(7, x, 0, i).Outcome != mfa.Full {
				t.Fatal("replacement tainted or expired with the withdrawn factor")
			}
			holder().expiredTOTP(x)
		}
	})
	t.Run("W53/LowerAtSetter", func(t *testing.T) {
		w := newPolicyWorld(t, seed())
		w.member("X", "member")
		w.save(0, x, resistant())
		w.resolve(0, x)
		w.check(7, x, mfa.Restricted)
		w.save(8, x, member())
		w.check(8, x, mfa.Full)
		if !w.snap.Current[x.PolicyKey()].Relaxation {
			t.Fatal("lowering not classified as privileged")
		}
	})
	t.Run("W54/WithdrawalAcrossArming", func(t *testing.T) {
		for _, at := range []time.Time{policyDay(2), policyDay(-1)} {
			for _, spec := range []mfa.PolicySpec{withdrawn(), narrowed()} {
				w := newPolicyWorld(t, legacy())
				w.member("X", "member")
				w.save(-1, x, member())
				w.armed = time.Time{}
				if at.Before(policyDay(0)) {
					w.armed = at
				}
				w.save(0, platform, spec)
				for _, n := range []int{1, 3, 6} {
					if !policyDay(n).Before(at) {
						w.armed = at
					}
					d := w.opening(n, x, 0, 1)
					if d.Outcome != mfa.Full || !w.carry(n, account, mfa.Enroll, mfa.AccountSecurity, d.Verdict.Assurance(), false).Verdict.Authority().Met {
						t.Fatal("arming interrupted hold")
					}
				}
				w.expiredTOTP(x)
			}
		}
	})
	t.Run("W60/LocalClassFilter", func(t *testing.T) {
		w := newPolicyWorld(t, legacy())
		spec := member()
		spec.Classes = []mfa.Class{mfa.Symmetric}
		w.save(0, y, spec)
		w.resolve(0, y)
		w.check(7, y, mfa.Restricted)
		w.check(7, account, mfa.Full)
		v := w.opening(7, account, 0, 1).Verdict
		if !w.carry(7, account, mfa.StepUp, mfa.AccountSecurity, v.Assurance(), false).Verdict.Authority().Met {
			t.Fatal("tenant filter vetoed account proof")
		}
		s, _, id, _ := legacyMemberOfY(t)
		_, atY, err := s.StandingAt(t.Context(), id, y, mfa.ReadOwnProfile)
		checkRecord(t, err)
		if !atY.Restricted() {
			t.Fatal("legacy factor still counted at Y")
		}
		res, err := s.RegenerateRecovery(t.Context(), id, mfa.TransportPQ)
		checkRecord(t, err)
		if len(res.Codes) == 0 {
			t.Fatal("recovery issuance returned no batch")
		}
	})
	t.Run("W81/RecoveryNeedsAcceptedFactor", func(t *testing.T) {
		class := member()
		class.Classes = []mfa.Class{mfa.Symmetric}
		for _, spec := range []mfa.PolicySpec{class, narrowed()} {
			w := newPolicyWorld(t, legacy(), policyCodes())
			w.save(0, y, spec)
			w.resolve(0, y)
			for _, tc := range []struct {
				scope mfa.Scope
				want  mfa.Outcome
			}{{y, mfa.Restricted}, {account, mfa.Full}} {
				d := w.opening(7, tc.scope, 0, 2)
				if d.Outcome != tc.want || !slices.Equal(d.Consume, []string{"batch"}) {
					t.Fatal("code counted without accepted companion or was not consumed")
				}
			}
		}
		s, u, _, codes := legacyMemberOfY(t)
		for i, scope := range []mfa.Scope{y, account} {
			session, err := s.Login(t.Context(), u.Email, challengeFixturePassword, "ua", "ip")
			ask := mustChallengeOnly(t, session, err, mfa.KindRecovery)
			got, err := s.VerifySecondFactor(t.Context(), ask.Ticket, mfa.KindRecovery, "", codes[i], "ua", "ip")
			checkRecord(t, err)
			id, err := s.signer.Verify(got.AccessToken)
			checkRecord(t, err)
			_, at, err := s.StandingAt(t.Context(), id, scope, mfa.ReadOwnProfile)
			checkRecord(t, err)
			if at.Restricted() != (scope == y) {
				t.Fatal("recovery acceptance did not follow the destination")
			}
		}
	})
	t.Run("W82/StrictestAccountAge", func(t *testing.T) {
		w := newPolicyWorld(t, seed())
		spec := narrowed()
		age := int64(300)
		spec.Categories = map[mfa.Category]mfa.CategoryRule{mfa.AccountSecurity: {MaxAgeSeconds: &age}}
		w.save(0, y, spec)
		a := w.opening(1, account, 0, 1).Verdict.Assurance()
		for i := range a.Proofs {
			a.Proofs[i].At = a.Proofs[i].At.Add(-10 * time.Minute)
		}
		if w.carry(1, account, mfa.StepUp, mfa.AccountSecurity, a, false).Verdict.Authority().Met {
			t.Fatal("expired category proof accepted")
		}
		p, _ := w.resolve(1, account)
		if p.TOTPAllowed(mfa.SHA1, mfa.TransportPQ) || !p.TOTPAllowed(mfa.SHA512, mfa.TransportPQ) {
			t.Fatal("wrong algorithm at account enrollment")
		}
	})
	t.Run("W101/MailAndGlobalRole", func(t *testing.T) {
		a := newPolicyWorld(t, seed()).facts.Account
		a.Credentials = append(a.Credentials, mfa.AutoLink("google", "google", "", 1))
		a.Credentials[0] = a.MailedPassword("pw", 2)
		if !a.Credentials[0].Anchors.Contains(mfa.Mail) || !a.RecoveryPending() {
			t.Fatal("mail replacement lost its anchor")
		}
		a = a.AfterReset(bootstrapPassword(3, true), true)
		if len(a.Credentials) != 2 || a.Credentials[0].Method != mfa.KindPassword || len(a.Credentials[0].Anchors) != 0 ||
			a.Credentials[1].ID != "google" || !a.Credentials[1].Anchors.Contains(mfa.Mail) || !a.RecoveryPending() {
			t.Fatal("reset either dirtied the password or cleared the remaining link")
		}

		w := newPolicyWorld(t)
		w.member("X", "member")
		q := mfa.ProviderAnchor("X", "q")
		w.facts.Account.Providers = mfa.Anchors{q}
		w.facts.Account.Credentials[0] = mfa.Credential{ID: "q", Method: mfa.KindLink, Version: 1, Level: mfa.AAL1, Provider: "q", ProviderAnchor: q, Anchors: mfa.Anchors{q}}
		w.facts.Admin = true
		w.save(0, x, member())
		link := w.opening(0, account, 0)
		i := w.enrollTOTP(0, link.Verdict.Assurance())
		if !w.facts.Account.Credentials[i].Anchors.Equal(mfa.Anchors{q}) {
			t.Fatal("SSO-only enrollment lost its provider")
		}
		for _, scope := range []mfa.Scope{account, x} {
			if w.opening(8, scope, 0, i).Outcome != mfa.Restricted {
				t.Fatal("provider proof met the global administrator requirement")
			}
		}
		w.facts.Admin = false
		for _, scope := range []mfa.Scope{account, x} {
			if w.opening(8, scope, 0, i).Outcome != mfa.Full {
				t.Fatal("local provider proof failed without the administrator requirement")
			}
		}
	})
	t.Run("W131/RecoveryTransport", func(t *testing.T) {
		w := newPolicyWorld(t, seed(), policyCodes())
		w.member("Z", "member")
		w.save(0, z, pq())
		w.resolve(0, z)
		if d := w.opening(7, z, 0, 2); d.Outcome != mfa.Restricted || !slices.Equal(d.Consume, []string{"batch"}) {
			t.Fatal("code compensated for a refused seed")
		}
		w.facts.Account.Credentials[1].Transport = mfa.TransportPQ
		if w.opening(7, z, 0, 2).Outcome != mfa.Full {
			t.Fatal("eligible companion refused")
		}
	})
	t.Run("W140/NarrowingWithCodes", func(t *testing.T) {
		for _, spec := range []mfa.PolicySpec{narrowed(), pq()} {
			w := newPolicyWorld(t, legacy(), policyCodes())
			w.save(-1, y, member())
			w.save(0, y, spec)
			w.check(6, y, mfa.Full)
			if d := w.opening(6, y, 0, 2); d.Outcome != mfa.Full || !slices.Equal(d.Consume, []string{"batch"}) {
				t.Fatal("paired code refused inside hold")
			}
			w.check(7, y, mfa.Restricted)
		}
	})
	t.Run("W151/UnattainableCategory", func(t *testing.T) {
		w := newPolicyWorld(t, seed())
		w.facts.Memberships = append(w.facts.Memberships, mfa.Membership{Scope: z, Role: "org:member"})
		spec := member()
		spec.Classes = []mfa.Class{mfa.Symmetric}
		w.save(0, y, spec)
		spec.Categories = map[mfa.Category]mfa.CategoryRule{mfa.AccountSecurity: {Minimum: mfa.PhishingResistant}}
		w.save(0, z, spec)
		a := w.opening(1, account, 0, 1).Verdict.Assurance()
		if !w.carry(1, account, mfa.StepUp, mfa.AccountSecurity, a, false).Verdict.Authority().Met {
			t.Fatal("unattainable category barred account step-up")
		}
	})
	t.Run("W152/PlatformTransportHold", func(t *testing.T) {
		for _, dest := range []mfa.Scope{l, y} {
			w := newPolicyWorld(t, seed())
			w.member(dest.OrgID, "member")
			w.save(-1, y, member())
			yes := true
			w.save(0, platform, mfa.PolicySpec{RequirePQTransport: &yes})
			w.check(6, dest, mfa.Full)
			w.expiredTOTP(dest)
		}
	})
	t.Run("W164/OwnRemoval", func(t *testing.T) {
		for _, held := range []bool{false, true} {
			w := newPolicyWorld(t)
			w.member("X", "member")
			if held {
				w.facts.Account.Credentials = append(w.facts.Account.Credentials, seed())
			}
			w.save(0, x, member())
			w.check(0, x, mfa.Full)
			if held {
				w.removeTOTP(1, x)
				w.check(1, x, mfa.Restricted)
				w.due(x, 1)
			} else {
				w.check(1, x, mfa.Full)
				w.due(x, 7)
			}
		}
		s, u := passwordFixture(t, true)
		armPolicyClock(t, s)
		id := completeEnrollment(t, s, signInForAct(t, s, u, initialPassword))
		factors, err := s.records.store.Factors(t.Context(), u.ID)
		checkRecord(t, err)
		_, err = s.RemoveFactor(t.Context(), id, factors[0].ID, "ua", "ip")
		checkRecord(t, err)
		line, err := s.records.store.ReadTimeline(t.Context(), u.ID)
		checkRecord(t, err)
		if !slices.ContainsFunc(line.Levels, func(d mfa.Deadline) bool { return d.Key == "platform" && d.Due.Equal(s.now()) }) {
			t.Fatal("factor removal did not commit the immediate deadline")
		}
	})
	t.Run("W165/PreArmTransport", func(t *testing.T) {
		code := policyCodes()
		code.Transport = mfa.TransportClassical
		w := newPolicyWorld(t, seed(), code)
		w.member("L", "member")
		w.armed = time.Time{}
		before := w.opening(-1, l, 0, 1).Verdict.Assurance()
		yes := true
		change := mfa.PolicySpec{RequirePQTransport: &yes}
		w.save(0, platform, change)
		if ask := w.opening(5, l, 0); ask.Outcome != mfa.ChallengeRequired || !slices.Equal(ask.Candidates, []string{"batch", "otp"}) {
			t.Fatal("platform narrowing failed to hold both credentials")
		}
		w.check(5, l, mfa.Full)
		if d := w.opening(5, l, 0, 2); d.Outcome != mfa.Full || !slices.Equal(d.Consume, []string{"batch"}) {
			t.Fatal("code withdrawn too early")
		}
		for _, pat := range []bool{true, false} {
			if w.carry(5, l, mfa.Check, "", before, pat).Outcome != mfa.Full {
				t.Fatal("dormant hold did not cover use")
			}
		}
		a := w.opening(5, l, 0, 1).Verdict.Assurance()
		i := w.enrollTOTP(5, a)
		if w.opening(7, l, 0, i).Outcome != mfa.Full {
			t.Fatal("replacement did not survive the hold")
		}
		other := newPolicyWorld(t, seed())
		other.member("L", "member")
		other.armed = time.Time{}
		prior := other.opening(-1, l, 0, 1).Verdict.Assurance()
		other.save(0, platform, change)
		other.expiredTOTP(l)
		if other.carry(7, l, mfa.Check, "", prior, true).Outcome != mfa.Refused {
			t.Fatal("expired hold did not restrict dormant account")
		}
	})
	t.Run("W180/LossDuringGrace", func(t *testing.T) {
		w := newPolicyWorld(t, seed())
		w.save(0, y, resistant())
		w.check(0, y, mfa.Full)
		w.check(3, y, mfa.Full)
		w.removeTOTP(4, y)
		w.check(4, y, mfa.Restricted)
		w.due(y, 7)

		for _, factor := range []mfa.Credential{legacy(), seed()} {
			w := newPolicyWorld(t, factor, policyCodes())
			w.save(0, y, resistant())
			w.check(0, y, mfa.Full)
			w.check(3, y, mfa.Full)
			if paired := w.opening(3, y, 0, 2); paired.Outcome != mfa.Full {
				t.Fatal("the code beside the held factor missed the lower floor")
			}
			w.save(4, platform, mfa.PolicySpec{Broken: []mfa.Class{factor.Class}})
			login := w.opening(4, y, 0)
			if factor.Class == mfa.SymmetricLegacy {
				if login.Outcome != mfa.ChallengeRequired || !slices.Equal(login.Candidates, []string{"batch"}) {
					t.Fatal("breaking the legacy class also removed the recovery challenge")
				}
				if got := w.opening(4, y, 0, 2); got.Outcome != mfa.Restricted || !slices.Equal(got.Consume, []string{"batch"}) {
					t.Fatal("a valid code counted without a held companion during the higher grace")
				}
			} else if login.Outcome != mfa.Restricted {
				t.Fatal("breaking both the batch and factor left the account full")
			}
			w.due(y, 7)
		}
	})
	t.Run("W184/EnrolDuringHold", func(t *testing.T) {
		w := newPolicyWorld(t, legacy(), policyCodes())
		w.save(-1, y, member())
		p := pq()
		p.TOTPAlgorithms = []string{mfa.SHA512}
		w.save(0, y, p)
		w.check(1, y, mfa.Full)
		resolved, _ := w.resolve(1, account)
		if resolved.TOTPAllowed(mfa.SHA1, mfa.TransportPQ) || resolved.TOTPAllowed(mfa.SHA512, mfa.TransportClassical) || !resolved.TOTPAllowed(mfa.SHA512, mfa.TransportPQ) || resolved.CanEnrol(recoveryProfile(mfa.TransportClassical)) || !resolved.CanEnrol(recoveryProfile(mfa.TransportPQ)) {
			t.Fatal("new enrollment inherited a hold")
		}
	})
	t.Run("W197/RecoverLowerFloor", func(t *testing.T) {
		w := newPolicyWorld(t, seed())
		w.save(0, y, resistant())
		w.resolve(0, y)
		w.removeTOTP(1, y)
		w.check(2, y, mfa.Restricted)
		a := w.opening(2, y, 0).Verdict.Assurance()
		i := w.enrollTOTP(2, a)
		if w.opening(3, y, 0, i).Outcome != mfa.Full || w.opening(7, y, 0, i).Outcome != mfa.Restricted {
			t.Fatal("a restored lower minimum must last only to the original deadline")
		}
		w.due(y, 7)
	})
	t.Run("W211/RemoveThenRaise", func(t *testing.T) {
		w := newPolicyWorld(t, seed())
		w.save(0, y, member())
		w.check(0, y, mfa.Full)
		w.removeTOTP(1, y)
		w.save(2, y, resistant())
		w.check(2, y, mfa.Restricted)
		i := w.enrollTOTP(2, w.opening(2, y, 0).Verdict.Assurance())
		if w.opening(3, y, 0, i).Outcome != mfa.Restricted {
			t.Fatal("restoring only the lower minimum erased the immediate deadline")
		}
		w.due(y, 1)
	})
	t.Run("W246/FeasibleAtSetter", func(t *testing.T) {
		w := newPolicyWorld(t, seed())
		w.member("Z", "member")
		p := resistant()
		p.Classes = []mfa.Class{mfa.Symmetric}
		w.save(0, z, p)
		w.resolve(0, z)
		w.check(7, z, mfa.Restricted)
		w.check(7, account, mfa.Full)
		w.save(8, platform, mfa.PolicySpec{Classes: []mfa.Class{mfa.Symmetric}})
		w.check(15, account, mfa.Full)
	})
	t.Run("W282/BootstrapWithPolicy", func(t *testing.T) {
		for _, lost := range []bool{false, true} {
			s, u := passwordFixture(t, true)
			zero := int64(0)
			checkRecord(t, s.records.acts.runner.Run(t.Context(), func(tx context.Context) error {
				return s.records.store.CommitPolicy(tx, mfa.Revision{
					Key: platform.PolicyKey(), Scope: platform, Revision: 1, At: s.now(),
					Policy: mfa.PolicySpec{GraceSeconds: &zero},
				})
			}))
			armPolicyClock(t, s)
			completeEnrollment(t, s, signInForAct(t, s, u, initialPassword))
			if lost {
				s.passwords = newArmedHasher(t, PasswordHasherOptions{Sealer: sealerOver(t, testKeyRing(t, "k2"), "k2")})
				s.bootstrapAdminPassword = ""
				askReset(t, s, u)
				_, err := s.ConfirmPasswordReset(t.Context(), "synthetic", replacementPassword, "ua", "ip")
				s.bootstrapAdminPassword = initialPassword
				if !errors.Is(err, ErrSecondFactor) {
					t.Fatal("mail replacement lost voluntary challenge")
				}
			} else {
				current := bootUser(t, s)
				p := current.Provenance.Clone()
				p.BootstrapVerifier = ""
				s.bootstrapAdminPassword = replacementPassword
				_, err := s.store.PatchUser(t.Context(), u.ID, identity.UserPatch{Provenance: p})
				checkRecord(t, err)
			}
			if !boot(t, s).Rotated {
				t.Fatal("missing verifier did not rotate")
			}
			checkBootFactors(t, s, 0)
			id := signInForAct(t, s, u, s.bootstrapAdminPassword)
			assertPlatform(t, s, id, true)
			line, err := s.records.store.ReadTimeline(t.Context(), u.ID)
			checkRecord(t, err)
			if !slices.ContainsFunc(line.Levels, func(d mfa.Deadline) bool {
				return d.Key == platform.PolicyKey() && !d.Due.IsZero() && !d.Due.After(s.now())
			}) {
				t.Fatal("administrator requirement did not bind after rotation")
			}
			assertPlatform(t, s, completeEnrollment(t, s, id), false)
		}
	})
	t.Run("W305/WriterStepBoundary", func(t *testing.T) {
		for _, early := range []bool{false, true} {
			s, u := passwordFixture(t, true)
			claim := s.now()
			stampAt := claim.Add(-migrate.ClockSkew)
			if early {
				stampAt = stampAt.Add(-time.Millisecond)
			}
			p := u.Provenance.Clone()
			if !slices.Contains(p.PasswordStamp.Steps, mfa.EnforcementStep) || !slices.Contains(p.PasswordStamp.Steps, mfa.RecordsStep) {
				t.Fatal("new writer omitted known step")
			}
			for _, stamp := range []*identity.ProvenanceStamp{p.PasswordStamp, p.PlatformRole} {
				stamp.At = stampAt
				stamp.Steps = []string{mfa.RecordsStep}
			}
			_, err := s.store.PatchUser(t.Context(), u.ID, identity.UserPatch{Provenance: p})
			checkRecord(t, err)
			s.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return claim, claim.Add(time.Hour), true })
			got, a, err := s.facts(t.Context(), u)
			checkRecord(t, err)
			if got.IsSuperAdmin != early || a.Credentials[0].Anchors.Contains(mfa.Mail) == early {
				t.Fatal("enforcement claim skew boundary ignored")
			}
			stamp := identity.StampProvenance(stampAt, "pat", u.ID, "test")
			stamp.Steps = []string{mfa.RecordsStep}
			proof := mfa.LegacyAssurance(nil)
			if s.patProof(PATSnapshot{Stamp: stamp, Assurance: &proof}, u.ID, "test").PostClaim == early {
				t.Fatal("old PAT writer trusted across boundary")
			}
		}
	})
	t.Run("W79/FirstEnrolmentMinimum", func(t *testing.T) {
		w := newPolicyWorld(t)
		p := resistant()
		p.Categories = map[mfa.Category]mfa.CategoryRule{mfa.AccountSecurity: {Minimum: mfa.PhishingResistant}}
		w.save(0, y, p)
		w.resolve(0, y)
		w.check(8, y, mfa.Restricted)
		a := w.opening(8, y, 0).Verdict.Assurance()
		if !w.carry(8, account, mfa.Enroll, mfa.AccountSecurity, a, false).Verdict.Authority().Met {
			t.Fatal("category minimum stranded first enrollment")
		}
		s, u := unmanagedPasswordFixture(t, true)
		armPolicyClock(t, s)
		reset := operatorReset(t, s, u)
		res, err := s.ChangePasswordPending(t.Context(), u.Email, reset.Temporary, replacementPassword, "ua", "ip")
		checkRecord(t, err)
		id, err := s.signer.Verify(res.AccessToken)
		checkRecord(t, err)
		assertPlatform(t, s, completeEnrollment(t, s, id), false)
	})
	t.Run("W97/DisjointOrgs", func(t *testing.T) {
		w := newPolicyWorld(t, seed())
		w.facts.Memberships = append(w.facts.Memberships, mfa.Membership{Scope: z, Role: "org:member"})
		w.save(0, y, member())
		w.save(0, z, resistant())
		w.resolve(0, account)
		w.check(7, y, mfa.Full)
		w.check(7, z, mfa.Restricted)
		w.check(7, account, mfa.Full)
	})
	t.Run("W02/CleanReanchor", func(t *testing.T) {
		w := newPolicyWorld(t, seed())
		w.save(0, y, member())
		w.save(0, platform, member())
		w.facts.Account.Credentials[1].Anchors = mfa.Anchors{mfa.ProviderAnchor("Y", "q")}
		d := w.opening(7, y, 0, 1)
		if d.Outcome != mfa.Full || len(d.Changes) != 1 || d.Changes[0].ID != "otp" || len(d.Changes[0].After) != 0 || len(d.Verdict.Assurance().Proofs[0].Anchors) != 0 {
			t.Fatal("paired proof failed to narrow cleanly")
		}
	})
	t.Run("W32/ThreeLandings", func(t *testing.T) {
		w := qOnly(t)
		w.facts.Memberships = append(w.facts.Memberships, mfa.Membership{Scope: z, Role: "org:member"})
		w.save(0, y, member())
		w.save(0, z, member())
		w.resolve(0, account)
		w.check(7, z, mfa.Restricted)
		w.check(7, account, mfa.Full)
		w.check(7, y, mfa.Full)
	})
	t.Run("W37/CodeOnly", func(t *testing.T) {
		w := newPolicyWorld(t, policyCodes())
		w.save(0, y, member())
		w.resolve(0, y)
		w.check(7, y, mfa.Restricted)
		a := w.opening(7, y, 0, 1).Verdict.Assurance()
		if !w.carry(7, account, mfa.Enroll, mfa.AccountSecurity, a, false).Verdict.Authority().Met {
			t.Fatal("code cannot authorize replacement")
		}
		w.facts.Account.Credentials = append(w.facts.Account.Credentials, seed())
		if w.opening(7, y, 0, 2).Outcome != mfa.Full {
			t.Fatal("replacement did not satisfy requirement")
		}
	})
	t.Run("W39/SameRoleDifferentSetter", func(t *testing.T) {
		w := qOnly(t)
		w.save(0, platform, member())
		w.resolve(0, y)
		w.check(7, y, mfa.Restricted)
		w.check(7, account, mfa.Full)
		w.save(8, platform, mfa.PolicySpec{})
		w.save(8, y, member())
		w.check(15, y, mfa.Full)
	})
	t.Run("W46/GraceDoesNotGrantAuthority", func(t *testing.T) {
		w := qOnly(t)
		w.facts.Admin = true
		w.check(0, platform, mfa.Full)
		a := w.opening(0, platform, 0, 1).Verdict.Assurance()
		if w.carry(0, platform, mfa.StepUp, mfa.Platform, a, false).Verdict.Authority().Met {
			t.Fatal("grace granted platform authority")
		}
	})
	t.Run("W86/SuperAdminReset", func(t *testing.T) {
		w := newPolicyWorld(t)
		w.facts.Admin = true
		w.resolve(0, platform)
		w.check(7, platform, mfa.Restricted)
		w.facts.Account.Credentials = append(w.facts.Account.Credentials, seed())
		w.check(8, platform, mfa.Full)
	})
	t.Run("W161/ReplaceRoot", func(t *testing.T) {
		s, u := passwordFixture(t, true)
		armPolicyClock(t, s)
		old := signInForAct(t, s, u, initialPassword)
		other := signInForAct(t, s, u, initialPassword)
		next := completeEnrollment(t, s, old)
		for _, id := range []Identity{old, other} {
			if _, err := s.CheckStanding(t.Context(), id); err == nil {
				t.Fatal("old root survived enrollment")
			}
		}
		assertPlatform(t, s, next, false)
	})
	t.Run("W202/StaleWriter", func(t *testing.T) {
		w := newPolicyWorld(t)
		w.save(0, y, member())
		w.resolve(0, y)
		w.line.Exemption.ExpiresAt = policyDay(12)
		for _, pat := range []bool{false, true} {
			if w.carry(8, y, mfa.Check, "", mfa.LegacyAssurance(nil), pat).Outcome != mfa.Full || w.carry(8, y, mfa.Check, "", mfa.MissingAssurance(), pat).Outcome == mfa.Full {
				t.Fatal("exemption laundered post-claim assurance")
			}
		}
	})
}
func armPolicyClock(t *testing.T, s *Service) {
	t.Helper()
	now := s.now()
	s.sessions.(*MemorySessionStore).SetClock(s.now)
	s.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return now.Add(-time.Hour), now.Add(-time.Minute), true })
}
