package mfa

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"
)

// seed100669Request is the account-security step-up (a factor removal) of
// a password session whose ticket verified the gitlab link K and the
// recovery batch R. K's proof narrows the anchors of the factors beside
// it, which moves the account trust: an evaluation that kept the trust it
// read before those changes would let the re-anchored proofs count.
func seed100669Request() Request {
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	y, ty, tz := ScopeForOrg("Y"), ScopeForTeam("Y", "TY"), ScopeForTeam("Y", "TZ")
	snap := Snapshot{Current: map[string]Revision{
		"platform":     {Key: "platform", Scope: PlatformScope(), Policy: allowEmailOTP(PolicySpec{Roles: memberRule("org:member")})},
		y.PolicyKey():  {Key: y.PolicyKey(), Scope: y, Policy: PolicySpec{Roles: memberRule("org:member"), Methods: []Kind{KindRecovery, KindEmailOTP}}},
		ty.PolicyKey(): {Key: ty.PolicyKey(), Scope: ty},
		tz.PolicyKey(): {Key: tz.PolicyKey(), Scope: tz},
	}}
	creds := []Credential{
		{ID: "R", Version: 1, Method: KindRecovery, Level: AAL2, Class: Symmetric, Algorithm: HMACSHA384, Transport: TransportPQ, Anchors: Anchors{"org:Y/gitlab"}},
		{ID: "T1", Version: 1, Method: KindTOTP, Level: AAL2, Class: SymmetricLegacy, Algorithm: SHA1, Transport: TransportClassical, Anchors: Anchors{Mail, "org:Y/github"}},
		{ID: "password", Version: 1, Method: KindPassword, Level: AAL1, Anchors: Anchors{Mail, "org:Y/github"}, AccountCap: Anchors{Mail, "org:Y/github"}},
		{ID: "T0", Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Transport: TransportPQ, Anchors: Anchors{"org:Y/gitlab"}},
		{ID: "K", Version: 1, Method: KindLink, Level: AAL1, Provider: "gitlab", ProviderAnchor: "org:Y/gitlab", Anchors: Anchors{Mail, "org:Y/github", "org:Y/gitlab"}, AccountCap: Anchors{"org:Y/github"}},
	}
	f := Facts{
		Account:     Account{Credentials: creds, Providers: Anchors{"org:Y/github", "org:Y/gitlab"}, Retained: []Anchors{{"org:Y/github", "org:Y/gitlab"}}},
		Memberships: []Membership{{y, "org:member"}, {ty, "team:member"}},
	}
	scope := AccountScope()
	action := Action{Operation: "remove-factor", Target: "A", Scope: scope, Destination: scope, Use: StepUp, Category: AccountSecurity, Act: RemoveFactor}
	carried := LegacyAssurance(Anchors{"org:Y/github", "org:Y/gitlab"}).Proofs[0]
	carried.Challenge, carried.Opening = 1, true
	link, recovery := creds[4].Proof(now), creds[0].Proof(now)
	link.AssertedTime = true
	return Request{AccountID: "A", Root: "lineage", Generation: 7, Use: StepUp, Scope: scope, Category: AccountSecurity, Act: RemoveFactor,
		Account: f.Account, Policy: resolved(snap, f, scope, AccountSecurity, now), RecordsArmed: true, StepUpArmed: true, Now: now,
		Carried: Assurance{Version: AssuranceVersion, Proofs: []Proof{carried}}, Action: action, Verified: []Proof{link, recovery}}
}

// The account trust is read again once the verified proofs re-anchor the
// credentials: the factor removal of seed100669Request answers
// step_up_required, and the re-anchoring did change a credential.
func TestReAnchoredProofsReadTheChangedAccountTrust(t *testing.T) {
	r := seed100669Request()
	e := evaluation{Request: r, gate: compiled}
	if !e.prepare() {
		t.Fatal("fixture: prepare refused the request")
	}
	if _, changes := e.narrow(r.Verified); len(changes) == 0 {
		t.Fatal("fixture: the verified proofs re-anchor nothing")
	}
	if d := compiled.decision(r); d.Outcome != StepUpRequired {
		t.Fatalf("the factor removal answered %s, want %s", d.Outcome, StepUpRequired)
	}
	if d := Evaluate(r); d.Outcome != StepUpRequired {
		t.Fatalf("the public evaluation of the factor removal answered %s, want %s", d.Outcome, StepUpRequired)
	}
}

// reAnchorAnchors are nested anchor sets: fresh proofs drawn over them
// narrow one another, so the re-anchoring changes move the account trust.
var reAnchorAnchors = []Anchors{
	{}, {"org:Y/github"}, {"org:Y/github", "org:Y/gitlab"}, {"org:Y/github", "org:Y/gitlab", "org:Q/github"},
	{"org:Y/github", "org:Y/gitlab"}, {"org:Y/gitlab"}, {Mail, "org:Y/github"},
}

// reAnchorWorld draws an account-security step-up over nested anchors: a
// password, the links L and K with provider anchors, TOTPs, a recovery
// batch, and a ticket that verified up to three answers.
func reAnchorWorld(rng *rand.Rand, seed uint64) exactWorld {
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	y, ty := ScopeForOrg("Y"), ScopeForTeam("Y", "TY")
	draw := func() Anchors { return Union(reAnchorAnchors[rng.IntN(len(reAnchorAnchors))]) }
	platform := allowEmailOTP(PolicySpec{Roles: memberRule("org:member")})
	org := PolicySpec{Roles: memberRule("org:member")}
	if rng.IntN(2) == 0 {
		org.Methods = []Kind{KindRecovery, KindEmailOTP}
	}
	snap := Snapshot{Current: map[string]Revision{
		"platform":    {Key: "platform", Scope: PlatformScope(), Policy: platform},
		y.PolicyKey(): {Key: y.PolicyKey(), Scope: y, Policy: org},
	}}
	creds := []Credential{
		{ID: "password", Version: 1, Method: KindPassword, Level: AAL1, Anchors: draw()},
		{ID: "L", Version: 1, Method: KindLink, Level: AAL1, Provider: "github", ProviderAnchor: "org:Y/github", Anchors: Union(draw(), Anchors{"org:Y/github"})},
		{ID: "K", Version: 1, Method: KindLink, Level: AAL1, Provider: "gitlab", ProviderAnchor: "org:Y/gitlab", Anchors: Union(draw(), Anchors{"org:Y/gitlab"})},
	}
	if rng.IntN(3) == 0 {
		creds[0].AccountCap = draw()
	}
	if rng.IntN(3) == 0 {
		creds[2].AccountCap = draw()
	}
	for i := range 1 + rng.IntN(3) {
		c := Credential{ID: fmt.Sprintf("T%d", i), Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Transport: TransportPQ, Anchors: draw()}
		if rng.IntN(3) == 0 {
			c.Class, c.Algorithm, c.Transport = SymmetricLegacy, SHA1, TransportClassical
		}
		creds = append(creds, c)
	}
	if rng.IntN(2) == 0 {
		creds = append(creds, Credential{ID: "R", Version: 1, Method: KindRecovery, Level: AAL2, Class: Symmetric, Algorithm: HMACSHA384, Transport: TransportPQ, Anchors: draw()})
	}
	rng.Shuffle(len(creds), func(i, j int) { creds[i], creds[j] = creds[j], creds[i] })
	acct := Account{Credentials: creds, Providers: Anchors{"org:Y/github", "org:Y/gitlab"}}
	if rng.IntN(2) == 0 {
		acct.Retained = []Anchors{draw()}
	}
	f := Facts{Account: acct, Memberships: []Membership{{y, "org:member"}, {ty, "team:member"}}}
	scope := AccountScope()
	act := []Act{RemoveFactor, IssueRecoveryCodes}[rng.IntN(2)]
	action := Action{Operation: "remove-factor", Target: "A", Scope: scope, Destination: scope, Use: StepUp, Category: AccountSecurity, Act: act}
	carried := LegacyAssurance(draw()).Proofs[0]
	if rng.IntN(2) == 0 {
		pw := creds[slices.IndexFunc(creds, func(c Credential) bool { return c.ID == "password" })]
		carried = pw.Proof(now.Add(-time.Minute))
	}
	carried.Challenge, carried.Opening = 1, true
	r := Request{AccountID: "A", Root: "lineage", Generation: 7, Use: StepUp, Scope: scope, Category: AccountSecurity, Act: act,
		Account: f.Account, Policy: resolved(snap, f, scope, AccountSecurity, now), RecordsArmed: true, StepUpArmed: true, Now: now,
		Carried: Assurance{Version: AssuranceVersion, Proofs: []Proof{carried}}, Action: action}
	b := Binding{UserID: "A", Root: "lineage", Generation: 7, Use: StepUp, Scope: scope, Category: AccountSecurity, Act: act, Primary: carried,
		Step: &StepBinding{Action: action.Clone(), AccessExpires: now.Add(time.Hour)}}
	for range 1 + rng.IntN(3) {
		answer := creds[rng.IntN(len(creds))]
		p := answer.Proof(now)
		p.AssertedTime = answer.Method == KindLink
		if next, ok := b.With(p); ok {
			b = next
		}
	}
	r.Verified = b.Verified()
	return exactWorld{fmt.Sprintf("re-anchor seed=%d", seed), r, b}
}

// The memo never changes a decision: on every world of the exactness grid,
// the biased team worlds and the re-anchoring worlds, with up to two more
// fresh answers, the memoised evaluation (full and outcome-only) equals the
// evaluation that reads the account afresh at every step, on every field of
// the Decision. The re-anchoring worlds change credentials before landing,
// where a stale memo would show.
func TestMemoisedEvaluationEqualsTheEvaluationWithoutMemo(t *testing.T) {
	worlds := exactWorlds(3000)
	for i := range 1000 {
		worlds = append(worlds, biasedTeamWorld(rand.New(rand.NewPCG(uint64(i), 0xb1a5)), uint64(i)))
	}
	for i := range 1000 {
		worlds = append(worlds, reAnchorWorld(rand.New(rand.NewPCG(uint64(i), 0x4ea7)), uint64(i)))
	}
	checked, changed := 0, 0
	for _, w := range worlds {
		base := w.r.Verified
		trials := [][]Proof{base}
		for i, c := range w.r.Account.Credentials {
			one := append(slices.Clone(base), c.Proof(w.r.Now))
			trials = append(trials, one)
			for _, d := range w.r.Account.Credentials[i+1:] {
				trials = append(trials, append(slices.Clone(one), d.Proof(w.r.Now)))
			}
		}
		for _, proofs := range trials {
			q := w.r
			q.Verified = proofs
			for _, outcomeOnly := range []bool{false, true} {
				memoised, direct := compiled.judge(q, outcomeOnly), compiled.judgeWith(q, outcomeOnly, nil)
				if !reflect.DeepEqual(memoised, direct) {
					t.Fatalf("%s verified=%v outcomeOnly=%t: the memoised evaluation decides %s, the one without memo %s\nmemoised %#v\ndirect   %#v",
						w.name, proofIDs(proofs), outcomeOnly, memoised.Outcome, direct.Outcome, memoised, direct)
				}
				checked++
			}
			if e := (evaluation{Request: q, gate: compiled}); e.prepare() {
				if _, changes := e.narrow(q.Verified); len(changes) > 0 {
					changed++
				}
			}
		}
	}
	if changed == 0 {
		t.Fatal("fixture: no evaluation re-anchors a credential")
	}
	t.Logf("%d evaluations, %d trials re-anchor credentials", checked, changed)
}
