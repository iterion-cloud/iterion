package mfa

import (
	"slices"
	"testing"
	"time"
)

// Run category decisions through the same resolution used by primary
// reads. In particular zero is a resolved age and a valid generation.
func TestStepUpCategory(t *testing.T) {
	f := gateFixture()
	top, account := PlatformScope(), AccountScope()
	snapshot := func(c Category, level Level, age int64, scope Scope) Snapshot {
		spec := PolicySpec{Categories: map[Category]CategoryRule{c: {Minimum: level, MaxAgeSeconds: ptr(age)}}}
		return Snapshot{Current: map[string]Revision{scope.PolicyKey(): {Scope: scope, Policy: spec}}}
	}
	resolve := func(t *testing.T, s Snapshot, scope Scope, cat Category, creds ...Credential) Request {
		t.Helper()
		r := f.next(t, f.open(creds...), StepUp)
		facts := Facts{Memberships: []Membership{{Scope: f.x, Role: "org:member"}, {Scope: f.y, Role: "org:member"}}, Account: r.Account}
		r.Scope, r.Category, r.StepUpArmed = scope, cat, true
		r.Action = Action{Operation: "write", Target: "item", Scope: scope, Destination: scope, Use: r.Use, Category: cat, Authority: "org"}
		r.Policy, _ = s.ResolveFor(&Timeline{}, facts, scope, cat, r.Now, r.Now.Add(-time.Hour))
		return r
	}
	t.Run("W79/BindingAdmission", func(t *testing.T) {
		r := f.next(t, f.open(f.password, f.totp), Check)
		r.Scope = account
		r.Policy.Binding = []Requirement{{Scope: account, Minimum: AAL2}}
		r.Carried.Proofs = r.Carried.Proofs[:1]
		expectGate(t, r, StepUpRequired)
		for _, operation := range []Operation{EnrollFactor, ProveHeldFactor} {
			r.CheckOnly = operation
			v := expectGate(t, r, Restricted).Verdict
			if !v.Allows(operation) || v.Allows(SignOutCurrent) || v.Allows("") || v.Authority().Met {
				t.Fatal("preliminary admission is not limited to its proof")
			}
			r.PAT = true
			expectGate(t, r, Refused)
			r.PAT = false
		}
		r.CheckOnly = ReadOwnProfile
		expectGate(t, r, StepUpRequired)
	})
	t.Run("W25/PlatformProvider", func(t *testing.T) {
		for _, cred := range []Credential{f.global, f.password} {
			r := resolve(t, Snapshot{}, top, Platform, cred)
			r.Carried.Proofs[0].AssertedTime = true
			r.Action.Operation = "replace-provider"
			r.Action.Target = "google"
			r.Action.ExcludeProviders = []string{"google"}
			r.ExcludeProviders = []string{"google"}
			if cred.ID == f.global.ID {
				expectGate(t, r, StepUpRequired)
				r.Action.ExcludeProviders = nil
				r.ExcludeProviders = nil
			}
			expectGate(t, r, Full)
		}
	})
	t.Run("W82/AccountMinimum", func(t *testing.T) {
		s := snapshot(AccountSecurity, "", 60, f.x)
		x := s.Current[f.x.PolicyKey()]
		x.Policy.Roles = map[string]RoleRule{"org:member": {Required: ptr(true), Minimum: AAL2}}
		x.Policy.TOTPAlgorithms = []string{SHA512}
		s.Current[f.x.PolicyKey()] = x
		r := resolve(t, s, account, AccountSecurity, f.password, f.totp)
		if r.StepUpAge() != 5*time.Minute || r.Policy.TOTPAllowed(SHA1, TransportPQ) || !r.Policy.TOTPAllowed(SHA512, TransportPQ) {
			t.Fatal("wrong age floor or enrolment choices")
		}
		r.Now = r.Now.Add(5*time.Minute - time.Nanosecond)
		expectGate(t, r, Full)
		r.Now = r.Now.Add(time.Nanosecond)
		expectGate(t, r, Full)
		r.Now = r.Now.Add(time.Nanosecond)
		expectGate(t, r, StepUpRequired)
		r.Now = r.Now.Add(5*time.Minute - time.Nanosecond)
		expectGate(t, r, StepUpRequired)
	})
	t.Run("W99/StrongestAge", func(t *testing.T) {
		s := snapshot(AccountSecurity, "", 600, top)
		s.Current[f.x.PolicyKey()] = snapshot(AccountSecurity, "", 900, f.x).Current[f.x.PolicyKey()]
		for _, scope := range []Scope{f.x, account} {
			r := resolve(t, s, scope, AccountSecurity, f.password, f.totp)
			if r.StepUpAge() != 10*time.Minute {
				t.Fatal("did not inherit shorter duration")
			}
			r.Now = r.Now.Add(12 * time.Minute)
			expectGate(t, r, StepUpRequired)
		}
	})
	t.Run("W56/AssertedTime", func(t *testing.T) {
		for _, c := range []Category{AccountSecurity, Members} {
			scope := account
			if c == Members {
				scope = f.x
			}
			r := resolve(t, Snapshot{}, scope, c, f.global)
			if c == Members {
				expectGate(t, r, Full)
				continue
			}
			expectGate(t, r, StepUpRequired)
			r.Action.Use, r.Use = Enroll, Enroll
			expectGate(t, r, Full)
			r.Carried.Proofs[0].Opening = false
			expectGate(t, r, StepUpRequired)
		}
	})
	t.Run("W60/AccountLevel", func(t *testing.T) {
		r := resolve(t, Snapshot{}, f.y, Members, f.link)
		expectGate(t, r, Full)
		r.Policy.Binding = []Requirement{{Scope: f.y, Minimum: AAL2}}
		r.Account.Credentials = append(r.Account.Credentials, f.password, f.totp)
		expectGate(t, r, StepUpRequired)
		r.Verified = []Proof{f.password.Proof(r.Now), f.totp.Proof(r.Now)}
		expectGate(t, r, Full)
	})
	t.Run("W88/MinimumWithoutRole", func(t *testing.T) {
		r := resolve(t, snapshot(Members, AAL2, 0, f.x), f.x, Members, f.link)
		if len(r.Policy.Binding) > 0 {
			t.Fatal("unexpected binding requirement")
		}
		expectGate(t, r, StepUpRequired)
		r.Policy.Minimum = AAL1
		expectGate(t, r, Full)
	})
	t.Run("W59/ResistantCredentials", func(t *testing.T) {
		r := resolve(t, snapshot(Credentials, PhishingResistant, 3600, f.x), f.x, Credentials, f.password, f.totp)
		if d := expectGate(t, r, StepUpRequired); len(d.Candidates) != 0 {
			t.Fatal("offered an unavailable method")
		}
	})
	t.Run("W116/FeasibleMinimum", func(t *testing.T) {
		r := resolve(t, snapshot(AccountSecurity, AAL2, 900, f.x), account, AccountSecurity, f.password)
		expectGate(t, r, StepUpRequired)
		r = resolve(t, snapshot(AccountSecurity, AAL2, 900, f.x), account, AccountSecurity, f.password, f.totp)
		expectGate(t, r, Full)
	})
	t.Run("W151/UnavailableMinimum", func(t *testing.T) {
		s := snapshot(AccountSecurity, PhishingResistant, 900, f.x)
		r := resolve(t, s, account, AccountSecurity, f.password, f.totp)
		if r.Policy.Minimum != "" {
			t.Fatal("imported infeasible requirement")
		}
		expectGate(t, r, Full)
		expectGate(t, resolve(t, s, f.x, AccountSecurity, f.password, f.totp), StepUpRequired)
	})
	t.Run("W134/DifferentLevels", func(t *testing.T) {
		s := snapshot(Members, PhishingResistant, 0, f.x)
		expectGate(t, resolve(t, s, account, AccountSecurity, f.password, f.totp), Full)
		expectGate(t, resolve(t, s, f.x, Members, f.password, f.totp), StepUpRequired)
		expectGate(t, resolve(t, s, f.y, Members, f.password, f.totp), Full)
	})
	t.Run("W246/Availability", func(t *testing.T) {
		s := snapshot(AccountSecurity, AAL2, 900, f.x)
		x := s.Current[f.x.PolicyKey()]
		x.Policy.Classes = []Class{"interim"}
		s.Current[f.x.PolicyKey()] = x
		expectGate(t, resolve(t, s, account, AccountSecurity, f.password), Full)
		expectGate(t, resolve(t, s, f.x, AccountSecurity, f.password), StepUpRequired)
	})
	t.Run("UnresolvedAge", func(t *testing.T) {
		r := resolve(t, Snapshot{}, f.x, Credentials, f.password)
		r.Policy = Policy{}
		r.Now = r.Now.Add(time.Hour + time.Second)
		expectGate(t, r, StepUpRequired)
		r.PAT = true
		expectGate(t, r, Refused)
		r.Policy, _ = snapshot(Platform, "", 0, top).ResolveFor(&Timeline{}, Facts{}, top, Platform, r.Now, r.Now)
		expectGate(t, r, Refused)
	})
	t.Run("PolicyReplacesCompiledAge", func(t *testing.T) {
		for _, n := range []int64{0, 7200} {
			r := resolve(t, snapshot(Credentials, "", n, top), f.x, Credentials, f.password)
			r.Now = r.Now.Add(time.Hour + time.Second)
			expectGate(t, r, Full)
			r.StepUpArmed = false
			expectGate(t, r, StepUpRequired)
			r.StepUpArmed = true
			r.PAT = true
			if n == 0 {
				expectGate(t, r, Full)
			} else {
				expectGate(t, r, Refused)
			}
		}
	})
	t.Run("W22/FrozenProofs", func(t *testing.T) {
		for _, c := range categories {
			scope := f.x
			if c == Platform {
				scope = top
			}
			if c == AccountSecurity {
				scope = account
			}
			r := resolve(t, Snapshot{}, scope, c, f.password, f.totp)
			r.Carried.Proofs[1].Challenge++
			r.PAT = true
			age, _ := c.MaximumAge()
			if age > 0 {
				expectGate(t, r, Refused)
				continue
			}
			d := expectGate(t, r, Full)
			if len(d.Verdict.Authority().Proofs) != 2 || d.ReplaceRoot || len(d.Candidates) > 0 {
				t.Fatal("PAT assurance changed")
			}
			r.Verified = []Proof{f.totp.Proof(r.Now)}
			expectGate(t, r, Refused)
			r.Verified = nil
			r.Action.Target = ""
			expectGate(t, r, Refused)
		}
	})
	t.Run("ExactHeldFactor", func(t *testing.T) {
		for _, pat := range []bool{false, true} {
			r := resolve(t, Snapshot{}, f.x, Members, f.password, f.totp)
			r.PAT = pat
			other := f.totp
			other.ID = "other"
			r.Account.Credentials = append(r.Account.Credentials, other)
			expectGate(t, r, Full)
			for _, drop := range []string{"version", "absence", "unusable"} {
				q := r
				q.Account.Credentials = slices.Clone(r.Account.Credentials)
				switch drop {
				case "version":
					q.Account.Credentials[1].Version++
				case "absence":
					q.Account.Credentials = slices.Delete(q.Account.Credentials, 1, 2)
				case "unusable":
					q.Account.Credentials[1].Unusable = true
				}
				if pat {
					expectGate(t, q, Refused)
				} else {
					expectGate(t, q, StepUpRequired)
				}
			}
		}
	})
	t.Run("OnlyThisAction", func(t *testing.T) {
		r := resolve(t, Snapshot{}, f.x, Members, f.password)
		r.Action.ExcludeProviders = []string{"excluded"}
		r.ExcludeProviders = slices.Clone(r.Action.ExcludeProviders)
		v := expectGate(t, r, Full).Verdict
		if !v.ValidAction(r.Action) || !v.ValidGeneration(0) || v.ValidGeneration(1) || (Verdict{}).ValidAction(r.Action) {
			t.Fatal("missing or zero binding confused")
		}
		for _, move := range []func(*Action){
			func(a *Action) { a.Operation = "other" }, func(a *Action) { a.Target = "other" }, func(a *Action) { a.Scope = f.y },
			func(a *Action) { a.Destination = f.y }, func(a *Action) { a.Grant = ManageOrg }, func(a *Action) { a.Authority = "platform" },
			func(a *Action) { a.Use = Check }, func(a *Action) { a.Category = OrgSettings }, func(a *Action) { a.Act = AdminReset },
			func(a *Action) { a.TeamVersion++ }, func(a *Action) { a.OrgVersion++ }, func(a *Action) { a.AuthorityVersion++ },
			func(a *Action) { a.ExcludeProviders[0] = "different" },
			func(a *Action) { a.Untainted = true }, func(a *Action) { a.TakesOthers = true },
		} {
			a := r.Action.Clone()
			move(&a)
			if v.ValidAction(a) {
				t.Fatal("verdict reused for another operation")
			}
		}
		r.Action.ExcludeProviders[0] = "different"
		if v.ValidAction(r.Action) {
			t.Fatal("verdict retained caller slice")
		}
	})
	t.Run("OnlyCompletableChoices", func(t *testing.T) {
		r := resolve(t, Snapshot{}, f.x, Members, f.password, f.totp)
		r.Policy.Binding = []Requirement{{Scope: f.x, Minimum: AAL2}}
		r.Account.Credentials = append(r.Account.Credentials, f.batch, f.link)
		r.Carried.Proofs = r.Carried.Proofs[:1]
		r.ExcludeProviders = []string{"q"}
		r.Action.ExcludeProviders = r.ExcludeProviders
		expectGate(t, r, StepUpRequired)
		if !slices.Equal(offerEvaluate(r).Candidates, []string{"P", "T"}) {
			t.Fatal("offered excluded provider or recovery")
		}
		r.Verified = []Proof{f.password.Proof(r.Now)}
		expectGate(t, r, StepUpRequired)
		if !slices.Equal(offerEvaluate(r).Candidates, []string{"T"}) {
			t.Fatal("ineligible completion")
		}
	})
}
