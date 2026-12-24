package mfa

import (
	"slices"
	"testing"
	"time"
)

// holdWorld is org Y requiring aal1 of its members, met by the password and
// the mailbox, under a platform that allows the email OTP; requirements are
// armed ten days before now and the account is first evaluated an hour later.
func holdWorld(t *testing.T) (otpWorld, Facts, *Timeline, time.Time) {
	t.Helper()
	w := newOTPWorld(allowEmailOTP(PolicySpec{}), requireRole("org:member", AAL1))
	f := w.member(w.password, w.mailbox)
	armed := w.now.Add(-10 * 24 * time.Hour)
	var line Timeline
	expectMailboxAsked(t, w.openAt(&line, f, w.y, armed.Add(time.Hour), armed, w.password))
	return w, f, &line, armed
}

// replayTo replays the snapshot's unseen revisions on line up to at.
func (w *otpWorld) replayTo(line *Timeline, f Facts, at, armed time.Time) {
	w.snap.Replay(line, f, at, armed)
	w.snap.Changes = nil
}

// ADR-191 §4, the hold date: a method no longer allowed is a rise whatever
// the shape of the edit. The platform's reset of its methods to the compiled
// default refuses the email OTP as an explicit list does: the mailbox counts
// until the hold date, at the org and so at the account level, and the hold
// is the grace. The model's timeline: refused at day 10, full until day 17,
// restricted from it.
func TestEmailOTPPlatformWithdrawalHolds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		methods []Kind
	}{{"ResetToDefault", nil}, {"ExplicitList", []Kind{KindTOTP, KindRecovery}}} {
		t.Run(tc.name, func(t *testing.T) {
			w, f, line, armed := holdWorld(t)
			t1 := w.now.Add(-time.Hour)
			w.snap = stepRev(t, w.snap, PlatformScope(), PolicySpec{Methods: tc.methods}, t1, 1)
			r1 := w.snap.Current["platform"]
			if !slices.Equal(r1.Fields, []string{"methods"}) || !r1.HoldUntil.Equal(t1.Add(7*24*time.Hour)) {
				t.Fatalf("the withdrawal recorded fields=%v hold=%v", r1.Fields, r1.HoldUntil)
			}
			w.replayTo(line, f, w.now, armed)
			if !slices.ContainsFunc(line.Awards, func(a Award) bool { return a.ID == MailboxID && a.Setter == "platform" && a.At == w.y.PolicyKey() }) {
				t.Fatalf("no hold for the mailbox at org Y: %+v", line.Awards)
			}
			for _, at := range []time.Time{w.now, w.now.Add(6 * 24 * time.Hour)} {
				w.replayTo(line, f, at, armed)
				expectMailboxAsked(t, w.openAt(line, f, w.y, at, armed, w.password))
				expectGate(t, w.openAt(line, f, w.y, at, armed, w.password, w.mailbox), Full)
				expectGate(t, w.openAt(line, f, AccountScope(), at, armed, w.password), Restricted)
			}
			after := r1.HoldUntil.Add(time.Minute)
			w.replayTo(line, f, after, armed)
			r := w.openAt(line, f, w.y, after, armed, w.password)
			if r.Policy.acceptedAt(w.mailbox.Proof(after), w.y, AAL1, after) {
				t.Fatal("the mailbox still counts at org Y past the hold date")
			}
			expectGate(t, r, Restricted)
			if d := line.Levels[0]; !d.Due.Equal(r1.HoldUntil) {
				t.Fatalf("the hold was not the grace: deadline %+v, hold %v", d, r1.HoldUntil)
			}
		})
	}

	// A later platform edit inside the hold keeps the award: the platform's
	// unset list still refuses the email OTP there (Replay's kept awards).
	t.Run("ResetToDefaultThenAnotherEdit", func(t *testing.T) {
		w, f, line, armed := holdWorld(t)
		w.snap = stepRev(t, w.snap, PlatformScope(), PolicySpec{}, w.now.Add(-2*time.Hour), 1)
		w.snap = stepRev(t, w.snap, PlatformScope(), PolicySpec{RememberSeconds: ptr(int64(3600))}, w.now.Add(-time.Hour), 2)
		w.replayTo(line, f, w.now, armed)
		expectMailboxAsked(t, w.openAt(line, f, w.y, w.now, armed, w.password))
		expectGate(t, w.openAt(line, f, w.y, w.now, armed, w.password, w.mailbox), Full)
	})

	// A later platform rise of another field inside the hold excludes the
	// email OTP on both of its sides: it awards the mailbox nothing, so the
	// mailbox's hold stays the first one's (one filter, one date). Past it
	// the mailbox counts at org Y no more.
	t.Run("ResetToDefaultThenAnotherRise", func(t *testing.T) {
		w, f, line, armed := holdWorld(t)
		t1 := w.now.Add(-6 * 24 * time.Hour)
		w.snap = stepRev(t, w.snap, PlatformScope(), PolicySpec{}, t1, 1)
		w.snap = stepRev(t, w.snap, PlatformScope(), PolicySpec{TOTPAlgorithms: []string{SHA512}}, t1.Add(24*time.Hour), 2)
		if r2 := w.snap.Current["platform"]; !slices.Equal(r2.Fields, []string{"totp_algorithms"}) {
			t.Fatalf("the second rise recorded fields=%v", r2.Fields)
		}
		after := t1.Add(7*24*time.Hour + time.Minute)
		w.replayTo(line, f, after, armed)
		if slices.ContainsFunc(line.Awards, func(a Award) bool { return a.ID == MailboxID }) {
			t.Fatalf("a hold names the mailbox past the first hold date: %+v", line.Awards)
		}
		r := w.openAt(line, f, w.y, after, armed, w.password, w.mailbox)
		if r.Policy.acceptedAt(w.mailbox.Proof(after), w.y, AAL1, after) {
			t.Fatal("the mailbox still counts at org Y past the first hold date")
		}
		expectNotFull(t, r, "org Y past the first hold date, password and mailbox")
	})

	// Org Y refused the email OTP with a longer hold of its own; the platform
	// then withdraws it with a shorter one. Past the platform's hold date the
	// method is allowed nowhere (ADR-191 §1): the mailbox counts nowhere,
	// whatever hold org Y's refusal earned, and nothing offers it.
	for _, tc := range []struct {
		name    string
		methods []Kind
	}{{"LowerHoldOutlivedResetToDefault", nil}, {"LowerHoldOutlivedExplicitList", []Kind{KindTOTP, KindRecovery}}} {
		t.Run(tc.name, func(t *testing.T) {
			long := allowEmailOTP(PolicySpec{GraceSeconds: ptr(int64(30 * 24 * 3600))})
			w := newOTPWorld(long, requireRole("org:member", AAL1))
			f := w.member(w.password, w.mailbox)
			armed := w.now.Add(-40 * 24 * time.Hour)
			var line Timeline
			w.openAt(&line, f, w.y, armed.Add(time.Hour), armed, w.password)
			refuse := requireRole("org:member", AAL1)
			refuse.Methods = []Kind{KindTOTP, KindRecovery}
			w.snap = stepRev(t, w.snap, w.y, refuse, w.now.Add(-20*24*time.Hour), 1)
			short := long
			short.GraceSeconds = ptr(int64(24 * 3600))
			w.snap = stepRev(t, w.snap, PlatformScope(), short, w.now.Add(-19*24*time.Hour), 2)
			gone := short
			gone.Methods = tc.methods
			w.snap = stepRev(t, w.snap, PlatformScope(), gone, w.now.Add(-18*24*time.Hour), 3)
			w.replayTo(&line, f, w.now, armed)
			r := w.openAt(&line, f, w.y, w.now, armed, w.password)
			if r.Policy.acceptedAt(w.mailbox.Proof(w.now), w.y, AAL1, w.now) {
				t.Fatal("the mailbox still counts at org Y past the platform's hold date")
			}
			expectGate(t, r, Restricted)
			opened := w.now.Add(-18*24*time.Hour + time.Hour)
			pp, mp := w.password.Proof(opened), w.mailbox.Proof(opened)
			pp.Challenge, mp.Challenge = 1, 1
			use := Request{AccountID: "A", Root: "lineage", Use: Check, Scope: w.y, Account: f.Account, Policy: r.Policy, RecordsArmed: true, StepUpArmed: true, Now: w.now,
				Carried: Assurance{Version: AssuranceVersion, Proofs: []Proof{pp, mp}}}
			if got := Evaluate(use).Outcome; got == Full {
				t.Fatal("a session carrying the mailbox proof is full at org Y past the platform's hold date")
			}
		})
	}

	// The platform resets its methods to the default; org Y refuses the email
	// OTP inside that hold. A day past the platform's hold date the mailbox
	// counts at Y no more, org Y's own hold notwithstanding.
	t.Run("ResetThenOrgRefusal", func(t *testing.T) {
		w, f, line, armed := holdWorld(t)
		w.snap = stepRev(t, w.snap, PlatformScope(), PolicySpec{}, w.now.Add(-8*24*time.Hour), 1)
		refuse := requireRole("org:member", AAL1)
		refuse.Methods = []Kind{KindTOTP, KindRecovery}
		w.snap = stepRev(t, w.snap, w.y, refuse, w.now.Add(-6*24*time.Hour), 2)
		w.replayTo(line, f, w.now, armed)
		r := w.openAt(line, f, w.y, w.now, armed, w.password)
		if r.Policy.acceptedAt(w.mailbox.Proof(w.now), w.y, AAL1, w.now) {
			t.Fatal("the mailbox still counts at org Y past the platform's hold date")
		}
		expectGate(t, r, Restricted)
	})
}

// Rule 7: a method a rise excludes at any setting level still counts until
// the rise's hold date. Org Y refusing the email OTP inside the platform's
// withdrawal hold makes a rise of its own: the mailbox, which counted at Y
// when Y refused it, keeps counting there until the platform's hold date,
// the earlier of the two. The model's timeline: the platform at day 10,
// org Y at day 12, full until day 17.
func TestEmailOTPRefusalInsideAnAncestorsHold(t *testing.T) {
	t.Run("OrgInsideThePlatformsHold", func(t *testing.T) {
		w, f, line, armed := holdWorld(t)
		t1, t2 := w.now.Add(-3*24*time.Hour), w.now.Add(-2*24*time.Hour)
		w.snap = stepRev(t, w.snap, PlatformScope(), PolicySpec{Methods: []Kind{KindTOTP, KindRecovery}}, t1, 1)
		refuse := requireRole("org:member", AAL1)
		refuse.Methods = []Kind{KindTOTP, KindRecovery}
		w.snap = stepRev(t, w.snap, w.y, refuse, t2, 2)
		ry := w.snap.Current[w.y.PolicyKey()]
		if !slices.Equal(ry.Fields, []string{"methods"}) || !ry.HoldUntil.Equal(t2.Add(7*24*time.Hour)) || ry.Relaxation {
			t.Fatalf("org Y's refusal inside the platform's hold recorded fields=%v hold=%v relaxation=%v", ry.Fields, ry.HoldUntil, ry.Relaxation)
		}
		holds := w.snap.ActiveHolds(w.now)
		if !slices.ContainsFunc(holds, func(h Hold) bool { return h.Scope == w.y.PolicyKey() && slices.Equal(h.Fields, []string{"methods"}) }) {
			t.Fatalf("holds=%+v, want org Y's methods hold", holds)
		}
		w.replayTo(line, f, w.now, armed)
		expectMailboxAsked(t, w.openAt(line, f, w.y, w.now, armed, w.password))
		expectGate(t, w.openAt(line, f, w.y, w.now, armed, w.password, w.mailbox), Full)
		after := t1.Add(7*24*time.Hour + time.Minute)
		w.replayTo(line, f, after, armed)
		r := w.openAt(line, f, w.y, after, armed, w.password)
		if r.Policy.acceptedAt(w.mailbox.Proof(after), w.y, AAL1, after) {
			t.Fatal("the mailbox still counts at org Y past the platform's hold date")
		}
		expectGate(t, r, Restricted)
	})

	// A team refusing the email OTP inside its org's refusal hold, for a
	// requirement the team sets, makes a rise of its own too.
	t.Run("TeamInsideItsOrgsHold", func(t *testing.T) {
		w := newOTPWorld(allowEmailOTP(PolicySpec{}), PolicySpec{})
		team := ScopeForTeam("Y", "TY")
		w.snap.Current[team.PolicyKey()] = Revision{Key: team.PolicyKey(), Scope: team, Policy: requireRole("team:member", AAL1)}
		f := Facts{Account: Account{Credentials: []Credential{w.password, w.mailbox}}, Memberships: []Membership{{team, "team:member"}}}
		armed := w.now.Add(-10 * 24 * time.Hour)
		var line Timeline
		expectMailboxAsked(t, w.openAt(&line, f, team, armed.Add(time.Hour), armed, w.password))
		t1, t2 := w.now.Add(-3*24*time.Hour), w.now.Add(-2*24*time.Hour)
		w.snap = stepRev(t, w.snap, w.y, PolicySpec{Methods: []Kind{KindTOTP, KindRecovery}}, t1, 1)
		refuse := requireRole("team:member", AAL1)
		refuse.Methods = []Kind{KindTOTP, KindRecovery}
		w.snap = stepRev(t, w.snap, team, refuse, t2, 2)
		if r := w.snap.Current[team.PolicyKey()]; !slices.Equal(r.Fields, []string{"methods"}) || r.HoldUntil.IsZero() {
			t.Fatalf("the team's refusal inside org Y's hold recorded fields=%v hold=%v", r.Fields, r.HoldUntil)
		}
		w.replayTo(&line, f, w.now, armed)
		expectMailboxAsked(t, w.openAt(&line, f, team, w.now, armed, w.password))
		after := t1.Add(7*24*time.Hour + time.Minute)
		w.replayTo(&line, f, after, armed)
		r := w.openAt(&line, f, team, after, armed, w.password)
		if r.Policy.acceptedAt(w.mailbox.Proof(after), team, AAL1, after) {
			t.Fatal("the mailbox still counts at the team past org Y's hold date")
		}
		expectGate(t, r, Restricted)
	})

	// A refusal past the ancestor's hold date, or under an ancestor that
	// never allowed the method, refuses nothing the parent allows: no rise.
	t.Run("PastTheAncestorsHold", func(t *testing.T) {
		w, _, _, _ := holdWorld(t)
		t1 := w.now.Add(-9 * 24 * time.Hour)
		w.snap = stepRev(t, w.snap, PlatformScope(), PolicySpec{Methods: []Kind{KindTOTP, KindRecovery}}, t1, 1)
		explicit := requireRole("org:member", AAL1)
		explicit.Methods = []Kind{KindTOTP, KindRecovery}
		w.snap = stepRev(t, w.snap, w.y, explicit, w.now, 2)
		if r := w.snap.Current[w.y.PolicyKey()]; len(r.Fields) != 0 || r.Relaxation {
			t.Fatalf("a list past the platform's hold recorded fields=%v relaxation=%v", r.Fields, r.Relaxation)
		}
	})
}

// Rule 9 at the account level, under Rule 7's hold. Org Y requires aal1 and
// allows only the email OTP; the platform withdraws it, or org Y refuses it.
// Until the hold date the mailbox counts at org Y, so org Y's aal1 stays
// imported at the account level: the password alone is restricted there and
// passes no address-change step-up. Past the hold date the mailbox counts at
// org Y no more and the import goes with it. The model's world binds both or
// neither: the account level binds org Y's aal1 while the mailbox counts at
// Y, nothing once Y refuses it.
func TestEmailOTPWithdrawalKeepsTheImportWhileTheMailboxCounts(t *testing.T) {
	for _, tc := range []struct {
		name     string
		platform bool
	}{{"PlatformWithdraws", true}, {"OrgRefuses", false}} {
		t.Run(tc.name, func(t *testing.T) {
			onlyOTP := requireRole("org:member", AAL1)
			onlyOTP.Methods = []Kind{KindEmailOTP}
			w := newOTPWorld(allowEmailOTP(PolicySpec{}), onlyOTP)
			f := w.member(w.password, w.mailbox)
			day0 := w.now.Add(-20 * 24 * time.Hour)
			at := func(d int) time.Time { return day0.Add(time.Duration(d) * 24 * time.Hour) }
			armed := day0.Add(-time.Hour)
			var line Timeline
			imported := []Requirement{{Scope: AccountScope(), Minimum: AAL1, origin: w.y}}
			w.openAt(&line, f, w.y, at(1), armed, w.password)
			if r := w.openAt(&line, f, AccountScope(), at(5), armed, w.password); !slices.Equal(r.Policy.Binding, imported) {
				t.Fatalf("before the withdrawal: account-level binding %+v", r.Policy.Binding)
			}
			if tc.platform {
				w.snap = stepRev(t, w.snap, PlatformScope(), PolicySpec{Methods: []Kind{KindTOTP, KindRecovery}}, at(10), 1)
			} else {
				refuse := onlyOTP
				refuse.Methods = []Kind{}
				w.snap = stepRev(t, w.snap, w.y, refuse, at(10), 1)
			}
			if w.snap.Effective(w.y).CanMeetAt(w.y, AAL1) {
				t.Fatal("fixture: org Y can still meet its aal1 by a method it allows")
			}
			hold := at(10).Add(7 * 24 * time.Hour)
			for _, d := range []int{12, 16} {
				w.replayTo(&line, f, at(d), armed)
				r := w.openAt(&line, f, AccountScope(), at(d), armed, w.password)
				if !slices.Equal(r.Policy.Binding, imported) {
					t.Fatalf("day %d, inside the hold: account-level binding %+v, want org Y's aal1 imported", d, r.Policy.Binding)
				}
				if got := w.accountStepUp(t, &line, f, r, armed); got != StepUpRequired {
					t.Fatalf("day %d: account_security step-up on a fresh password: %s, want %s", d, got, StepUpRequired)
				}
				expectGate(t, w.openAt(&line, f, w.y, at(d), armed, w.password, w.mailbox), Full)
			}
			after := hold.Add(time.Hour)
			w.replayTo(&line, f, after, armed)
			r := w.openAt(&line, f, AccountScope(), after, armed, w.password)
			if len(r.Policy.Binding) != 0 {
				t.Fatalf("past the hold date: account-level binding %+v, want none", r.Policy.Binding)
			}
			expectGate(t, r, Full)
			expectNotFull(t, w.openAt(&line, f, w.y, after, armed, w.password, w.mailbox), "org Y past the hold date, password and mailbox")
		})
	}

	// The same at a team: org Y allows only the email OTP and team TY holds
	// its members to aal1; TY refusing the email OTP is a rise of the team,
	// whose path no longer allows the method, so its aal1 stays imported
	// while the mailbox's hold counts there.
	t.Run("TeamRefuses", func(t *testing.T) {
		w := newOTPWorld(allowEmailOTP(PolicySpec{}), PolicySpec{Methods: []Kind{KindEmailOTP}})
		team := ScopeForTeam("Y", "TY")
		own := requireRole("team:member", AAL1)
		w.snap.Current[team.PolicyKey()] = Revision{Key: team.PolicyKey(), Scope: team, Policy: own}
		f := Facts{Account: Account{Credentials: []Credential{w.password, w.mailbox}}, Memberships: []Membership{{team, "team:member"}}}
		day0 := w.now.Add(-20 * 24 * time.Hour)
		at := func(d int) time.Time { return day0.Add(time.Duration(d) * 24 * time.Hour) }
		armed := day0.Add(-time.Hour)
		var line Timeline
		w.openAt(&line, f, team, at(1), armed, w.password)
		refuse := own
		refuse.Methods = []Kind{}
		w.snap = stepRev(t, w.snap, team, refuse, at(10), 1)
		if r := w.snap.Current[team.PolicyKey()]; !slices.Equal(r.Fields, []string{"methods"}) {
			t.Fatalf("fixture: team TY's refusal recorded fields=%v", r.Fields)
		}
		imported := []Requirement{{Scope: AccountScope(), Minimum: AAL1, origin: team}}
		for _, d := range []int{12, 16} {
			w.replayTo(&line, f, at(d), armed)
			r := w.openAt(&line, f, AccountScope(), at(d), armed, w.password)
			if !slices.Equal(r.Policy.Binding, imported) {
				t.Fatalf("day %d inside the team's hold: account-level binding %+v, want TY's aal1 imported", d, r.Policy.Binding)
			}
			if got := w.accountStepUp(t, &line, f, r, armed); got != StepUpRequired {
				t.Fatalf("day %d: account_security step-up on a fresh password: %s, want %s", d, got, StepUpRequired)
			}
		}
		after := at(17).Add(time.Hour)
		w.replayTo(&line, f, after, armed)
		if r := w.openAt(&line, f, AccountScope(), after, armed, w.password); len(r.Policy.Binding) != 0 {
			t.Fatalf("past the hold date: account-level binding %+v, want none", r.Policy.Binding)
		}
	})

	// The mailbox's hold counts only for the minimum levels it met before
	// the rise: org Y holds its members to aal1 and its team's members to
	// aal2, allowing only the email OTP; inside the platform's withdrawal
	// hold the account level imports org Y's aal1, never its aal2, which the
	// mailbox never met (the model's Timeline.counts: the rise's met set).
	t.Run("MixedRolesImportOnlyWhatTheMailboxMet", func(t *testing.T) {
		spec := PolicySpec{Methods: []Kind{KindEmailOTP}, Roles: map[string]RoleRule{
			"org:member":  {Required: ptr(true), Minimum: AAL1},
			"team:member": {Required: ptr(true), Minimum: AAL2},
		}}
		w := newOTPWorld(allowEmailOTP(PolicySpec{}), spec)
		f := w.teamMember(ScopeForTeam("Y", "TY"), w.password, w.mailbox)
		day0 := w.now.Add(-20 * 24 * time.Hour)
		at := func(d int) time.Time { return day0.Add(time.Duration(d) * 24 * time.Hour) }
		armed := day0.Add(-time.Hour)
		var line Timeline
		w.openAt(&line, f, AccountScope(), at(5), armed, w.password)
		w.snap = stepRev(t, w.snap, PlatformScope(), PolicySpec{Methods: []Kind{KindTOTP, KindRecovery}}, at(10), 1)
		w.replayTo(&line, f, at(12), armed)
		r := w.openAt(&line, f, AccountScope(), at(12), armed, w.password)
		if !slices.Equal(r.Policy.Binding, []Requirement{{Scope: AccountScope(), Minimum: AAL1, origin: w.y}}) {
			t.Fatalf("inside the hold: account-level binding %+v, want only org Y's aal1", r.Policy.Binding)
		}
	})

	// The mailbox stands in for the import only where it meets the
	// requirement: org Y allowing only the email OTP and requiring aal2 can
	// meet it by nothing, so nothing is imported (the model's level_can_meet).
	t.Run("AnAAL2TheMailboxCannotMeet", func(t *testing.T) {
		onlyOTP := requireRole("org:member", AAL2)
		onlyOTP.Methods = []Kind{KindEmailOTP}
		w := newOTPWorld(allowEmailOTP(PolicySpec{}), onlyOTP)
		f := w.member(w.password, w.mailbox)
		armed := w.now.Add(-30 * 24 * time.Hour)
		var line Timeline
		w.openAt(&line, f, AccountScope(), armed.Add(time.Hour), armed, w.password)
		r := w.openAt(&line, f, AccountScope(), w.now, armed, w.password)
		if len(r.Policy.Binding) != 0 {
			t.Fatalf("past the grace: account-level binding %+v, want none: org Y can meet its aal2 by nothing", r.Policy.Binding)
		}
		expectGate(t, r, Full)
	})

	// Nor where the mailbox never counts: the platform allowing only the
	// email OTP holds org members to aal1, which nothing meets at the
	// platform (Rule 6: mail counts at an org or a team only).
	t.Run("APlatformRequirementTheMailboxNeverMeets", func(t *testing.T) {
		platform := PolicySpec{Methods: []Kind{KindEmailOTP}, Roles: map[string]RoleRule{
			"super_admin": {Required: ptr(false)},
			"org:member":  {Required: ptr(true), Minimum: AAL1},
		}}
		w := newOTPWorld(platform, PolicySpec{})
		f := w.member(w.password, w.mailbox)
		armed := w.now.Add(-30 * 24 * time.Hour)
		var line Timeline
		w.openAt(&line, f, AccountScope(), armed.Add(time.Hour), armed, w.password)
		r := w.openAt(&line, f, AccountScope(), w.now, armed, w.password)
		if len(r.Policy.Binding) != 0 {
			t.Fatalf("past the grace: account-level binding %+v, want none: the platform can meet its aal1 by nothing", r.Policy.Binding)
		}
	})

	// Control: org Y also allowing the TOTP can still meet its aal1, so the
	// import never depended on the mailbox.
	t.Run("TOTPAllowedAtTheOrg", func(t *testing.T) {
		w := newOTPWorld(allowEmailOTP(PolicySpec{}), requireRole("org:member", AAL1))
		f := w.member(w.password, w.mailbox)
		armed := w.now.Add(-10 * 24 * time.Hour)
		var line Timeline
		w.openAt(&line, f, w.y, armed.Add(time.Hour), armed, w.password)
		w.snap = stepRev(t, w.snap, PlatformScope(), PolicySpec{Methods: []Kind{KindTOTP, KindRecovery}}, w.now.Add(-2*24*time.Hour), 1)
		w.replayTo(&line, f, w.now, armed)
		r := w.openAt(&line, f, AccountScope(), w.now, armed, w.password)
		if !slices.Equal(r.Policy.Binding, []Requirement{{Scope: AccountScope(), Minimum: AAL1, origin: w.y}}) {
			t.Fatalf("account-level binding %+v, want org Y's aal1 imported", r.Policy.Binding)
		}
		if got := w.accountStepUp(t, &line, f, r, armed); got != StepUpRequired {
			t.Fatalf("account_security step-up on a fresh password: %s, want %s", got, StepUpRequired)
		}
	})

	// A held factor keeps Rule 9's literal reading, as the model does: org Y
	// accepts only the symmetric class and the platform withdraws it, a rise.
	// The TOTP counts at org Y until the hold date, the account level imports
	// nothing from the rise, and Rule 11 still asks the held TOTP there.
	t.Run("HeldFactorUnderAClassHold", func(t *testing.T) {
		symmetric := requireRole("org:member", AAL2)
		symmetric.Classes = []Class{Symmetric}
		w := newOTPWorld(allowEmailOTP(PolicySpec{}), symmetric)
		f := w.member(w.password, w.totp)
		armed := w.now.Add(-10 * 24 * time.Hour)
		var line Timeline
		expectGate(t, w.openAt(&line, f, w.y, armed.Add(time.Hour), armed, w.password, w.totp), Full)
		withdraw := allowEmailOTP(PolicySpec{Classes: []Class{SymmetricLegacy, "pq", "interim"}})
		w.snap = stepRev(t, w.snap, PlatformScope(), withdraw, w.now.Add(-2*24*time.Hour), 1)
		w.replayTo(&line, f, w.now, armed)
		expectGate(t, w.openAt(&line, f, w.y, w.now, armed, w.password, w.totp), Full)
		r := w.openAt(&line, f, AccountScope(), w.now, armed, w.password)
		if len(r.Policy.Binding) != 0 {
			t.Fatalf("account-level binding %+v under the class hold, want none", r.Policy.Binding)
		}
		if d := expectGate(t, r, ChallengeRequired); !slices.Contains(d.Candidates, w.totp.ID) {
			t.Fatalf("the held TOTP was not asked at the account level: %v", d.Candidates)
		}
	})
}

// Rule 7's hold follows the factor it excludes. The mailbox's version, which
// follows the account's credential version, dates a fresh proof: a password
// change or an address change inside org Y's refusal hold ends nothing. The
// model's timeline keys a rise's hold by the factor, and an unrelated
// credential act inside the hold leaves the mailbox counting.
func TestEmailOTPHoldSurvivesCredentialActs(t *testing.T) {
	for _, act := range []string{"PasswordChange", "AddressChange"} {
		t.Run(act, func(t *testing.T) {
			w, f, line, armed := holdWorld(t)
			refuse := requireRole("org:member", AAL1)
			refuse.Methods = []Kind{KindTOTP, KindRecovery}
			w.snap = stepRev(t, w.snap, w.y, refuse, w.now.Add(-2*24*time.Hour), 1)
			w.replayTo(line, f, w.now.Add(-time.Hour), armed)
			moved := MailboxCredential(1)
			password := w.password
			if act == "PasswordChange" {
				password.Version = 2
			}
			after := w.member(password, moved)
			w.snap.ApplyLoss(line, f, after, w.now.Add(-30*time.Minute), UnprovedRemoval)
			if d := line.Levels[0]; d.Lost != "" {
				t.Fatalf("the credential act recorded a loss: %+v", d)
			}
			// A later edit of org Y replays the awards over the moved facts.
			later := refuse
			later.Categories = map[Category]CategoryRule{Members: {Minimum: AAL1}}
			w.snap = stepRev(t, w.snap, w.y, later, w.now.Add(-20*time.Minute), 2)
			w.replayTo(line, after, w.now.Add(-10*time.Minute), armed)
			r := w.openAt(line, after, w.y, w.now, armed, password)
			if !binds(r.Policy, w.y, AAL1) {
				t.Fatalf("binding %+v", r.Policy.Binding)
			}
			expectMailboxAsked(t, r)
			expectGate(t, w.openAt(line, after, w.y, w.now, armed, password, moved), Full)
			stale := w.openAt(line, after, w.y, w.now, armed, password)
			stale.Verified = append(stale.Verified, w.mailbox.Proof(w.now))
			expectGate(t, stale, Refused)
		})
	}
}

// Only the mailbox's hold ignores the credential version: a held factor's
// hold names the version it was earned by. Org Y's rise refuses a legacy
// TOTP's class and the email OTP, holding the TOTP at aal2 and the mailbox at
// aal1. The account re-keys the TOTP inside the hold: the new version is no
// factor the rise held, so it counts at org Y no more and org Y's aal2 fails
// at once; the mailbox, moved to the account's new credential version by the
// same act, keeps its hold.
func TestEmailOTPHoldNamesAHeldFactorsVersion(t *testing.T) {
	w, team := mixedWorld(AAL1, AAL2)
	legacy := Credential{ID: "T", Version: 1, Method: KindTOTP, Level: AAL2, Class: SymmetricLegacy, Algorithm: SHA1, Transport: TransportPQ, Anchors: Anchors{}}
	f := w.teamMember(team, w.password, legacy, w.mailbox)
	armed := w.now.Add(-10 * 24 * time.Hour)
	var line Timeline
	expectGate(t, w.openAt(&line, f, team, armed.Add(time.Hour), armed, w.password, legacy), Full)
	rise := w.snap.Current[w.y.PolicyKey()].Policy
	rise.Classes = []Class{Symmetric}
	rise.Methods = []Kind{KindTOTP, KindRecovery}
	w.snap = stepRev(t, w.snap, w.y, rise, w.now.Add(-2*24*time.Hour), 1)
	w.replayTo(&line, f, w.now.Add(-time.Hour), armed)
	rekeyed := legacy
	rekeyed.Version = 2
	moved := MailboxCredential(1)
	after := w.teamMember(team, w.password, rekeyed, moved)
	at := w.now.Add(-30 * time.Minute)
	w.snap.ApplyLoss(&line, f, after, at, ProvedRemoval)
	p, _ := w.snap.ResolveFor(&line, after, team, "", w.now, armed)
	if p.acceptedAt(rekeyed.Proof(w.now), w.y, AAL2, w.now) {
		t.Fatal("the re-keyed TOTP counts at org Y under its earlier version's hold")
	}
	if i := slices.IndexFunc(line.Levels, func(d Deadline) bool { return d.Key == w.y.PolicyKey() && !d.Due.IsZero() }); i < 0 {
		t.Fatalf("no deadline started at org Y: %+v", line.Levels)
	}
	if !p.acceptedAt(moved.Proof(w.now), w.y, AAL1, w.now) {
		t.Fatalf("the mailbox lost its hold at org Y with the re-key: %+v", line.Awards)
	}
}

// A class named broken counts nowhere, a mailbox proof's class aside
// (Acceptance): the platform naming symmetric broken, in the withdrawal's
// own edit or in a later one, keeps the mailbox's hold (Replay's award and
// the award it keeps).
func TestEmailOTPHoldBesideABrokenClass(t *testing.T) {
	withdraw := PolicySpec{Methods: []Kind{KindTOTP, KindRecovery}}
	broken := withdraw
	broken.Broken = []Class{Symmetric}
	for _, tc := range []struct {
		name  string
		edits []PolicySpec
	}{
		{"PlatformSymmetricBroken/WithdrawnInTheSameEdit", []PolicySpec{broken}},
		{"PlatformSymmetricBroken/BrokenInALaterEdit", []PolicySpec{withdraw, broken}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, f, line, armed := holdWorld(t)
			for i, spec := range tc.edits {
				w.snap = stepRev(t, w.snap, PlatformScope(), spec, w.now.Add(-time.Duration(len(tc.edits)-i)*time.Hour), int64(i+1))
			}
			w.replayTo(line, f, w.now, armed)
			if !slices.ContainsFunc(line.Awards, func(a Award) bool { return a.ID == MailboxID && a.At == w.y.PolicyKey() }) {
				t.Fatalf("the mailbox lost its hold at org Y: %+v", line.Awards)
			}
			expectGate(t, w.openAt(line, f, w.y, w.now, armed, w.password, w.mailbox), Full)
		})
	}
}

// legacyTOTP is a SHA1 TOTP, class symmetric_legacy, which a class rise
// takes.
var legacyTOTP = Credential{ID: "T", Version: 1, Method: KindTOTP, Level: AAL2, Class: SymmetricLegacy, Algorithm: SHA1, Transport: TransportPQ, Anchors: Anchors{}}

// withoutLegacy refuses the symmetric_legacy class at the level: a rise.
func withoutLegacy(spec PolicySpec) PolicySpec {
	spec.Classes = []Class{Symmetric, "pq", "interim"}
	return spec
}

// roleRules requires each role of pairs (role, minimum, ...) at its minimum.
func roleRules(pairs ...any) PolicySpec {
	spec := PolicySpec{Roles: map[string]RoleRule{}}
	for i := 0; i < len(pairs); i += 2 {
		spec.Roles[pairs[i].(string)] = RoleRule{Required: ptr(true), Minimum: pairs[i+1].(Level)}
	}
	return spec
}

// dated drives one account through dated edits from day 0, armed an hour
// before it, the platform's grace the default seven days; Replay runs at
// every step, as loadPolicy runs it before a request.
type dated struct {
	t     *testing.T
	w     otpWorld
	line  Timeline
	day0  time.Time
	armed time.Time
	seq   int64
}

func newDated(t *testing.T, w otpWorld) *dated {
	day0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return &dated{t: t, w: w, day0: day0, armed: day0.Add(-time.Hour)}
}

func (x *dated) at(d int) time.Time { return x.day0.Add(time.Duration(d) * 24 * time.Hour) }

// edit commits spec at scope on day d and replays it over f, the facts in
// force then.
func (x *dated) edit(f Facts, scope Scope, spec PolicySpec, d int) {
	x.t.Helper()
	x.seq++
	x.w.snap = stepRev(x.t, x.w.snap, scope, spec, x.at(d), x.seq)
	x.w.replayTo(&x.line, f, x.at(d), x.armed)
}

// open replays to day d over f and opens a sign-in at dest with verified.
func (x *dated) open(f Facts, dest Scope, d int, verified ...Credential) Request {
	x.w.replayTo(&x.line, f, x.at(d), x.armed)
	return x.w.openAt(&x.line, f, dest, x.at(d), x.armed, verified...)
}

// due is the deadline of setter, zero when it has none.
func (x *dated) due(setter Scope) time.Time {
	for _, d := range x.line.Levels {
		if d.Key == setter.PolicyKey() {
			return d.Due
		}
	}
	return time.Time{}
}

// expectRestricted asserts that on day d nothing the account presents at
// dest lands full: the password with the TOTP, with the mailbox beside it
// too, a lineage the password alone opened, and a token the password alone
// minted, there and at the account level. Rule 11 asks the held TOTP at
// every sign-in, so a sign-in proves it beside the mailbox.
func (x *dated) expectRestricted(f Facts, dest Scope, d int) {
	x.t.Helper()
	at := x.at(d)
	expectNotFull(x.t, x.open(f, dest, d, x.w.password, legacyTOTP), "the password and the TOTP")
	expectNotFull(x.t, x.open(f, dest, d, x.w.password, legacyTOTP, x.w.mailbox), "the password, the TOTP and the mailbox")
	carried := x.w.password.Proof(at.Add(-time.Hour))
	carried.Challenge = 1
	use := Request{AccountID: "A", Root: "lineage", Use: Check, Scope: dest, Account: f.Account,
		Carried: Assurance{Version: AssuranceVersion, Proofs: []Proof{carried}}, RecordsArmed: true, StepUpArmed: true, Now: at}
	use.Policy, _ = x.w.snap.ResolveFor(&x.line, f, dest, "", at, x.armed)
	expectNotFull(x.t, use, "a lineage the password alone opened")
	expectNotFull(x.t, x.w.patAt(&x.line, f, dest, at, x.armed), "a token the password alone minted")
	expectNotFull(x.t, x.w.patAt(&x.line, f, AccountScope(), at, x.armed), "a token the password alone minted, at the account level")
}

// ADR-191 §4: the hold is the grace. An account that met a level until a
// rise's hold date and fails it only because of that rise has the level's
// deadline at the hold date, and no role, team or membership change within
// the level buys a grace: a requirement entering force after the hold date
// that the held factor kept met until then is judged at that date. The
// mailbox, which meets a weaker requirement in full through the hold date,
// leaves no failure for the hold's end to date, so the later requirement
// is what must find it (the model's Timeline.hold_end and World
// fails_only_by_hold_end: restricted from the promotion or the raise).
func TestEmailOTPHoldDateDatesALaterDeadline(t *testing.T) {
	admins := roleRules("org:admin", AAL2, "org:member", AAL1)
	admin := func(w otpWorld, creds ...Credential) Facts {
		return Facts{Account: Account{Credentials: creds}, Memberships: []Membership{{w.y, "org:admin"}}}
	}
	member := func(w otpWorld, creds ...Credential) Facts {
		return Facts{Account: Account{Credentials: creds}, Memberships: []Membership{{w.y, "org:member"}}}
	}

	// Org Y refuses the legacy class on day 3, its hold date day 10; the
	// admin is demoted on day 7, the mailbox meeting the members' aal1, and
	// promoted on day 11: restricted at once, the deadline at the hold date.
	t.Run("DemotedInsideTheHoldPromotedAfterIt", func(t *testing.T) {
		x := newDated(t, newOTPWorld(allowEmailOTP(PolicySpec{}), admins))
		w := x.w
		creds := []Credential{w.password, legacyTOTP, w.mailbox}
		expectGate(t, x.open(admin(w, creds...), w.y, 2, w.password, legacyTOTP), Full)
		x.edit(admin(w, creds...), w.y, withoutLegacy(admins), 3)
		if hold := x.w.snap.Current[w.y.PolicyKey()].HoldUntil; !hold.Equal(x.at(10)) {
			t.Fatalf("fixture: the class rise's hold date is %v, want day 10", hold)
		}
		x.open(admin(w, creds...), w.y, 7)
		for _, d := range []int{7, 9, 10} {
			expectGate(t, x.open(member(w, creds...), w.y, d, w.password, legacyTOTP, w.mailbox), Full)
		}
		if due := x.due(w.y); !due.IsZero() {
			t.Fatalf("the hold's end dated a deadline the member's aal1 does not fail: %v", due)
		}
		r := x.open(admin(w, creds...), w.y, 11, w.password)
		if !slices.Equal(r.Policy.Binding, []Requirement{{Scope: w.y, Minimum: AAL2}}) {
			t.Fatalf("promoted after the hold date: binding %+v, want org Y's aal2", r.Policy.Binding)
		}
		if due := x.due(w.y); !due.Equal(x.at(10)) {
			t.Fatalf("promoted after the hold date: org Y's deadline %v, want the hold date %v", due, x.at(10))
		}
		for _, d := range []int{11, 17} {
			x.expectRestricted(admin(w, creds...), w.y, d)
		}
	})

	// The control: without the mailbox nothing meets the members' aal1 past
	// the hold date, so the hold's end itself dates the deadline.
	t.Run("WithoutTheMailbox", func(t *testing.T) {
		x := newDated(t, newOTPWorld(allowEmailOTP(PolicySpec{}), admins))
		w := x.w
		creds := []Credential{w.password, legacyTOTP}
		x.open(admin(w, creds...), w.y, 2)
		x.edit(admin(w, creds...), w.y, withoutLegacy(admins), 3)
		x.open(admin(w, creds...), w.y, 7)
		x.open(member(w, creds...), w.y, 10)
		if due := x.due(w.y); !due.Equal(x.at(10)) {
			t.Fatalf("the hold's end: org Y's deadline %v, want the hold date", due)
		}
		expectNotFull(t, x.open(admin(w, creds...), w.y, 11, w.password, legacyTOTP), "promoted after the hold date, the password and the TOTP")
	})

	// A level's own lowering inside the hold and its raise after the hold
	// date, at the team (TY's own rule, org Y's rise) and at the org.
	for _, tc := range []struct {
		name string
		team bool
	}{{"TeamLowersAndRaisesItsOwn", true}, {"OrgLowersAndRaisesItsOwn", false}} {
		t.Run(tc.name, func(t *testing.T) {
			team := ScopeForTeam("Y", "TY")
			setter, role, org := team, "team:member", PolicySpec{}
			if !tc.team {
				setter, role, org = ScopeForOrg("Y"), "org:member", roleRules("org:member", AAL2)
			}
			x := newDated(t, newOTPWorld(allowEmailOTP(PolicySpec{}), org))
			w := x.w
			if tc.team {
				w.snap.Current[team.PolicyKey()] = Revision{Key: team.PolicyKey(), Scope: team, Policy: roleRules(role, AAL2)}
				x.w = w
			}
			f := w.teamMember(team, w.password, legacyTOTP, w.mailbox)
			own := func(min Level) PolicySpec {
				if tc.team {
					return roleRules(role, min)
				}
				return withoutLegacy(roleRules(role, min))
			}
			expectGate(t, x.open(f, team, 2, w.password, legacyTOTP), Full)
			x.edit(f, w.y, withoutLegacy(org), 3)
			x.edit(f, setter, own(AAL1), 7)
			for _, d := range []int{7, 10} {
				expectGate(t, x.open(f, team, d, w.password, legacyTOTP, w.mailbox), Full)
			}
			x.edit(f, setter, own(AAL2), 11)
			x.open(f, team, 11)
			if due := x.due(setter); !due.Equal(x.at(10)) {
				t.Fatalf("raised after the hold date: %s's deadline %v, want the hold date %v", setter.PolicyKey(), due, x.at(10))
			}
			for _, d := range []int{11, 17} {
				x.expectRestricted(f, team, d)
			}
		})
	}

	// W118's membership shape: the account leaves team TY, whose own aal2
	// the TOTP met, before org Y's hold date and rejoins after it: no grace,
	// with or without the mailbox.
	for _, mailbox := range []bool{true, false} {
		name := "LeavingTheTeamAcrossTheHoldDate"
		if !mailbox {
			name += "WithoutTheMailbox"
		}
		t.Run(name, func(t *testing.T) {
			team := ScopeForTeam("Y", "TY")
			x := newDated(t, newOTPWorld(allowEmailOTP(PolicySpec{}), PolicySpec{}))
			x.w.snap.Current[team.PolicyKey()] = Revision{Key: team.PolicyKey(), Scope: team, Policy: roleRules("team:member", AAL2)}
			w := x.w
			creds := []Credential{w.password, legacyTOTP}
			if mailbox {
				creds = append(creds, w.mailbox)
			}
			in, out := w.teamMember(team, creds...), w.member(creds...)
			expectGate(t, x.open(in, team, 2, w.password, legacyTOTP), Full)
			x.edit(in, w.y, withoutLegacy(PolicySpec{}), 3)
			x.open(in, team, 7)
			x.open(out, w.y, 10)
			x.open(out, w.y, 11)
			r := x.open(in, team, 11, w.password)
			if !binds(r.Policy, team, AAL2) {
				t.Fatalf("rejoined after the hold date: binding %+v, want team TY's aal2", r.Policy.Binding)
			}
			if due := x.due(team); !due.Equal(x.at(10)) {
				t.Fatalf("rejoined after the hold date: team TY's deadline %v, want the hold date %v", due, x.at(10))
			}
			expectNotFull(t, x.open(in, team, 11, w.password, legacyTOTP), "rejoined, the password and the TOTP")
			expectNotFull(t, x.w.patAt(&x.line, in, team, x.at(11), x.armed), "rejoined, a token the password alone minted")
		})
	}

	// A hold date that passed before requirements were armed dates nothing:
	// the grace runs from the first armed evaluation (§4).
	t.Run("AHoldDateBeforeArming", func(t *testing.T) {
		x := newDated(t, newOTPWorld(allowEmailOTP(PolicySpec{}), admins))
		x.armed = x.at(12)
		w := x.w
		f := admin(w, w.password, legacyTOTP, w.mailbox)
		x.seq++
		x.w.snap = stepRev(t, x.w.snap, w.y, withoutLegacy(admins), x.at(3), x.seq)
		expectGate(t, x.open(f, w.y, 13, w.password, legacyTOTP), Full)
		if due := x.due(w.y); !due.Equal(x.at(20)) {
			t.Fatalf("first armed evaluation after a pre-arming hold date: deadline %v, want the grace from it, %v", due, x.at(20))
		}
		expectNotFull(t, x.open(f, w.y, 20, w.password, legacyTOTP), "past the grace, the password and the TOTP")
	})

	// In production, requirements not yet armed read as a zero arming
	// instant (loadPolicy): a hold date passing then dates nothing either,
	// and the grace runs from the first armed evaluation.
	t.Run("AHoldDateWhileUnarmed", func(t *testing.T) {
		x := newDated(t, newOTPWorld(allowEmailOTP(PolicySpec{}), admins))
		x.armed = time.Time{}
		w := x.w
		f := admin(w, w.password, legacyTOTP, w.mailbox)
		x.edit(f, w.y, withoutLegacy(admins), 3)
		x.open(f, w.y, 11)
		x.armed = x.at(12)
		expectGate(t, x.open(f, w.y, 13, w.password, legacyTOTP), Full)
		if due := x.due(w.y); !due.Equal(x.at(20)) {
			t.Fatalf("first armed evaluation after a hold date passed unarmed: deadline %v, want the grace from it, %v", due, x.at(20))
		}
	})

	// The holds still running at the hold date count when that date is
	// judged: org Y narrows the TOTP algorithms to SHA512 on day 5, a hold
	// running to day 12, past the class hold's date: the admin promoted on
	// day 11 is restricted at once, the deadline at day 10 (the model's
	// hold_end counts every rise whose hold still runs).
	t.Run("ASecondRiseStillRunningAtTheHoldDate", func(t *testing.T) {
		x := newDated(t, newOTPWorld(allowEmailOTP(PolicySpec{}), admins))
		w := x.w
		creds := []Credential{w.password, legacyTOTP, w.mailbox}
		expectGate(t, x.open(admin(w, creds...), w.y, 2, w.password, legacyTOTP), Full)
		x.edit(admin(w, creds...), w.y, withoutLegacy(admins), 3)
		narrowed := withoutLegacy(admins)
		narrowed.TOTPAlgorithms = []string{SHA512}
		x.edit(admin(w, creds...), w.y, narrowed, 5)
		if r := x.w.snap.Current[w.y.PolicyKey()]; !slices.Equal(r.Fields, []string{"totp_algorithms"}) || !r.HoldUntil.Equal(x.at(12)) {
			t.Fatalf("fixture: the second rise recorded fields=%v hold=%v", r.Fields, r.HoldUntil)
		}
		x.open(admin(w, creds...), w.y, 6)
		for _, d := range []int{7, 9, 10} {
			expectGate(t, x.open(member(w, creds...), w.y, d, w.password, legacyTOTP, w.mailbox), Full)
		}
		x.open(admin(w, creds...), w.y, 11, w.password)
		if !slices.ContainsFunc(x.line.Awards, func(a Award) bool { return a.Field == "totp_algorithms" && a.Until.Equal(x.at(12)) }) {
			t.Fatalf("fixture: no running totp_algorithms hold on day 11: %+v", x.line.Awards)
		}
		if due := x.due(w.y); !due.Equal(x.at(10)) {
			t.Fatalf("promoted after the class hold date, the algorithm hold running: org Y's deadline %v, want the hold date %v", due, x.at(10))
		}
		x.expectRestricted(admin(w, creds...), w.y, 11)
	})

	// Every requirement of the level must have been met at the hold date:
	// org Y held its members to aal1 when it refused the class, so the TOTP's
	// hold covers aal1 only; Y's aal2 for its team's members, added after the
	// hold date, gets a fresh grace, Y's aal1 still binding (the model: grace
	// from day 11 to 18).
	t.Run("ARequirementTheHoldNeverCovered", func(t *testing.T) {
		team := ScopeForTeam("Y", "TY")
		x := newDated(t, newOTPWorld(allowEmailOTP(PolicySpec{}), roleRules("org:member", AAL1)))
		w := x.w
		f := w.teamMember(team, w.password, legacyTOTP, w.mailbox)
		expectGate(t, x.open(f, team, 2, w.password, legacyTOTP), Full)
		x.edit(f, w.y, withoutLegacy(roleRules("org:member", AAL1)), 3)
		expectGate(t, x.open(f, team, 10, w.password, legacyTOTP, w.mailbox), Full)
		x.edit(f, w.y, withoutLegacy(roleRules("org:member", AAL1, "team:member", AAL2)), 11)
		for _, d := range []int{11, 17} {
			r := x.open(f, team, d, w.password)
			if !slices.Equal(r.Policy.Binding, []Requirement{{Scope: w.y, Minimum: AAL1}}) {
				t.Fatalf("day %d in the team's fresh grace: binding %+v, want org Y's aal1", d, r.Policy.Binding)
			}
			expectGate(t, x.open(f, team, d, w.password, legacyTOTP, w.mailbox), Full)
		}
		if due := x.due(w.y); !due.Equal(x.at(18)) {
			t.Fatalf("org Y's deadline %v, want a fresh grace to %v", due, x.at(18))
		}
		expectNotFull(t, x.open(f, team, 18, w.password, legacyTOTP, w.mailbox), "past the fresh grace, the password, the TOTP and the mailbox")
	})

	// Reopening the class cancels its passed hold too: a later rise of the
	// same class dates from its own hold, so the promotion inside it gets the
	// grace (the model's reopen drops the rise: deadline day 20).
	t.Run("AReopeningCancelsThePassedHold", func(t *testing.T) {
		x := newDated(t, newOTPWorld(allowEmailOTP(PolicySpec{}), admins))
		w := x.w
		creds := []Credential{w.password, legacyTOTP, w.mailbox}
		x.open(admin(w, creds...), w.y, 2)
		x.edit(admin(w, creds...), w.y, withoutLegacy(admins), 3)
		x.open(admin(w, creds...), w.y, 7)
		x.open(member(w, creds...), w.y, 10)
		x.edit(member(w, creds...), w.y, admins, 11)
		x.edit(member(w, creds...), w.y, withoutLegacy(admins), 12)
		x.open(member(w, creds...), w.y, 13)
		expectGate(t, x.open(admin(w, creds...), w.y, 13, w.password, legacyTOTP), Full)
		if due := x.due(w.y); !due.Equal(x.at(20)) {
			t.Fatalf("promoted inside the second rise's hold: deadline %v, want %v", due, x.at(20))
		}
	})

	// The entry points that start a deadline other than a request: a loss
	// (ApplyLoss) and a zero-grace withdrawal (Replay). Org Y holds admins to
	// aal2 and its team's members to aal1, which the mailbox meets; the admin
	// is demoted inside the class hold and promoted after it, with no request
	// in between.
	lossWorld := func(t *testing.T) (*dated, Facts) {
		team := ScopeForTeam("Y", "TY")
		spec := roleRules("org:admin", AAL2, "team:member", AAL1)
		x := newDated(t, newOTPWorld(allowEmailOTP(PolicySpec{}), spec))
		w := x.w
		creds := []Credential{w.password, legacyTOTP, w.mailbox}
		promoted := Facts{Account: Account{Credentials: creds}, Memberships: []Membership{{team, "team:member"}, {w.y, "org:admin"}}}
		demoted := w.teamMember(team, creds...)
		expectGate(t, x.open(promoted, team, 2, w.password, legacyTOTP), Full)
		x.edit(promoted, w.y, withoutLegacy(spec), 3)
		x.open(promoted, team, 7)
		expectGate(t, x.open(demoted, team, 10, w.password, legacyTOTP, w.mailbox), Full)
		x.w.replayTo(&x.line, demoted, x.at(11), x.armed)
		return x, promoted
	}
	t.Run("AnUnprovedLossAfterThePromotion", func(t *testing.T) {
		x, promoted := lossWorld(t)
		after := promoted
		after.Account.Credentials = []Credential{x.w.password, legacyTOTP}
		x.w.snap.ApplyLoss(&x.line, promoted, after, x.at(12), UnprovedRemoval)
		if due := x.due(x.w.y); !due.Equal(x.at(10)) {
			t.Fatalf("the loss started org Y's deadline at %v, want the hold date %v", due, x.at(10))
		}
	})
	t.Run("AZeroGraceWithdrawalAfterThePromotion", func(t *testing.T) {
		x, promoted := lossWorld(t)
		zero := allowEmailOTP(PolicySpec{GraceSeconds: ptr(int64(0))})
		x.edit(promoted, PlatformScope(), zero, 12)
		gone := zero
		gone.Methods = nil
		x.seq++
		x.w.snap = stepRev(t, x.w.snap, PlatformScope(), gone, x.at(12).Add(time.Hour), x.seq)
		if r := x.w.snap.Current["platform"]; !slices.Equal(r.Fields, []string{"methods"}) || !r.HoldUntil.Equal(r.At) {
			t.Fatalf("fixture: the withdrawal recorded fields=%v hold=%v at %v", r.Fields, r.HoldUntil, r.At)
		}
		x.w.replayTo(&x.line, promoted, x.at(12).Add(2*time.Hour), x.armed)
		if due := x.due(x.w.y); !due.Equal(x.at(10)) {
			t.Fatalf("the withdrawal started org Y's deadline at %v, want the hold date %v", due, x.at(10))
		}
	})
}

// ADR-191 §4 and Rule 7: a factor a rise excludes counts under the rise's
// hold for the minimum levels of the setting level it met before the rise,
// and a hold date judges a later requirement for those only. Org Y holds its
// admins to aal2 when it refuses the legacy class on day 3 (hold date day
// 10): the TOTP met aal2 in full, never an aal1 not in force then. An aal1
// entering force for the account on day 11, by a demotion and a rule for
// members, by Y's own rule dropped and set again, or by leaving Y and
// rejoining it as a member, gets a fresh grace to day 18 (the model's
// Timeline: the rise's met set names (Y, aal2) only; grace on days 11 to 17,
// restricted from day 18). The control sets aal2 again: restricted at once,
// the deadline at the hold date.
func TestEmailOTPPassedHoldCountsForTheMinimaItMet(t *testing.T) {
	admins := roleRules("org:admin", AAL2)
	both := roleRules("org:admin", AAL2, "org:member", AAL1)
	as := func(w otpWorld, role string) Facts {
		f := Facts{Account: Account{Credentials: []Credential{w.password, legacyTOTP}}}
		if role != "" {
			f.Memberships = []Membership{{w.y, role}}
		}
		return f
	}
	rise := func(t *testing.T, org PolicySpec) *dated {
		x := newDated(t, newOTPWorld(allowEmailOTP(PolicySpec{}), org))
		expectGate(t, x.open(as(x.w, "org:admin"), x.w.y, 2, x.w.password, legacyTOTP), Full)
		x.edit(as(x.w, "org:admin"), x.w.y, withoutLegacy(org), 3)
		return x
	}
	for _, tc := range []struct {
		name  string
		org   PolicySpec
		after func(x *dated) Facts
	}{
		{"DemotedThenMembersHeldToAAL1", admins, func(x *dated) Facts {
			x.open(as(x.w, "org:member"), x.w.y, 7)
			x.open(as(x.w, "org:member"), x.w.y, 10)
			x.edit(as(x.w, "org:member"), x.w.y, withoutLegacy(both), 11)
			return as(x.w, "org:member")
		}},
		{"OwnRuleDroppedThenAAL1", admins, func(x *dated) Facts {
			x.edit(as(x.w, "org:admin"), x.w.y, withoutLegacy(PolicySpec{}), 7)
			x.open(as(x.w, "org:admin"), x.w.y, 10)
			x.edit(as(x.w, "org:admin"), x.w.y, withoutLegacy(roleRules("org:admin", AAL1)), 11)
			return as(x.w, "org:admin")
		}},
		{"LeftThenRejoinedAsMember", both, func(x *dated) Facts {
			x.w.replayTo(&x.line, as(x.w, ""), x.at(7), x.armed)
			x.w.replayTo(&x.line, as(x.w, ""), x.at(10), x.armed)
			return as(x.w, "org:member")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := rise(t, tc.org)
			w := x.w
			f := tc.after(x)
			for _, d := range []int{11, 17} {
				r := x.open(f, w.y, d, w.password, legacyTOTP)
				expectGate(t, r, Full)
				if len(r.Policy.Binding) != 0 {
					t.Fatalf("day %d inside the fresh grace: binding %+v, want none", d, r.Policy.Binding)
				}
			}
			if due := x.due(w.y); !due.Equal(x.at(18)) {
				t.Fatalf("an aal1 the TOTP never met at the rise: org Y's deadline %v, want a fresh grace to %v", due, x.at(18))
			}
			r := x.open(f, w.y, 18, w.password, legacyTOTP)
			if !slices.Equal(r.Policy.Binding, []Requirement{{Scope: w.y, Minimum: AAL1}}) {
				t.Fatalf("past the fresh grace: binding %+v, want org Y's aal1", r.Policy.Binding)
			}
			expectNotFull(t, r, "past the fresh grace, the password and the TOTP")
			expectNotFull(t, x.w.patAt(&x.line, f, w.y, x.at(18), x.armed), "past the fresh grace, a token the password alone minted")
		})
	}
	t.Run("Control-OwnRuleDroppedThenAAL2", func(t *testing.T) {
		x := rise(t, admins)
		w := x.w
		f := as(w, "org:admin")
		x.edit(f, w.y, withoutLegacy(PolicySpec{}), 7)
		x.open(f, w.y, 10)
		x.edit(f, w.y, withoutLegacy(admins), 11)
		expectNotFull(t, x.open(f, w.y, 11, w.password, legacyTOTP), "the aal2 the TOTP met at the rise, set again after the hold date")
		if due := x.due(w.y); !due.Equal(x.at(10)) {
			t.Fatalf("the aal2 the TOTP met at the rise: org Y's deadline %v, want the hold date %v", due, x.at(10))
		}
	})

	// A minimum the credential met only at a floor below a stronger one is
	// never listed: org Y holds its admins to phishing_resistant, which the
	// TOTP meets at aal2 only, and its team's members to aal2, which it meets
	// in full; the hold names aal2 for the team's requirement alone (the
	// model's counts: a factor meets a requirement at or below its level).
	t.Run("AFloorIsNeverListed", func(t *testing.T) {
		team := ScopeForTeam("Y", "TY")
		for _, tc := range []struct {
			name string
			org  PolicySpec
			want []Level
		}{{"StrongerOnly", roleRules("org:admin", PhishingResistant), nil},
			{"BesideAnAAL2", roleRules("org:admin", PhishingResistant, "team:member", AAL2), []Level{AAL2}}} {
			x := newDated(t, newOTPWorld(allowEmailOTP(PolicySpec{}), tc.org))
			w := x.w
			f := Facts{Account: Account{Credentials: []Credential{w.password, legacyTOTP}}, Memberships: []Membership{{team, "team:member"}, {w.y, "org:admin"}}}
			x.open(f, team, 2, w.password, legacyTOTP)
			x.edit(f, w.y, withoutLegacy(tc.org), 3)
			i := slices.IndexFunc(x.line.Awards, func(a Award) bool { return a.ID == legacyTOTP.ID && a.At == w.y.PolicyKey() })
			if i < 0 {
				t.Fatalf("%s: no hold for the TOTP at org Y: %+v", tc.name, x.line.Awards)
			}
			if a := x.line.Awards[i]; a.Minimum != AAL2 || !slices.Equal(a.Met, tc.want) {
				t.Fatalf("%s: the TOTP's hold names minimum %s, met in full %v; want aal2, %v", tc.name, a.Minimum, a.Met, tc.want)
			}
		}
	})
}

// ADR-191 §4: each rise has its own hold date. Org Z, where the account is a
// member held to aal1 (the mailbox meets it), refuses the legacy class on day
// 5, its hold date day 12, after org Y's (day 10). Y's admin, demoted inside
// Y's hold and promoted on day 13, is restricted at once, the deadline at
// Y's hold date, whether or not a request reached Z in between (the model's
// World binds it at once; its Timeline, which reads the latest hold date of
// any level, gives a grace). A later hold date on Y's own path, the
// platform's withdrawal of the email OTP, is the one Y's requirements are
// judged at: a fresh grace (the model's Timeline: grace on days 13 to 19).
func TestEmailOTPPassedHoldsAreKeptPerRisingLevel(t *testing.T) {
	admins := roleRules("org:admin", AAL2, "org:member", AAL1)
	zspec := roleRules("org:member", AAL1)
	z := ScopeForOrg("Z")
	world := func(t *testing.T) (*dated, Facts, Facts) {
		x := newDated(t, newOTPWorld(allowEmailOTP(PolicySpec{}), admins))
		x.w.snap.Current[z.PolicyKey()] = Revision{Key: z.PolicyKey(), Scope: z, Policy: zspec}
		w := x.w
		creds := []Credential{w.password, legacyTOTP, w.mailbox}
		admin := Facts{Account: Account{Credentials: creds}, Memberships: []Membership{{w.y, "org:admin"}, {z, "org:member"}}}
		member := Facts{Account: Account{Credentials: creds}, Memberships: []Membership{{w.y, "org:member"}, {z, "org:member"}}}
		expectGate(t, x.open(admin, w.y, 2, w.password, legacyTOTP), Full)
		x.edit(admin, w.y, withoutLegacy(admins), 3)
		return x, admin, member
	}
	for _, active := range []bool{false, true} {
		name := "WithZ-Lazy"
		if active {
			name = "WithZ-ActiveAtZ"
		}
		t.Run(name, func(t *testing.T) {
			x, admin, member := world(t)
			w := x.w
			x.edit(admin, z, withoutLegacy(zspec), 5)
			if hold := x.w.snap.Current[z.PolicyKey()].HoldUntil; !hold.Equal(x.at(12)) {
				t.Fatalf("fixture: org Z's hold date is %v, want day 12", hold)
			}
			x.open(admin, w.y, 6)
			for _, d := range []int{7, 10} {
				expectGate(t, x.open(member, w.y, d, w.password, legacyTOTP, w.mailbox), Full)
			}
			if active {
				expectGate(t, x.open(member, z, 12, w.password, legacyTOTP, w.mailbox), Full)
			}
			r := x.open(admin, w.y, 13, w.password)
			if !slices.Equal(r.Policy.Binding, []Requirement{{Scope: w.y, Minimum: AAL2}}) {
				t.Fatalf("promoted after both hold dates: binding %+v, want org Y's aal2", r.Policy.Binding)
			}
			if due := x.due(w.y); !due.Equal(x.at(10)) {
				t.Fatalf("promoted after org Z's later hold date: org Y's deadline %v, want Y's hold date %v", due, x.at(10))
			}
			x.expectRestricted(admin, w.y, 13)
		})
	}
	// Org Y holds its members to nothing here, so the demotion leaves no
	// requirement the holds' ends could date.
	t.Run("Control-ThePlatformsLaterHoldDate", func(t *testing.T) {
		org := roleRules("org:admin", AAL2)
		x := newDated(t, newOTPWorld(allowEmailOTP(PolicySpec{}), org))
		w := x.w
		creds := []Credential{w.password, legacyTOTP, w.mailbox}
		admin := Facts{Account: Account{Credentials: creds}, Memberships: []Membership{{w.y, "org:admin"}}}
		member := Facts{Account: Account{Credentials: creds}, Memberships: []Membership{{w.y, "org:member"}}}
		expectGate(t, x.open(admin, w.y, 2, w.password, legacyTOTP), Full)
		x.edit(admin, w.y, withoutLegacy(org), 3)
		x.edit(admin, PlatformScope(), PolicySpec{Methods: []Kind{KindTOTP, KindRecovery}}, 5)
		if r := x.w.snap.Current["platform"]; !slices.Equal(r.Fields, []string{"methods"}) || !r.HoldUntil.Equal(x.at(12)) {
			t.Fatalf("fixture: the platform's withdrawal recorded fields=%v hold=%v", r.Fields, r.HoldUntil)
		}
		for _, d := range []int{7, 10} {
			expectGate(t, x.open(member, w.y, d, w.password, legacyTOTP), Full)
		}
		expectGate(t, x.open(admin, w.y, 13, w.password, legacyTOTP), Full)
		if due := x.due(w.y); !due.Equal(x.at(20)) {
			t.Fatalf("promoted after the platform's later hold date: org Y's deadline %v, want a fresh grace to %v", due, x.at(20))
		}
	})
}

// ADR-191 §4: a failure at or below the minimum a cleared deadline
// remembered, inside its take-back window, restricts the account from the
// date taken back until it meets that minimum again, which only held
// factors do: the mailbox, which meets aal1 alone, neither lifts an aal1
// take-back nor satisfies it (the model's met_min). Org Y refuses the email
// OTP on day 2, restricting at its hold date, day 9; it allows it again on
// day 10, which clears the deadline, and raises its requirement to aal2 on
// day 11: restricted outright from then (the model: restricted days
// 11-19). A TOTP enrolled on day 12 meets aal2 and lifts it, under a raise
// to phishing_resistant too.
func TestEmailOTPTakeBackIsLiftedByHeldFactorsOnly(t *testing.T) {
	takeBack := func(t *testing.T, raise Level) (*dated, Facts) {
		x := newDated(t, newOTPWorld(allowEmailOTP(PolicySpec{}), roleRules("org:member", AAL1)))
		w := x.w
		f := w.member(w.password, w.mailbox)
		expectMailboxAsked(t, x.open(f, w.y, 0, w.password))
		refuse := roleRules("org:member", AAL1)
		refuse.Methods = []Kind{KindTOTP, KindRecovery}
		x.edit(f, w.y, refuse, 2)
		expectGate(t, x.open(f, w.y, 8, w.password, w.mailbox), Full)
		expectNotFull(t, x.open(f, w.y, 9, w.password, w.mailbox), "the hold date, the password and the mailbox")
		x.edit(f, w.y, roleRules("org:member", AAL1), 10)
		expectGate(t, x.open(f, w.y, 10, w.password, w.mailbox), Full)
		if due := x.due(w.y); !due.IsZero() {
			t.Fatalf("allowed again: org Y's deadline %v, want it cleared", due)
		}
		x.edit(f, w.y, roleRules("org:member", raise), 11)
		return x, f
	}
	t.Run("TheMailboxNeverSatisfiesIt", func(t *testing.T) {
		x, f := takeBack(t, AAL2)
		w := x.w
		for _, d := range []int{11, 12, 17, 18} {
			r := x.open(f, w.y, d, w.password, w.mailbox)
			if !slices.Equal(r.Policy.Binding, []Requirement{{Scope: w.y, Minimum: AAL2}}) {
				t.Fatalf("day %d inside the take-back window: binding %+v, deadlines %+v, want org Y's aal2", d, r.Policy.Binding, x.line.Levels)
			}
			expectNotFull(t, r, "the password and the mailbox")
			expectNotFull(t, x.open(f, w.y, d, w.password), "the password alone")
			expectNotFull(t, x.w.patAt(&x.line, f, w.y, x.at(d), x.armed), "a token the password alone minted")
		}
	})
	// Control: the TOTP meets the raise itself, which clears the deadline
	// whether or not it lifts the date taken back.
	t.Run("AHeldFactorMeetsTheRaise", func(t *testing.T) {
		x, f := takeBack(t, AAL2)
		w := x.w
		f.Account.Credentials = append(f.Account.Credentials, w.totp)
		expectGate(t, x.open(f, w.y, 12, w.password, w.totp), Full)
		expectNotFull(t, x.open(f, w.y, 12, w.password, w.mailbox), "the password and the mailbox against org Y's aal2")
	})
	// The lift itself: org Y raises its requirement to phishing_resistant,
	// which the TOTP held from day 12 does not meet: it meets the aal1 taken
	// back, which goes, and the raise's own grace runs to day 18 (the model:
	// the date taken back gone, grace on days 12 to 17, restricted from 18).
	t.Run("AHeldFactorLiftsIt", func(t *testing.T) {
		x, f := takeBack(t, PhishingResistant)
		w := x.w
		deadline := func() Deadline {
			i := slices.IndexFunc(x.line.Levels, func(d Deadline) bool { return d.Key == w.y.PolicyKey() })
			if i < 0 {
				t.Fatalf("no deadline at org Y: %+v", x.line.Levels)
			}
			return x.line.Levels[i]
		}
		expectNotFull(t, x.open(f, w.y, 11, w.password, w.mailbox), "the date taken back, the password and the mailbox")
		if d := deadline(); d.TakenMinimum != AAL1 || !d.Taken.Equal(x.at(9)) {
			t.Fatalf("fixture: the raise did not take back the aal1 date: %+v", d)
		}
		f.Account.Credentials = append(f.Account.Credentials, w.totp)
		expectGate(t, x.open(f, w.y, 12, w.password, w.totp), Full)
		if d := deadline(); d.TakenMinimum != "" || !d.Taken.IsZero() || !d.Due.Equal(x.at(18)) {
			t.Fatalf("the held TOTP met the aal1 taken back: deadline %+v, want the date taken back gone and the grace to %v", d, x.at(18))
		}
		expectNotFull(t, x.open(f, w.y, 12, w.password, w.mailbox), "the password and the mailbox against the TOTP's aal2 floor")
		expectNotFull(t, x.open(f, w.y, 18, w.password, w.totp), "past the raise's grace, the password and the TOTP")
	})
}
