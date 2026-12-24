package mfa

import (
	"maps"
	"slices"
	"testing"
	"time"
)

// graceWorld is org Y requiring minimum of its members, armed an hour ago,
// so the requirement's own deadline runs: Rule 9 binds the account at what
// its held factors meet there, never at what the mailbox meets below the
// requirement in force (ADR-191 §2 Rule 9, W34).
func graceWorld(minimum Level) (otpWorld, time.Time) {
	w := newOTPWorld(allowEmailOTP(PolicySpec{}), requireRole("org:member", minimum))
	return w, w.now.Add(-time.Hour)
}

func (w otpWorld) resolve(line *Timeline, f Facts, at, armedAt time.Time) Policy {
	p, _ := w.snap.ResolveFor(line, f, w.y, "", at, armedAt)
	return p
}

func TestW34EmailOTPGrace(t *testing.T) {
	t.Run("W34/Gate/Slice6/AAL2InItsGrace", func(t *testing.T) {
		w, armed := graceWorld(AAL2)
		f := w.member(w.password, w.mailbox)
		var line Timeline
		p := w.resolve(&line, f, w.now, armed)
		if len(p.Binding) != 0 {
			t.Fatalf("the mailbox floored an aal2 requirement in its grace: %+v", p.Binding)
		}
		r := w.open(f, w.y, w.password)
		r.Policy = p
		expectGate(t, r, Full)

		// A token the password alone minted, pinned to org Y.
		frozen := w.password.Proof(w.now.Add(-time.Hour))
		frozen.Challenge = 1
		pat := Request{AccountID: "A", Root: "lineage", Use: Check, Scope: w.y, Account: f.Account, Policy: p, PAT: true,
			Carried: Assurance{Version: AssuranceVersion, Proofs: []Proof{frozen}}, RecordsArmed: true, StepUpArmed: true, Now: w.now}
		expectGate(t, pat, Full)
	})
	// The mailbox meets an aal1 requirement in full: it binds and is asked.
	t.Run("W34/Gate/Slice6/AAL1InItsGrace", func(t *testing.T) {
		w, armed := graceWorld(AAL1)
		f := w.member(w.password, w.mailbox)
		var line Timeline
		r := w.open(f, w.y, w.password)
		r.Policy = w.resolve(&line, f, w.now, armed)
		if !binds(r.Policy, w.y, AAL1) {
			t.Fatalf("an aal1 requirement the mailbox meets did not bind: %+v", r.Policy.Binding)
		}
		if d := expectGate(t, r, ChallengeRequired); !slices.Contains(d.Candidates, MailboxID) {
			t.Fatalf("the mailbox was not offered: %v", d.Candidates)
		}
	})
	// A loss records only what held factors met below the requirement: the
	// mailbox leaving an account never leaves an aal1 debt behind an aal2
	// requirement (ApplyLoss).
	t.Run("W34/Gate/Slice6/MailboxLossLeavesNoDebt", func(t *testing.T) {
		w, armed := graceWorld(AAL2)
		before, after := w.member(w.password, w.mailbox), w.member(w.password)
		var line Timeline
		w.resolve(&line, before, w.now.Add(-30*time.Minute), armed)
		w.snap.ApplyLoss(&line, before, after, w.now.Add(-20*time.Minute), ProvedRemoval)
		r := w.open(after, w.y, w.password)
		r.Policy = w.resolve(&line, after, w.now, armed)
		if len(r.Policy.Binding) != 0 {
			t.Fatalf("the lost mailbox left a binding: %+v, deadlines %+v", r.Policy.Binding, line.Levels)
		}
		expectGate(t, r, Full)
	})
	// Org Y refuses the email OTP with a hold, then raises its requirement
	// to aal2 before the hold ends. The hold's end takes the mailbox, which
	// met only the earlier aal1: no debt binds the account at aal1 (expire).
	t.Run("W34/Gate/Slice6/HoldEndAfterARise", func(t *testing.T) {
		w, _ := graceWorld(AAL1)
		armed := w.now.Add(-3 * 24 * time.Hour)
		t1 := w.now.Add(-2 * 24 * time.Hour)
		refuse := requireRole("org:member", AAL1)
		refuse.Methods = []Kind{KindTOTP, KindRecovery}
		raise := refuse
		raise.Roles = map[string]RoleRule{"org:member": {Required: ptr(true), Minimum: AAL2}}
		key := w.y.PolicyKey()
		r1 := Revision{Key: key, Scope: w.y, Revision: 1, Sequence: 1, At: t1, HoldUntil: t1.Add(24 * time.Hour), Fields: []string{"methods"}, Before: requireRole("org:member", AAL1), Policy: refuse}
		r2 := Revision{Key: key, Scope: w.y, Revision: 2, Sequence: 2, At: t1.Add(12 * time.Hour), Before: refuse, Policy: raise}
		w.snap.Current[key] = r2
		w.snap.Changes = []Revision{r1, r2}
		f := w.member(w.password, w.mailbox)
		var line Timeline
		w.snap.Replay(&line, f, w.now, armed)
		r := w.open(f, w.y, w.password)
		r.Policy = w.resolve(&line, f, w.now, armed)
		if len(r.Policy.Binding) != 0 {
			t.Fatalf("the hold's end left an aal1 debt: %+v, deadlines %+v", r.Policy.Binding, line.Levels)
		}
		expectGate(t, r, Full)
	})
	// The platform names a class broken and withdraws the email OTP in one
	// edit, inside org Y's aal2 grace: what the mailbox met before it, below
	// the requirement, is no loss the level keeps binding (Replay).
	t.Run("W34/Gate/Slice6/BreakAndWithdrawal", func(t *testing.T) {
		w, _ := graceWorld(AAL2)
		armed := w.now.Add(-3 * 24 * time.Hour)
		t1 := w.now.Add(-2 * 24 * time.Hour)
		withdraw := PolicySpec{Broken: []Class{SymmetricLegacy}}
		r1 := Revision{Key: "platform", Scope: PlatformScope(), Revision: 1, Sequence: 1, At: t1, HoldUntil: t1.Add(24 * time.Hour), Fields: []string{"methods"}, Before: allowEmailOTP(PolicySpec{}), Policy: withdraw}
		w.snap.Current["platform"] = r1
		w.snap.Changes = []Revision{r1}
		f := w.member(w.password, w.mailbox)
		var line Timeline
		w.snap.Replay(&line, f, w.now, armed)
		r := w.open(f, w.y, w.password)
		r.Policy = w.resolve(&line, f, w.now, armed)
		if len(r.Policy.Binding) != 0 {
			t.Fatalf("the withdrawal left an aal1 debt: %+v, deadlines %+v", r.Policy.Binding, line.Levels)
		}
		expectGate(t, r, Full)
	})
}

// editAt dates the policy edits these tests compare: no history, no hold.
var editAt = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

// methodsWorld is org Y under a platform that allows the email OTP or not.
func methodsWorld(allow bool) (Snapshot, Scope) {
	platform := PolicySpec{}
	if allow {
		platform = allowEmailOTP(platform)
	}
	y := ScopeForOrg("Y")
	return Snapshot{Current: map[string]Revision{"platform": {Key: "platform", Scope: PlatformScope(), Policy: platform}}}, y
}

func withLayer(s Snapshot, scope Scope, spec PolicySpec) Snapshot {
	next := Snapshot{Current: maps.Clone(s.Current)}
	before := s.Current[scope.PolicyKey()]
	next.Current[scope.PolicyKey()] = Revision{Key: scope.PolicyKey(), Scope: scope, Revision: before.Revision + 1, Before: before.Policy, Policy: spec}
	return next
}

// Below the platform, a methods list refuses only what its parent allows: an
// explicit [totp, recovery] under a platform that never allowed the email
// OTP records what a slice-5 binary records, and the platform keeps every
// method a policy can name (its allowance widens, its removal rises).
func TestEmailOTPMethodsDomainIsTheParents(t *testing.T) {
	explicit := PolicySpec{Methods: []Kind{KindTOTP, KindRecovery}}
	for _, tc := range []struct {
		name  string
		allow bool
		rises []string
		back  bool
	}{{"PlatformNeverAllowed", false, nil, false}, {"PlatformAllows", true, []string{"methods"}, true}} {
		t.Run(tc.name, func(t *testing.T) {
			base, y := methodsWorld(tc.allow)
			set := withLayer(base, y, explicit)
			rises, proof := CompareAt(base, set, y, editAt)
			if !slices.Equal(rises, tc.rises) || proof {
				t.Fatalf("inherit -> [totp recovery]: rises=%v proof=%v, want %v and no relaxation", rises, proof, tc.rises)
			}
			if rises, proof = CompareAt(set, withLayer(set, y, PolicySpec{}), y, editAt); len(rises) != 0 || proof != tc.back {
				t.Fatalf("[totp recovery] -> inherit: rises=%v proof=%v, want none and relaxation=%v", rises, proof, tc.back)
			}
		})
	}

	// The hold a rise of another field earns lists only what the list
	// refuses of its parent's allowance (ActiveHolds).
	for _, tc := range []struct {
		name   string
		allow  bool
		fields []string
	}{{"HoldsPlatformNeverAllowed", false, []string{"totp_algorithms"}}, {"HoldsPlatformAllows", true, []string{"methods", "totp_algorithms"}}} {
		t.Run(tc.name, func(t *testing.T) {
			base, y := methodsWorld(tc.allow)
			spec := explicit
			spec.TOTPAlgorithms = []string{SHA512}
			next := withLayer(base, y, spec)
			rises, _ := CompareAt(base, next, y, editAt)
			if !slices.Equal(rises, tc.fields) {
				t.Fatalf("rises=%v, want %v", rises, tc.fields)
			}
			now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
			r := next.Current[y.PolicyKey()]
			r.Sequence, r.At, r.HoldUntil, r.Fields = 1, now, now.Add(time.Hour), rises
			next.Current[y.PolicyKey()] = r
			next.Changes = []Revision{r}
			holds := next.ActiveHolds(now)
			if len(holds) != 1 || !slices.Equal(holds[0].Fields, tc.fields) {
				t.Fatalf("holds=%+v, want fields %v", holds, tc.fields)
			}
		})
	}

	// A team under org Y, which refuses the email OTP, writing the same list
	// refuses nothing its parent allows: no rise and no relaxation either
	// way, and a hold another field earns lists that field only.
	t.Run("TeamUnderARefusingOrg", func(t *testing.T) {
		base, y := methodsWorld(true)
		base = withLayer(base, y, explicit)
		team := ScopeForTeam("Y", "TY")
		set := withLayer(base, team, explicit)
		if rises, proof := CompareAt(base, set, team, editAt); len(rises) != 0 || proof {
			t.Fatalf("inherit -> [totp recovery] at the team: rises=%v proof=%v, want none", rises, proof)
		}
		if rises, proof := CompareAt(set, withLayer(set, team, PolicySpec{}), team, editAt); len(rises) != 0 || proof {
			t.Fatalf("[totp recovery] -> inherit at the team: rises=%v proof=%v, want none", rises, proof)
		}
		spec := explicit
		spec.TOTPAlgorithms = []string{SHA512}
		next := withLayer(base, team, spec)
		rises, _ := CompareAt(base, next, team, editAt)
		if !slices.Equal(rises, []string{"totp_algorithms"}) {
			t.Fatalf("rises=%v, want [totp_algorithms]", rises)
		}
		r := next.Current[team.PolicyKey()]
		r.Sequence, r.At, r.HoldUntil, r.Fields = 1, editAt, editAt.Add(time.Hour), rises
		next.Current[team.PolicyKey()] = r
		next.Changes = []Revision{r}
		if holds := next.ActiveHolds(editAt); len(holds) != 1 || !slices.Equal(holds[0].Fields, []string{"totp_algorithms"}) {
			t.Fatalf("holds=%+v, want the team's totp_algorithms hold only", holds)
		}
	})

	// A later platform allowance leaves that hold as it was earned: the org's
	// list refused nothing of its parent's allowance when it was written.
	t.Run("HoldsUnderTheParentAtWriteTime", func(t *testing.T) {
		base, y := methodsWorld(false)
		spec := explicit
		spec.TOTPAlgorithms = []string{SHA512}
		next := withLayer(base, y, spec)
		now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		r := next.Current[y.PolicyKey()]
		r.Sequence, r.At, r.HoldUntil, r.Fields = 1, now, now.Add(time.Hour), []string{"totp_algorithms"}
		later := withLayer(next, PlatformScope(), allowEmailOTP(PolicySpec{}))
		p := later.Current["platform"]
		p.Sequence, p.At = 2, now.Add(time.Minute)
		later.Current["platform"], later.Current[y.PolicyKey()] = p, r
		later.Changes = []Revision{r, p}
		holds := later.ActiveHolds(now.Add(2 * time.Minute))
		if len(holds) != 1 || holds[0].Scope != y.PolicyKey() || !slices.Equal(holds[0].Fields, []string{"totp_algorithms"}) {
			t.Fatalf("holds=%+v, want org Y's totp_algorithms hold only", holds)
		}
	})

	t.Run("Platform", func(t *testing.T) {
		never, _ := methodsWorld(false)
		allows, _ := methodsWorld(true)
		if rises, proof := CompareAt(never, allows, PlatformScope(), editAt); len(rises) != 0 || !proof {
			t.Fatalf("allowing the email OTP: rises=%v proof=%v, want a widening", rises, proof)
		}
		if rises, _ := CompareAt(allows, never, PlatformScope(), editAt); !slices.Equal(rises, []string{"methods"}) {
			t.Fatalf("withdrawing the email OTP: rises=%v, want [methods]", rises)
		}
	})

	// A platform edit leaves the child's own list unchanged: judged over one
	// parent on both sides, it neither rises nor reopens there.
	t.Run("ChildOfAPlatformEdit", func(t *testing.T) {
		for _, allow := range []bool{false, true} {
			before, y := methodsWorld(allow)
			before = withLayer(before, y, explicit)
			after := withLayer(before, PlatformScope(), func() PolicySpec {
				if allow {
					return PolicySpec{}
				}
				return allowEmailOTP(PolicySpec{})
			}())
			if rises, proof := CompareAt(before, after, y, editAt); len(rises) != 0 || proof {
				t.Fatalf("platform allowance %v -> %v: child rises=%v proof=%v, want none", allow, !allow, rises, proof)
			}
		}
	})
}

// mixedWorld is org Y holding its members to org, and the members of its
// team TY to team, an org-set requirement sharing Y's deadline; the platform
// allows the email OTP. The team membership is listed first.
func mixedWorld(org, team Level) (otpWorld, Scope) {
	spec := PolicySpec{Roles: map[string]RoleRule{
		"org:member":  {Required: ptr(true), Minimum: org},
		"team:member": {Required: ptr(true), Minimum: team},
	}}
	return newOTPWorld(allowEmailOTP(PolicySpec{}), spec), ScopeForTeam("Y", "TY")
}

func (w otpWorld) teamMember(team Scope, creds ...Credential) Facts {
	return Facts{Account: Account{Credentials: creds}, Memberships: []Membership{{team, "team:member"}, {w.y, "org:member"}}}
}

// openAt resolves dest on line at `at`, armed since armed, and opens a
// sign-in there with verified.
func (w otpWorld) openAt(line *Timeline, f Facts, dest Scope, at, armed time.Time, verified ...Credential) Request {
	r := Request{AccountID: "A", Root: "lineage", Use: Open, Scope: dest, Account: f.Account, RecordsArmed: true, StepUpArmed: true, Now: at}
	r.Policy, _ = w.snap.ResolveFor(line, f, dest, "", at, armed)
	for _, c := range verified {
		r.Verified = append(r.Verified, c.Proof(at))
	}
	return r
}

// accountStepUp is the account_security step-up (POST /api/me/email) on a
// fresh password, carrying what the restricted opening r granted.
func (w otpWorld) accountStepUp(t *testing.T, line *Timeline, f Facts, r Request, armed time.Time) Outcome {
	t.Helper()
	d := expectGate(t, r, Restricted)
	at := r.Now.Add(time.Minute)
	step := Request{AccountID: "A", Root: "lineage", Use: StepUp, Scope: AccountScope(), Category: AccountSecurity,
		Account: f.Account, Carried: d.Verdict.Assurance(), RecordsArmed: true, StepUpArmed: true, Now: at,
		Verified: []Proof{w.password.Proof(at)}}
	step.Policy, _ = w.snap.ResolveFor(line, f, AccountScope(), AccountSecurity, at, armed)
	return Evaluate(step).Outcome
}

func expectMailboxAsked(t *testing.T, r Request) {
	t.Helper()
	if d := expectGate(t, r, ChallengeRequired); !slices.Contains(d.Candidates, MailboxID) {
		t.Fatalf("the mailbox was not offered at %v: %v", r.Scope, d.Candidates)
	}
}

// ADR-191 §4: a level's requirement binds an account that meets it, and
// inside the level's grace the level binds at what held factors meet only
// for a requirement the account does not meet in full. Each requirement of
// a setting level is judged on its own (the model's binds()).
func TestW34EmailOTPGracePerRequirement(t *testing.T) {
	// Org Y holds its members to aal1, which the mailbox meets in full, and
	// its team's members to aal2, in its grace: the aal1 requirement keeps
	// binding at the org, at the team and at the account level.
	t.Run("W34/Gate/Slice6/MixedSameSetter", func(t *testing.T) {
		w, team := mixedWorld(AAL1, AAL2)
		f := w.teamMember(team, w.password, w.mailbox)
		armed := w.now.Add(-time.Hour)
		var line Timeline
		for _, dest := range []Scope{w.y, team} {
			r := w.openAt(&line, f, dest, w.now, armed, w.password)
			if len(r.Policy.Binding) != 1 || !binds(r.Policy, w.y, AAL1) {
				t.Fatalf("at %v: binding %+v, want org Y at aal1 only", dest, r.Policy.Binding)
			}
			expectMailboxAsked(t, r)
			expectGate(t, w.openAt(&line, f, dest, w.now, armed, w.password, w.mailbox), Full)
		}
		if d := line.Levels[0]; d.Key != w.y.PolicyKey() || !d.Due.After(w.now) {
			t.Fatalf("org Y's grace does not run: %+v", line.Levels)
		}
		r := w.openAt(&line, f, AccountScope(), w.now, armed, w.password)
		if !slices.Equal(r.Policy.Binding, []Requirement{{Scope: AccountScope(), Minimum: AAL1, origin: w.y}}) {
			t.Fatalf("account level: binding %+v, want org Y's aal1 imported", r.Policy.Binding)
		}
		if got := w.accountStepUp(t, &line, f, r, armed); got != StepUpRequired {
			t.Fatalf("account_security step-up on a fresh password: %s, want %s", got, StepUpRequired)
		}
	})

	// Org Y holds its members to aal2, in its grace, and its team's members
	// to aal1: at the org nothing binds; at the team the team's requirement,
	// which the mailbox meets in full, binds.
	t.Run("W34/Gate/Slice6/TwoRequirementsOneSetter", func(t *testing.T) {
		w, team := mixedWorld(AAL2, AAL1)
		f := w.teamMember(team, w.password, w.mailbox)
		armed := w.now.Add(-2 * time.Hour)
		var line Timeline
		at := w.now.Add(-time.Hour)
		r := w.openAt(&line, f, team, at, armed, w.password)
		if !slices.Equal(r.Policy.Binding, []Requirement{{Scope: w.y, Minimum: AAL1}}) {
			t.Fatalf("at the team: binding %+v, want the team's aal1", r.Policy.Binding)
		}
		expectMailboxAsked(t, r)
		if r = w.openAt(&line, f, w.y, at, armed, w.password); len(r.Policy.Binding) != 0 {
			t.Fatalf("the mailbox floored org Y's aal2 requirement in its grace: %+v", r.Policy.Binding)
		}
		expectGate(t, r, Full)
		if r = w.openAt(&line, f, AccountScope(), at, armed, w.password); !slices.Equal(r.Policy.Binding, []Requirement{{Scope: AccountScope(), Minimum: AAL1, origin: w.y}}) {
			t.Fatalf("account level: binding %+v, want the team's aal1 imported", r.Policy.Binding)
		}
		expectGate(t, r, Restricted)

		// What a change leaves met is no loss: a credential act that keeps
		// the mailbox, and a platform edit naming a class the account does
		// not hold broken, leave org Y's aal2 grace binding nothing.
		w.snap.ApplyLoss(&line, f, f, at.Add(5*time.Minute), UnprovedRemoval)
		broken := allowEmailOTP(PolicySpec{Broken: []Class{SymmetricLegacy}})
		w.snap = stepRev(t, w.snap, PlatformScope(), broken, at.Add(6*time.Minute), 1)
		w.snap.Replay(&line, f, at.Add(7*time.Minute), armed)
		w.snap.Changes = nil
		if r = w.openAt(&line, f, w.y, at.Add(8*time.Minute), armed, w.password); len(r.Policy.Binding) != 0 {
			t.Fatalf("at org Y after changes that took nothing: binding %+v, deadlines %+v", r.Policy.Binding, line.Levels)
		}

		// A removal no proof authorized takes the mailbox: what it met there,
		// the team's aal1, keeps binding the level until its deadline, at the
		// org too, once the mailbox is back, the team resolved first and a
		// later edit replayed (only held factors clear the debt).
		w.snap.ApplyLoss(&line, f, w.teamMember(team, w.password), at.Add(10*time.Minute), UnprovedRemoval)
		w.snap.ApplyLoss(&line, f, f, at.Add(15*time.Minute), UnprovedRemoval)
		w.snap = stepRev(t, w.snap, PlatformScope(), allowEmailOTP(PolicySpec{}), at.Add(20*time.Minute), 2)
		w.snap.Replay(&line, f, at.Add(30*time.Minute), armed)
		w.snap.Changes = nil
		w.openAt(&line, f, team, w.now, armed, w.password)
		r = w.openAt(&line, f, w.y, w.now, armed, w.password)
		if !slices.Equal(r.Policy.Binding, []Requirement{{Scope: w.y, Minimum: AAL1}}) {
			t.Fatalf("at org Y after the unproved loss: binding %+v, deadlines %+v, want the aal1 debt", r.Policy.Binding, line.Levels)
		}
		expectMailboxAsked(t, r)
	})

	// A tightening edit of org Y adds an aal2 requirement for its team: it
	// buys no grace for the aal1 requirement the mailbox meets in full.
	t.Run("W34/Gate/Slice6/TighteningKeepsTheAccountLevel", func(t *testing.T) {
		w := newOTPWorld(allowEmailOTP(PolicySpec{}), requireRole("org:member", AAL1))
		team := ScopeForTeam("Y", "TY")
		f := w.teamMember(team, w.password, w.mailbox)
		armed := w.now.Add(-2 * time.Hour)
		var line Timeline
		imported := []Requirement{{Scope: AccountScope(), Minimum: AAL1, origin: w.y}}
		before := w.openAt(&line, f, AccountScope(), w.now.Add(-time.Hour), armed, w.password)
		if !slices.Equal(before.Policy.Binding, imported) {
			t.Fatalf("before the edit: binding %+v", before.Policy.Binding)
		}
		tighten := requireRole("org:member", AAL1)
		tighten.Roles["team:member"] = RoleRule{Required: ptr(true), Minimum: AAL2}
		w.snap = stepRev(t, w.snap, w.y, tighten, w.now.Add(-30*time.Minute), 1)
		if r := w.snap.Current[w.y.PolicyKey()]; len(r.Fields) != 0 || r.Relaxation {
			t.Fatalf("the tightening recorded fields=%v relaxation=%v", r.Fields, r.Relaxation)
		}
		w.snap.Replay(&line, f, w.now, armed)
		w.snap.Changes = nil
		r := w.openAt(&line, f, AccountScope(), w.now, armed, w.password)
		if !slices.Equal(r.Policy.Binding, imported) {
			t.Fatalf("after the edit: binding %+v, want org Y's aal1 imported", r.Policy.Binding)
		}
		if got := w.accountStepUp(t, &line, f, r, armed); got != StepUpRequired {
			t.Fatalf("account_security step-up on a fresh password: %s, want %s", got, StepUpRequired)
		}
	})

	// No membership change buys a grace: joining a team whose org-set
	// requirement the account fails keeps the aal1 requirement binding.
	t.Run("W34/Gate/Slice6/JoiningATeamBuysNoGrace", func(t *testing.T) {
		w, team := mixedWorld(AAL1, AAL2)
		armed := w.now.Add(-2 * time.Hour)
		var line Timeline
		member := w.member(w.password, w.mailbox)
		expectMailboxAsked(t, w.openAt(&line, member, w.y, w.now.Add(-time.Hour), armed, w.password))
		joined := w.teamMember(team, w.password, w.mailbox)
		r := w.openAt(&line, joined, team, w.now, armed, w.password)
		if !binds(r.Policy, w.y, AAL1) {
			t.Fatalf("after joining the team: binding %+v", r.Policy.Binding)
		}
		expectMailboxAsked(t, r)
		expectGate(t, w.openAt(&line, joined, AccountScope(), w.now, armed, w.password), Restricted)
	})

	// Org Y refuses the email OTP again inside the aal2 grace: the mailbox
	// met org Y's aal1 before that rise, so it counts there until the hold
	// date (Rule 7); the hold's end restricts at once, the grace's deadline
	// staying (ADR-191 §4, the hold date).
	t.Run("W34/Gate/Slice6/MixedRiseHoldsTheMailbox", func(t *testing.T) {
		w, team := mixedWorld(AAL1, AAL2)
		f := w.teamMember(team, w.password, w.mailbox)
		armed := w.now.Add(-10 * 24 * time.Hour)
		refuse := w.snap.Current[w.y.PolicyKey()].Policy
		refuse.Methods = []Kind{KindTOTP, KindRecovery}
		w.snap = stepRev(t, w.snap, w.y, refuse, w.now.Add(-7*24*time.Hour-2*time.Hour), 1)
		if r := w.snap.Current[w.y.PolicyKey()]; !slices.Equal(r.Fields, []string{"methods"}) || !r.HoldUntil.Before(w.now) {
			t.Fatalf("the refusal recorded fields=%v hold=%v", r.Fields, r.HoldUntil)
		}
		var line Timeline
		inside := w.now.Add(-7*24*time.Hour + 2*time.Hour)
		w.snap.Replay(&line, f, inside, armed)
		w.snap.Changes = nil
		w.openAt(&line, f, team, inside, armed, w.password)
		r := w.openAt(&line, f, w.y, inside, armed, w.password)
		if !binds(r.Policy, w.y, AAL1) {
			t.Fatalf("inside the hold: binding %+v, awards %+v", r.Policy.Binding, line.Awards)
		}
		expectMailboxAsked(t, r)
		expectGate(t, w.openAt(&line, f, w.y, inside, armed, w.password, w.mailbox), Full)

		w.snap.Replay(&line, f, w.now, armed)
		r = w.openAt(&line, f, w.y, w.now, armed, w.password)
		if !binds(r.Policy, w.y, AAL1) {
			t.Fatalf("after the hold date: binding %+v, deadlines %+v", r.Policy.Binding, line.Levels)
		}
		expectGate(t, r, Restricted)
		if d := line.Levels[0]; d.Lost != AAL1 || !d.Due.After(w.now) {
			t.Fatalf("the hold's end: deadline %+v, want aal1 lost and the grace's deadline kept", d)
		}
	})

	// Org Y refusing the email OTP holds the mailbox at org Y's aal1, the
	// level it met before the rise; the TOTP, which the rise leaves counting,
	// needs no hold. The TOTP removed inside the hold, the mailbox still
	// meets aal1 at org Y (the model's timeline: a rise's hold follows each
	// factor it met).
	t.Run("W34/Gate/Slice6/MixedRiseAwardsEachLevel", func(t *testing.T) {
		w, team := mixedWorld(AAL1, AAL2)
		f, without := w.teamMember(team, w.password, w.totp, w.mailbox), w.teamMember(team, w.password, w.mailbox)
		armed := w.now.Add(-3 * 24 * time.Hour)
		var line Timeline
		expectGate(t, w.openAt(&line, f, team, armed.Add(time.Hour), armed, w.password, w.totp), Full)
		refuse := w.snap.Current[w.y.PolicyKey()].Policy
		refuse.Methods = []Kind{KindTOTP, KindRecovery}
		w.snap = stepRev(t, w.snap, w.y, refuse, w.now.Add(-2*time.Hour), 1)
		w.snap.Replay(&line, f, w.now.Add(-time.Hour), armed)
		w.snap.Changes = nil
		if !slices.ContainsFunc(line.Awards, func(a Award) bool { return a.ID == MailboxID && a.Minimum == AAL1 }) {
			t.Fatalf("no aal1 hold for the mailbox: %+v", line.Awards)
		}
		w.snap.ApplyLoss(&line, f, without, w.now.Add(-30*time.Minute), ProvedRemoval)
		r := w.openAt(&line, without, w.y, w.now, armed, w.password, w.mailbox)
		expectGate(t, r, Full)
	})

	// A rise excluding a factor that met both of org Y's levels holds it at
	// the strongest, aal2 (ADR-191 §4: for every minimum level it met):
	// inside the hold the aal2 requirement keeps binding and no deadline
	// starts; the hold is the grace, so past its date a session carrying the
	// password and the mailbox is not full at the aal2 team. Both membership
	// orders: the levels' order must not decide the hold.
	t.Run("W34/Gate/Slice6/MixedRiseHoldsTheTOTPAtItsLevel", func(t *testing.T) {
		for _, orgFirst := range []bool{false, true} {
			w, team := mixedWorld(AAL1, AAL2)
			legacy := Credential{ID: "T", Version: 1, Method: KindTOTP, Level: AAL2, Class: SymmetricLegacy, Algorithm: SHA1, Transport: TransportPQ, Anchors: Anchors{}}
			f := w.teamMember(team, w.password, legacy, w.mailbox)
			if orgFirst {
				f.Memberships = []Membership{{w.y, "org:member"}, {team, "team:member"}}
			}
			armed := w.now.Add(-10 * 24 * time.Hour)
			var line Timeline
			expectGate(t, w.openAt(&line, f, team, armed.Add(time.Hour), armed, w.password, legacy), Full)
			rise := w.snap.Current[w.y.PolicyKey()].Policy
			rise.Classes = []Class{Symmetric}
			w.snap = stepRev(t, w.snap, w.y, rise, w.now.Add(-5*24*time.Hour), 1)
			hold := w.snap.Current[w.y.PolicyKey()].HoldUntil
			inside := w.now.Add(-3 * 24 * time.Hour)
			w.replayTo(&line, f, inside, armed)
			if !slices.ContainsFunc(line.Awards, func(a Award) bool { return a.ID == legacy.ID && a.At == w.y.PolicyKey() && a.Minimum == AAL2 }) {
				t.Fatalf("org first %v: the TOTP's hold at org Y does not name aal2: %+v", orgFirst, line.Awards)
			}
			r := w.openAt(&line, f, team, inside, armed, w.password, legacy)
			if !binds(r.Policy, w.y, AAL2) {
				t.Fatalf("org first %v: inside the hold, binding %+v, want org Y's aal2", orgFirst, r.Policy.Binding)
			}
			expectGate(t, r, Full)
			if i := slices.IndexFunc(line.Levels, func(d Deadline) bool { return d.Key == w.y.PolicyKey() && !d.Due.IsZero() }); i >= 0 {
				t.Fatalf("org first %v: a deadline started inside the hold: %+v", orgFirst, line.Levels[i])
			}
			after := hold.Add(time.Hour)
			w.replayTo(&line, f, after, armed)
			p, _ := w.snap.ResolveFor(&line, f, team, "", after, armed)
			opened := after.Add(-30 * time.Minute)
			pp, mp := w.password.Proof(opened), w.mailbox.Proof(opened)
			pp.Challenge, mp.Challenge = 1, 1
			carried := Request{AccountID: "A", Root: "lineage", Use: Check, Scope: team, Account: f.Account, Policy: p, RecordsArmed: true, StepUpArmed: true, Now: after,
				Carried: Assurance{Version: AssuranceVersion, Proofs: []Proof{pp, mp}}}
			expectNotFull(t, carried, "past the hold date, a session carrying the password and the mailbox at the aal2 team")
		}
	})

	// The account's own removal of a TOTP that met both of org Y's levels
	// takes aal2, the strongest it met, and restricts at once (the model's
	// own_act_loss: the deadline from now; lose keeps the strongest): a
	// mailbox gained afterwards never lands full at the aal2 team. Both
	// membership orders.
	t.Run("W34/Gate/Slice6/MixedOwnRemovalOfTheTOTP", func(t *testing.T) {
		for _, orgFirst := range []bool{false, true} {
			w, team := mixedWorld(AAL1, AAL2)
			with, without, gained := w.teamMember(team, w.password, w.totp), w.teamMember(team, w.password), w.teamMember(team, w.password, w.mailbox)
			if orgFirst {
				for _, f := range []*Facts{&with, &without, &gained} {
					f.Memberships = []Membership{{w.y, "org:member"}, {team, "team:member"}}
				}
			}
			armed := w.now.Add(-3 * 24 * time.Hour)
			var line Timeline
			expectGate(t, w.openAt(&line, with, team, armed.Add(time.Hour), armed, w.password, w.totp), Full)
			loss := w.now.Add(-time.Hour)
			w.snap.ApplyLoss(&line, with, without, loss, ProvedRemoval)
			if d := line.Levels[0]; d.Key != w.y.PolicyKey() || d.Lost != AAL2 || !d.Due.Equal(loss) {
				t.Fatalf("org first %v: the own removal recorded %+v, want aal2 lost and due at %v", orgFirst, d, loss)
			}
			expectNotFull(t, w.openAt(&line, gained, team, w.now, armed, w.password, w.mailbox), "the aal2 team after the own removal, password and a later mailbox")
		}
	})

	// The platform sets its grace to zero inside the aal2 grace, then
	// withdraws the email OTP: no hold, the withdrawal binds at once what the
	// mailbox met there, org Y's aal1 (Replay's loss, cause HoldEnd).
	t.Run("W34/Gate/Slice6/MixedZeroGraceWithdrawal", func(t *testing.T) {
		w, team := mixedWorld(AAL1, AAL2)
		f := w.teamMember(team, w.password, w.mailbox)
		armed := w.now.Add(-2 * time.Hour)
		var line Timeline
		expectMailboxAsked(t, w.openAt(&line, f, team, w.now.Add(-time.Hour), armed, w.password))
		zero := allowEmailOTP(PolicySpec{GraceSeconds: ptr(int64(0))})
		w.snap = stepRev(t, w.snap, PlatformScope(), zero, w.now.Add(-40*time.Minute), 1)
		gone := zero
		gone.Methods = nil
		w.snap = stepRev(t, w.snap, PlatformScope(), gone, w.now.Add(-30*time.Minute), 2)
		if r := w.snap.Current["platform"]; !slices.Equal(r.Fields, []string{"methods"}) || !r.HoldUntil.Equal(r.At) {
			t.Fatalf("the withdrawal recorded fields=%v hold=%v at %v", r.Fields, r.HoldUntil, r.At)
		}
		w.snap.Replay(&line, f, w.now, armed)
		w.snap.Changes = nil
		r := w.openAt(&line, f, w.y, w.now, armed, w.password)
		if !binds(r.Policy, w.y, AAL1) {
			t.Fatalf("binding %+v, deadlines %+v", r.Policy.Binding, line.Levels)
		}
		expectGate(t, r, Restricted)
	})

	// Losing the mailbox, which met org Y's aal1 in full, inside the aal2
	// grace restricts at once, by the account's own act or by a removal no
	// proof authorized.
	t.Run("W34/Gate/Slice6/MixedLossOfTheMailbox", func(t *testing.T) {
		for _, cause := range []Loss{ProvedRemoval, UnprovedRemoval} {
			w, team := mixedWorld(AAL1, AAL2)
			f, without := w.teamMember(team, w.password, w.mailbox), w.teamMember(team, w.password)
			armed := w.now.Add(-2 * time.Hour)
			var line Timeline
			w.openAt(&line, f, team, w.now.Add(-time.Hour), armed, w.password)
			w.snap.ApplyLoss(&line, f, without, w.now.Add(-30*time.Minute), cause)
			r := w.openAt(&line, without, w.y, w.now, armed, w.password)
			if !binds(r.Policy, w.y, AAL1) {
				t.Fatalf("cause %d: binding %+v, deadlines %+v", cause, r.Policy.Binding, line.Levels)
			}
			expectGate(t, r, Restricted)
		}
	})

	// An unproved loss of the mailbox leaves an aal1 debt at org Y; org Y
	// then raises its requirement to aal2. The mailbox, back, does not meet
	// aal2 in full: the raise's replay keeps the debt (Replay's met).
	t.Run("W34/Gate/Slice6/UnprovedLossThenRaise", func(t *testing.T) {
		w := newOTPWorld(allowEmailOTP(PolicySpec{}), requireRole("org:member", AAL1))
		armed := w.now.Add(-3 * 24 * time.Hour)
		with, without := w.member(w.password, w.mailbox), w.member(w.password)
		var line Timeline
		w.snap.ResolveFor(&line, with, w.y, "", armed.Add(time.Hour), armed)
		w.snap.ApplyLoss(&line, with, without, w.now.Add(-2*time.Hour), UnprovedRemoval)
		w.snap = stepRev(t, w.snap, w.y, requireRole("org:member", AAL2), w.now.Add(-time.Hour), 1)
		w.snap.Replay(&line, with, w.now, armed)
		if d := line.Levels[0]; d.Lost != AAL1 {
			t.Fatalf("the raise cleared the aal1 debt: %+v", d)
		}
		r := w.openAt(&line, with, w.y, w.now, armed, w.password)
		if !binds(r.Policy, w.y, AAL1) {
			t.Fatalf("binding %+v, want the aal1 debt", r.Policy.Binding)
		}
		expectMailboxAsked(t, r)
	})
}

// expectNotFull fails when r lands full.
func expectNotFull(t *testing.T, r Request, what string) {
	t.Helper()
	if got := Evaluate(r).Outcome; got == Full {
		t.Fatalf("%s: full, binding %+v", what, r.Policy.Binding)
	}
}

// patAt is a request at dest of a token the password alone minted an hour
// before at: its frozen proofs are the password's.
func (w otpWorld) patAt(line *Timeline, f Facts, dest Scope, at, armed time.Time) Request {
	frozen := w.password.Proof(at.Add(-time.Hour))
	frozen.Challenge = 1
	r := Request{AccountID: "A", Root: "lineage", Use: Check, Scope: dest, Account: f.Account, PAT: true,
		Carried: Assurance{Version: AssuranceVersion, Proofs: []Proof{frozen}}, RecordsArmed: true, StepUpArmed: true, Now: at}
	r.Policy, _ = w.snap.ResolveFor(line, f, dest, "", at, armed)
	return r
}

// ADR-191 §4: each level's requirement binds under that level's own trust and
// deadline, and none is merged into another. An ancestor's stronger minimum
// binds under the ancestor; the level's own aal1, which the mailbox meets in
// full, keeps binding beside it (the model's _binding binds the platform's
// org-member requirement and org Y's own separately).
func TestW34EmailOTPAncestorMinimumKeepsTheLevelsOwn(t *testing.T) {
	// The platform holds org members to aal2, a tightening with no hold, over
	// org Y's own aal1. Inside the platform's grace the model binds org Y's
	// aal1 at org Y, at its team and at the account level: the password
	// alone is challenged, restricted at the account level, and neither the
	// address-change step-up on a fresh password nor a token the password
	// alone minted passes.
	t.Run("W34/Gate/Slice6/PlatformRaiseOverTheOrgsOwn", func(t *testing.T) {
		w := newOTPWorld(allowEmailOTP(PolicySpec{}), requireRole("org:member", AAL1))
		team := ScopeForTeam("Y", "TY")
		f := w.teamMember(team, w.password, w.mailbox)
		armed := w.now.Add(-10 * 24 * time.Hour)
		var line Timeline
		expectMailboxAsked(t, w.openAt(&line, f, w.y, armed.Add(time.Hour), armed, w.password))
		raised := w.now.Add(-2 * 24 * time.Hour)
		w.snap = stepRev(t, w.snap, PlatformScope(), allowEmailOTP(requireRole("org:member", AAL2)), raised, 1)
		if r := w.snap.Current["platform"]; len(r.Fields) != 0 || r.Relaxation {
			t.Fatalf("the platform's raise recorded fields=%v relaxation=%v", r.Fields, r.Relaxation)
		}
		w.replayTo(&line, f, raised, armed)
		own := []Requirement{{Scope: w.y, Minimum: AAL1}}
		imported := []Requirement{{Scope: AccountScope(), Minimum: AAL1, origin: w.y}}
		for _, at := range []time.Time{raised.Add(time.Hour), w.now.Add(4 * 24 * time.Hour)} {
			for _, dest := range []Scope{w.y, team} {
				r := w.openAt(&line, f, dest, at, armed, w.password)
				if !slices.Equal(r.Policy.Binding, own) {
					t.Fatalf("at %v on %v: binding %+v, want org Y's own aal1", dest, at, r.Policy.Binding)
				}
				expectMailboxAsked(t, r)
				expectGate(t, w.openAt(&line, f, dest, at, armed, w.password, w.mailbox), Full)
				expectNotFull(t, w.patAt(&line, f, dest, at, armed), "a token the password alone minted")
			}
			r := w.openAt(&line, f, AccountScope(), at, armed, w.password)
			if !slices.Equal(r.Policy.Binding, imported) {
				t.Fatalf("account level on %v: binding %+v, want org Y's aal1 imported", at, r.Policy.Binding)
			}
			if got := w.accountStepUp(t, &line, f, r, armed); got != StepUpRequired {
				t.Fatalf("account_security step-up on a fresh password on %v: %s, want %s", at, got, StepUpRequired)
			}
		}
		if d := slices.IndexFunc(line.Levels, func(d Deadline) bool { return d.Key == w.y.PolicyKey() && d.Failed != "" }); d >= 0 {
			t.Fatalf("org Y's deadline remembers a failure: %+v", line.Levels[d])
		}
	})

	// Org Y holds the members of its teams to aal2 above team TY's own aal1,
	// which the mailbox meets: inside org Y's grace TY's aal1 binds at the
	// team and at the account level (the model: org Y binds nothing, TY its
	// aal1).
	t.Run("W34/Gate/Slice6/OrgRaiseOverTheTeamsOwn", func(t *testing.T) {
		w := newOTPWorld(allowEmailOTP(PolicySpec{}), PolicySpec{})
		team := ScopeForTeam("Y", "TY")
		w.snap.Current[team.PolicyKey()] = Revision{Key: team.PolicyKey(), Scope: team, Policy: requireRole("team:member", AAL1)}
		f := Facts{Account: Account{Credentials: []Credential{w.password, w.mailbox}}, Memberships: []Membership{{team, "team:member"}}}
		armed := w.now.Add(-10 * 24 * time.Hour)
		var line Timeline
		expectMailboxAsked(t, w.openAt(&line, f, team, armed.Add(time.Hour), armed, w.password))
		raised := w.now.Add(-2 * 24 * time.Hour)
		w.snap = stepRev(t, w.snap, w.y, requireRole("team:member", AAL2), raised, 1)
		if r := w.snap.Current[w.y.PolicyKey()]; len(r.Fields) != 0 || r.Relaxation {
			t.Fatalf("org Y's raise recorded fields=%v relaxation=%v", r.Fields, r.Relaxation)
		}
		w.replayTo(&line, f, raised, armed)
		r := w.openAt(&line, f, team, w.now, armed, w.password)
		if !slices.Equal(r.Policy.Binding, []Requirement{{Scope: team, Minimum: AAL1}}) {
			t.Fatalf("at the team: binding %+v, want the team's own aal1", r.Policy.Binding)
		}
		expectMailboxAsked(t, r)
		expectGate(t, w.openAt(&line, f, team, w.now, armed, w.password, w.mailbox), Full)
		r = w.openAt(&line, f, AccountScope(), w.now, armed, w.password)
		if !slices.Equal(r.Policy.Binding, []Requirement{{Scope: AccountScope(), Minimum: AAL1, origin: team}}) {
			t.Fatalf("account level: binding %+v, want the team's aal1 imported", r.Policy.Binding)
		}
		if got := w.accountStepUp(t, &line, f, r, armed); got != StepUpRequired {
			t.Fatalf("account_security step-up on a fresh password: %s, want %s", got, StepUpRequired)
		}
	})

	// The platform raises, lowers and raises again its org-member rule. Org
	// Y's own aal1 is met throughout: its deadline never remembers the
	// platform's aal2, and after the second raise the platform's fresh grace
	// binds nothing; org Y binds its aal1 (the model: full with the mailbox,
	// one deadline, the platform's).
	t.Run("W34/Gate/Slice6/PlatformRaiseLowerRaise", func(t *testing.T) {
		w := newOTPWorld(allowEmailOTP(PolicySpec{}), requireRole("org:member", AAL1))
		f := w.member(w.password, w.mailbox)
		day0 := w.now.Add(-20 * 24 * time.Hour)
		at := func(d int) time.Time { return day0.Add(time.Duration(d) * 24 * time.Hour) }
		armed := day0.Add(-time.Hour)
		var line Timeline
		w.openAt(&line, f, w.y, at(0), armed, w.password)
		edit := func(spec PolicySpec, d int, seq int64) {
			w.snap = stepRev(t, w.snap, PlatformScope(), spec, at(d), seq)
			w.replayTo(&line, f, at(d), armed)
			w.openAt(&line, f, w.y, at(d), armed, w.password)
		}
		edit(allowEmailOTP(requireRole("org:member", AAL2)), 1, 1)
		edit(allowEmailOTP(PolicySpec{}), 3, 2)
		edit(allowEmailOTP(requireRole("org:member", AAL2)), 10, 3)
		r := w.openAt(&line, f, w.y, at(11), armed, w.password, w.mailbox)
		if !slices.Equal(r.Policy.Binding, []Requirement{{Scope: w.y, Minimum: AAL1}}) {
			t.Fatalf("after the second raise: binding %+v, deadlines %+v, want org Y's own aal1", r.Policy.Binding, line.Levels)
		}
		expectGate(t, r, Full)
		for _, d := range line.Levels {
			if d.Key == w.y.PolicyKey() && (d.Failed != "" || !d.Due.IsZero()) {
				t.Fatalf("org Y's deadline remembers the platform's minimum: %+v", d)
			}
		}
	})

	// A level requiring a role without a minimum of its own inherits the
	// resolved one (ADR-191 §4: a field is nil when it inherits): the
	// platform's aal1 for org members, which org Y makes required, binds at
	// org Y and the mailbox meets it.
	t.Run("UnsetMinimumInherits", func(t *testing.T) {
		platform := allowEmailOTP(PolicySpec{Roles: map[string]RoleRule{"org:member": {Minimum: AAL1}}})
		w := newOTPWorld(platform, PolicySpec{Roles: map[string]RoleRule{"org:member": {Required: ptr(true)}}})
		f := w.member(w.password, w.mailbox)
		var line Timeline
		r := w.openAt(&line, f, w.y, w.now, w.now.Add(-time.Hour), w.password)
		if !slices.Equal(r.Policy.Binding, []Requirement{{Scope: w.y, Minimum: AAL1}}) {
			t.Fatalf("binding %+v, want org Y's inherited aal1", r.Policy.Binding)
		}
		expectMailboxAsked(t, r)
	})

	// A level rule setting a minimum without Required inherits Required: org
	// Y's own aal1 for its members, the platform then requiring aal2 of them
	// (Validate accepts both writes in that order). Inside the platform's
	// grace org Y binds its own aal1, as PlatformRaiseOverTheOrgsOwn's
	// required rule does (the model: f1_f3_model.log, Y binds aal1).
	t.Run("OwnMinimumWithInheritedRequired", func(t *testing.T) {
		own := PolicySpec{Roles: map[string]RoleRule{"org:member": {Minimum: AAL1}}}
		w := newOTPWorld(allowEmailOTP(PolicySpec{}), own)
		if err := own.Validate(w.y, w.snap.Effective(PlatformScope())); err != nil {
			t.Fatalf("fixture: org Y's own aal1 without Required refused: %v", err)
		}
		f := w.member(w.password, w.mailbox)
		armed := w.now.Add(-10 * 24 * time.Hour)
		var line Timeline
		w.openAt(&line, f, w.y, armed.Add(time.Hour), armed, w.password)
		raised := w.now.Add(-2 * 24 * time.Hour)
		w.snap = stepRev(t, w.snap, PlatformScope(), allowEmailOTP(requireRole("org:member", AAL2)), raised, 1)
		w.replayTo(&line, f, raised, armed)
		at := raised.Add(time.Hour)
		r := w.openAt(&line, f, w.y, at, armed, w.password)
		if !slices.Equal(r.Policy.Binding, []Requirement{{Scope: w.y, Minimum: AAL1}}) {
			t.Fatalf("org Y in the platform's grace: binding %+v, want org Y's own aal1", r.Policy.Binding)
		}
		expectMailboxAsked(t, r)
		expectNotFull(t, w.openAt(&line, f, AccountScope(), at, armed, w.password), "the password alone at the account level")
		expectNotFull(t, w.patAt(&line, f, w.y, at, armed), "a token the password alone minted")
	})

	// A level dropping its own rule under an ancestor that still requires
	// the role clears the deadline its rule failed, judged on its own rule
	// on each side (loweredFailure): the platform and org Y both hold org
	// members to aal2 from day 0, which the mailbox fails; Y drops its rule
	// on day 3, the platform its own on day 4, and Y requires aal2 again on
	// day 5: a fresh grace to day 12 (the model's timeline: grace on days 6,
	// 8 and 11, restricted from day 12).
	t.Run("OwnDropUnderARequiringAncestor", func(t *testing.T) {
		x := newDated(t, newOTPWorld(allowEmailOTP(requireRole("org:member", AAL2)), requireRole("org:member", AAL2)))
		w := x.w
		f := w.member(w.password, w.mailbox)
		x.open(f, w.y, 0, w.password)
		if err := (PolicySpec{}).Validate(w.y, w.snap.Effective(PlatformScope())); err != nil {
			t.Fatalf("fixture: org Y dropping its rule refused: %v", err)
		}
		x.edit(f, w.y, PolicySpec{}, 3)
		x.open(f, w.y, 3, w.password)
		x.edit(f, PlatformScope(), allowEmailOTP(PolicySpec{}), 4)
		x.open(f, w.y, 4, w.password)
		x.edit(f, w.y, requireRole("org:member", AAL2), 5)
		x.open(f, w.y, 5, w.password)
		for _, d := range []int{8, 11} {
			expectGate(t, x.open(f, w.y, d, w.password, w.mailbox), Full)
		}
		if due := x.due(w.y); !due.Equal(x.at(12)) {
			t.Fatalf("org Y's deadline %v, want the fresh grace's %v", due, x.at(12))
		}
		expectNotFull(t, x.open(f, w.y, 13, w.password, w.mailbox), "past the fresh grace, the password and the mailbox")
	})

	// ADR-191 §4, the account level: each level brings the step-up minimum
	// it sets itself, while that level can meet it. Org Y sets
	// account_security to phishing_resistant, which nothing armed meets; its
	// team TY set aal2 before, which a TOTP meets there. The account level
	// asks TY's aal2: a fresh password alone passes no account_security
	// step-up. With the email OTP: org Y allowing only it sets aal2, team TY
	// aal1, which the mailbox meets at TY.
	t.Run("CategoryMinimumIsTheLevelsOwn", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			org, team      PolicySpec
			want           Level
			passwordPasses bool
		}{
			{"TOTP", PolicySpec{Categories: map[Category]CategoryRule{AccountSecurity: {Minimum: PhishingResistant}}},
				PolicySpec{Categories: map[Category]CategoryRule{AccountSecurity: {Minimum: AAL2}}}, AAL2, false},
			{"EmailOTP", PolicySpec{Methods: []Kind{KindEmailOTP}, Categories: map[Category]CategoryRule{AccountSecurity: {Minimum: AAL2}}},
				PolicySpec{Categories: map[Category]CategoryRule{AccountSecurity: {Minimum: AAL1}}}, AAL1, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w := newOTPWorld(allowEmailOTP(PolicySpec{}), tc.org)
				team := ScopeForTeam("Y", "TY")
				w.snap.Current[team.PolicyKey()] = Revision{Key: team.PolicyKey(), Scope: team, Policy: tc.team}
				f := Facts{Account: Account{Credentials: []Credential{w.password}}, Memberships: []Membership{{team, "team:member"}}}
				if got := w.snap.Category(f, AccountScope(), AccountSecurity).Minimum; got != tc.want {
					t.Fatalf("account_security minimum at the account level: %q, want team TY's own %q", got, tc.want)
				}
				var line Timeline
				armed := w.now.Add(-time.Hour)
				opened := expectGate(t, w.openAt(&line, f, AccountScope(), w.now, armed, w.password), Full)
				at := w.now.Add(time.Minute)
				step := Request{AccountID: "A", Root: "lineage", Use: StepUp, Scope: AccountScope(), Category: AccountSecurity,
					Account: f.Account, Carried: opened.Verdict.Assurance(), RecordsArmed: true, StepUpArmed: true, Now: at,
					Verified: []Proof{w.password.Proof(at)}}
				step.Policy, _ = w.snap.ResolveFor(&line, f, AccountScope(), AccountSecurity, at, armed)
				if got := Evaluate(step).Outcome; (got == Full) != tc.passwordPasses {
					t.Fatalf("account_security step-up on a fresh password: %s", got)
				}
			})
		}
	})

	// The platform's own step-up minimum at the account level, and org Y's
	// own aal2 under a platform phishing_resistant nothing armed meets, Y
	// writing first (Validate refuses the reverse order): a fresh password
	// alone passes no account_security step-up (the model's category_fields:
	// aal2 and phishing_resistant, met=False).
	t.Run("AccountLevelCategoryMinimum", func(t *testing.T) {
		unmeetable := allowEmailOTP(PolicySpec{Categories: map[Category]CategoryRule{AccountSecurity: {Minimum: PhishingResistant}}})
		for _, tc := range []struct {
			name          string
			platform, org PolicySpec
			later         *PolicySpec
			want          Level
		}{
			{"ThePlatformsOwn", allowEmailOTP(PolicySpec{Categories: map[Category]CategoryRule{AccountSecurity: {Minimum: AAL2}}}), PolicySpec{}, nil, AAL2},
			{"OrgUnderAnUnmeetablePlatform", allowEmailOTP(PolicySpec{}), PolicySpec{Categories: map[Category]CategoryRule{AccountSecurity: {Minimum: AAL2}}}, &unmeetable, AAL2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w := newOTPWorld(tc.platform, tc.org)
				if err := tc.org.Validate(w.y, w.snap.Effective(PlatformScope())); err != nil {
					t.Fatalf("fixture: org Y's write refused: %v", err)
				}
				if tc.later != nil {
					w.snap = stepRev(t, w.snap, PlatformScope(), *tc.later, w.now.Add(-time.Hour), 1)
					w.snap.Changes = nil
				}
				f := w.member(w.password)
				if got := w.snap.Category(f, AccountScope(), AccountSecurity).Minimum; got != tc.want {
					t.Fatalf("account_security minimum at the account level: %q, want %q", got, tc.want)
				}
				var line Timeline
				armed := w.now.Add(-time.Hour)
				opened := expectGate(t, w.openAt(&line, f, AccountScope(), w.now, armed, w.password), Full)
				at := w.now.Add(time.Minute)
				step := Request{AccountID: "A", Root: "lineage", Use: StepUp, Scope: AccountScope(), Category: AccountSecurity,
					Account: f.Account, Carried: opened.Verdict.Assurance(), RecordsArmed: true, StepUpArmed: true, Now: at,
					Verified: []Proof{w.password.Proof(at)}}
				step.Policy, _ = w.snap.ResolveFor(&line, f, AccountScope(), AccountSecurity, at, armed)
				if got := Evaluate(step).Outcome; got == Full {
					t.Fatalf("account_security step-up on a fresh password alone: full, minimum %q", step.Policy.Minimum)
				}
			})
		}
	})

	// A level dropping its own requirement is a relaxation even below an
	// ancestor's rule, which hides the change in the resolved value: org Y's
	// own aal2 under the platform's required aal2, which the platform can
	// meet, and under its phishing_resistant, which nothing armed meets (Y
	// writing first). Each side reads org Y's own rule; the feasible
	// ancestor leaves no feasibility check to raise the flag instead.
	t.Run("OwnLoweringUnderAStrongerAncestor", func(t *testing.T) {
		for _, top := range []Level{AAL2, PhishingResistant} {
			base, y := methodsWorld(true)
			base = withLayer(base, y, requireRole("org:member", AAL2))
			base = withLayer(base, PlatformScope(), allowEmailOTP(requireRole("org:member", top)))
			if err := (PolicySpec{}).Validate(y, base.Effective(PlatformScope())); err != nil {
				t.Fatalf("fixture: org Y dropping its rule under the platform's %s refused: %v", top, err)
			}
			if _, proof := CompareAt(base, withLayer(base, y, PolicySpec{}), y, editAt); !proof {
				t.Fatalf("org Y dropping its own aal2 under the platform's %s read as no relaxation", top)
			}
		}
	})
}

// stepRev commits spec at scope as changePolicy does: CompareAt over the
// history so far, at its time, a hold of the platform's grace for a rise.
func stepRev(t *testing.T, s Snapshot, scope Scope, spec PolicySpec, at time.Time, seq int64) Snapshot {
	t.Helper()
	next := withLayer(s, scope, spec)
	next.Changes = slices.Clone(s.Changes)
	fields, relax := CompareAt(s, next, scope, at)
	r := next.Current[scope.PolicyKey()]
	r.At, r.Sequence, r.Fields, r.Relaxation = at, seq, fields, relax
	if len(fields) > 0 {
		r.HoldUntil = at.Add(s.Effective(PlatformScope()).Grace())
	}
	next.Current[scope.PolicyKey()] = r
	next.Changes = append(next.Changes, r)
	return next
}
