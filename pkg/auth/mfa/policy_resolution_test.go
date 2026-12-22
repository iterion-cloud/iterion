package mfa

import (
	"slices"
	"testing"
	"time"
)

func TestPolicyResolution(t *testing.T) {
	day := func(n int) time.Time { return time.Date(2026, 1, 1+n, 0, 0, 0, 0, time.UTC) }
	y, z := ScopeForOrg("Y"), ScopeForOrg("Z")
	platform, account := PlatformScope(), AccountScope()
	now := day(20)
	facts := Facts{Memberships: []Membership{{y, "org:member"}, {z, "org:member"}}, Account: Account{Credentials: []Credential{
		{ID: "password", Version: 1, Method: KindPassword, Level: AAL1, Anchors: Anchors{}},
		{ID: "otp", Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Transport: TransportPQ, Anchors: Anchors{}},
	}}}
	build := func(top, a, b PolicySpec) Snapshot {
		return Snapshot{Current: map[string]Revision{platform.PolicyKey(): {Scope: platform, Policy: top}, y.PolicyKey(): {Scope: y, Policy: a}, z.PolicyKey(): {Scope: z, Policy: b}}}
	}
	require := func(min Level) PolicySpec {
		return PolicySpec{Roles: map[string]RoleRule{"org:member": {Required: ptr(true), Minimum: min}}}
	}
	category := func(min Level, seconds int64) PolicySpec {
		return PolicySpec{Categories: map[Category]CategoryRule{AccountSecurity: {Minimum: min, MaxAgeSeconds: ptr(seconds)}}}
	}
	policy := func(s Snapshot, f Facts, dest Scope) Policy {
		var line Timeline
		s.ResolveFor(&line, f, dest, AccountSecurity, day(0), day(-1))
		p, _ := s.ResolveFor(&line, f, dest, AccountSecurity, now, day(-1))
		return p
	}
	checkAge := func(t *testing.T, s Snapshot, dest Scope, age, elapsed time.Duration, expected Outcome) {
		t.Helper()
		p := policy(s, facts, dest)
		if p.MaximumAge != age {
			t.Fatal("wrong resolved category age")
		}
		r := Request{AccountID: "user", Account: facts.Account, Policy: p, Root: "r", Scope: dest, Use: Open, Now: now}
		for _, c := range r.Account.Credentials {
			r.Verified = append(r.Verified, c.Proof(now.Add(-elapsed)))
		}
		opened := Evaluate(r)
		if opened.Outcome != Full {
			t.Fatal("control opening failed")
		}
		r.Verified = nil
		r.Carried = opened.Verdict.Assurance()
		r.Use = StepUp
		r.Category = AccountSecurity
		if Evaluate(r).Outcome != expected {
			t.Fatal("wrong age decision")
		}
	}
	t.Run("W82/StrictestAccountAge", func(t *testing.T) {
		spec := require(AAL2)
		spec.Categories = category("", 300).Categories
		spec.TOTPAlgorithms = []string{SHA512}
		s := build(PolicySpec{}, spec, PolicySpec{})
		checkAge(t, s, account, 5*time.Minute, 10*time.Minute, StepUpRequired)
		checkAge(t, s, account, 5*time.Minute, 5*time.Minute, Full)
		p := policy(s, facts, account)
		if p.TOTPAllowed(SHA1, TransportPQ) || !p.TOTPAllowed(SHA512, TransportPQ) {
			t.Fatal("setter did not decide enrolment")
		}
	})
	t.Run("W99/LowerAgeWins", func(t *testing.T) {
		s := build(category("", 600), category("", 900), PolicySpec{})
		for _, scope := range []Scope{account, y} {
			checkAge(t, s, scope, 10*time.Minute, 12*time.Minute, StepUpRequired)
		}
	})
	t.Run("W151/UnattainableCategory", func(t *testing.T) {
		a, b := require(AAL2), category(PhishingResistant, 900)
		a.Classes = []Class{Symmetric}
		b.Classes = []Class{Symmetric}
		s := build(PolicySpec{}, a, b)
		if s.Category(facts, account, AccountSecurity).Minimum != "" || s.Category(facts, z, AccountSecurity).Minimum != PhishingResistant {
			t.Fatal("wrong attainable minimum")
		}
		checkAge(t, s, account, 15*time.Minute, time.Minute, Full)
	})
	t.Run("W246/FeasibleAtSetter", func(t *testing.T) {
		top := Defaults()
		if !top.CanMeetAt(PlatformScope(), AAL2) || top.CanMeetAt(PlatformScope(), PhishingResistant) {
			t.Fatal("unsupported method counted")
		}
		for _, field := range []string{"methods", "transport-class", "algorithm", "broken", "seed", "primary"} {
			p := Defaults()
			switch field {
			case "methods":
				p.Methods = []Kind{KindRecovery}
			case "transport-class":
				p.Classes = []Class{"interim"}
			case "algorithm":
				p.Algorithms = []string{HMACSHA384}
			case "broken":
				p.Broken = []Class{Symmetric, SymmetricLegacy}
			case "seed":
				p.TOTPAlgorithms = []string{}
			case "primary":
				p.Primaries = []Kind{}
			}
			if p.CanMeetAt(PlatformScope(), AAL2) {
				t.Fatalf("impossible tuple accepted for %s", field)
			}
		}
		spec := require(PhishingResistant)
		spec.Categories = category(PhishingResistant, 900).Categories
		s := build(PolicySpec{}, PolicySpec{}, spec)
		if len(policy(s, facts, account).Binding) != 0 || !slices.Contains(policy(s, facts, z).Binding, Requirement{Scope: z, Minimum: PhishingResistant}) {
			t.Fatal("capability affected the wrong landing")
		}
	})
	t.Run("W97/DisjointOrgs", func(t *testing.T) {
		a, b := require(AAL2), require(PhishingResistant)
		a.Classes = []Class{Symmetric}
		b.Classes = []Class{"pq"}
		s := build(PolicySpec{}, a, b)
		if !policy(s, facts, account).TOTPAllowed(SHA512, TransportClassical) || !s.Effective(y).CanMeetAt(y, AAL2) || s.Effective(z).CanMeetAt(z, AAL2) {
			t.Fatal("mixed acceptance across orgs")
		}
	})
	t.Run("W116/CategoryAddsMethods", func(t *testing.T) {
		a, b := require(AAL2), category(PhishingResistant, 900)
		a.TOTPAlgorithms = []string{SHA512}
		b.TOTPAlgorithms = []string{SHA1}
		s := build(PolicySpec{}, a, b)
		if !policy(s, facts, account).TOTPAllowed(SHA1, TransportPQ) {
			t.Fatal("category setter omitted")
		}
		b.Categories = nil
		if policy(build(PolicySpec{}, a, b), facts, account).TOTPAllowed(SHA1, TransportPQ) {
			t.Fatal("unrelated setter counted")
		}
	})
	t.Run("W117/EnrolmentUnion", func(t *testing.T) {
		a, b := require(AAL2), require(PhishingResistant)
		a.TOTPAlgorithms = []string{SHA1}
		b.RequirePQTransport = ptr(true)
		b.TOTPAlgorithms = []string{SHA512}
		s := build(PolicySpec{}, a, b)
		p := policy(s, facts, account)
		if !p.TOTPAllowed(SHA1, TransportClassical) || !p.TOTPAllowed(SHA512, TransportPQ) || p.TOTPAllowed(SHA512, TransportClassical) {
			t.Fatal("mixed method and transport between setters")
		}
		single := facts
		single.Memberships = single.Memberships[1:]
		if policy(s, single, account).TOTPAllowed(SHA1, TransportClassical) {
			t.Fatal("absent setter accepted a tuple")
		}
	})
	t.Run("W134/CategoryOnlyAcceptance", func(t *testing.T) {
		spec := category(PhishingResistant, 900)
		spec.TOTPAlgorithms = []string{}
		s := build(PolicySpec{}, PolicySpec{}, spec)
		if !policy(s, facts, account).TOTPAllowed(SHA512, TransportPQ) {
			t.Fatal("category-only veto")
		}
		checkAge(t, s, account, 15*time.Minute, time.Minute, Full)
	})
	q := facts
	q.Memberships = q.Memberships[:1]
	q.Account.Credentials = slices.Clone(facts.Account.Credentials)
	anchor := ProviderAnchor("Y", "q")
	q.Account.Providers = Anchors{anchor}
	q.Account.Credentials[0] = Credential{ID: "link", Version: 1, Method: KindLink, Level: AAL1, Provider: "q", ProviderAnchor: anchor, Anchors: Anchors{anchor}}
	q.Account.Credentials[1].Anchors = Anchors{anchor}
	t.Run("W119/SetterTrust", func(t *testing.T) {
		p := policy(build(require(AAL2), require(PhishingResistant), PolicySpec{}), q, y)
		if !slices.Contains(p.Binding, Requirement{Scope: platform, Minimum: AAL2}) || !slices.Contains(p.Binding, Requirement{Scope: y, Minimum: PhishingResistant}) {
			t.Fatal("setter minimum collapsed")
		}
		if p.inventoryFloor(q, platform, now, AAL2) != "" || p.inventoryFloor(q, y, now, PhishingResistant) != AAL2 {
			t.Fatal("trust crossed setters")
		}
	})
	t.Run("W39/SameRoleDifferentSetter", func(t *testing.T) {
		a, b := build(require(AAL2), PolicySpec{}, PolicySpec{}), build(PolicySpec{}, require(AAL2), PolicySpec{})
		for _, tc := range []struct {
			s     Snapshot
			scope Scope
			want  bool
		}{{a, y, false}, {a, account, true}, {b, y, true}} {
			p := policy(tc.s, q, tc.scope)
			if len(p.Binding) != 1 {
				t.Fatal("missing requirement")
			}
			e := evaluation{Request: Request{Account: q.Account, Policy: p, Now: now}, gate: compiled}
			if e.meets(p.Binding[0], []Proof{q.Account.Credentials[0].Proof(now), q.Account.Credentials[1].Proof(now)}) != tc.want {
				t.Fatal("trust followed landing instead of setter")
			}
		}
	})
	advance := func(d *Deadline, n int, min, met, prev Level, cause Loss, lower bool) Level {
		return d.Advance(Transition{At: day(n), Grace: 7 * 24 * time.Hour, Required: min, Met: met, PreviouslyMet: prev, Cause: cause, Lowered: lower})
	}
	t.Run("W209/TakeBackOnSecondLoss", func(t *testing.T) {
		for _, key := range []string{"platform", "org:X"} {
			d := Deadline{Key: key}
			for _, n := range []int{1, 3} {
				advance(&d, n, AAL2, "", AAL2, UnprovedRemoval, false)
				if !d.Due.Equal(day(8)) {
					t.Fatal("reuse bought grace")
				}
				if n == 1 {
					advance(&d, 2, AAL2, AAL2, "", Evaluation, false)
				}
			}
			if advance(&d, 8, AAL2, "", "", Evaluation, false) != AAL2 {
				t.Fatal("deadline did not bind")
			}
		}
	})
	t.Run("W210/LossCause", func(t *testing.T) {
		for cause, date := range map[Loss]int{UnprovedRemoval: 12, ProvedRemoval: 5, Break: 5, HoldEnd: 5} {
			var d Deadline
			if advance(&d, 5, AAL2, "", AAL2, cause, false) != AAL2 || !d.Due.Equal(day(date)) {
				t.Fatal("wrong first loss date")
			}
		}
	})
	t.Run("W244/GhostInGrace", func(t *testing.T) {
		for _, n := range []int{1, 5} {
			var d Deadline
			advance(&d, n, PhishingResistant, "", AAL2, UnprovedRemoval, false)
			if advance(&d, n+1, PhishingResistant, "", "", Evaluation, false) != AAL2 || !d.Due.Equal(day(n+7)) {
				t.Fatal("ghost lost in stronger grace")
			}
		}
	})
	t.Run("W221/TakeBackBounds", func(t *testing.T) {
		for _, lower := range []bool{false, true} {
			var d Deadline
			advance(&d, 0, AAL2, "", "", Evaluation, false)
			if lower {
				advance(&d, 2, "", "", "", Evaluation, true)
			} else {
				advance(&d, 2, AAL2, AAL2, "", Evaluation, false)
			}
			advance(&d, 3, PhishingResistant, AAL2, "", Evaluation, false)
			if !d.Due.Equal(day(10)) || advance(&d, 8, PhishingResistant, AAL2, "", Evaluation, false) != AAL2 {
				t.Fatal("prior date applied to stronger minimum")
			}
			if lower && !d.Cleared.IsZero() {
				t.Fatal("lowering left a reusable cure")
			}
		}
		var d Deadline
		advance(&d, 0, PhishingResistant, "", "", Evaluation, false)
		advance(&d, 2, PhishingResistant, PhishingResistant, "", Evaluation, false)
		advance(&d, 3, AAL2, "", AAL2, UnprovedRemoval, false)
		if advance(&d, 9, AAL2, AAL2, "", Evaluation, false) != AAL2 || !d.Due.IsZero() {
			t.Fatal("restored member still owes owner debt")
		}
		if advance(&d, 12, PhishingResistant, AAL2, "", Evaluation, false) != AAL2 || !d.Due.Equal(day(19)) {
			t.Fatal("promotion reused lower date")
		}
	})
	t.Run("W245/TwoConcurrentDates", func(t *testing.T) {
		for _, lost := range []int{2, 3} {
			var d Deadline
			advance(&d, 0, AAL2, "", "", Evaluation, false)
			advance(&d, 1, AAL2, AAL2, "", Evaluation, false)
			advance(&d, 2, PhishingResistant, AAL2, "", Evaluation, false)
			advance(&d, lost, PhishingResistant, "", AAL2, EligibilityLoss, false)
			for _, n := range []int{3, 6, 7, 8, 9} {
				met, want := Level(""), Level("")
				if n >= 7 {
					want = AAL2
				}
				if n >= 8 {
					met = AAL2
				}
				if n == 9 {
					want = PhishingResistant
				}
				if advance(&d, n, PhishingResistant, met, "", Evaluation, false) != want || !d.Due.Equal(day(9)) {
					t.Fatalf("lost one of two dates on day %d", n)
				}
				if n == 8 {
					copy := d
					if advance(&copy, 8, PhishingResistant, "", AAL2, EligibilityLoss, false) != "" {
						t.Fatal("expired window still bound")
					}
				}
			}
		}
	})
	t.Run("W247/QuietLoss", func(t *testing.T) {
		for _, dated := range []bool{true, false} {
			var d Deadline
			for i, loss := range []int{1, 8, 23, 38} {
				read := []int{1, 15, 30, 45}[i]
				if dated {
					d.Advance(Transition{At: day(loss), Grace: 7 * 24 * time.Hour, Required: AAL2, PreviouslyMet: AAL2, Cause: EligibilityLoss, Historical: true})
				} else {
					advance(&d, read, AAL2, "", AAL2, UnprovedRemoval, false)
				}
				for n := read; n < []int{7, 22, 37, 52}[i]; n++ {
					floor := advance(&d, n, AAL2, "", "", Evaluation, false)
					if (floor == AAL2) != (i > 0 || !dated) {
						t.Fatalf("wrong quiet loss at %d", n)
					}
					if n == 15 && (!d.Due.Equal(day(8)) && dated || !d.Due.Equal(day(22)) && !dated) {
						t.Fatal("suppressed failure onset")
					}
				}
				if i < 3 {
					advance(&d, []int{7, 22, 37}[i], AAL2, AAL2, "", Evaluation, false)
				}
			}
		}
	})
}
