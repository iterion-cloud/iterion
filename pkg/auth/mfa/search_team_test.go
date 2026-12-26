package mfa

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

// The team grids hold the production searches to the oracle, restricted
// to oracleFurther further answers, outside the base grid: team scopes
// beside their org (two binding requirements, a team stricter than its
// org), the account level importing org and team requirements, links with
// provider anchors, credentials anchored at two providers of the org and
// at another org, mail-anchored factors, carried factor proofs, risk debts
// and tickets that verified answers.

var teamAnchorPool = []Anchors{
	{}, {}, {"org:Y/github"}, {"org:Y/gitlab"}, {"org:Q/github"},
	{"org:Q/github", "org:Y/github"}, {"org:Q/gitlab", "org:Y/gitlab"}, {"org:Y/github", "org:Y/gitlab"}, {Mail},
}

func teamAnchors(rng *rand.Rand) Anchors { return Union(teamAnchorPool[rng.IntN(len(teamAnchorPool))]) }

func teamSpec(rng *rand.Rand, role string) PolicySpec {
	var spec PolicySpec
	switch rng.IntN(4) {
	case 0:
	case 1:
		spec.Roles = map[string]RoleRule{role: {Required: ptr(true), Minimum: AAL1}}
	default:
		spec.Roles = map[string]RoleRule{role: {Required: ptr(true), Minimum: AAL2}}
	}
	if rng.IntN(3) == 0 {
		spec.RequirePQTransport = ptr(true)
	}
	switch rng.IntN(6) {
	case 0:
		spec.Methods = []Kind{KindEmailOTP}
	case 1:
		spec.Methods = []Kind{KindTOTP}
	case 2:
		spec.Methods = []Kind{KindTOTP, KindEmailOTP, KindRecovery}
	}
	if rng.IntN(5) == 0 {
		spec.TOTPAlgorithms = []string{SHA512}
	}
	return spec
}

func teamRandomTOTP(rng *rand.Rand, id string) Credential {
	c := Credential{ID: id, Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Transport: TransportPQ, Anchors: teamAnchors(rng)}
	if rng.IntN(3) == 0 {
		c.Class, c.Algorithm = SymmetricLegacy, SHA1
	}
	switch rng.IntN(3) {
	case 0:
		c.Transport = TransportClassical
	case 1:
		c.Transport = TransportUnknown
	}
	if rng.IntN(10) == 0 {
		c.Method, c.Class, c.Algorithm = KindRecovery, Symmetric, HMACSHA384
	}
	return c
}

// teamRandomWorld draws a ceremony at org Y, team TY or the account level:
// a requirement step-up, the remove-factor step-up, the TOTP enrolment
// authority or a sign-in, with the answers its ticket verified.
func teamRandomWorld(rng *rand.Rand, seed uint64) exactWorld {
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	y, ty := ScopeForOrg("Y"), ScopeForTeam("Y", "TY")
	platform := PolicySpec{}
	if rng.IntN(2) == 0 {
		platform = allowEmailOTP(platform)
	}
	org, team := teamSpec(rng, "org:member"), teamSpec(rng, "team:member")
	// A level never widens its parent: drop what the parent does not allow.
	if org.Methods != nil && platform.Methods == nil {
		org.Methods = slices.DeleteFunc(org.Methods, func(k Kind) bool { return k == KindEmailOTP })
	}
	parent := org.Methods
	if parent == nil {
		parent = platform.Methods
	}
	if team.Methods != nil && parent != nil {
		team.Methods = slices.DeleteFunc(team.Methods, func(k Kind) bool { return !slices.Contains(parent, k) })
	}
	if team.Methods != nil && parent == nil {
		team.Methods = slices.DeleteFunc(team.Methods, func(k Kind) bool { return k == KindEmailOTP })
	}
	if org.RequirePQTransport != nil {
		team.RequirePQTransport = ptr(true)
	}
	snap := Snapshot{Current: map[string]Revision{
		"platform":     {Key: "platform", Scope: PlatformScope(), Policy: platform},
		y.PolicyKey():  {Key: y.PolicyKey(), Scope: y, Policy: org},
		ty.PolicyKey(): {Key: ty.PolicyKey(), Scope: ty, Policy: team},
	}}
	var creds []Credential
	pw := Credential{ID: "password", Version: 1, Method: KindPassword, Level: AAL1, Anchors: teamAnchors(rng)}
	if rng.IntN(4) != 0 {
		creds = append(creds, pw)
	}
	for _, l := range []Credential{
		{ID: "G", Version: 1, Method: KindLink, Level: AAL1, Provider: "google", Anchors: teamAnchors(rng)},
		{ID: "L", Version: 1, Method: KindLink, Level: AAL1, Provider: "github", ProviderAnchor: "org:Y/github", Anchors: Union(teamAnchors(rng), Anchors{"org:Y/github"})},
		{ID: "E", Version: 1, Method: KindLink, Level: AAL1, Provider: "github", Anchors: Anchors{"org:elsewhere/github"}},
	} {
		if rng.IntN(2) == 0 {
			creds = append(creds, l)
		}
	}
	if len(creds) == 0 {
		creds = append(creds, pw)
	}
	if rng.IntN(2) == 0 {
		creds = append(creds, MailboxCredential(0))
	}
	for i := range 1 + rng.IntN(4) {
		creds = append(creds, teamRandomTOTP(rng, fmt.Sprintf("T%d", i)))
	}
	memberships := []Membership{{y, "org:member"}}
	if rng.IntN(3) != 0 {
		memberships = append(memberships, Membership{ty, "team:member"})
	}
	f := Facts{Account: Account{Credentials: creds, Providers: Anchors{"org:Y/github", "org:Y/gitlab"}}, Memberships: memberships}
	primaries := slices.DeleteFunc(slices.Clone(creds), func(c Credential) bool { return !c.Method.primary() })
	primary := primaries[rng.IntN(len(primaries))]
	dest := []Scope{y, ty, ty}[rng.IntN(3)]
	use := []string{"meet", "meet", "meet", "category", "enrol", "open", "open"}[rng.IntN(7)]
	name := fmt.Sprintf("team seed=%d use=%s dest=%v primary=%s", seed, use, dest, primary.ID)
	if use == "open" {
		p := primary.Proof(now)
		p.AssertedTime = primary.Method == KindLink
		r := Request{AccountID: "A", Root: "lineage", Use: Open, Scope: dest, Account: f.Account, Policy: resolved(snap, f, dest, "", now), RecordsArmed: true, Now: now}
		b := Binding{UserID: "A", Root: "lineage", Use: Open, Scope: dest, Primary: p}
		for range rng.IntN(3) {
			second := creds[rng.IntN(len(creds))]
			q := second.Proof(now)
			q.AssertedTime = second.Method == KindLink
			if next, ok := b.With(q); ok {
				b = next
			}
		}
		r.Verified = b.Verified()
		return exactWorld{name, r, b}
	}
	carried := primary.Proof(now.Add(-time.Minute))
	carried.AssertedTime, carried.Challenge, carried.Opening = primary.Method == KindLink, 1, true
	proofs := []Proof{carried}
	if rng.IntN(4) == 0 {
		// A session whose opening also proved a factor.
		for _, c := range creds {
			if !c.Method.primary() && c.Method != KindEmailOTP {
				q := c.Proof(now.Add(-time.Minute))
				q.Challenge, q.Opening = 1, true
				proofs = append(proofs, q)
				break
			}
		}
	}
	riskSkipped := rng.IntN(5) == 0
	if riskSkipped {
		for i := range proofs {
			proofs[i].RiskSkipped = true
		}
	}
	scope, category, act, stepUse := dest, Category(""), Act(""), StepUp
	action := Action{Operation: MeetBinding, Target: "A", Scope: dest, Destination: dest, Use: StepUp, Authority: "use"}
	switch use {
	case "category":
		scope, act, category = AccountScope(), RemoveFactor, AccountSecurity
		action = Action{Operation: "remove-factor", Target: "A", Scope: scope, Destination: scope, Use: StepUp, Category: AccountSecurity, Act: act}
	case "enrol":
		scope, category, stepUse = AccountScope(), AccountSecurity, Enroll
		action = Action{Operation: "enroll-totp", Target: "A", Scope: scope, Destination: scope, Use: Enroll, Category: AccountSecurity}
	}
	policy := resolved(snap, f, scope, category, now)
	if riskSkipped {
		policy.OnRisk = true
	}
	r := Request{AccountID: "A", Root: "lineage", Generation: 7, Use: stepUse, Scope: scope, Category: category, Act: act,
		Account: f.Account, Policy: policy, RecordsArmed: true, StepUpArmed: true, Now: now,
		Carried: Assurance{Version: AssuranceVersion, Proofs: proofs}, Action: action}
	b := Binding{UserID: "A", Root: "lineage", Generation: 7, Use: stepUse, Scope: scope, Category: category, Act: act, Primary: carried,
		Step: &StepBinding{Action: action.Clone(), AccessExpires: now.Add(time.Hour)}}
	for range rng.IntN(3) {
		answer := creds[rng.IntN(len(creds))]
		p := answer.Proof(now)
		p.AssertedTime = answer.Method == KindLink
		if next, ok := b.With(p); ok {
			b = next
		}
	}
	r.Verified = b.Verified()
	return exactWorld{name, r, b}
}

// The production searches match the oracle at every state a ceremony
// reaches: each world restarts from its bare ticket and walks through
// answers the oracle accepts, and at each state Answerable (whose first
// evaluation is the gate's Evaluate) agrees with the oracle: no extra
// offer, no lockout.
func TestSearchesMatchTheOracleAlongCeremonyWalks(t *testing.T) {
	svc := answerService(t)
	const n = 1000
	states, multi, deep, mismatches := 0, 0, 0, 0
	for i := range n {
		seed := uint64(i)
		w := teamRandomWorld(rand.New(rand.NewPCG(seed, 0x3a3)), seed)
		if len(w.r.Policy.Binding) > 1 {
			multi++
		}
		b := w.b
		b.Answers = nil
		if b.Step != nil {
			b.Step = &StepBinding{Action: b.Step.Action.Clone(), AccessExpires: b.Step.AccessExpires}
		} else {
			b.Password = nil
		}
		r := w.r
		walk := rand.New(rand.NewPCG(seed, 0x77))
		for step := 0; step < 5; step++ {
			r.Verified = b.Verified()
			states++
			if got, want := offerEvaluate(r), oracleEvaluate(r, oracleFurther); got.Outcome != want.Outcome || !slices.Equal(got.Candidates, want.Candidates) {
				mismatches++
				t.Errorf("%s step %d: verified %v: Evaluate %s %v, oracle %s %v", w.name, step, proofIDs(r.Verified), got.Outcome, got.Candidates, want.Outcome, want.Candidates)
			}
			ids, asks := svc.Answerable(b, r)
			wantIDs, wantAsks := oracleAnswerable(svc, b, r, oracleFurther)
			if asks != wantAsks || !slices.Equal(ids, wantIDs) {
				mismatches++
				t.Errorf("%s step %d: verified %v: Answerable %v (asks %t), oracle %v (asks %t)", w.name, step, proofIDs(r.Verified), ids, asks, wantIDs, wantAsks)
			}
			if mismatches > 20 {
				t.Fatal("too many mismatches")
			}
			if len(wantIDs) == 0 {
				break
			}
			id := wantIDs[walk.IntN(len(wantIDs))]
			c, _ := r.Account.find(id)
			p := c.Proof(r.Now)
			p.AssertedTime = c.Method == KindLink
			q := r
			q.Verified = append(b.Verified(), p)
			if completes(q, compiled.decision(q)) {
				if step >= 2 {
					deep++
				}
				break
			}
			next, ok := b.With(p)
			if !ok {
				t.Fatalf("%s step %d: the oracle accepts %s but no continuation carries it", w.name, step, id)
			}
			b = next
		}
	}
	// The walks reach states beyond the first ticket, worlds with two or
	// more binding requirements, and ceremonies of three answers.
	if states < n+n/4 || multi < n/5 || deep < 10 {
		t.Fatalf("walks too weak: %d states over %d worlds, %d with two or more requirements, %d ceremonies of three answers", states, n, multi, deep)
	}
	t.Logf("%d worlds, %d states, %d with two or more requirements, %d ceremonies of three answers", n, states, multi, deep)
}

// biasedTeamWorld draws a team-scope step-up where the team is stricter
// than its org (PQ transport, SHA512 only, or classes), with primaries and
// factors anchored at the org's providers and at another org, the session
// opened through a link the team does not trust.
func biasedTeamWorld(rng *rand.Rand, seed uint64) exactWorld {
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	y, ty := ScopeForOrg("Y"), ScopeForTeam("Y", "TY")
	team := PolicySpec{Roles: map[string]RoleRule{"team:member": {Required: ptr(true), Minimum: []Level{AAL1, AAL2}[rng.IntN(2)]}}}
	switch rng.IntN(3) {
	case 0:
		team.RequirePQTransport = ptr(true)
	case 1:
		team.TOTPAlgorithms = []string{SHA512}
	default:
		team.Classes = []Class{Symmetric}
	}
	org := PolicySpec{}
	if rng.IntN(3) == 0 {
		org.Roles = map[string]RoleRule{"org:member": {Required: ptr(true), Minimum: AAL1}}
	}
	snap := Snapshot{Current: map[string]Revision{
		"platform":     {Key: "platform", Scope: PlatformScope(), Policy: PolicySpec{}},
		y.PolicyKey():  {Key: y.PolicyKey(), Scope: y, Policy: org},
		ty.PolicyKey(): {Key: ty.PolicyKey(), Scope: ty, Policy: team},
	}}
	pool := []Anchors{{"org:Y/github"}, {"org:Y/gitlab"}, {"org:Q/github", "org:Y/github"}, {"org:Q/gitlab", "org:Y/gitlab"}, {"org:Q/github", "org:Y/gitlab"}, {"org:Y/github", "org:Y/gitlab"}, {}}
	pick := func() Anchors { return Union(pool[rng.IntN(len(pool))]) }
	e := Credential{ID: "E", Version: 1, Method: KindLink, Level: AAL1, Provider: "github", Anchors: Anchors{"org:elsewhere/github"}}
	pw := Credential{ID: "password", Version: 1, Method: KindPassword, Level: AAL1, Anchors: pick()}
	creds := []Credential{e, pw}
	if rng.IntN(3) == 0 {
		creds = append(creds, Credential{ID: "L", Version: 1, Method: KindLink, Level: AAL1, Provider: "gitlab", ProviderAnchor: "org:Y/gitlab", Anchors: Union(pick(), Anchors{"org:Y/gitlab"})})
	}
	for i := range 2 + rng.IntN(3) {
		c := Credential{ID: fmt.Sprintf("T%d", i), Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Transport: TransportPQ, Anchors: pick()}
		if rng.IntN(2) == 0 {
			c.Transport = TransportClassical
		}
		if rng.IntN(3) == 0 {
			c.Class, c.Algorithm = SymmetricLegacy, SHA1
		}
		creds = append(creds, c)
	}
	f := Facts{Account: Account{Credentials: creds, Providers: Anchors{"org:Y/github", "org:Y/gitlab"}}, Memberships: []Membership{{ty, "team:member"}, {y, "org:member"}}}
	carried := e.Proof(now.Add(-time.Minute))
	carried.AssertedTime, carried.Challenge = true, 1
	action := Action{Operation: MeetBinding, Target: "A", Scope: ty, Destination: ty, Use: StepUp, Authority: "use"}
	r := Request{AccountID: "A", Root: "lineage", Use: StepUp, Scope: ty, Account: f.Account, Policy: resolved(snap, f, ty, "", now),
		RecordsArmed: true, StepUpArmed: true, Now: now, Carried: Assurance{Version: AssuranceVersion, Proofs: []Proof{carried}}, Action: action}
	b := Binding{UserID: "A", Root: "lineage", Use: StepUp, Scope: ty, Primary: carried, Step: &StepBinding{Action: action.Clone(), AccessExpires: now.Add(time.Hour)}}
	return exactWorld{fmt.Sprintf("biased seed=%d", seed), r, b}
}

// The gate matches the oracle on team-scope step-ups where the team is
// stricter than its org, the worlds where a ceremony's length matters:
// some need three answers (the oracle restricted to two offers less). A
// world that needs four is rare among them (about one in three thousand);
// TestOfferSearchResidualBeyondTheLength pins one.
func TestSearchesMatchTheOracleOnStricterTeams(t *testing.T) {
	svc := answerService(t)
	const n = 1000
	asked, three, mismatches := 0, 0, 0
	for i := range n {
		w := biasedTeamWorld(rand.New(rand.NewPCG(uint64(i), 0xb1a5)), uint64(i))
		got, want := offerEvaluate(w.r), oracleEvaluate(w.r, oracleFurther)
		if got.Outcome == StepUpRequired {
			asked++
		}
		if got.Outcome != want.Outcome || !slices.Equal(got.Candidates, want.Candidates) {
			mismatches++
			t.Errorf("%s: Evaluate %s %v, oracle %s %v", w.name, got.Outcome, got.Candidates, want.Outcome, want.Candidates)
		}
		ids, asks := svc.Answerable(w.b, w.r)
		wantIDs, wantAsks := oracleAnswerable(svc, w.b, w.r, oracleFurther)
		if asks != wantAsks || !slices.Equal(ids, wantIDs) {
			mismatches++
			t.Errorf("%s: Answerable %v (asks %t), oracle %v (asks %t)", w.name, ids, asks, wantIDs, wantAsks)
		}
		if mismatches > 20 {
			t.Fatal("too many mismatches")
		}
		if !slices.Equal(want.Candidates, oracleEvaluate(w.r, oracleFurther-1).Candidates) {
			three++
		}
	}
	if asked < n/2 || three < n/20 {
		t.Fatalf("grid too weak: %d of %d worlds ask, %d need three answers", asked, n, three)
	}
	t.Logf("%d worlds, %d ask, %d need three answers", n, asked, three)
}

// residualWorld needs four answers: team TY requires aal2 and a PQ
// enrolment transport, org Y accepts classical, and the session opened
// through a link TY does not trust. The password P carries org:Y/github
// and org:Q/github; the PQ TOTP T carries org:Y/gitlab and org:Q/gitlab;
// the classical TOTPs R1 and R2 carry org:Y/github and org:Y/gitlab. R1 and
// R2 count on the path at org Y, so Rule 5 narrows P and T to the empty
// set beside them, but TY refuses them as witnesses: only P, T, R1 and R2
// together complete.
func residualWorld() (Request, Binding) {
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	y, ty := ScopeForOrg("Y"), ScopeForTeam("Y", "TY")
	snap := Snapshot{Current: map[string]Revision{
		"platform":     {Key: "platform", Scope: PlatformScope(), Policy: PolicySpec{}},
		y.PolicyKey():  {Key: y.PolicyKey(), Scope: y, Policy: PolicySpec{}},
		ty.PolicyKey(): {Key: ty.PolicyKey(), Scope: ty, Policy: PolicySpec{Roles: memberRule("team:member"), RequirePQTransport: ptr(true)}},
	}}
	l := Credential{ID: "L", Version: 1, Method: KindLink, Level: AAL1, Provider: "github", Anchors: Anchors{"org:elsewhere/github"}}
	p := Credential{ID: "password", Version: 1, Method: KindPassword, Level: AAL1, Anchors: Anchors{"org:Q/github", "org:Y/github"}}
	tt := Credential{ID: "T", Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Transport: TransportPQ, Anchors: Anchors{"org:Q/gitlab", "org:Y/gitlab"}}
	r1 := Credential{ID: "R1", Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Transport: TransportClassical, Anchors: Anchors{"org:Y/github"}}
	r2 := Credential{ID: "R2", Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Transport: TransportClassical, Anchors: Anchors{"org:Y/gitlab"}}
	f := Facts{Account: Account{Credentials: []Credential{l, p, tt, r1, r2}, Providers: Anchors{"org:Y/github", "org:Y/gitlab"}},
		Memberships: []Membership{{ty, "team:member"}, {y, "org:member"}}}
	carried := l.Proof(now.Add(-time.Minute))
	carried.AssertedTime, carried.Challenge = true, 1
	action := Action{Operation: MeetBinding, Target: "A", Scope: ty, Destination: ty, Use: StepUp, Authority: "use"}
	r := Request{AccountID: "A", Root: "lineage", Use: StepUp, Scope: ty, Account: f.Account, Policy: resolved(snap, f, ty, "", now),
		RecordsArmed: true, StepUpArmed: true, Now: now, Carried: Assurance{Version: AssuranceVersion, Proofs: []Proof{carried}}, Action: action}
	b := Binding{UserID: "A", Root: "lineage", Use: StepUp, Scope: ty, Primary: carried, Step: &StepBinding{Action: action.Clone(), AccessExpires: now.Add(time.Hour)}}
	return r, b
}

// A requirement only four answers meet gets no offer (MaxFurtherAnswers):
// the gate still answers step_up_required, with no candidate, and the
// ticket accepts nothing, so the step-up issues no challenge. The oracle
// restricted to three agrees; allowed four, it offers the password, the
// first answer of the ceremony the constant withholds. Raising the
// constant changes this test on purpose.
func TestOfferSearchResidualBeyondTheLength(t *testing.T) {
	r, b := residualWorld()
	fresh := func(ids ...string) Request {
		q := r
		q.Verified = nil
		for _, id := range ids {
			c, _ := r.Account.find(id)
			q.Verified = append(q.Verified, c.Proof(r.Now))
		}
		return q
	}
	for _, set := range [][]string{{"password", "T"}, {"password", "T", "R1"}, {"password", "T", "R2"}, {"password", "R1", "R2"}, {"T", "R1", "R2"}} {
		if q := fresh(set...); completes(q, compiled.decision(q)) {
			t.Fatalf("fixture: %v completes", set)
		}
	}
	if q := fresh("password", "T", "R1", "R2"); !completes(q, compiled.decision(q)) {
		t.Fatal("fixture: the four answers do not complete")
	}
	if d := offerEvaluate(r); d.Outcome != StepUpRequired || len(d.Candidates) != 0 {
		t.Fatalf("the gate answers %s %v, want step_up_required with no candidate", d.Outcome, d.Candidates)
	}
	svc := answerService(t)
	if ids, asks := svc.Answerable(b, r); !asks || len(ids) != 0 {
		t.Fatalf("the ticket accepts %v (asks %t), want nothing while the gate asks", ids, asks)
	}
	if d := oracleEvaluate(r, oracleFurther); len(d.Candidates) != 0 {
		t.Fatalf("the oracle restricted to %d offers %v", oracleFurther, d.Candidates)
	}
	if ids, _ := oracleAnswerable(svc, b, r, oracleFurther); len(ids) != 0 {
		t.Fatalf("the oracle restricted to %d accepts %v", oracleFurther, ids)
	}
	if d := oracleEvaluate(r, 4); !slices.Equal(d.Candidates, []string{"password"}) {
		t.Fatalf("fixture: the oracle allowed four answers offers %v, want the password", d.Candidates)
	}
}

// signInResidualWorld is a sign-in at team TY through an SSO link that
// carries mail. The platform requires aal2 of team members, TY requires
// aal2 and a PQ enrolment transport. Beside the password (anchored at org
// Y's github) the account holds Fp (a classical TOTP, no anchor: counts at
// the platform, not at TY), Ft (a PQ TOTP anchored at org Y's gitlab:
// counts at TY, not at the platform) and Tq (a TOTP enrolled under org Q's
// provider: held, counts at neither). Rule 11 asks every held factor.
func signInResidualWorld() (Request, Binding) {
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	y, ty := ScopeForOrg("Y"), ScopeForTeam("Y", "TY")
	snap := Snapshot{Current: map[string]Revision{
		"platform":     {Key: "platform", Scope: PlatformScope(), Policy: PolicySpec{Roles: memberRule("team:member")}},
		y.PolicyKey():  {Key: y.PolicyKey(), Scope: y, Policy: PolicySpec{}},
		ty.PolicyKey(): {Key: ty.PolicyKey(), Scope: ty, Policy: PolicySpec{Roles: memberRule("team:member"), RequirePQTransport: ptr(true)}},
	}}
	m := Credential{ID: "M", Version: 1, Method: KindLink, Level: AAL1, Provider: "gitlab", ProviderAnchor: "org:Y/gitlab", Anchors: Union(Anchors{Mail, "org:Y/gitlab"})}
	pw := Credential{ID: "password", Version: 1, Method: KindPassword, Level: AAL1, Anchors: Anchors{"org:Y/github"}}
	fp := Credential{ID: "Fp", Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Transport: TransportClassical, Anchors: Anchors{}}
	ft := Credential{ID: "Ft", Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Transport: TransportPQ, Anchors: Anchors{"org:Y/gitlab"}}
	tq := Credential{ID: "Tq", Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Transport: TransportClassical, Anchors: Anchors{"org:Q/github"}}
	f := Facts{Account: Account{Credentials: []Credential{m, pw, fp, ft, tq}, Providers: Anchors{"org:Y/github", "org:Y/gitlab"}},
		Memberships: []Membership{{ty, "team:member"}, {y, "org:member"}}}
	proof := m.Proof(now)
	proof.AssertedTime = true
	r := Request{AccountID: "A", Root: "lineage", Use: Open, Scope: ty, Account: f.Account, Policy: resolved(snap, f, ty, "", now), RecordsArmed: true, Now: now, Verified: []Proof{proof}}
	return r, Binding{UserID: "A", Root: "lineage", Use: Open, Scope: ty, Primary: proof}
}

// The residual at a sign-in: the first ticket withholds Tq, a held factor
// the evaluator itself asks, because every ceremony that starts with it
// needs four answers (Tq, the password, Fp and Ft), one past
// MaxFurtherAnswers; Fp and Ft, from which three answers complete, stay
// offered, so the sign-in is not locked out. The ticket that carries Tq
// accepts the rest. The oracle restricted to three agrees; allowed four,
// it accepts Tq too.
func TestSignInResidualWithholdsTheAnswerThatNeedsFourMore(t *testing.T) {
	r, b := signInResidualWorld()
	with := func(ids ...string) Request {
		q := r
		q.Verified = []Proof{b.Primary}
		for _, id := range ids {
			c, _ := r.Account.find(id)
			p := c.Proof(r.Now)
			p.AssertedTime = c.Method == KindLink
			q.Verified = append(q.Verified, p)
		}
		return q
	}
	for _, set := range [][]string{{"Tq", "Fp", "Ft"}, {"Tq", "password", "Fp"}, {"Tq", "password", "Ft"}} {
		if q := with(set...); completes(q, compiled.decision(q)) {
			t.Fatalf("fixture: %v completes beside the link", set)
		}
	}
	if q := with("Tq", "password", "Fp", "Ft"); !completes(q, compiled.decision(q)) {
		t.Fatal("fixture: Tq, the password, Fp and Ft do not complete beside the link")
	}
	if q := with("Fp", "password", "Ft"); !completes(q, compiled.decision(q)) {
		t.Fatal("fixture: Fp, the password and Ft do not complete beside the link")
	}
	if d := compiled.decision(with()); d.Outcome != ChallengeRequired || !slices.Equal(d.Candidates, []string{"Fp", "Ft", "Tq"}) {
		t.Fatalf("fixture: the sign-in asks %s %v, want the three held factors", d.Outcome, d.Candidates)
	}
	svc := answerService(t)
	if ids, asks := svc.Answerable(b, r); !asks || !slices.Equal(ids, []string{"Fp", "Ft"}) {
		t.Fatalf("the first ticket accepts %v (asks %t), want [Fp Ft]: Tq needs four answers", ids, asks)
	}
	tq, _ := r.Account.find("Tq")
	carried, ok := b.With(tq.Proof(r.Now))
	if !ok {
		t.Fatal("no continuation carries Tq")
	}
	if ids, _ := svc.Answerable(carried, r); !slices.Equal(ids, []string{"Fp", "Ft", "password"}) {
		t.Fatalf("the ticket that carries Tq accepts %v, want [Fp Ft password]", ids)
	}
	if ids, _ := oracleAnswerable(svc, b, r, oracleFurther); !slices.Equal(ids, []string{"Fp", "Ft"}) {
		t.Fatalf("the oracle restricted to %d accepts %v", oracleFurther, ids)
	}
	if ids, _ := oracleAnswerable(svc, b, r, 4); !slices.Equal(ids, []string{"Fp", "Ft", "Tq"}) {
		t.Fatalf("fixture: the oracle allowed four answers accepts %v, want Tq too", ids)
	}
}
