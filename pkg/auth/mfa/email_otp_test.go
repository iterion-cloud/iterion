package mfa

import (
	"maps"
	"slices"
	"testing"
	"time"
)

// otpWorld resolves real policy snapshots: a platform that allows the
// email OTP and org Y requiring aal1 of its members (ADR-191 witness world).
type otpWorld struct {
	y        Scope
	now      time.Time
	snap     Snapshot
	password Credential
	mailbox  Credential
	totp     Credential
}

func allowEmailOTP(spec PolicySpec) PolicySpec {
	spec.Methods = []Kind{KindTOTP, KindRecovery, KindEmailOTP}
	return spec
}

func requireRole(role string, min Level) PolicySpec {
	return PolicySpec{Roles: map[string]RoleRule{role: {Required: ptr(true), Minimum: min}}}
}

func newOTPWorld(platform, org PolicySpec) otpWorld {
	y := ScopeForOrg("Y")
	return otpWorld{
		y:   y,
		now: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
		snap: Snapshot{Current: map[string]Revision{
			"platform":    {Key: "platform", Scope: PlatformScope(), Policy: platform},
			y.PolicyKey(): {Key: y.PolicyKey(), Scope: y, Policy: org},
		}},
		password: Credential{ID: "P", Version: 1, Method: KindPassword, Level: AAL1, Anchors: Anchors{}},
		mailbox:  MailboxCredential(0),
		totp:     Credential{ID: "T", Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Transport: TransportPQ, Anchors: Anchors{}},
	}
}

func (w otpWorld) member(creds ...Credential) Facts {
	return Facts{Account: Account{Credentials: creds}, Memberships: []Membership{{w.y, "org:member"}}}
}

// policy runs the production resolution, armed, past the grace period.
func (w otpWorld) policy(f Facts, dest Scope) Policy {
	var line Timeline
	start := w.now.Add(-30 * 24 * time.Hour)
	w.snap.ResolveFor(&line, f, dest, "", start, start.Add(-time.Hour))
	p, _ := w.snap.ResolveFor(&line, f, dest, "", w.now, start.Add(-time.Hour))
	return p
}

func (w otpWorld) open(f Facts, dest Scope, verified ...Credential) Request {
	r := Request{AccountID: "A", Root: "lineage", Use: Open, Scope: dest, Account: f.Account, Policy: w.policy(f, dest), RecordsArmed: true, Now: w.now}
	for _, c := range verified {
		r.Verified = append(r.Verified, c.Proof(w.now))
	}
	return r
}

func binds(p Policy, scope Scope, min Level) bool {
	return slices.ContainsFunc(p.Binding, func(r Requirement) bool { return r.Scope == scope && r.Minimum == min })
}

// apply writes a decision's re-anchoring to the account, as the sign-in's
// commit does, so the next sign-in reads what this one left.
func apply(f Facts, changes []Change) Facts {
	f.Account.Credentials = slices.Clone(f.Account.Credentials)
	for _, ch := range changes {
		for i := range f.Account.Credentials {
			ch.Apply(&f.Account.Credentials[i])
		}
	}
	return f
}

func TestW01EmailOTPCountsInOrgNeverAtAccountLevel(t *testing.T) {
	w := newOTPWorld(allowEmailOTP(PolicySpec{}), requireRole("org:member", AAL1))
	f := w.member(w.password, w.mailbox)
	// Sign-in 1 changes nothing (asserted below), so sign-in 2 reads the
	// same facts: the row's "twice" is the same full outcome again.
	var carried Assurance
	for pass := range 2 {
		r := w.open(f, w.y, w.password, w.mailbox)
		if !binds(r.Policy, w.y, AAL1) {
			t.Fatal("org Y's requirement did not bind")
		}
		d := expectGate(t, r, Full)
		if len(d.Changes) != 0 {
			t.Fatalf("sign-in %d: the email OTP re-anchored a credential", pass+1)
		}
		carried = d.Verdict.Assurance()
		if p := carried.Proofs[0]; p.Method != KindPassword || len(p.Anchors) != 0 || len(f.Account.Credentials[0].Anchors) != 0 {
			t.Fatalf("sign-in %d: the password lost its untainted anchors", pass+1)
		}
	}
	use := Request{AccountID: "A", Root: "lineage", Use: Check, Scope: AccountScope(), Account: f.Account, Policy: w.policy(f, AccountScope()), Carried: carried, RecordsArmed: true, Now: w.now}
	if !binds(use.Policy, AccountScope(), AAL1) {
		t.Fatal("org Y's requirement was not imported at the account level")
	}
	expectGate(t, use, Restricted)

	// Rule 6's team half: at a team of org Y, under the org's requirement
	// or the team's own, the mailbox counts there too.
	team := ScopeForTeam("Y", "TY")
	t.Run("W01/Gate/Slice6/TeamLanding", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			layer Scope
			spec  PolicySpec
		}{{"OrgRequires", w.y, requireRole("org:member", AAL1)}, {"TeamRequires", team, requireRole("team:member", AAL1)}} {
			tw := newOTPWorld(allowEmailOTP(PolicySpec{}), PolicySpec{})
			tw.snap.Current = map[string]Revision{
				"platform":           tw.snap.Current["platform"],
				tc.layer.PolicyKey(): {Key: tc.layer.PolicyKey(), Scope: tc.layer, Policy: tc.spec},
			}
			tf := Facts{Account: Account{Credentials: []Credential{tw.password, tw.mailbox}}, Memberships: []Membership{{tw.y, "org:member"}, {team, "team:member"}}}
			r := tw.open(tf, team, tw.password, tw.mailbox)
			if !binds(r.Policy, tc.layer, AAL1) {
				t.Fatalf("%s: the requirement did not bind at the team: %+v", tc.name, r.Policy.Binding)
			}
			expectGate(t, r, Full)
			d := expectGate(t, tw.open(tf, team, tw.password), ChallengeRequired)
			if !slices.Contains(d.Candidates, MailboxID) {
				t.Fatalf("%s: the mailbox was not offered at the team: %v", tc.name, d.Candidates)
			}
		}
	})
}

func TestW36EmailOTPPairingBanAndPlatform(t *testing.T) {
	w := newOTPWorld(allowEmailOTP(PolicySpec{}), requireRole("org:member", AAL1))
	mailed := w.password
	mailed.Anchors = Anchors{Mail}
	google := Credential{ID: "G", Version: 1, Method: KindLink, Level: AAL1, Provider: "google", Anchors: Anchors{}}
	f := w.member(mailed, w.mailbox, google)
	t.Run("W36/Meets/Slice6", func(t *testing.T) {
		p := w.policy(f, w.y)
		req := Requirement{Scope: w.y, Minimum: AAL1}
		if !binds(p, w.y, AAL1) {
			t.Fatal("org Y's requirement did not bind")
		}
		e := evaluation{Request: Request{Account: f.Account, Policy: p, Now: w.now}, gate: compiled}
		all := []Proof{mailed.Proof(w.now), w.mailbox.Proof(w.now), google.Proof(w.now)}
		if e.meets(req, all) {
			t.Fatal("Google and email OTP beside a mailed password met the requirement")
		}
		if !e.meets(req, all[1:]) {
			t.Fatal("Google and email OTP alone did not meet the requirement")
		}
		expectGate(t, w.open(f, w.y, google, w.mailbox), Full)
	})

	// Clause 1 through the gate: a lineage the mailed password opened, then
	// a step-up proving Google and the mailbox. A control lineage opened by
	// a clean password meets the same step-up.
	t.Run("W36/Gate/Slice6/CarriedMailedPassword", func(t *testing.T) {
		stepUp := func(f Facts, opened Credential) Outcome {
			first := opened.Proof(w.now.Add(-time.Minute))
			first.Challenge = 1
			r := Request{AccountID: "A", Root: "lineage", Use: StepUp, Scope: w.y, Account: f.Account, Policy: w.policy(f, w.y),
				Carried: Assurance{Version: AssuranceVersion, Proofs: []Proof{first}}, RecordsArmed: true, Now: w.now,
				Verified: []Proof{google.Proof(w.now), w.mailbox.Proof(w.now)},
				Action:   Action{Operation: MeetBinding, Target: "t", Scope: w.y, Use: StepUp}}
			return Evaluate(r).Outcome
		}
		if got := stepUp(f, mailed); got != StepUpRequired {
			t.Fatalf("Google and email OTP beside a carried mailed password: %s, want %s", got, StepUpRequired)
		}
		if got := stepUp(w.member(w.password, w.mailbox, google), w.password); got != Full {
			t.Fatalf("control, clean password: %s, want %s", got, Full)
		}
	})

	// The mailbox's code authorizes no enrolment: a TOTP enrolled in a
	// lineage the email OTP opened records what the password carries, and that
	// lineage goes on. Rule 6 bans the pair beside any proof that carries
	// mail, a factor's included.
	t.Run("W36/Gate/Slice6/MailFactorBesideTheMailbox", func(t *testing.T) {
		f0 := w.member(w.password, w.mailbox)
		opened := w.open(f0, w.y, w.password, w.mailbox)
		opened.StepUpArmed = true
		d := expectGate(t, opened, Full)
		enrol := w.open(f0, AccountScope())
		enrol.Use, enrol.Carried, enrol.StepUpArmed = Enroll, d.Verdict.Assurance(), true
		de := Evaluate(enrol)
		anchors := ProofAnchors(de.Verdict.Authority().Proofs)
		if !de.Verdict.Authority().Met || len(anchors) != 0 {
			t.Fatalf("the first enrolment of that lineage: met=%v anchors=%v, want the password's none", de.Verdict.Authority().Met, anchors)
		}
		if proofs := de.Verdict.Assurance().Proofs; !slices.ContainsFunc(proofs, func(p Proof) bool { return p.Method == KindEmailOTP }) {
			t.Fatal("the lineage lost its proof of the mailbox")
		}
		// An act on the org records the whole challenge that opened the
		// lineage, and an enrolment keeps the mark of any other proof.
		act := w.open(f0, w.y)
		act.Use, act.Category, act.Carried, act.StepUpArmed = StepUp, Members, d.Verdict.Assurance(), true
		if da := Evaluate(act); !da.Verdict.Authority().Met || !ProofAnchors(da.Verdict.Authority().Proofs).Contains(Mail) {
			t.Fatalf("an act of that lineage on org Y: %s, authority %+v, want the mailbox's mark", da.Outcome, da.Verdict.Authority())
		}
		beside := w.open(w.member(mailed, w.mailbox, google), AccountScope())
		beside.Use, beside.StepUpArmed, beside.Carried = Enroll, true, Assurance{Version: AssuranceVersion}
		for _, c := range []Credential{google, mailed} {
			proof := c.Proof(w.now)
			proof.Challenge, proof.AssertedTime = 1, true
			beside.Carried.Proofs = append(beside.Carried.Proofs, proof)
		}
		if db := Evaluate(beside); !db.Verdict.Authority().Met || !ProofAnchors(db.Verdict.Authority().Proofs).Contains(Mail) {
			t.Fatalf("an enrolment beside a mailed password: %s, authority %+v, want its mark", db.Outcome, db.Verdict.Authority())
		}
		for _, c := range []struct {
			anchors Anchors
			want    Outcome
		}{{anchors, Full}, {Anchors{Mail}, StepUpRequired}} {
			totp := w.totp
			totp.Anchors = c.anchors
			f := w.member(w.password, w.mailbox, totp)
			carried := d.Verdict.Assurance()
			next := totp.Proof(w.now.Add(time.Minute))
			next.Challenge = carried.lastChallenge() + 1
			carried.Proofs = append(carried.Proofs, next)
			use := Request{AccountID: "A", Root: "lineage", Use: Check, Scope: w.y, Account: f.Account, Policy: w.policy(f, w.y), Carried: carried, RecordsArmed: true, StepUpArmed: true, Now: w.now.Add(2 * time.Minute)}
			expectGate(t, use, c.want)
		}
	})

	// Rule 6: "never in a session another proof of which carries mail". A
	// second proof of the mailbox is another proof: a lineage carrying the
	// password and two of them meets nothing at org Y (the model's counts
	// skips the proof itself only), the same lineage with one is full.
	t.Run("W36/Gate/Slice6/TwoProofsOfTheMailbox", func(t *testing.T) {
		f0 := w.member(w.password, w.mailbox)
		p := w.policy(f0, w.y)
		e := evaluation{Request: Request{Account: f0.Account, Policy: p, Now: w.now}, gate: compiled}
		req := Requirement{Scope: w.y, Minimum: AAL1}
		first, second := w.mailbox.Proof(w.now.Add(-2*time.Hour)), w.mailbox.Proof(w.now.Add(-time.Hour))
		if !e.meets(req, []Proof{w.password.Proof(w.now), first}) {
			t.Fatal("the password and one proof of the mailbox did not meet org Y's aal1")
		}
		if e.meets(req, []Proof{w.password.Proof(w.now), first, second}) {
			t.Fatal("the password and two proofs of the mailbox met org Y's aal1")
		}
		opened := w.password.Proof(w.now.Add(-2 * time.Hour))
		opened.Challenge, first.Challenge, second.Challenge = 1, 1, 2
		use := func(proofs ...Proof) Outcome {
			r := Request{AccountID: "A", Root: "lineage", Use: Check, Scope: w.y, Account: f0.Account, Policy: p,
				Carried: Assurance{Version: AssuranceVersion, Proofs: proofs}, RecordsArmed: true, StepUpArmed: true, Now: w.now}
			return Evaluate(r).Outcome
		}
		if got := use(opened, first); got != Full {
			t.Fatalf("a lineage carrying the password and the mailbox at org Y: %s, want %s", got, Full)
		}
		if got := use(opened, first, second); got != StepUpRequired {
			t.Fatalf("a lineage carrying the password and two proofs of the mailbox at org Y: %s, want %s", got, StepUpRequired)
		}
	})

	// A fresh proof of the mailbox joins the carried set, where beside the
	// carried one it counts nowhere: the gate never asks it again there. A
	// members step-up on a lineage the password and the mailbox opened,
	// proving the mailbox once more, offers the password alone, whose fresh
	// proof beside the carried mailbox meets org Y's aal1; a lineage the
	// password alone opened is still asked the mailbox.
	t.Run("W36/Gate/Slice6/StepUpBesideACarriedMailboxProof", func(t *testing.T) {
		f0 := w.member(w.password, w.mailbox)
		opened := expectGate(t, w.open(f0, w.y, w.password, w.mailbox), Full)
		at := w.now.Add(time.Hour)
		stepUp := func(carried Assurance, verified ...Credential) Decision {
			r := Request{AccountID: "A", Root: "lineage", Use: StepUp, Scope: w.y, Category: Members, Account: f0.Account, Policy: w.policy(f0, w.y),
				Carried: carried, RecordsArmed: true, StepUpArmed: true, Now: at}
			for _, c := range verified {
				r.Verified = append(r.Verified, c.Proof(at))
			}
			return Evaluate(r)
		}
		if d := stepUp(opened.Verdict.Assurance(), w.mailbox); d.Outcome != StepUpRequired || !slices.Equal(d.Candidates, []string{w.password.ID}) {
			t.Fatalf("a members step-up re-proving the mailbox beside the carried one: %s, candidates %v, want %s offering the password alone",
				d.Outcome, d.Candidates, StepUpRequired)
		}
		if d := stepUp(opened.Verdict.Assurance(), w.password); d.Outcome != Full {
			t.Fatalf("a members step-up re-proving the password beside the carried mailbox: %s, want %s", d.Outcome, Full)
		}
		password := w.password.Proof(at.Add(-time.Minute))
		password.Challenge = 1
		if d := stepUp(Assurance{Version: AssuranceVersion, Proofs: []Proof{password}}); d.Outcome != StepUpRequired || !slices.Contains(d.Candidates, MailboxID) {
			t.Fatalf("a members step-up on a lineage the password alone opened: %s, candidates %v, want the mailbox asked", d.Outcome, d.Candidates)
		}
	})

	t.Run("W36/Gate/Slice6/AutoLinkBesideTheMailbox", func(t *testing.T) {
		auto := AutoLink("A", "google", "", 1)
		f := w.member(w.password, auto, w.mailbox)
		expectGate(t, w.open(f, w.y, auto, w.mailbox), ChallengeRequired)
		expectGate(t, w.open(f, w.y, w.password, w.mailbox), Full)
	})

	t.Run("W36/Gate/Slice6/Platform", func(t *testing.T) {
		admin := newOTPWorld(allowEmailOTP(requireRole("super_admin", AAL1)), PolicySpec{})
		sa := Facts{Account: Account{Credentials: []Credential{admin.password, admin.mailbox}}, Admin: true}
		r := admin.open(sa, PlatformScope(), admin.password, admin.mailbox)
		if !binds(r.Policy, PlatformScope(), AAL1) {
			t.Fatal("the super-admin requirement did not bind")
		}
		expectGate(t, r, Restricted)
	})
}

func TestW51MailboxIsChallengedWhereTheOrgAllowsIt(t *testing.T) {
	w := newOTPWorld(allowEmailOTP(PolicySpec{}), requireRole("org:member", AAL1))
	f := w.member(w.password, w.mailbox)
	d := expectGate(t, w.open(f, w.y, w.password), ChallengeRequired)
	if !slices.Contains(d.Candidates, MailboxID) {
		t.Fatalf("the mailbox was not offered: %v", d.Candidates)
	}
	// The same org refusing the method again offers nothing.
	refused := newOTPWorld(allowEmailOTP(PolicySpec{}), func() PolicySpec {
		spec := requireRole("org:member", AAL1)
		spec.Methods = []Kind{KindTOTP, KindRecovery}
		return spec
	}())
	expectGate(t, refused.open(f, refused.y, refused.password), Restricted)
}

func TestW19MailedPasswordBesideEmailOTPIsChallenged(t *testing.T) {
	// The passkey of the first clause is slice 8's; a held TOTP stands for
	// the protection it gives: an enrolled account opened by a mailed
	// password.
	t.Run("W19/Gate/Slice6/BesideTheMailbox", func(t *testing.T) {
		w := newOTPWorld(allowEmailOTP(PolicySpec{}), PolicySpec{})
		mailed := w.password
		mailed.Anchors = Anchors{Mail}
		f := w.member(mailed, w.totp, w.mailbox)
		d := expectGate(t, w.open(f, w.y, mailed, w.mailbox), ChallengeRequired)
		if !slices.Equal(d.Candidates, []string{"T"}) {
			t.Fatalf("the held factor was not asked: %v", d.Candidates)
		}
		if len(d.Changes) != 0 || !apply(f, d.Changes).Account.Credentials[0].Anchors.Equal(Anchors{Mail}) {
			t.Fatal("the password lost mail")
		}
	})
	// Beside the only factor, of a class withdrawn as broken, in an org that
	// allows the email OTP and requires aal1: the mailbox never stands in.
	// The model's W19 answers restricted for the mailed password and the
	// broken factor (model.py, w19); the gate refuses a fresh proof of a
	// class named broken outright, with or without the email OTP. That last
	// assertion pins the code's refusal; the slice that owns broken classes
	// decides which side is right.
	t.Run("W19/Gate/Slice6/BesideABrokenFactor", func(t *testing.T) {
		platform := allowEmailOTP(PolicySpec{})
		platform.Broken = []Class{SymmetricLegacy}
		w := newOTPWorld(platform, requireRole("org:member", AAL1))
		mailed := w.password
		mailed.Anchors = Anchors{Mail}
		legacy := Credential{ID: "T", Version: 1, Method: KindTOTP, Level: AAL2, Class: SymmetricLegacy, Algorithm: SHA1, Transport: TransportPQ, Anchors: Anchors{}}
		f := w.member(mailed, legacy, w.mailbox)
		// The broken factor is never offered: the sign-in its password
		// opens lands restricted, and a proof of it is refused outright.
		d := expectGate(t, w.open(f, w.y, mailed), Restricted)
		if len(d.Candidates) != 0 {
			t.Fatalf("a candidate stood in for the broken factor: %v", d.Candidates)
		}
		if len(d.Changes) != 0 || !apply(f, d.Changes).Account.Credentials[0].Anchors.Equal(Anchors{Mail}) {
			t.Fatal("the password lost mail")
		}
		d = expectGate(t, w.open(f, w.y, mailed, w.mailbox), Restricted)
		if len(d.Changes) != 0 {
			t.Fatal("the password lost mail beside the mailbox")
		}
		expectGate(t, w.open(f, w.y, mailed, legacy), Refused)
	})
}

type fakeMethod struct {
	kind  Kind
	level Level
}

func (m fakeMethod) Kind() Kind                               { return m.kind }
func (m fakeMethod) Level() Level                             { return m.level }
func (fakeMethod) Class() Class                               { return Symmetric }
func (fakeMethod) Enroll(EnrollRequest) (Enrollment, error)   { return Enrollment{}, errNotEnrollable }
func (fakeMethod) Challenge(ChallengeRequest) (Prompt, error) { return Prompt{}, ErrFactorChanged }
func (fakeMethod) Verify(VerifyRequest) (Verification, error) { return Verification{}, ErrBadCode }

type besideMethod struct {
	fakeMethod
	held bool
}

func (m besideMethod) Held() bool       { return m.held }
func (besideMethod) MailAnchored() bool { return false }

func TestNewGateKeepsHeldMethodsAtAAL2(t *testing.T) {
	panics := func(name string, m Method) {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("the gate accepted the method")
				}
			}()
			NewGate(m)
		})
	}
	panics("AAL1Held", besideMethod{fakeMethod{"sms", AAL1}, true})
	panics("AAL1NotBeside", fakeMethod{"sms", AAL1})
	panics("NoLevel", besideMethod{fakeMethod{"sms", ""}, false})
	panics("KnownKind", besideMethod{fakeMethod{KindTOTP, AAL1}, false})
	g := NewGate(besideMethod{fakeMethod{"sms", AAL1}, false}, fakeMethod{"key", AAL2})
	if !g.notHeld("sms") || g.notHeld("key") || g.notHeld("unknown") {
		t.Fatal("wrong held profile")
	}
	if !compiled.notHeld(KindEmailOTP) || !compiled.mailAnchored(KindEmailOTP) ||
		!compiled.supports(MailboxCredential(0).Proof(time.Unix(1, 0))) {
		t.Fatal("wrong compiled email OTP profile")
	}
	other := MailboxCredential(0).Proof(time.Unix(1, 0))
	other.Algorithm = SHA512
	if compiled.supports(other) {
		t.Fatal("the email OTP profile accepts another algorithm")
	}
}

func TestEmailOTPNeverEnrolsNorHolds(t *testing.T) {
	w := newOTPWorld(allowEmailOTP(PolicySpec{}), PolicySpec{})
	a := Account{Credentials: []Credential{w.password, w.mailbox}}
	if a.Enrolled() || a.Protected() {
		t.Fatal("the mailbox enrolled the account")
	}
	if !(Account{Credentials: []Credential{w.password, {ID: "N", Method: "newer"}}}).Enrolled() {
		t.Fatal("an unknown factor kind read as absent")
	}
	if StrongProof(w.mailbox.Proof(w.now)) || !StrongProof(w.totp.Proof(w.now)) || StrongProof(w.password.Proof(w.now)) {
		t.Fatal("wrong strong proof")
	}
	e := evaluation{Request: Request{Account: a, Policy: w.policy(w.member(a.Credentials...), w.y), Now: w.now}, gate: compiled}
	if e.held(w.mailbox) || !e.counts(w.mailbox.Proof(w.now), w.y) {
		t.Fatal("the mailbox is held, or does not count where allowed")
	}
}

// A category step-up owes a held factor's proof: an email OTP never meets
// one, even where it meets the org's requirement.
func TestEmailOTPNeverMeetsACategoryStepUp(t *testing.T) {
	w := newOTPWorld(allowEmailOTP(PolicySpec{}), requireRole("org:member", AAL1))
	f := w.member(w.password, w.totp, w.mailbox)
	r := w.open(f, w.y, w.password, w.totp)
	d := expectGate(t, r, Full)
	r.Carried, r.Use, r.Verified = d.Verdict.Assurance(), StepUp, nil
	r.Now = r.Now.Add(time.Hour)
	r.Category = SignInConfig
	r.Verified = []Proof{w.mailbox.Proof(r.Now)}
	d = expectGate(t, r, StepUpRequired)
	if slices.Contains(d.Candidates, MailboxID) {
		t.Fatal("the mailbox was offered for a category step-up")
	}
	r.Verified = []Proof{w.totp.Proof(r.Now)}
	expectGate(t, r, Full)
}

// A nil method list inherits the compiled choices, which leave the email
// OTP off: only a list that names it admits it.
func TestEmailOTPNeedsAnExplicitAllowance(t *testing.T) {
	w := newOTPWorld(allowEmailOTP(PolicySpec{}), requireRole("org:member", AAL1))
	proof := w.mailbox.Proof(w.now)
	if (Acceptance{}).accepts(proof) || !(Acceptance{Methods: []Kind{KindEmailOTP}}).accepts(proof) || !(Acceptance{}).accepts(w.totp.Proof(w.now)) {
		t.Fatal("wrong explicit allowance")
	}
	f := w.member(w.password, w.mailbox)
	r := w.open(f, w.y, w.password)
	r.Policy.Platform, r.Policy.Levels = Acceptance{}, nil
	expectGate(t, r, Restricted)
}

// Rule 5: a mailbox proof re-anchors nothing, and nothing re-anchors the
// mailbox.
func TestEmailOTPReanchorsNothing(t *testing.T) {
	x := ScopeForOrg("X")
	q := ProviderAnchor("X", "q")
	w := newOTPWorld(allowEmailOTP(PolicySpec{}), PolicySpec{})
	w.y = x
	w.snap.Current = map[string]Revision{"platform": w.snap.Current["platform"]}
	tainted := w.password
	tainted.Anchors = Anchors{Mail, q}
	f := w.member(tainted, w.mailbox)
	f.Account.Providers = Anchors{q}
	r := w.open(f, x, tainted, w.mailbox)
	if d := Evaluate(r); len(d.Changes) != 0 {
		t.Fatalf("the email OTP re-anchored the password: %+v", d.Changes)
	}

	f = w.member(w.password, w.totp, w.mailbox)
	d := expectGate(t, w.open(f, x, w.password, w.totp, w.mailbox), Full)
	if len(d.Changes) != 0 {
		t.Fatalf("a factor re-anchored the mailbox: %+v", d.Changes)
	}
	for _, p := range d.Verdict.Assurance().Proofs {
		if p.Method == KindEmailOTP && !p.Anchors.Equal(Anchors{Mail}) {
			t.Fatal("the mailbox proof lost mail")
		}
	}
}

// F12: feasibility is judged at the requirement's setting level. The email
// OTP makes an org's requirement feasible there, never the platform's; the
// account level imports what its setting level can meet (ADR-191 §2 Rule 9).
func TestEmailOTPFeasibilityIsScoped(t *testing.T) {
	only := PolicySpec{Methods: []Kind{KindEmailOTP}}
	top := Resolve([]Layer{{Scope: PlatformScope(), Spec: allowEmailOTP(PolicySpec{})}}).Effective
	org := Resolve([]Layer{{Scope: PlatformScope(), Spec: allowEmailOTP(PolicySpec{})}, {Scope: ScopeForOrg("Y"), Spec: only}}).Effective
	if !org.CanMeetAt(ScopeForOrg("Y"), AAL1) || !org.CanMeetAt(ScopeForTeam("Y", "T"), AAL1) {
		t.Fatal("the email OTP did not make an org requirement feasible")
	}
	if org.CanMeetAt(PlatformScope(), AAL1) || org.CanMeetAt(ScopeForOrg("Y"), AAL2) {
		t.Fatal("the email OTP made a platform or aal2 requirement feasible")
	}
	if !top.CanMeetAt(PlatformScope(), AAL1) {
		t.Fatal("control: TOTP no longer feasible")
	}
	admin := Resolve([]Layer{{Scope: PlatformScope(), Spec: PolicySpec{Methods: []Kind{KindEmailOTP}, Roles: map[string]RoleRule{"super_admin": {Required: ptr(true), Minimum: AAL1}}}}}).Effective
	if admin.AdminFeasible() {
		t.Fatal("an email-OTP-only platform met the super-admin requirement")
	}

	spec := requireRole("org:member", AAL1)
	spec.Methods = only.Methods
	w := newOTPWorld(allowEmailOTP(PolicySpec{}), spec)
	f := w.member(w.password, w.mailbox)
	if !binds(w.policy(f, w.y), w.y, AAL1) {
		t.Fatal("org Y's requirement did not bind in org Y")
	}
	if p := w.policy(f, AccountScope()); !slices.Contains(p.Binding, Requirement{Scope: AccountScope(), Minimum: AAL1, origin: w.y}) {
		t.Fatalf("an email-OTP-only requirement was not imported at the account level: %+v", p.Binding)
	}
	// Setting that requirement is no relaxation: org Y can meet it. The
	// platform drops its own aal2 requirement, which no org without TOTP
	// meets.
	relaxed := newOTPWorld(allowEmailOTP(PolicySpec{Roles: map[string]RoleRule{"super_admin": {Required: ptr(false)}}}), spec)
	before := Snapshot{Current: map[string]Revision{"platform": relaxed.snap.Current["platform"]}}
	if _, proof := CompareAt(before, relaxed.snap, relaxed.y, editAt); proof {
		t.Fatal("an org requirement the email OTP meets read as infeasible")
	}

	withCategory := spec
	withCategory.Categories = map[Category]CategoryRule{AccountSecurity: {Minimum: AAL1}}
	w = newOTPWorld(allowEmailOTP(PolicySpec{}), withCategory)
	if got := w.snap.Category(f, AccountScope(), AccountSecurity).Minimum; got != AAL1 {
		t.Fatalf("an email-OTP-only category minimum was not imported at the account level: %q", got)
	}
}

// A password thief in an email-OTP-only org: the org's requirement holds the
// account level, where mail never counts, so the password alone cannot move
// the address the org's only factor reaches. The member cannot enrol a factor
// the org refuses either: Rule 10 says why none can (ADR-191 §2 Rule 9,
// Rule 10; the Mailboxes consequence).
func TestEmailOTPOnlyOrgHoldsTheAccountLevel(t *testing.T) {
	spec := requireRole("org:member", AAL1)
	spec.Methods = []Kind{KindEmailOTP}
	w := newOTPWorld(allowEmailOTP(PolicySpec{}), spec)
	f := w.member(w.password, w.mailbox)

	open := w.open(f, AccountScope(), w.password)
	open.StepUpArmed = true
	d := expectGate(t, open, Restricted)
	if len(d.Candidates) != 0 {
		t.Fatalf("the account level offered a proof: %v", d.Candidates)
	}
	if reason := open.Policy.Restriction(f.Account); reason != "no_method" {
		t.Fatalf("restriction reason %q, want no_method", reason)
	}

	// POST /api/me/email lands at the account level, category account_security.
	var line Timeline
	start := w.now.Add(-30 * 24 * time.Hour)
	w.snap.ResolveFor(&line, f, AccountScope(), AccountSecurity, start, start.Add(-time.Hour))
	policy, _ := w.snap.ResolveFor(&line, f, AccountScope(), AccountSecurity, w.now, start.Add(-time.Hour))
	step := Request{AccountID: "A", Root: "lineage", Use: StepUp, Scope: AccountScope(), Category: AccountSecurity,
		Account: f.Account, Policy: policy, Carried: d.Verdict.Assurance(), RecordsArmed: true, StepUpArmed: true, Now: w.now.Add(time.Minute)}
	step.Verified = []Proof{w.password.Proof(step.Now)}
	expectGate(t, step, StepUpRequired)

	expectGate(t, w.open(f, w.y, w.password, w.mailbox), Full)
}

func TestEmailOTPPolicyChoices(t *testing.T) {
	platform := allowEmailOTP(PolicySpec{})
	if err := platform.Validate(PlatformScope(), Defaults()); err != nil {
		t.Fatalf("the platform cannot allow the email OTP: %v", err)
	}
	if Defaults().Acceptance().accepts(MailboxCredential(0).Proof(time.Unix(1, 0))) {
		t.Fatal("the email OTP is on by default")
	}
	parent := Resolve([]Layer{{Scope: PlatformScope(), Spec: platform}}).Effective
	y := ScopeForOrg("Y")
	if err := (PolicySpec{Methods: []Kind{KindTOTP}}).Validate(y, parent); err != nil {
		t.Fatalf("an org cannot refuse the email OTP again: %v", err)
	}
	if err := (PolicySpec{Methods: []Kind{KindTOTP, KindEmailOTP}}).Validate(y, Defaults()); err == nil {
		t.Fatal("an org allowed the email OTP the platform does not")
	}
	if _, proof := Compare(PlatformScope(), Defaults(), Resolve([]Layer{{Scope: PlatformScope(), Spec: platform}}).Effective); !proof {
		t.Fatal("allowing the email OTP is not a widening")
	}
	before := Snapshot{Current: map[string]Revision{"platform": {Key: "platform", Scope: PlatformScope(), Policy: platform}}}
	after := Snapshot{Current: map[string]Revision{"platform": before.Current["platform"], y.PolicyKey(): {Key: y.PolicyKey(), Scope: y, Policy: PolicySpec{Methods: []Kind{KindTOTP, KindRecovery}}}}}
	if rises, _ := CompareAt(before, after, y, editAt); !slices.Equal(rises, []string{"methods"}) {
		t.Fatalf("refusing the email OTP again is not a rise: %v", rises)
	}
	if got := (PolicySpec{Methods: []Kind{KindTOTP}}).excluded(MailboxCredential(0).Proof(time.Unix(1, 0))); !slices.Equal(got, []string{"methods"}) {
		t.Fatalf("a policy refusing the email OTP did not exclude its proof: %v", got)
	}
}

// Rule 7 judges class, algorithm and enrolment transport for a second
// factor, a recovery code or a passkey only. A policy that allows the email
// OTP and narrows those fields still counts the mailbox: only the method
// filter and Rule 6 decide it (ADR-191 §2 Rules 6, 7).
func TestEmailOTPOnlyItsMethodFilters(t *testing.T) {
	for _, tc := range []struct {
		name   string
		narrow func(*PolicySpec)
	}{
		{"RequirePQTransport", func(p *PolicySpec) { p.RequirePQTransport = ptr(true) }},
		{"ClassesWithoutSymmetric", func(p *PolicySpec) { p.Classes = []Class{SymmetricLegacy} }},
		{"AlgorithmsWithoutHMACSHA384", func(p *PolicySpec) { p.Algorithms = []string{SHA512} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := requireRole("org:member", AAL1)
			tc.narrow(&spec)
			w := newOTPWorld(allowEmailOTP(PolicySpec{}), spec)
			f := w.member(w.password, w.mailbox)
			expectGate(t, w.open(f, w.y, w.password, w.mailbox), Full)
			d := expectGate(t, w.open(f, w.y, w.password), ChallengeRequired)
			if !slices.Contains(d.Candidates, MailboxID) {
				t.Fatalf("the mailbox was not offered: %v", d.Candidates)
			}
			only := spec
			only.Methods = []Kind{KindEmailOTP}
			if !newOTPWorld(allowEmailOTP(PolicySpec{}), only).snap.Effective(w.y).CanMeetAt(w.y, AAL1) {
				t.Fatal("an email-OTP-only org reads infeasible")
			}
			if fields := Resolve([]Layer{{Scope: PlatformScope(), Spec: allowEmailOTP(PolicySpec{})}, {Scope: w.y, Spec: spec}}).Effective.excluded(w.mailbox.Proof(w.now)); len(fields) != 0 {
				t.Fatalf("the narrowing excluded the mailbox proof: %v", fields)
			}
		})
	}
	// The platform's narrowings are read by prepare() too, which checks a
	// fresh proof at the platform's acceptance; a class named broken, which
	// counts nowhere, withdraws a factor's class, never the mailbox's.
	for _, tc := range []struct {
		name   string
		narrow func(*PolicySpec)
	}{
		{"PlatformRequirePQTransport", func(p *PolicySpec) { p.RequirePQTransport = ptr(true) }},
		{"PlatformSymmetricBroken", func(p *PolicySpec) { p.Broken = []Class{Symmetric} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			platform := allowEmailOTP(PolicySpec{})
			tc.narrow(&platform)
			w := newOTPWorld(platform, requireRole("org:member", AAL1))
			f := w.member(w.password, w.mailbox)
			expectGate(t, w.open(f, w.y, w.password, w.mailbox), Full)
			if d := expectGate(t, w.open(f, w.y, w.password), ChallengeRequired); !slices.Contains(d.Candidates, MailboxID) {
				t.Fatalf("the mailbox was not offered: %v", d.Candidates)
			}
		})
	}
}

// Feasibility and the gate read one acceptance: for an account holding only
// a password and its mailbox, an email-OTP-only setter's requirement is
// feasible exactly where the gate meets it.
func TestEmailOTPFeasibilityAgreesWithTheGate(t *testing.T) {
	team := ScopeForTeam("Y", "TY")
	for _, tc := range []struct {
		name   string
		narrow func(*PolicySpec)
	}{
		{"Allowed", func(*PolicySpec) {}},
		{"SymmetricBroken", func(*PolicySpec) {}},
		{"RequirePQTransport", func(p *PolicySpec) { p.RequirePQTransport = ptr(true) }},
		{"ClassesWithoutSymmetric", func(p *PolicySpec) { p.Classes = []Class{SymmetricLegacy} }},
		{"AlgorithmsWithoutHMACSHA384", func(p *PolicySpec) { p.Algorithms = []string{SHA512} }},
		{"Refused", func(p *PolicySpec) { p.Methods = []Kind{} }},
	} {
		for _, at := range []struct {
			setter Scope
			role   string
		}{{ScopeForOrg("Y"), "org:member"}, {team, "team:member"}} {
			t.Run(tc.name+"/"+string(at.setter.Kind), func(t *testing.T) {
				spec := requireRole(at.role, AAL1)
				spec.Methods = []Kind{KindEmailOTP}
				tc.narrow(&spec)
				platform := allowEmailOTP(PolicySpec{})
				if tc.name == "SymmetricBroken" {
					platform.Broken = []Class{Symmetric}
				}
				w := newOTPWorld(platform, PolicySpec{})
				w.snap.Current = map[string]Revision{
					"platform":            w.snap.Current["platform"],
					at.setter.PolicyKey(): {Key: at.setter.PolicyKey(), Scope: at.setter, Policy: spec},
				}
				f := Facts{Account: Account{Credentials: []Credential{w.password, w.mailbox}}, Memberships: []Membership{{w.y, "org:member"}, {team, "team:member"}}}
				r := w.open(f, team, w.password, w.mailbox)
				if !binds(r.Policy, at.setter, AAL1) {
					t.Fatalf("the requirement did not bind: %+v", r.Policy.Binding)
				}
				feasible := w.snap.Effective(at.setter).CanMeetAt(at.setter, AAL1)
				if met := Evaluate(r).Outcome == Full; met != feasible {
					t.Fatalf("CanMeetAt=%v, gate met=%v", feasible, met)
				}
				if feasible != (tc.name != "Refused") {
					t.Fatalf("CanMeetAt=%v", feasible)
				}
			})
		}
	}
}

// Rule 10's "says why none can": an enrolled account whose only factor the
// platform no longer accepts takes the administrator's reset; the mailbox,
// which is no held factor, never turns that into an enrolment.
func TestEmailOTPRestrictionReason(t *testing.T) {
	platform := allowEmailOTP(PolicySpec{})
	platform.TOTPAlgorithms = []string{SHA512}
	w := newOTPWorld(platform, PolicySpec{})
	legacy := Credential{ID: "T", Version: 1, Method: KindTOTP, Level: AAL2, Class: SymmetricLegacy, Algorithm: SHA1, Transport: TransportPQ, Anchors: Anchors{}}
	for _, creds := range [][]Credential{{w.password, legacy}, {w.password, legacy, w.mailbox}} {
		f := Facts{Account: Account{Credentials: creds}}
		r := w.open(f, AccountScope(), w.password)
		expectGate(t, r, Restricted)
		if reason := r.Policy.Restriction(f.Account); reason != "admin_reset" {
			t.Fatalf("%d credentials: restriction reason %q, want admin_reset", len(creds), reason)
		}
	}
}

// A mailbox proof made before a credential act, an address change included,
// is refused when it is presented fresh: the mailbox's version follows the
// account's credential version.
func TestEmailOTPMailboxVersionFollowsTheCredentialVersion(t *testing.T) {
	if MailboxCredential(0).Version == MailboxCredential(1).Version {
		t.Fatal("the mailbox version ignores the credential version")
	}
	w := newOTPWorld(allowEmailOTP(PolicySpec{}), requireRole("org:member", AAL1))
	moved := MailboxCredential(1)
	f := w.member(w.password, moved)
	stale := w.open(f, w.y, w.password)
	stale.Verified = append(stale.Verified, MailboxCredential(0).Proof(w.now))
	expectGate(t, stale, Refused)
	current := w.open(f, w.y, w.password, moved)
	expectGate(t, current, Full)
}

// Compare judges a requirement and a category minimum at the scope that
// sets them, each on its own: a platform narrowing that leaves only the
// email OTP meeting a platform-set minimum is a relaxation (ADR-191 §3).
func TestEmailOTPPlatformNarrowingIsARelaxation(t *testing.T) {
	old := Resolve([]Layer{{Scope: PlatformScope(), Spec: allowEmailOTP(PolicySpec{Roles: map[string]RoleRule{"super_admin": {Required: ptr(false)}}})}}).Effective
	narrow := func(edit func(*PolicySpec)) PolicySpec {
		spec := PolicySpec{Methods: []Kind{KindEmailOTP, KindRecovery}, Roles: map[string]RoleRule{"super_admin": {Required: ptr(false)}}}
		edit(&spec)
		return Resolve([]Layer{{Scope: PlatformScope(), Spec: spec}}).Effective
	}
	for _, tc := range []struct {
		name string
		edit func(*PolicySpec)
	}{
		{"CategoryMinimum", func(p *PolicySpec) { p.Categories = map[Category]CategoryRule{AccountSecurity: {Minimum: AAL1}} }},
		{"RoleRequirement", func(p *PolicySpec) {
			p.Roles["org:member"] = RoleRule{Required: ptr(true), Minimum: AAL1}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := old
			if tc.name == "CategoryMinimum" {
				before.Categories = maps.Clone(old.Categories)
				before.Categories[AccountSecurity] = CategoryRule{Minimum: AAL1, MaxAgeSeconds: old.Categories[AccountSecurity].MaxAgeSeconds}
			} else {
				before.Roles = maps.Clone(old.Roles)
				before.Roles["org:member"] = RoleRule{Required: ptr(true), Minimum: AAL1}
			}
			rises, proof := Compare(PlatformScope(), before, narrow(tc.edit))
			if !slices.Equal(rises, []string{"methods"}) || !proof {
				t.Fatalf("rises=%v proof=%v, want [methods] and a relaxation", rises, proof)
			}
		})
	}
}
