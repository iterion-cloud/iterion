package mfa

import (
	"slices"
	"testing"
)

// W30/W64/W115/W136/W145/W158/W166/W252: under on_risk a primary proof that
// counts at the account level skips the held-factor challenge when no risk
// signal matched; a signal, an uncounted or unproven primary, or every_login
// keeps the challenge. A skipped opening owes the held factor before landing
// where a level holds the account to a requirement.
func TestRiskGateWitnesses(t *testing.T) {
	enrolled := func(f fixture, r Request) Request {
		r.Account = f.account(f.password, f.totp)
		return r
	}
	onRisk := func(f fixture, r Request) Request {
		r.Policy.OnRisk = true
		return r
	}
	link := func(f fixture, id string, anchors Anchors, unproven bool) Credential {
		return Credential{ID: id, Version: 1, Method: KindLink, Level: AAL1, Anchors: anchors, Unproven: unproven}
	}

	t.Run("W30/OnRisk", func(t *testing.T) {
		f := gateFixture()
		silent := enrolled(f, onRisk(f, f.open(f.password)))
		d := expectGate(t, silent, Full)
		proofs := d.Verdict.Assurance().Latest()
		if len(proofs) != 1 || !proofs[0].RiskSkipped {
			t.Fatalf("skipped opening proof not marked: %+v", proofs)
		}
		withSignal := enrolled(f, onRisk(f, f.open(f.password)))
		withSignal.Risk = true
		if d := expectGate(t, withSignal, ChallengeRequired); !slices.Equal(d.Candidates, []string{"T"}) {
			t.Fatalf("risk signal did not ask the held factor: %v", d.Candidates)
		}
		everyLogin := enrolled(f, f.open(f.password))
		expectGate(t, everyLogin, ChallengeRequired)
		answered := onRisk(f, f.open(f.password, f.totp))
		if got := expectGate(t, answered, Full).Verdict.Assurance().Latest(); got[0].RiskSkipped || got[1].RiskSkipped {
			t.Fatal("a proven held factor was marked as skipped")
		}
	})
	t.Run("W166/OnRisk", func(t *testing.T) {
		f := gateFixture()
		expectGate(t, enrolled(f, onRisk(f, f.open(f.password))), Full)
		// Without on_risk the same account asks the held factor.
		expectGate(t, enrolled(f, f.open(f.password)), ChallengeRequired)
	})
	t.Run("W64/Uncounted", func(t *testing.T) {
		// A primary proof that does not count at the account level is
		// always a risk signal, whatever the seam answered.
		f := gateFixture()
		r := enrolled(f, onRisk(f, f.open(f.password)))
		r.Account.Credentials = append(r.Account.Credentials, link(f, "Lq", Anchors{ProviderAnchor("X", "q"), ProviderAnchor("X", "unknown")}, false))
		r.Verified = []Proof{r.Account.Credentials[len(r.Account.Credentials)-1].Proof(r.Now)}
		expectGate(t, r, ChallengeRequired)
	})
	t.Run("W115/BindingInGrace", func(t *testing.T) {
		// A skipped opening landing where a level holds a requirement owes
		// the held factor even while the account's grace runs. A role that
		// requires enrolment but whose floor is still empty in grace sets
		// LandingRequired without a binding requirement.
		f := gateFixture()
		r := enrolled(f, onRisk(f, f.open(f.password)))
		r.Policy.Binding = []Requirement{{Scope: f.y, Minimum: AAL2}}
		r.Scope = ScopeForTeam("Y", "TY")
		if d := expectGate(t, r, ChallengeRequired); !slices.Equal(d.Candidates, []string{"T"}) {
			t.Fatalf("required landing did not ask the held factor: %v", d.Candidates)
		}
		inGrace := enrolled(f, onRisk(f, f.open(f.password)))
		inGrace.Policy.Binding = nil
		inGrace.Policy.LandingRequired = true
		inGrace.Scope = ScopeForTeam("Y", "TY")
		if d := expectGate(t, inGrace, ChallengeRequired); !slices.Equal(d.Candidates, []string{"T"}) {
			t.Fatalf("landing required in grace without a floor did not ask the held factor: %v", d.Candidates)
		}
		plain := enrolled(f, onRisk(f, f.open(f.password)))
		plain.Scope = ScopeForTeam("X", "TX")
		expectGate(t, plain, Full)
	})
	t.Run("RiskEvaluatorFailed", func(t *testing.T) {
		f := gateFixture()
		r := enrolled(f, onRisk(f, f.open(f.password)))
		r.Policy.RiskRules = nil
		r.RiskFailed = true
		r.Risk = r.RiskFailed || r.Signals.Matches(r.Policy.RiskRules)
		expectGate(t, r, ChallengeRequired)
	})
	t.Run("W136/LandingDebt", func(t *testing.T) {
		f := gateFixture()
		open := enrolled(f, onRisk(f, f.open(f.password)))
		carried := expectGate(t, open, Full).Verdict.Assurance()
		r := enrolled(f, onRisk(f, f.open(f.password)))
		r.Use = Check
		r.Verified = nil
		r.Carried = carried
		r.Scope = ScopeForTeam("Y", "TY")
		r.Policy.Binding = []Requirement{{Scope: f.y, Minimum: AAL2}}
		if d := expectGate(t, r, StepUpRequired); !slices.Equal(d.Candidates, []string{"T"}) {
			t.Fatalf("debt did not offer the held factor: %v", d.Candidates)
		}
		rFree := r
		rFree.Scope = ScopeForTeam("X", "TX")
		rFree.Policy.Binding = nil
		expectGate(t, rFree, Full)
		// A held-factor proof of the lineage clears the debt: an assurance
		// carrying the skipped opening proof beside a held proof lands full.
		after := carried.Clone()
		held := f.totp.Proof(r.Now)
		held.Challenge = 2
		after.Proofs = append(after.Proofs, held)
		next := r
		next.Carried = after
		expectGate(t, next, Full)
	})
	t.Run("W145/W158/W252/ProvenAndUnprovenLinks", func(t *testing.T) {
		f := gateFixture()
		// A link trusted at the account level and proven beside the factor
		// lands full under on_risk without a signal.
		proven := enrolled(f, onRisk(f, f.open(f.password)))
		proven.Account.Credentials = append(proven.Account.Credentials, link(f, "Lp", Anchors{}, false))
		proven.Verified = []Proof{proven.Account.Credentials[len(proven.Account.Credentials)-1].Proof(proven.Now)}
		expectGate(t, proven, Full)
		// A link not yet proven beside a held factor, or written by an act
		// that met no step-up, is a risk signal at every sign-in.
		unproven := enrolled(f, onRisk(f, f.open(f.password)))
		unproven.Account.Credentials = append(unproven.Account.Credentials, link(f, "Lu", Anchors{}, true))
		unproven.Verified = []Proof{unproven.Account.Credentials[len(unproven.Account.Credentials)-1].Proof(unproven.Now)}
		expectGate(t, unproven, ChallengeRequired)
	})
}
