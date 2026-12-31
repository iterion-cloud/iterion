package mfa

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"
)

// exactWorld is one ceremony of the exactness grid: a request with its
// policy resolved and the ticket bound to it.
type exactWorld struct {
	name string
	r    Request
	b    Binding
}

// randomTOTP draws a second factor over the values of every field the
// evaluator reads, so that two drawn rows often differ in one field only.
func randomTOTP(rng *rand.Rand, id string) Credential {
	c := Credential{ID: id, Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Transport: TransportPQ, Anchors: Anchors{}}
	if rng.IntN(3) == 0 {
		c.Class, c.Algorithm = SymmetricLegacy, SHA1
	}
	// The class and the algorithm also differ alone.
	if rng.IntN(6) == 0 {
		c.Class = SymmetricLegacy
	}
	if rng.IntN(6) == 0 {
		c.Algorithm = SHA1
	}
	if rng.IntN(3) == 0 {
		c.Transport = TransportClassical
	}
	switch rng.IntN(5) {
	case 0:
		c.Anchors = Anchors{"org:Y/github"}
	case 1:
		c.Anchors = Anchors{"org:elsewhere/github"}
	case 2:
		c.Anchors = Anchors{"org:Y/github", "org:elsewhere/github"}
	}
	if rng.IntN(8) == 0 {
		c.Version = 2
	}
	if rng.IntN(10) == 0 {
		c.Level = AAL1
	}
	if rng.IntN(10) == 0 {
		c.Unproven = true
	}
	if rng.IntN(12) == 0 {
		c.Unusable = true
	}
	if rng.IntN(12) == 0 {
		c.Method, c.Class, c.Algorithm = KindRecovery, Symmetric, HMACSHA384
	}
	return c
}

// randomWorld draws a ceremony: platform and org policies, an account of
// primaries, a mailbox and one to six second factors, the carried primary,
// a use (requirement step-up, account-security step-up, enrolment or
// sign-in), a risk debt, and the answers the ticket already verified.
func randomWorld(rng *rand.Rand, seed uint64) exactWorld {
	platform := PolicySpec{}
	if rng.IntN(2) == 0 {
		platform = allowEmailOTP(platform)
	}
	org := requireRole("org:member", []Level{AAL1, AAL2}[rng.IntN(2)])
	switch rng.IntN(5) {
	case 0:
		org.Methods = []Kind{KindEmailOTP}
	case 1:
		org.Methods = []Kind{KindTOTP}
	case 2:
		org.Methods = []Kind{KindTOTP, KindEmailOTP, KindRecovery}
	}
	if rng.IntN(4) == 0 {
		org.Algorithms, org.TOTPAlgorithms = []string{SHA512, HMACSHA384}, []string{SHA512}
	}
	if rng.IntN(5) == 0 {
		org.RequirePQTransport = ptr(true)
	}
	if rng.IntN(5) == 0 {
		org.Classes = []Class{Symmetric}
	}
	w := newOTPWorld(platform, org)
	pw := w.password
	pw.ID = "password"
	if rng.IntN(6) == 0 {
		pw.Anchors = Anchors{"org:elsewhere/github"}
	}
	links := []Credential{
		{ID: "G", Version: 1, Method: KindLink, Level: AAL1, Provider: "google", Anchors: Anchors{}},
		{ID: "L", Version: 1, Method: KindLink, Level: AAL1, Provider: "github", Anchors: Anchors{"org:elsewhere/github"}},
		{ID: "M", Version: 1, Method: KindLink, Level: AAL1, Provider: "github", Anchors: Anchors{Mail}},
		{ID: "Y", Version: 1, Method: KindLink, Level: AAL1, Provider: "github", ProviderAnchor: "org:Y/github", Anchors: Anchors{"org:Y/github"}},
	}
	var creds []Credential
	if rng.IntN(5) != 0 {
		creds = append(creds, pw)
	}
	for _, l := range links {
		if rng.IntN(2) == 0 {
			creds = append(creds, l)
		}
	}
	if len(creds) == 0 {
		creds = append(creds, pw)
	}
	if rng.IntN(2) == 0 {
		creds = append(creds, w.mailbox)
	}
	factors := 1 + rng.IntN(6)
	for i := range factors {
		creds = append(creds, randomTOTP(rng, fmt.Sprintf("T%d", i)))
	}
	f := w.member(creds...)
	f.Account.Providers = Anchors{"org:Y/github"}
	primaries := slices.DeleteFunc(slices.Clone(creds), func(c Credential) bool { return !c.Method.primary() })
	primary := primaries[rng.IntN(len(primaries))]
	use := []string{"meet", "meet", "category", "enrol", "open"}[rng.IntN(5)]
	name := fmt.Sprintf("seed=%d use=%s primary=%s", seed, use, primary.ID)
	if use == "open" {
		r := w.open(f, w.y, primary)
		r.Account.Providers = f.Account.Providers
		b := Binding{UserID: "A", Root: "lineage", Use: Open, Scope: w.y, Primary: r.Verified[0]}
		if rng.IntN(3) == 0 {
			// A sign-in that verified one answer beside its primary.
			second := creds[rng.IntN(len(creds))]
			if next, ok := b.With(second.Proof(w.now)); ok {
				b = next
			}
		}
		r.Verified = b.Verified()
		return exactWorld{name, r, b}
	}
	carried := primary.Proof(w.now.Add(-time.Minute))
	carried.AssertedTime, carried.Challenge = primary.Method == KindLink, 1
	if rng.IntN(5) == 0 {
		carried.RiskSkipped = true
	}
	scope, category, act := w.y, Category(""), Act("")
	action := Action{Operation: MeetBinding, Target: "A", Scope: w.y, Destination: w.y, Use: StepUp, Authority: "use"}
	stepUse := StepUp
	switch use {
	case "category":
		scope, act = AccountScope(), RemoveFactor
		action = Action{Operation: "remove-factor", Target: "A", Scope: scope, Destination: scope, Use: StepUp, Category: AccountSecurity, Act: act}
		category = AccountSecurity
	case "enrol":
		scope, category, stepUse = AccountScope(), AccountSecurity, Enroll
		action = Action{Operation: "enroll-totp", Target: "A", Scope: scope, Destination: scope, Use: Enroll, Category: AccountSecurity}
	}
	r := Request{AccountID: "A", Root: "lineage", Generation: 7, Use: stepUse, Scope: scope, Category: category, Act: act,
		Account: f.Account, Policy: w.policy(f, scope), RecordsArmed: true, StepUpArmed: true, Now: w.now,
		Carried: Assurance{Version: AssuranceVersion, Proofs: []Proof{carried}}, Action: action}
	if carried.RiskSkipped {
		r.Policy.OnRisk = true
	}
	b := Binding{UserID: "A", Root: "lineage", Generation: 7, Use: stepUse, Scope: scope, Category: category, Act: act, Primary: carried,
		Step: &StepBinding{Action: action.Clone(), AccessExpires: w.now.Add(time.Hour)}}
	if rng.IntN(3) == 0 {
		// A ticket that verified one answer: a fresh primary or a factor.
		answer := creds[rng.IntN(len(creds))]
		p := answer.Proof(w.now)
		p.AssertedTime = answer.Method == KindLink
		if next, ok := b.With(p); ok {
			b = next
		}
	}
	r.Verified = b.Verified()
	return exactWorld{name, r, b}
}

// twinWorlds are ceremonies whose ticket verified the factor T0 while the
// account holds its twin T1 (one profile): a candidate list that names T0
// again asks a trial naming it twice, which prepare refuses, while the
// trial with T1 may complete.
func twinWorlds() []exactWorld {
	var out []exactWorld
	seed := uint64(1 << 20)
	for _, anchors := range []Anchors{{}, {"org:Y/github"}, {Mail}} {
		for i := range 64 {
			rng := rand.New(rand.NewPCG(seed, 0x7a1))
			w := randomWorld(rng, seed)
			seed++
			twin := Credential{ID: "T0", Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Transport: TransportPQ, Anchors: anchors}
			creds := slices.DeleteFunc(slices.Clone(w.r.Account.Credentials), func(c Credential) bool { return c.ID == "T0" || c.ID == "T1" })
			if i%2 == 0 && !slices.ContainsFunc(creds, func(c Credential) bool { return c.ID == MailboxID }) {
				creds = append(creds, MailboxCredential(0))
			}
			second := twin
			second.ID = "T1"
			w.r.Account.Credentials = append(creds, twin, second)
			b := w.b
			b.Answers = nil
			if b.Step != nil {
				b.Step = &StepBinding{Action: b.Step.Action.Clone(), AccessExpires: b.Step.AccessExpires}
			} else {
				b.Password = nil
			}
			next, ok := b.With(twin.Proof(w.r.Now))
			if !ok {
				continue
			}
			w.b, w.r.Verified = next, next.Verified()
			w.name = fmt.Sprintf("twin %s anchors=%v", w.name, anchors)
			out = append(out, w)
		}
	}
	return out
}

// exactWorlds is the grid: seeded random worlds and the twin worlds,
// deterministic.
func exactWorlds(n int) []exactWorld {
	out := make([]exactWorld, n)
	for i := range out {
		rng := rand.New(rand.NewPCG(uint64(i), 0x5eed))
		out[i] = randomWorld(rng, uint64(i))
	}
	return append(out, twinWorlds()...)
}

// The production searches offer exactly what the oracle restricted to
// oracleFurther further answers offers: the gate's candidates and
// Answerable's accepted answers agree on every world of the grid, which
// mixes profiles that differ in one field, primaries a level trusts or
// not, the email OTP allowed or not, a risk debt or not, and tickets that
// already verified an answer.
func TestSearchesMatchTheOracle(t *testing.T) {
	svc := answerService(t)
	worlds := exactWorlds(3000)
	searched, offered, mismatches, twins := 0, 0, 0, 0
	for _, w := range worlds {
		got, want := offerEvaluate(w.r), oracleEvaluate(w.r, oracleFurther)
		if slices.ContainsFunc(w.b.Verified(), func(p Proof) bool { return p.FactorID == "T0" }) && slices.Contains(want.Candidates, "T0") &&
			slices.ContainsFunc(w.r.Account.Credentials, func(c Credential) bool { return c.ID == "T1" }) {
			twins++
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
		if asks {
			searched++
		}
		if len(ids) > 0 {
			offered++
		}
		if mismatches > 20 {
			t.Fatal("too many mismatches")
		}
	}
	// The grid exercises the searches: most worlds ask, and many offer.
	if searched < len(worlds)/3 || offered < len(worlds)/4 {
		t.Fatalf("grid too weak: %d of %d worlds ask, %d offer", searched, len(worlds), offered)
	}
	// Some worlds ask again the factor the ticket verified, beside its twin.
	if twins == 0 {
		t.Fatal("grid too weak: no world lists a verified factor again beside its twin")
	}
	t.Logf("%d worlds, %d ask, %d offer an answer, %d list a verified factor again beside its twin", len(worlds), searched, offered, twins)
}

// Once the ticket verified an answer, a factor that completes beside it on
// its own (an enrolment, where no binding applies) is offered: the
// enrolment authority of an account whose TOTP T1 carries its org's
// provider anchor, and T2 none. The first ticket asks the password or T2;
// beside the verified password the continuation asks T2 too.
func TestContinuationOffersAFactorThatCompletesAlone(t *testing.T) {
	const anchor = "org:X/github"
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	g := Credential{ID: "G", Version: 1, Method: KindLink, Level: AAL1, Provider: "github", ProviderAnchor: anchor, Anchors: Anchors{anchor}}
	pw := Credential{ID: "password", Version: 1, Method: KindPassword, Level: AAL1, Anchors: Anchors{}}
	tainted := Credential{ID: "T1", Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Transport: TransportPQ, Anchors: Anchors{anchor}}
	clean := tainted
	clean.ID, clean.Anchors = "T2", Anchors{}
	carried := g.Proof(now.Add(-time.Minute))
	carried.AssertedTime, carried.Opening, carried.Challenge = true, true, 1
	action := Action{Operation: "enroll-totp", Target: "A", Scope: AccountScope(), Destination: AccountScope(), Use: Enroll, Category: AccountSecurity}
	r := Request{AccountID: "A", Root: "lineage", Generation: 7, Scope: AccountScope(), Use: Enroll, Category: AccountSecurity,
		Now: now, RecordsArmed: true, StepUpArmed: true, Account: Account{Credentials: []Credential{pw, g, tainted, clean}, Providers: Anchors{anchor}},
		Action: action, Carried: Assurance{Version: AssuranceVersion, Proofs: []Proof{carried}}}
	b := Binding{UserID: "A", Root: "lineage", Generation: 7, Use: Enroll, Scope: AccountScope(), Category: AccountSecurity, Primary: carried,
		Step: &StepBinding{Action: action.Clone(), AccessExpires: now.Add(time.Hour)}}
	svc := answerService(t)
	if ids, _ := svc.Answerable(b, r); !slices.Equal(ids, []string{"T2", "password"}) {
		t.Fatalf("first ticket accepts %v, want T2 and the password", ids)
	}
	next, ok := b.With(pw.Proof(now))
	if !ok {
		t.Fatal("no continuation carries the password")
	}
	q := r
	q.Verified = append(next.Verified(), clean.Proof(now))
	if d := Evaluate(q); !completes(q, d) {
		t.Fatalf("fixture: the password then T2 evaluates %s, want a met authority", d.Outcome)
	}
	q.Verified = next.Verified()
	if d := offerEvaluate(q); !slices.Contains(d.Candidates, "T2") {
		t.Fatalf("beside the verified password the gate asks %s %v, want T2 among them", d.Outcome, d.Candidates)
	}
	if ids, _ := svc.Answerable(next, r); !slices.Contains(ids, "T2") {
		t.Fatalf("the continuation accepts %v, want T2 among them", ids)
	}
}

// An evaluation for its outcome alone (the search's trials, the public
// Evaluate of an interactive step-up) decides what the full evaluation
// decides: the same outcome, verdict, changes and consumption, only
// without the candidates of a decision that asks. Checked on every world
// of the grid beside its verified proofs, one more answer and two more.
func TestOutcomeOnlyEvaluationKeepsTheDecision(t *testing.T) {
	checked, asking := 0, 0
	for _, w := range exactWorlds(3000) {
		base := w.b.Verified()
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
			full, alone := compiled.decision(q), compiled.judge(q, true)
			if full.Outcome == asked(q.Use) {
				asking++
			}
			full.Candidates, alone.Candidates = nil, nil
			if !reflect.DeepEqual(full, alone) {
				t.Fatalf("%s verified=%v: the outcome-only evaluation decides %s, the full one %s", w.name, proofIDs(proofs), alone.Outcome, full.Outcome)
			}
			checked++
		}
	}
	if asking == 0 || asking == checked {
		t.Fatalf("fixture: %d of %d evaluations ask", asking, checked)
	}
	t.Logf("%d evaluations, %d ask", checked, asking)
}
