package mfa

import (
	"fmt"
	"testing"
	"time"
)

// errSearchBudget stops a search that exceeds its test budget, so a
// regression fails fast instead of hanging the package.
type errSearchBudget struct{ limit int }

// evaluations runs f and returns the number of evaluations it prepared; it
// fails the test as soon as f exceeds limit.
func evaluations(t *testing.T, limit int, f func()) (n int) {
	t.Helper()
	restore := CountEvaluationsForTest(func() {
		if n++; n > limit {
			panic(errSearchBudget{limit})
		}
	})
	defer func() {
		restore()
		if v := recover(); v != nil {
			if _, ok := v.(errSearchBudget); !ok {
				panic(v)
			}
			t.Fatalf("the search exceeds its budget of %d evaluations", limit)
		}
	}()
	f()
	return n
}

// totpProfiles are TOTP rows that differ in a field the evaluator reads.
func totpProfiles(base Credential) []Credential {
	var out []Credential
	for _, alg := range []struct {
		name  string
		class Class
	}{{SHA512, Symmetric}, {SHA1, SymmetricLegacy}} {
		for _, transport := range []Transport{TransportPQ, TransportClassical, TransportUnknown} {
			c := base
			c.Algorithm, c.Class, c.Transport = alg.name, alg.class, transport
			out = append(out, c)
		}
	}
	return out
}

// manyTOTPs returns n TOTPs named T00..; spread cycles them over the
// profiles of totpProfiles.
func manyTOTPs(base Credential, n int, spread bool) []Credential {
	profiles := []Credential{base}
	if spread {
		profiles = totpProfiles(base)
	}
	out := make([]Credential, n)
	for i := range out {
		out[i] = profiles[i%len(profiles)]
		out[i].ID = fmt.Sprintf("T%02d", i)
	}
	return out
}

// costWorld is a requirement step-up (MeetBinding) at org Y for an account
// holding n TOTPs: otp makes Y accept the email OTP alone (the TOTPs never
// count there), untrusted carries a link Y does not trust instead of the
// password.
func costWorld(n int, spread, otp, untrusted bool) (Request, Binding) {
	org := requireRole("org:member", AAL2)
	platform := PolicySpec{}
	if otp {
		org = requireRole("org:member", AAL1)
		org.Methods = []Kind{KindEmailOTP}
		platform = allowEmailOTP(platform)
	}
	w := newOTPWorld(platform, org)
	pw := w.password
	pw.ID = "password"
	creds := []Credential{pw}
	carriedCred := pw
	if untrusted {
		l := Credential{ID: "L", Version: 1, Method: KindLink, Level: AAL1, Provider: "github", Anchors: Anchors{"org:elsewhere/github"}}
		creds = append(creds, l)
		carriedCred = l
	}
	creds = append(creds, manyTOTPs(w.totp, n, spread)...)
	if otp {
		creds = append(creds, w.mailbox)
	}
	f := w.member(creds...)
	carried := carriedCred.Proof(w.now.Add(-time.Minute))
	carried.AssertedTime, carried.Challenge = carriedCred.Method == KindLink, 1
	r := Request{AccountID: "A", Root: "lineage", Use: StepUp, Scope: w.y, Account: f.Account, Policy: w.policy(f, w.y),
		RecordsArmed: true, StepUpArmed: true, Now: w.now, Carried: Assurance{Version: AssuranceVersion, Proofs: []Proof{carried}},
		Action: Action{Operation: MeetBinding, Target: "A", Scope: w.y, Destination: w.y, Use: StepUp, Authority: "use"}}
	b := Binding{UserID: "A", Root: "lineage", Use: StepUp, Scope: w.y, Primary: carried,
		Step: &StepBinding{Action: r.Action.Clone(), AccessExpires: w.now.Add(time.Hour)}}
	return r, b
}

// enrolCostWorld is the enrolment authority of an account whose n TOTPs
// carry its org's provider anchor beside an untainted password: no TOTP
// counts at the account level without a fresh password beside it.
func enrolCostWorld(n int, spread bool) (Request, Binding) {
	const anchor = "org:X/github"
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	g := Credential{ID: "G", Version: 1, Method: KindLink, Level: AAL1, Provider: "github", ProviderAnchor: anchor, Anchors: Anchors{anchor}}
	pw := Credential{ID: "password", Version: 1, Method: KindPassword, Level: AAL1, Anchors: Anchors{}}
	carried := g.Proof(now.Add(-time.Minute))
	carried.AssertedTime, carried.Opening, carried.Challenge = true, true, 1
	base := Credential{Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Transport: TransportPQ, Anchors: Anchors{anchor}}
	creds := append([]Credential{pw, g}, manyTOTPs(base, n, spread)...)
	action := Action{Operation: "enroll-totp", Target: "A", Scope: AccountScope(), Destination: AccountScope(), Use: Enroll, Category: AccountSecurity}
	r := Request{AccountID: "A", Root: "lineage", Generation: 7, Scope: AccountScope(), Use: Enroll, Category: AccountSecurity,
		Now: now, RecordsArmed: true, StepUpArmed: true, Account: Account{Credentials: creds, Providers: Anchors{anchor}},
		Action: action, Carried: Assurance{Version: AssuranceVersion, Proofs: []Proof{carried}}}
	b := Binding{UserID: "A", Root: "lineage", Generation: 7, Use: Enroll, Scope: AccountScope(), Category: AccountSecurity, Primary: carried,
		Step: &StepBinding{Action: action.Clone(), AccessExpires: now.Add(time.Hour)}}
	return r, b
}

type costCase struct {
	name string
	make func(n int) (Request, Binding)
}

func costCases() []costCase {
	var cases []costCase
	for _, spread := range []bool{false, true} {
		for _, w := range []struct {
			name           string
			otp, untrusted bool
		}{{"Dormant", false, true}, {"OTPOnlyPassword", true, false}, {"OTPOnlyUntrustedLink", true, true}} {
			cases = append(cases, costCase{fmt.Sprintf("%s/spread=%t", w.name, spread), func(n int) (Request, Binding) {
				return costWorld(n, spread, w.otp, w.untrusted)
			}})
		}
		cases = append(cases, costCase{fmt.Sprintf("Enrol/spread=%t", spread), func(n int) (Request, Binding) {
			return enrolCostWorld(n, spread)
		}})
	}
	return cases
}

// searchBudget is the evaluation budget of one gate search or one
// Answerable call over n held factors of a few profiles: linear in n, where
// a search over every subset costs 2^n and one over every set of a bounded
// size n^k.
func searchBudget(n int) int { return 100 * n }

// The offer search of the gate and Answerable's continuation search cost a
// number of evaluations linear in the number of held factors of a few
// profiles: the server runs Answerable's for every request refused with
// step_up_required.
func TestOfferSearchCostIsPolynomial(t *testing.T) {
	svc := answerService(t)
	for _, tc := range costCases() {
		t.Run(tc.name, func(t *testing.T) {
			var gate, answer [2]int
			for i, n := range []int{10, 20} {
				r, b := tc.make(n)
				var d Decision
				gate[i] = evaluations(t, searchBudget(n), func() { d = offerEvaluate(r) })
				if d.Outcome != StepUpRequired || len(d.Candidates) == 0 {
					t.Fatalf("fixture n=%d: %s %v, want a step-up with offers", n, d.Outcome, d.Candidates)
				}
				var ids []string
				answer[i] = evaluations(t, searchBudget(n), func() { ids, _ = svc.Answerable(b, r) })
				if len(ids) == 0 {
					t.Fatalf("fixture n=%d: Answerable offers nothing (gate offers %v)", n, d.Candidates)
				}
				t.Logf("n=%d: Evaluate %d evaluations -> %v; Answerable %d evaluations -> %v", n, gate[i], d.Candidates, answer[i], ids)
			}
			// Doubling the factors at most doubles a linear cost.
			if gate[1] > 2*gate[0] || answer[1] > 2*answer[0] {
				t.Fatalf("cost grows faster than linearly: Evaluate %d -> %d, Answerable %d -> %d", gate[0], gate[1], answer[0], answer[1])
			}
		})
	}
}

// profileTOTPs returns p TOTPs of p distinct profiles: they differ in their
// enrolment transport, their algorithm and class, their anchors (base and
// one of variants) and, past the first half, a hold (an award) that names
// them. awards lists those holds.
func profileTOTPs(p int, base Anchors, variants []Anchors, now time.Time) (creds []Credential, awards []Award) {
	algs := []struct {
		name  string
		class Class
	}{{SHA512, Symmetric}, {SHA1, SymmetricLegacy}}
	transports := []Transport{TransportPQ, TransportClassical, TransportUnknown}
	half := len(algs) * len(transports) * len(variants)
	for i := range p {
		alg, transport := algs[(i/len(transports))%len(algs)], transports[i%len(transports)]
		anchors := Union(base, variants[(i/(len(algs)*len(transports)))%len(variants)])
		c := Credential{ID: fmt.Sprintf("T%02d", i), Version: 1, Method: KindTOTP, Level: AAL2, Class: alg.class, Algorithm: alg.name, Transport: transport, Anchors: anchors}
		creds = append(creds, c)
		if i >= half {
			awards = append(awards, Award{Field: "totp_algorithms", Setter: "org:Y", At: "org:Y", ID: c.ID, Version: 1, Minimum: AAL2, Until: now.Add(time.Duration(i) * time.Hour)})
		}
	}
	return creds, awards
}

// resolved runs the production policy resolution, armed, past the grace
// period.
func resolved(snap Snapshot, f Facts, dest Scope, cat Category, now time.Time) Policy {
	var line Timeline
	start := now.Add(-30 * 24 * time.Hour)
	snap.ResolveFor(&line, f, dest, cat, start, start.Add(-time.Hour))
	p, _ := snap.ResolveFor(&line, f, dest, cat, now, start.Add(-time.Hour))
	return p
}

var memberRule = func(role string) map[string]RoleRule {
	return map[string]RoleRule{role: {Required: ptr(true), Minimum: AAL2}}
}

// teamCostWorld is the requirement step-up (MeetBinding) at team TY under
// on_risk: the platform, org Y and team TY each require aal2 of the
// account (three binding requirements); its session opened through a link
// TY does not trust (a fresh primary is owed) and skipped its held factor
// (a risk debt). The account holds the password and p TOTPs of p profiles,
// none of which completes without a fresh primary: the gate's search walks
// every set of factors it may explore.
func teamCostWorld(t *testing.T, p int) (Request, Binding) {
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	y, ty := ScopeForOrg("Y"), ScopeForTeam("Y", "TY")
	snap := Snapshot{Current: map[string]Revision{
		"platform":     {Key: "platform", Scope: PlatformScope(), Policy: PolicySpec{Mode: "on_risk", Roles: memberRule("team:member")}},
		y.PolicyKey():  {Key: y.PolicyKey(), Scope: y, Policy: PolicySpec{Roles: memberRule("org:member")}},
		ty.PolicyKey(): {Key: ty.PolicyKey(), Scope: ty, Policy: PolicySpec{Roles: memberRule("team:member")}},
	}}
	l := Credential{ID: "L", Version: 1, Method: KindLink, Level: AAL1, Provider: "github", Anchors: Anchors{"org:elsewhere/github"}}
	pw := Credential{ID: "password", Version: 1, Method: KindPassword, Level: AAL1, Anchors: Anchors{}}
	totps, awards := profileTOTPs(p, Anchors{}, []Anchors{{}, {"org:Y/github"}}, now)
	f := Facts{Account: Account{Credentials: append([]Credential{l, pw}, totps...), Providers: Anchors{"org:Y/github", "org:Y/gitlab"}},
		Memberships: []Membership{{ty, "team:member"}, {y, "org:member"}}}
	policy := resolved(snap, f, ty, "", now)
	if len(policy.Binding) < 3 || !policy.OnRisk {
		t.Fatalf("fixture: %d binding requirements (on_risk %t), want three under on_risk: %+v", len(policy.Binding), policy.OnRisk, policy.Binding)
	}
	policy.awards = append(policy.awards, awards...)
	carried := l.Proof(now.Add(-time.Minute))
	carried.AssertedTime, carried.Challenge, carried.Opening, carried.RiskSkipped = true, 1, true, true
	action := Action{Operation: MeetBinding, Target: "A", Scope: ty, Destination: ty, Use: StepUp, Authority: "use"}
	r := Request{AccountID: "A", Root: "lineage", Use: StepUp, Scope: ty, Account: f.Account, Policy: policy,
		RecordsArmed: true, StepUpArmed: true, Now: now, Carried: Assurance{Version: AssuranceVersion, Proofs: []Proof{carried}}, Action: action}
	b := Binding{UserID: "A", Root: "lineage", Use: StepUp, Scope: ty, Primary: carried, Step: &StepBinding{Action: action.Clone(), AccessExpires: now.Add(time.Hour)}}
	return r, b
}

// accountCostWorld is an account-level ceremony under on_risk, the TOTP
// enrolment authority (enrol) or the remove-factor category step-up, for
// a member of three teams that each require aal2 (three requirements the
// account level imports). The account signed in through its SSO link and
// skipped its held factor (a risk debt); its p TOTPs of p profiles all
// carry the SSO provider's anchor, beside an untainted password.
func accountCostWorld(t *testing.T, p int, enrol bool) (Request, Binding) {
	const anchor = "org:X/github"
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	y := ScopeForOrg("Y")
	current := map[string]Revision{
		"platform":    {Key: "platform", Scope: PlatformScope(), Policy: PolicySpec{Mode: "on_risk"}},
		y.PolicyKey(): {Key: y.PolicyKey(), Scope: y, Policy: PolicySpec{}},
	}
	var memberships []Membership
	for i := range 3 {
		team := ScopeForTeam("Y", fmt.Sprintf("TY%d", i))
		current[team.PolicyKey()] = Revision{Key: team.PolicyKey(), Scope: team, Policy: PolicySpec{Roles: memberRule("team:member")}}
		memberships = append(memberships, Membership{team, "team:member"})
	}
	g := Credential{ID: "G", Version: 1, Method: KindLink, Level: AAL1, Provider: "github", ProviderAnchor: anchor, Anchors: Anchors{anchor}}
	pw := Credential{ID: "password", Version: 1, Method: KindPassword, Level: AAL1, Anchors: Anchors{}}
	totps, awards := profileTOTPs(p, Anchors{anchor}, []Anchors{{}, {"org:Z/github"}}, now)
	f := Facts{Account: Account{Credentials: append([]Credential{pw, g}, totps...), Providers: Anchors{anchor}}, Memberships: memberships}
	policy := resolved(Snapshot{Current: current}, f, AccountScope(), AccountSecurity, now)
	if len(policy.Binding) < 3 || !policy.OnRisk {
		t.Fatalf("fixture: %d binding requirements (on_risk %t), want three under on_risk: %+v", len(policy.Binding), policy.OnRisk, policy.Binding)
	}
	policy.awards = append(policy.awards, awards...)
	carried := g.Proof(now.Add(-time.Minute))
	carried.AssertedTime, carried.Opening, carried.Challenge, carried.RiskSkipped = true, true, 1, true
	use, act := Enroll, Act("")
	action := Action{Operation: "enroll-totp", Target: "A", Scope: AccountScope(), Destination: AccountScope(), Use: Enroll, Category: AccountSecurity}
	if !enrol {
		use, act = StepUp, RemoveFactor
		action = Action{Operation: "remove-factor", Target: "A", Scope: AccountScope(), Destination: AccountScope(), Use: StepUp, Category: AccountSecurity, Act: act}
	}
	r := Request{AccountID: "A", Root: "lineage", Generation: 7, Scope: AccountScope(), Use: use, Category: AccountSecurity, Act: act,
		Now: now, RecordsArmed: true, StepUpArmed: true, Account: f.Account, Policy: policy,
		Action: action, Carried: Assurance{Version: AssuranceVersion, Proofs: []Proof{carried}}}
	b := Binding{UserID: "A", Root: "lineage", Generation: 7, Use: use, Scope: AccountScope(), Category: AccountSecurity, Act: act, Primary: carried,
		Step: &StepBinding{Action: action.Clone(), AccessExpires: now.Add(time.Hour)}}
	return r, b
}

// otpRiskCostWorld is the requirement step-up at org Y, which only the
// email OTP meets, for a session opened by the password under on_risk that
// skipped its held factor (a risk debt): each of the p TOTPs of p profiles
// is a first answer whose continuation asks the mailbox, so Answerable
// searches a continuation per profile.
func otpRiskCostWorld(t *testing.T, p int) (Request, Binding) {
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	y := ScopeForOrg("Y")
	org := requireRole("org:member", AAL1)
	org.Methods = []Kind{KindEmailOTP}
	platform := allowEmailOTP(PolicySpec{Mode: "on_risk"})
	snap := Snapshot{Current: map[string]Revision{
		"platform":    {Key: "platform", Scope: PlatformScope(), Policy: platform},
		y.PolicyKey(): {Key: y.PolicyKey(), Scope: y, Policy: org},
	}}
	pw := Credential{ID: "password", Version: 1, Method: KindPassword, Level: AAL1, Anchors: Anchors{}}
	totps, awards := profileTOTPs(p, Anchors{}, []Anchors{{}, {"org:Y/github"}}, now)
	creds := append(append([]Credential{pw}, totps...), MailboxCredential(0))
	f := Facts{Account: Account{Credentials: creds, Providers: Anchors{"org:Y/github"}}, Memberships: []Membership{{y, "org:member"}}}
	policy := resolved(snap, f, y, "", now)
	if len(policy.Binding) == 0 || !policy.OnRisk {
		t.Fatalf("fixture: %d binding requirements (on_risk %t)", len(policy.Binding), policy.OnRisk)
	}
	policy.awards = append(policy.awards, awards...)
	carried := pw.Proof(now.Add(-time.Minute))
	carried.Challenge, carried.Opening, carried.RiskSkipped = 1, true, true
	action := Action{Operation: MeetBinding, Target: "A", Scope: y, Destination: y, Use: StepUp, Authority: "use"}
	r := Request{AccountID: "A", Root: "lineage", Use: StepUp, Scope: y, Account: f.Account, Policy: policy,
		RecordsArmed: true, StepUpArmed: true, Now: now, Carried: Assurance{Version: AssuranceVersion, Proofs: []Proof{carried}}, Action: action}
	b := Binding{UserID: "A", Root: "lineage", Use: StepUp, Scope: y, Primary: carried, Step: &StepBinding{Action: action.Clone(), AccessExpires: now.Add(time.Hour)}}
	return r, b
}

// signInCostWorld is a sign-in at team TY, where the platform, org Y and
// team TY each require aal2, through a personal link Y does not trust;
// each of the p TOTPs of p profiles carries one of Y's provider anchors,
// so none re-anchors the link: Rule 11 asks a held factor, then the
// landing asks the password beside it.
func signInCostWorld(t *testing.T, p int) (Request, Binding) {
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	y, ty := ScopeForOrg("Y"), ScopeForTeam("Y", "TY")
	snap := Snapshot{Current: map[string]Revision{
		"platform":     {Key: "platform", Scope: PlatformScope(), Policy: PolicySpec{Roles: memberRule("team:member")}},
		y.PolicyKey():  {Key: y.PolicyKey(), Scope: y, Policy: PolicySpec{Roles: memberRule("org:member")}},
		ty.PolicyKey(): {Key: ty.PolicyKey(), Scope: ty, Policy: PolicySpec{Roles: memberRule("team:member")}},
	}}
	e := Credential{ID: "E", Version: 1, Method: KindLink, Level: AAL1, Provider: "github", Anchors: Anchors{"org:elsewhere/github"}}
	pw := Credential{ID: "password", Version: 1, Method: KindPassword, Level: AAL1, Anchors: Anchors{}}
	totps, awards := profileTOTPs(p, Anchors{}, []Anchors{{"org:Y/github"}, {"org:Y/gitlab"}}, now)
	f := Facts{Account: Account{Credentials: append([]Credential{e, pw}, totps...), Providers: Anchors{"org:Y/github", "org:Y/gitlab"}},
		Memberships: []Membership{{ty, "team:member"}, {y, "org:member"}}}
	policy := resolved(snap, f, ty, "", now)
	if len(policy.Binding) < 3 {
		t.Fatalf("fixture: %d binding requirements, want three: %+v", len(policy.Binding), policy.Binding)
	}
	policy.awards = append(policy.awards, awards...)
	proof := e.Proof(now)
	proof.AssertedTime = true
	r := Request{AccountID: "A", Root: "lineage", Use: Open, Scope: ty, Account: f.Account, Policy: policy, RecordsArmed: true, Now: now, Verified: []Proof{proof}}
	return r, Binding{UserID: "A", Root: "lineage", Use: Open, Scope: ty, Primary: proof}
}

// accountSignInCostWorld is a sign-in at the account level through the
// account's SSO link, for a member of three teams that each require aal2,
// as the platform does (four requirements the account level imports). The
// platform accepts SHA-512 TOTPs only, and holds (awards) keep each SHA-1
// TOTP counting; every TOTP carries the SSO provider's anchor, so the
// account trust judges it. Rule 11 asks a held factor, and the landing then
// pairs each primary with each TOTP at the account level.
func accountSignInCostWorld(t *testing.T, p int) (Request, Binding) {
	const anchor = "org:X/github"
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	current := map[string]Revision{
		"platform": {Key: "platform", Scope: PlatformScope(), Policy: PolicySpec{Roles: memberRule("team:member"), TOTPAlgorithms: []string{SHA512}}},
	}
	var memberships []Membership
	for i := range 3 {
		team := ScopeForTeam("Y", fmt.Sprintf("TY%d", i))
		current[team.PolicyKey()] = Revision{Key: team.PolicyKey(), Scope: team, Policy: PolicySpec{Roles: memberRule("team:member")}}
		memberships = append(memberships, Membership{team, "team:member"})
	}
	g := Credential{ID: "G", Version: 1, Method: KindLink, Level: AAL1, Provider: "github", ProviderAnchor: anchor, Anchors: Anchors{anchor}}
	pw := Credential{ID: "password", Version: 1, Method: KindPassword, Level: AAL1, Anchors: Anchors{}}
	totps, _ := profileTOTPs(p, Anchors{anchor}, []Anchors{{}, {"org:Z/github"}}, now)
	f := Facts{Account: Account{Credentials: append([]Credential{pw, g}, totps...), Providers: Anchors{anchor}}, Memberships: memberships}
	policy := resolved(Snapshot{Current: current}, f, AccountScope(), "", now)
	if len(policy.Binding) < 4 {
		t.Fatalf("fixture: %d binding requirements, want four: %+v", len(policy.Binding), policy.Binding)
	}
	for i, c := range totps {
		if c.Algorithm == SHA1 {
			policy.awards = append(policy.awards, Award{Field: "totp_algorithms", Setter: "platform", At: "platform", ID: c.ID, Version: c.Version, Minimum: AAL2, Until: now.Add(time.Duration(i+1) * time.Hour)})
		}
	}
	proof := g.Proof(now)
	proof.AssertedTime = true
	r := Request{AccountID: "A", Root: "lineage", Use: Open, Scope: AccountScope(), Account: f.Account, Policy: policy, RecordsArmed: true, Now: now, Verified: []Proof{proof}}
	return r, Binding{UserID: "A", Root: "lineage", Use: Open, Scope: AccountScope(), Primary: proof}
}

// cubicBudget is the evaluation budget of one search over p distinct
// profiles: the sets of at most MaxFurtherAnswers further answers number
// O(p^3), where a search whose depth grows with the requirements costs an
// exponential in p.
func cubicBudget(p int) int { return p * p * p / 2 }

// quadraticBudget is the budget of Answerable at a sign-in whose answers
// each complete one continuation later: a continuation stops at the first
// answer it accepts, so each first answer costs O(p), where a continuation
// that lists every answer walks O(p^2) sets beyond it.
func quadraticBudget(p int) int { return p * p }

// The offer searches cost O(p^3) evaluations in the number p of distinct
// credential profiles, whatever the number of binding requirements, risk
// debts or authorities: at a requirement step-up, a category step-up, an
// enrolment and a sign-in, each with three binding requirements and
// on_risk debts where they apply, the gate's Evaluate and Answerable stay
// within a cubic budget, and doubling the profiles from 12 to 24 costs at
// most (24/12)^3 times more, with the slack a cubic's lower terms need
// (C(p,3) alone grows 9.2 times). A sign-in whose answers complete one
// continuation later stays within a quadratic budget.
func TestOfferSearchCostIsCubicInProfiles(t *testing.T) {
	svc := answerService(t)
	for _, tc := range []struct {
		name   string
		make   func(t *testing.T, p int) (Request, Binding)
		ask    Outcome
		budget func(int) int
	}{
		{"MeetBinding/team", teamCostWorld, StepUpRequired, cubicBudget},
		{"Category/account", func(t *testing.T, p int) (Request, Binding) { return accountCostWorld(t, p, false) }, StepUpRequired, cubicBudget},
		{"Enrol/account", func(t *testing.T, p int) (Request, Binding) { return accountCostWorld(t, p, true) }, StepUpRequired, cubicBudget},
		{"MeetBinding/otp-risk", otpRiskCostWorld, StepUpRequired, cubicBudget},
		{"SignIn/team", signInCostWorld, ChallengeRequired, quadraticBudget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gate, answer [2]int
			for i, p := range []int{12, 24} {
				r, b := tc.make(t, p)
				ps := newProfiles(r, b.Primary.FactorID)
				distinct := map[string]bool{}
				for _, c := range r.Account.Credentials {
					if c.Method == KindTOTP {
						distinct[ps.byID[c.ID]] = true
					}
				}
				if len(distinct) != p {
					t.Fatalf("fixture p=%d: %d distinct TOTP profiles", p, len(distinct))
				}
				var d Decision
				gate[i] = evaluations(t, tc.budget(p), func() { d = offerEvaluate(r) })
				if d.Outcome != tc.ask {
					t.Fatalf("fixture p=%d: %s %v, want %s", p, d.Outcome, d.Candidates, tc.ask)
				}
				var ids []string
				answer[i] = evaluations(t, tc.budget(p), func() { ids, _ = svc.Answerable(b, r) })
				if len(ids) == 0 {
					t.Fatalf("fixture p=%d: Answerable accepts nothing (gate asks %v)", p, d.Candidates)
				}
				t.Logf("p=%d: Evaluate %d evaluations -> %v; Answerable %d evaluations -> %d accepted", p, gate[i], d.Candidates, answer[i], len(ids))
			}
			const slack = 1.2
			if float64(gate[1]) > 8*slack*float64(max(gate[0], 1)) || float64(answer[1]) > 8*slack*float64(max(answer[0], 1)) {
				t.Fatalf("cost grows faster than cubically from 12 to 24 profiles: Evaluate %d -> %d, Answerable %d -> %d", gate[0], gate[1], answer[0], answer[1])
			}
		})
	}
}

// visits runs f and returns the number of credentials and holds the walks
// of its evaluations and searches visit.
func visits(f func()) (n int) {
	visitHook = func(k int) { n += k }
	defer func() { visitHook = nil }()
	f()
	return n
}

// copies returns r with k copies of each TOTP: a copy has its original's
// profile (every field, and the holds naming it), so the account grows
// while its distinct profiles stay.
func copies(r Request, k int) Request {
	var creds []Credential
	var awards []Award
	for _, c := range r.Account.Credentials {
		creds = append(creds, c)
		if c.Method != KindTOTP {
			continue
		}
		for j := 1; j < k; j++ {
			d := c.Clone()
			d.ID = fmt.Sprintf("%s_%02d", c.ID, j)
			creds = append(creds, d)
			for _, a := range r.Policy.awards {
				if a.ID == c.ID {
					a.ID = d.ID
					awards = append(awards, a)
				}
			}
		}
	}
	r.Account.Credentials = creds
	r.Policy.awards = append(cloneAwards(r.Policy.awards), awards...)
	return r
}

// mixedCopies returns r with kt copies of each TOTP (copies) and kl copies
// of each link: a copy has its original's profile, so the account's
// primaries and second factors both grow while its distinct profiles stay.
func mixedCopies(r Request, kt, kl int) Request {
	r = copies(r, kt)
	var creds []Credential
	for _, c := range r.Account.Credentials {
		creds = append(creds, c)
		if c.Method != KindLink {
			continue
		}
		for j := 1; j < kl; j++ {
			d := c.Clone()
			d.ID = fmt.Sprintf("%s_link%02d", c.ID, j)
			creds = append(creds, d)
		}
	}
	r.Account.Credentials = creds
	return r
}

// The public Evaluate runs one evaluation and names no candidate on an
// interactive step-up or enrolment that asks: only Answerable's search
// reads the candidates, and a caller that reads the outcome (a refused
// action, the step-up issue, the commit, the mailed code's send) pays no
// search. The search on the same request runs many.
func TestEvaluateRunsNoOfferSearch(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func(t *testing.T, p int) (Request, Binding)
	}{
		{"MeetBinding/team", teamCostWorld},
		{"Category/account", func(t *testing.T, p int) (Request, Binding) { return accountCostWorld(t, p, false) }},
		{"Enrol/account", func(t *testing.T, p int) (Request, Binding) { return accountCostWorld(t, p, true) }},
		{"MeetBinding/otp-risk", otpRiskCostWorld},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := tc.make(t, 12)
			var d Decision
			evaluations(t, 1, func() { d = Evaluate(r) })
			if d.Outcome != StepUpRequired || d.Candidates != nil {
				t.Fatalf("Evaluate answers %s %v, want step_up_required with no candidate", d.Outcome, d.Candidates)
			}
			if n := evaluations(t, cubicBudget(12), func() { offerEvaluate(r) }); n < 2 {
				t.Fatalf("fixture: the offer search runs %d evaluation", n)
			}
		})
	}
}

// The work of the offer searches is linear in the number of credentials at
// a fixed number of distinct profiles: copying each TOTP (and, in the
// mixed worlds, each link: primaries beside second factors) 8 and 32 times
// leaves the sets the searches explore (their evaluations) about as they
// are, and multiplies the credentials each evaluation visits by the size
// of the account at most, with slack for the evaluations copies add; an
// evaluation that walks the account once per pair or per counted proof
// visits it a quadratic number of times. A mixed world also holds as many
// links as TOTPs, 7 of each, within the default cap. At each size an
// evaluation visits at most perEvaluation credentials or holds per
// credential of the account: a step-up search judges each set for its
// outcome alone, and walks the account a bounded number of times; a
// sign-in's evaluation also pairs each primary profile with each second
// profile, at each requirement, after walking the account to group its
// credentials by profile, and each call of the held predicate is a visit.
// The test pins the visits the instrumented walks report (visited;
// TestEveryCredentialWalkReportsItsVisits), not wall-clock time. Each bound
// sits just above its size's ratio: a reported walk of the account
// repeated per credential adds n visits per evaluation and credential,
// which the bounds refuse; one repeated once per
// search adds about n/evaluations, which crosses the bounds of the larger
// sizes; one repeated once per evaluation adds one, which crosses the
// bound of the smallest size.
func TestOfferSearchWorkIsLinearInCredentials(t *testing.T) {
	svc := answerService(t)
	type shape struct {
		p, totps, links int
		perEvaluation   float64
	}
	sizes := func(bounds ...float64) []shape {
		return []shape{{12, 1, 1, bounds[0]}, {12, 8, 1, bounds[1]}, {12, 32, 1, bounds[2]}}
	}
	mixed := func(bounds ...float64) []shape {
		return []shape{{7, 1, 7, bounds[0]}, {12, 1, 1, bounds[1]}, {12, 8, 8, bounds[2]}, {12, 32, 32, bounds[3]}}
	}
	for _, tc := range []struct {
		name   string
		make   func(t *testing.T, p int) (Request, Binding)
		budget func(int) int
		shapes []shape
	}{
		{"SignIn/team", signInCostWorld, quadraticBudget, sizes(27, 15.5, 14)},
		{"SignIn/account", accountSignInCostWorld, quadraticBudget, sizes(33, 21.5, 20.2)},
		{"SignIn/team/mixed", signInCostWorld, quadraticBudget, mixed(22.5, 27, 15.5, 14.2)},
		{"SignIn/account/mixed", accountSignInCostWorld, quadraticBudget, mixed(28, 33, 21.5, 20.2)},
		{"MeetBinding/team", teamCostWorld, cubicBudget, sizes(10, 7.5, 7.2)},
		{"Category/account", func(t *testing.T, p int) (Request, Binding) { return accountCostWorld(t, p, false) }, cubicBudget, sizes(9.5, 7.5, 7)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var work, size []int
			for _, sh := range tc.shapes {
				r, b := tc.make(t, sh.p)
				r = mixedCopies(r, sh.totps, sh.links)
				n := len(r.Account.Credentials)
				var ids []string
				var evals int
				w := visits(func() { evals = evaluations(t, tc.budget(sh.p), func() { ids, _ = svc.Answerable(b, r) }) })
				if len(ids) == 0 {
					t.Fatalf("fixture n=%d: Answerable accepts nothing", n)
				}
				t.Logf("n=%d: Answerable %d evaluations, %d visits, %.2f per evaluation and credential", n, evals, w, float64(w)/float64(evals*n))
				if limit := sh.perEvaluation * float64(n*evals); float64(w) > limit {
					t.Fatalf("n=%d: Answerable visits %d credentials or holds in %d evaluations, beyond %.0f", n, w, evals, limit)
				}
				if sh.p == 12 {
					work, size = append(work, w), append(size, n)
				}
			}
			const slack = 1.5
			for i := 1; i < len(work); i++ {
				if float64(work[i]) > slack*float64(size[i])/float64(size[i-1])*float64(work[i-1]) {
					t.Fatalf("work grows faster than the account: %d credentials -> %d, %d visits -> %d", size[i-1], size[i], work[i-1], work[i])
				}
			}
		})
	}
}

// The account's own readings and transitions, and the policy's readings of
// one account, walk it a bounded number of times: at 1, 8 and 32 copies of
// each TOTP and link of a sign-in world, beside a recovery batch and the
// mailbox, each visits at most perCredential times the account's size and
// grows with it at most linearly (slack as above). heldSecond, which a
// recovery proof asks of a requirement, is measured through a fresh
// evaluation each time (its memo would answer the second call).
// PreparedVerification.Continue is not measured here: it needs a live
// challenge and a verified answer, and walks the continuation's candidates
// once.
func TestAccountReadingsAreLinearInCredentials(t *testing.T) {
	for _, tc := range []struct {
		name          string
		perCredential float64
		run           func(r Request)
	}{
		{"Policy.Restriction", 7.5, func(r Request) { r.Policy.Restriction(r.Account) }},
		{"Policy.mailboxHeld", 1.5, func(r Request) {
			r.Policy.mailboxHeld(Facts{Account: r.Account}, ScopeForOrg("Y"), r.Now, AAL1)
		}},
		{"Account.RecoveryPending", 2.5, func(r Request) { r.Account.RecoveryPending() }},
		{"Account.MailedPassword", 2.5, func(r Request) { r.Account.MailedPassword("password", 2) }},
		{"Account.AfterRemoval", 1.5, func(r Request) {
			r.Account.AfterRemoval(r.Account.Credentials[len(r.Account.Credentials)-1], Authority{})
		}},
		{"Account.AfterReset", 1.5, func(r Request) {
			r.Account.AfterReset(Credential{ID: "password", Version: 2, Method: KindPassword, Level: AAL1, Anchors: Anchors{}}, true)
		}},
		{"Account.AfterEnrollment", 2.5, func(r Request) {
			r.Account.AfterEnrollment(Credential{ID: "new", Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Transport: TransportPQ, Anchors: Anchors{}},
				Credential{ID: "batch", Version: 1, Method: KindRecovery, Level: AAL2, Class: Symmetric, Algorithm: HMACSHA384, Transport: TransportPQ, Anchors: Anchors{}})
		}},
		{"evaluation.heldSecond", 4, func(r Request) {
			for _, req := range r.Policy.Binding {
				evaluation{Request: r, gate: compiled, memo: &memo{}}.heldSecond(req)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var work, size []int
			for _, k := range []int{1, 8, 32} {
				r, _ := signInCostWorld(t, 12)
				r = mixedCopies(r, k, k)
				r.Account.Credentials = append(r.Account.Credentials,
					Credential{ID: "R", Version: 1, Method: KindRecovery, Level: AAL2, Class: Symmetric, Algorithm: HMACSHA384, Transport: TransportPQ, Anchors: Anchors{}},
					MailboxCredential(0))
				n := len(r.Account.Credentials)
				w := visits(func() { tc.run(r) })
				t.Logf("n=%d: %d visits, %.2f per credential", n, w, float64(w)/float64(n))
				if limit := tc.perCredential * float64(n); float64(w) > limit {
					t.Fatalf("n=%d: %d visits, beyond %.0f", n, w, limit)
				}
				work, size = append(work, w), append(size, n)
			}
			const slack = 1.5
			for i := 1; i < len(work); i++ {
				if float64(work[i]) > slack*float64(size[i])/float64(size[i-1])*float64(work[i-1]) {
					t.Fatalf("work grows faster than the account: %d credentials -> %d, %d visits -> %d", size[i-1], size[i], work[i-1], work[i])
				}
			}
		})
	}
}
