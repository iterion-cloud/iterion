package auth

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

func boolPtr(v bool) *bool { return &v }

func emailOTPMethods() []mfa.Kind {
	return []mfa.Kind{mfa.KindTOTP, mfa.KindRecovery, mfa.KindEmailOTP}
}

// armIdPTrust reads mfa.IdPTrustStep armed or unarmed on s. Armed, it
// first arms enforcement and step-up: the step is read armed only through
// its predecessors (D-31), and a fixture that forgets them answers
// ErrMFAUnknown, on which a refusal assertion could pass vacuously.
func armIdPTrust(s *Service, armed bool) {
	if armed {
		armProofs(time.Now(), s)
	}
	s.SetIdPTrustObserver(func() (time.Time, time.Time, bool) {
		if !armed {
			return time.Time{}, time.Time{}, true
		}
		at := time.Now().Add(-time.Minute)
		return at, at, true
	})
}

// withIdPTrust runs fn with mfa.IdPTrustStep read armed on s, through its
// predecessors, then restores the observers s had: a fixture that only
// needs the email OTP allowance's write keeps the arming it set up.
func withIdPTrust(s *Service, fn func()) {
	enforcement, stepUp, idpTrust := s.enforcement.Load(), s.stepUpObserver.Load(), s.idpTrustObserver.Load()
	defer func() {
		s.enforcement.Store(enforcement)
		s.stepUpObserver.Store(stepUp)
		s.idpTrustObserver.Store(idpTrust)
	}()
	armIdPTrust(s, true)
	fn()
}

// putPolicy writes spec at scope over its current revision.
func putPolicy(t *testing.T, s *Service, actor Identity, scope mfa.Scope, spec mfa.PolicySpec) error {
	t.Helper()
	rows, err := s.records.store.PolicySnapshot(t.Context(), []string{scope.PolicyKey()}, 0)
	checkRecord(t, err)
	_, err = s.PutMFAPolicy(policyRequest(t, s, actor), actor, scope, mfa.PolicyChange{Revision: rows.Current[scope.PolicyKey()].Revision, Policy: &spec})
	return err
}

// The platform's allowance of the email OTP waits for mfa-idp-trust-armed:
// every pod then reads the method (ADR-191 §9). Below the platform, a level
// only refuses it again.
func TestEmailOTPAllowanceAwaitsIdPTrustStep(t *testing.T) {
	for _, backend := range []struct {
		name string
		pods atomicPods
	}{{"Memory", memoryActPods}, {"Mongo", mongoActPods}} {
		t.Run(backend.name, func(t *testing.T) {
			a, b, actor, target := backend.pods(t)
			platform := func() mfa.PolicySpec {
				rows, err := b.records.store.PolicySnapshot(t.Context(), []string{"platform"}, 0)
				checkRecord(t, err)
				return rows.Effective(mfa.PlatformScope())
			}
			put := func(s *Service, scope mfa.Scope, spec mfa.PolicySpec) error {
				return putPolicy(t, s, actor, scope, spec)
			}
			allow := mfa.PolicySpec{Methods: emailOTPMethods()}
			if err := put(a, mfa.PlatformScope(), allow); !errors.Is(err, ErrEmailOTPNotArmed) {
				t.Fatalf("allowance with no observer: %v", err)
			}
			// The request is admitted before the step reads unknown, so the
			// write's own admission answers it and nothing commits.
			rows, err := a.records.store.PolicySnapshot(t.Context(), []string{"platform"}, 0)
			checkRecord(t, err)
			req := policyRequest(t, a, actor)
			a.SetIdPTrustObserver(func() (time.Time, time.Time, bool) { return time.Time{}, time.Time{}, false })
			if _, err := a.PutMFAPolicy(req, actor, mfa.PlatformScope(), mfa.PolicyChange{Revision: rows.Current["platform"].Revision, Policy: &allow}); !errors.Is(err, ErrMFAUnknown) {
				t.Fatalf("allowance with the step unknown: %v", err)
			}
			armIdPTrust(a, false)
			if err := put(a, mfa.PlatformScope(), allow); !errors.Is(err, ErrEmailOTPNotArmed) {
				t.Fatalf("allowance with the step unarmed: %v", err)
			}
			if slices.Contains(platform().Methods, mfa.KindEmailOTP) {
				t.Fatal("a refused allowance committed")
			}

			// F12: armed, an email-OTP-only platform still cannot meet the
			// super-admin requirement, which binds for the platform.
			armIdPTrust(a, true)
			infeasible := mfa.PolicySpec{Methods: []mfa.Kind{mfa.KindEmailOTP}, Roles: map[string]mfa.RoleRule{"super_admin": {Required: boolPtr(true), Minimum: mfa.AAL1}}}
			if err := put(a, mfa.PlatformScope(), infeasible); !errors.Is(err, ErrPolicyNotMet) {
				t.Fatalf("email-OTP-only platform requirement: %v", err)
			}
			feasible := infeasible
			feasible.Methods = emailOTPMethods()
			checkRecord(t, put(a, mfa.PlatformScope(), feasible))
			if !slices.Contains(platform().Methods, mfa.KindEmailOTP) {
				t.Fatal("the armed allowance did not commit")
			}

			// Kept rather than added, the method needs no reading of the step.
			armIdPTrust(b, false)
			kept := feasible
			zero := int64(0)
			kept.RememberSeconds = &zero
			checkRecord(t, put(b, mfa.PlatformScope(), kept))

			org := mfa.ScopeForOrg(target.DefaultOrgID)
			checkRecord(t, put(b, org, mfa.PolicySpec{Methods: []mfa.Kind{mfa.KindTOTP, mfa.KindRecovery}}))
			rows, err = b.records.store.PolicySnapshot(t.Context(), []string{"platform", org.PolicyKey()}, 0)
			checkRecord(t, err)
			if slices.Contains(rows.Effective(org).Methods, mfa.KindEmailOTP) {
				t.Fatal("the org did not refuse the email OTP again")
			}
		})
	}
}

// The mailbox is read beside the stored credentials while the account has
// an address and a mailer can reach it; it is never stored nor displayed.
// Its version follows the account's credential version, which a credential
// act, an administrator's address change included, advances.
func TestEmailOTPMailboxCredential(t *testing.T) {
	for _, backend := range []struct {
		name string
		pods atomicPods
	}{{"Memory", memoryActPods}, {"Mongo", mongoActPods}} {
		t.Run(backend.name, func(t *testing.T) {
			a, _, actor, target := backend.pods(t)
			ctx := t.Context()
			mailbox := func(id string) (mfa.Credential, bool) {
				u, err := a.store.GetUser(ctx, id)
				checkRecord(t, err)
				_, account, err := a.facts(ctx, u)
				checkRecord(t, err)
				for _, c := range account.Credentials {
					if c.Method == mfa.KindEmailOTP {
						return c, true
					}
				}
				return mfa.Credential{}, false
			}
			if _, ok := mailbox(target.ID); ok {
				t.Fatal("a mailbox without a mailer")
			}
			a.mailer = &disabledMailer{}
			if _, ok := mailbox(target.ID); ok {
				t.Fatal("a mailbox behind a disabled mailer")
			}
			a.mailer = &captureMailer{}

			u, err := a.store.GetUser(ctx, target.ID)
			checkRecord(t, err)
			patch, err := a.PrepareEmailChangeByAdmin(ctx, u, "moved-mailbox@example.org")
			checkRecord(t, err)
			_, _, err = a.ChangeAccount(WithTarget(ctx, u), actor, u, patch)
			checkRecord(t, err)
			moved, err := a.store.GetUser(ctx, target.ID)
			checkRecord(t, err)
			if moved.CredentialVersion <= u.CredentialVersion {
				t.Fatalf("the address change did not advance the credential version: %d -> %d", u.CredentialVersion, moved.CredentialVersion)
			}
			c, ok := mailbox(target.ID)
			if !ok || c.ID != mfa.MailboxID || c.Version != moved.CredentialVersion+1 || !c.Anchors.Equal(mfa.Anchors{mfa.Mail}) || c.Level != mfa.AAL1 {
				t.Fatalf("wrong mailbox credential at credential version %d: %+v", moved.CredentialVersion, c)
			}
			held, _, err := a.factorView().FactorDisplay(ctx, target.ID)
			checkRecord(t, err)
			if slices.ContainsFunc(held, func(c mfa.Credential) bool { return c.Method == mfa.KindEmailOTP }) {
				t.Fatal("the mailbox is displayed as a factor")
			}
			if pending, err := a.RecoveryPending(ctx, moved); err != nil || pending {
				t.Fatal("the mailbox protected the account")
			}

			bare, err := a.store.CreateUser(ctx, identity.User{ID: "no-address-" + backend.name, Name: "No address", Status: identity.UserStatusActive})
			checkRecord(t, err)
			if bare.Email != "" {
				t.Fatalf("the fixture account has an address: %q", bare.Email)
			}
			if _, ok := mailbox(bare.ID); ok {
				t.Fatal("a mailbox for an account without an address")
			}
		})
	}
}

// An email OTP is no strong proof: session records whose only non-primary
// proof is one, written to and read back from the session store, never
// clears stale_strong_proof (ADR-191 §4, Rule 11's held factor); the same
// records carrying a TOTP proof do.
func TestEmailOTPIsNoStrongProof(t *testing.T) {
	for _, backend := range []struct {
		name string
		pods atomicPods
	}{{"Memory", memoryActPods}, {"Mongo", mongoActPods}} {
		t.Run(backend.name, func(t *testing.T) {
			a, _, _, u := backend.pods(t)
			ctx := t.Context()
			if _, err := a.Login(ctx, u.Email, challengeFixturePassword, "ua", "ip"); err != nil {
				t.Fatal(err)
			}
			store := a.sessions.(ProofStore)
			now := time.Now().UTC().Truncate(time.Millisecond)
			stale := func(second mfa.Proof) bool {
				t.Helper()
				rows, err := store.ProofRecords(ctx, u.ID)
				checkRecord(t, err)
				if len(rows) == 0 {
					t.Fatal("no session record")
				}
				for _, row := range rows {
					if row.Assurance == nil || len(row.Assurance.Proofs) == 0 {
						t.Fatalf("a session record without an assurance: %+v", row)
					}
					assurance := mfa.Assurance{Version: row.Assurance.Version, Proofs: []mfa.Proof{row.Assurance.Proofs[0], second}}
					checkRecord(t, store.AnnotateProof(ctx, row, assurance, row.ProofStamp))
				}
				sig, err := a.Signals(ctx, RiskInputs{AccountID: u.ID, Transport: mfa.TransportPQ, Now: now})
				checkRecord(t, err)
				return sig&mfa.SignalStaleStrongProof != 0
			}
			if !stale(mfa.MailboxCredential(0).Proof(now)) {
				t.Fatal("an email OTP cleared the stale strong proof")
			}
			totp := mfa.Proof{FactorID: "T", FactorVersion: 1, Method: mfa.KindTOTP, Level: mfa.AAL2, Class: mfa.Symmetric, Algorithm: mfa.SHA512, At: now, Anchors: mfa.Anchors{}}
			if stale(totp) {
				t.Fatal("control: a TOTP proof did not clear the stale strong proof")
			}
			session := mfa.Assurance{Version: mfa.AssuranceVersion, Proofs: []mfa.Proof{mfa.MailboxCredential(0).Proof(now)}}
			if strongProofAssurance(session) {
				t.Fatal("a session's email OTP read as a strong proof")
			}
		})
	}
}

// Below the platform a methods list refuses only what its parent allows: an
// org's explicit [totp, recovery] under a platform that never allowed the
// email OTP stores what a slice-5 binary stores, no rise, no hold and no
// relaxation either way; once the platform allows it, the same list refuses
// it with a hold and going back to inherit relaxes.
func TestEmailOTPOrgMethodsListRecordsNoSpuriousRise(t *testing.T) {
	for _, backend := range []struct {
		name string
		pods atomicPods
	}{{"Memory", memoryActPods}, {"Mongo", mongoActPods}} {
		t.Run(backend.name, func(t *testing.T) {
			a, b, actor, target := backend.pods(t)
			org := mfa.ScopeForOrg(target.DefaultOrgID)
			explicit := mfa.PolicySpec{Methods: []mfa.Kind{mfa.KindTOTP, mfa.KindRecovery}}
			stored := func() mfa.Revision {
				rows, err := b.records.store.PolicySnapshot(t.Context(), []string{org.PolicyKey()}, 0)
				checkRecord(t, err)
				return rows.Current[org.PolicyKey()]
			}
			holds := func() []mfa.Hold {
				view, err := b.GetMFAPolicy(policyRequest(t, b, actor), actor, org)
				checkRecord(t, err)
				return view.Holds
			}

			checkRecord(t, putPolicy(t, b, actor, org, explicit))
			if r := stored(); len(r.Fields) != 0 || !r.HoldUntil.IsZero() || r.Relaxation {
				t.Fatalf("an explicit list under a platform without the email OTP recorded fields=%v hold=%v relaxation=%v", r.Fields, r.HoldUntil, r.Relaxation)
			}
			if h := holds(); len(h) != 0 {
				t.Fatalf("a hold over nothing: %+v", h)
			}
			checkRecord(t, putPolicy(t, b, actor, org, mfa.PolicySpec{}))
			if stored().Relaxation {
				t.Fatal("going back to inherit read as a relaxation")
			}

			armIdPTrust(a, true)
			checkRecord(t, putPolicy(t, a, actor, mfa.PlatformScope(), mfa.PolicySpec{Methods: emailOTPMethods()}))
			checkRecord(t, putPolicy(t, b, actor, org, explicit))
			if r := stored(); !slices.Equal(r.Fields, []string{"methods"}) || r.HoldUntil.IsZero() {
				t.Fatalf("refusing the allowed email OTP recorded fields=%v hold=%v", r.Fields, r.HoldUntil)
			}
			if h := holds(); len(h) != 1 || !slices.Equal(h[0].Fields, []string{"methods"}) {
				t.Fatalf("holds=%+v, want the methods hold", h)
			}
			checkRecord(t, putPolicy(t, b, actor, org, mfa.PolicySpec{}))
			if !stored().Relaxation {
				t.Fatal("allowing the email OTP again at the org was no relaxation")
			}
		})
	}
}

// Only a full sign-in that proved a held factor clears the clone warning
// (settleCloneWarning, mfa.StrongProof): an email OTP stands beside the
// factors. The effect is read back from the risk store. The end-to-end
// sign-in answered by an email OTP is TestEmailOTPSignInLeavesTheCloneWarning.
// Sign-ins answered by the held TOTP go through finishAnswer here: a full
// one clears the warning, a restricted one (the org refusing the TOTP's
// class, no grace) leaves it.
//
// Memory only: which proof clears the warning is decided before the store
// (settleCloneWarning), and the restricted sign-in needs the memory session
// store's clock (armPolicyClock). The Mongo risk store's raise, clear and
// shared read are pinned by mfa.TestMongoDeviceStore.
func TestEmailOTPNeverClearsTheCloneWarning(t *testing.T) {
	a, _, actor, u := memoryActPods(t)
	ctx := t.Context()
	e, _ := enrollChallengeFixture(t, a, u)
	now := proofClock(t, a, a)
	*now = now.Add(time.Minute)
	warned := func() bool {
		t.Helper()
		sig, err := a.Signals(ctx, RiskInputs{AccountID: u.ID, Transport: mfa.TransportPQ, Now: *now})
		checkRecord(t, err)
		return sig&mfa.SignalCloneWarning != 0
	}
	totp := mfa.Proof{FactorID: e.ID, FactorVersion: 1, Method: mfa.KindTOTP, Level: mfa.AAL2, Class: mfa.Symmetric, Algorithm: mfa.SHA512, At: *now}
	password := mfa.Proof{FactorID: "password", FactorVersion: 1, Method: mfa.KindPassword, Level: mfa.AAL1, At: *now}
	for _, tc := range []struct {
		name       string
		restricted bool
		proofs     []mfa.Proof
	}{
		{"EmailOTP", false, []mfa.Proof{mfa.MailboxCredential(0).Proof(*now)}},
		{"Password", false, []mfa.Proof{password}},
		{"PasswordThenEmailOTP", false, []mfa.Proof{password, mfa.MailboxCredential(0).Proof(*now)}},
		{"RestrictedTOTP", true, []mfa.Proof{password, totp}},
	} {
		a.RaiseCloneWarning(ctx, u.ID, *now)
		a.settleCloneWarning(ctx, tc.restricted, tc.proofs, u.ID)
		if !warned() {
			t.Fatalf("%s cleared the clone warning", tc.name)
		}
	}
	a.settleCloneWarning(ctx, false, []mfa.Proof{password, totp, mfa.MailboxCredential(0).Proof(*now)}, u.ID)
	if warned() {
		t.Fatal("control: a full sign-in's TOTP proof left the clone warning")
	}

	a.RaiseCloneWarning(ctx, u.ID, *now)
	first, err := a.Login(ctx, u.Email, challengeFixturePassword, "ua", "ip")
	prompt := mustChallengeOnly(t, first, err, mfa.KindTOTP)
	if _, err = a.VerifySecondFactor(ctx, prompt.Ticket, mfa.KindTOTP, e.ID, authenticatorCode(t, e.URI, *now), "ua", "ip"); err != nil {
		t.Fatal(err)
	}
	if warned() {
		t.Fatal("a full sign-in answered by the held TOTP left the clone warning")
	}

	// The account's org refuses the TOTP's class with no grace: a sign-in
	// answered by the held TOTP lands restricted at the account's team and
	// leaves the warning raised.
	zero := int64(0)
	checkRecord(t, putPolicy(t, a, actor, mfa.PlatformScope(), mfa.PolicySpec{GraceSeconds: &zero}))
	org := mfa.PolicySpec{Classes: []mfa.Class{"pq"}, Roles: map[string]mfa.RoleRule{}}
	for _, role := range []string{"org:owner", "org:admin", "org:member"} {
		org.Roles[role] = mfa.RoleRule{Required: boolPtr(true), Minimum: mfa.AAL2}
	}
	checkRecord(t, putPolicy(t, a, actor, mfa.ScopeForOrg(u.DefaultOrgID), org))
	armPolicyClock(t, a)
	*now = now.Add(time.Minute)
	a.RaiseCloneWarning(ctx, u.ID, *now)
	first, err = a.Login(ctx, u.Email, challengeFixturePassword, "ua", "ip")
	prompt = mustChallengeOnly(t, first, err, mfa.KindTOTP)
	restricted, err := a.VerifySecondFactor(ctx, prompt.Ticket, mfa.KindTOTP, e.ID, authenticatorCode(t, e.URI, *now), "ua", "ip")
	checkRecord(t, err)
	if !restricted.Restricted {
		t.Fatal("fixture: the sign-in answered by the TOTP the org refuses was not restricted")
	}
	if !warned() {
		t.Fatal("a restricted sign-in answered by the held TOTP cleared the clone warning")
	}
}

// Rule 7 at the write path: the platform withdraws the email OTP by
// resetting its methods to the default, a rise with its hold; org Y then
// refuses the method inside that hold, where it still counts, which is a
// rise of org Y's own with its own hold (changePolicy reads the path's
// history).
func TestEmailOTPOrgRefusalInsideThePlatformsHold(t *testing.T) {
	for _, backend := range []struct {
		name string
		pods atomicPods
	}{{"Memory", memoryActPods}, {"Mongo", mongoActPods}} {
		t.Run(backend.name, func(t *testing.T) {
			a, b, actor, target := backend.pods(t)
			org := mfa.ScopeForOrg(target.DefaultOrgID)
			stored := func(scope mfa.Scope) mfa.Revision {
				rows, err := b.records.store.PolicySnapshot(t.Context(), []string{scope.PolicyKey()}, 0)
				checkRecord(t, err)
				return rows.Current[scope.PolicyKey()]
			}
			armIdPTrust(a, true)
			checkRecord(t, putPolicy(t, a, actor, mfa.PlatformScope(), mfa.PolicySpec{Methods: emailOTPMethods()}))
			checkRecord(t, putPolicy(t, b, actor, mfa.PlatformScope(), mfa.PolicySpec{}))
			if r := stored(mfa.PlatformScope()); !slices.Equal(r.Fields, []string{"methods"}) || r.HoldUntil.IsZero() {
				t.Fatalf("the reset to the default recorded fields=%v hold=%v", r.Fields, r.HoldUntil)
			}
			checkRecord(t, putPolicy(t, b, actor, org, mfa.PolicySpec{Methods: []mfa.Kind{mfa.KindTOTP, mfa.KindRecovery}}))
			if r := stored(org); !slices.Equal(r.Fields, []string{"methods"}) || r.HoldUntil.IsZero() || r.Relaxation {
				t.Fatalf("org Y's refusal inside the platform's hold recorded fields=%v hold=%v relaxation=%v", r.Fields, r.HoldUntil, r.Relaxation)
			}
			view, err := b.GetMFAPolicy(policyRequest(t, b, actor), actor, org)
			checkRecord(t, err)
			if !slices.ContainsFunc(view.Holds, func(h mfa.Hold) bool {
				return h.Scope == org.PolicyKey() && slices.Equal(h.Fields, []string{"methods"})
			}) {
				t.Fatalf("holds=%+v, want org Y's methods hold", view.Holds)
			}
		})
	}
}

// The same at a team: org Y refuses the email OTP with a hold; its team then
// refuses it inside that hold, where it still counts, which is a rise of the
// team's own with its own hold (changePolicy reads the team path's history,
// org Y's revisions included).
func TestEmailOTPTeamRefusalInsideTheOrgsHold(t *testing.T) {
	for _, backend := range []struct {
		name string
		pods atomicPods
	}{{"Memory", memoryActPods}, {"Mongo", mongoActPods}} {
		t.Run(backend.name, func(t *testing.T) {
			a, b, actor, target := backend.pods(t)
			if target.DefaultTeamID == "" {
				t.Fatal("fixture: the target account has no default team")
			}
			org := mfa.ScopeForOrg(target.DefaultOrgID)
			team := mfa.ScopeForTeam(target.DefaultOrgID, target.DefaultTeamID)
			stored := func(scope mfa.Scope) mfa.Revision {
				rows, err := b.records.store.PolicySnapshot(t.Context(), []string{scope.PolicyKey()}, 0)
				checkRecord(t, err)
				return rows.Current[scope.PolicyKey()]
			}
			refuse := mfa.PolicySpec{Methods: []mfa.Kind{mfa.KindTOTP, mfa.KindRecovery}}
			armIdPTrust(a, true)
			checkRecord(t, putPolicy(t, a, actor, mfa.PlatformScope(), mfa.PolicySpec{Methods: emailOTPMethods()}))
			checkRecord(t, putPolicy(t, b, actor, org, refuse))
			if r := stored(org); !slices.Equal(r.Fields, []string{"methods"}) || r.HoldUntil.IsZero() {
				t.Fatalf("org Y's refusal recorded fields=%v hold=%v", r.Fields, r.HoldUntil)
			}
			checkRecord(t, putPolicy(t, b, actor, team, refuse))
			if r := stored(team); !slices.Equal(r.Fields, []string{"methods"}) || r.HoldUntil.IsZero() || r.Relaxation {
				t.Fatalf("the team's refusal inside org Y's hold recorded fields=%v hold=%v relaxation=%v", r.Fields, r.HoldUntil, r.Relaxation)
			}
			view, err := b.GetMFAPolicy(policyRequest(t, b, actor), actor, team)
			checkRecord(t, err)
			if !slices.ContainsFunc(view.Holds, func(h mfa.Hold) bool {
				return h.Scope == team.PolicyKey() && slices.Equal(h.Fields, []string{"methods"})
			}) {
				t.Fatalf("holds=%+v, want the team's methods hold", view.Holds)
			}
		})
	}
}

// The same refusal past the platform's hold date refuses nothing org Y's
// parent allows: no rise (CompareAt judges the hold at the edit's time).
// Memory only: the memory store's clock moves, a Mongo store's does not.
func TestEmailOTPOrgListPastThePlatformsHold(t *testing.T) {
	a, b, actor, target := memoryActPods(t)
	org := mfa.ScopeForOrg(target.DefaultOrgID)
	clock := time.Now().UTC()
	b.sessions.(*MemorySessionStore).SetClock(func() time.Time { return clock })
	minute := int64(60)
	armIdPTrust(a, true)
	checkRecord(t, putPolicy(t, a, actor, mfa.PlatformScope(), mfa.PolicySpec{Methods: emailOTPMethods(), GraceSeconds: &minute}))
	checkRecord(t, putPolicy(t, b, actor, mfa.PlatformScope(), mfa.PolicySpec{GraceSeconds: &minute}))
	clock = clock.Add(2 * time.Minute)
	checkRecord(t, putPolicy(t, b, actor, org, mfa.PolicySpec{Methods: []mfa.Kind{mfa.KindTOTP, mfa.KindRecovery}}))
	rows, err := b.records.store.PolicySnapshot(t.Context(), []string{org.PolicyKey()}, 0)
	checkRecord(t, err)
	if r := rows.Current[org.PolicyKey()]; len(r.Fields) != 0 || !r.HoldUntil.IsZero() {
		t.Fatalf("a list past the platform's hold date recorded fields=%v hold=%v", r.Fields, r.HoldUntil)
	}
}
