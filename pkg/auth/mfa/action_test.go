package mfa

import (
	"slices"
	"testing"
	"time"
)

// An unbound action can still need a clean primary beside a held proof
// whose anchors alone do not count at the destination or account.
func TestStepUpUnboundChoices(t *testing.T) {
	f := gateFixture()
	f.totp.Anchors = Anchors{f.q}
	open := f.open(f.link, f.totp)
	open.Account.Credentials = append(open.Account.Credentials, f.password)
	r := f.next(t, open, StepUp)
	r.Now = r.Now.Add(2 * time.Hour)
	r.Scope, r.Category, r.StepUpArmed = f.y, Credentials, true
	r.Action = Action{Operation: "write", Target: "item", Scope: r.Scope, Destination: r.Scope, Use: r.Use, Category: r.Category, Authority: "org"}
	choices := func(q Request, want ...string) {
		t.Helper()
		d := expectGate(t, q, StepUpRequired)
		if !slices.Equal(offerEvaluate(q).Candidates, want) || len(d.Changes) != 0 || len(d.Consume) != 0 || d.ReplaceRoot {
			t.Fatal("incorrect projection or premature change")
		}
	}
	choices(r, f.password.ID)
	r.Verified = []Proof{f.password.Proof(r.Now)}
	choices(r, f.totp.ID)
	r.Verified = append(r.Verified, f.totp.Proof(r.Now))
	d := expectGate(t, r, Full)
	if !d.ReplaceRoot || len(d.Changes) != 1 || d.Changes[0].ID != f.totp.ID || !d.Changes[0].Before.Equal(Anchors{f.q}) || len(d.Changes[0].After) != 0 || len(d.Verdict.Authority().Proofs) != 2 {
		t.Fatal("missing fresh pair or strict narrowing")
	}
	r.Verified = nil
	// The same pair can begin with a different eligible provider.
	r.Account.Credentials = append(r.Account.Credentials, f.global)
	choices(r, f.global.ID, f.password.ID)
	r.ExcludeProviders = []string{f.global.Provider}
	r.Action.ExcludeProviders = r.ExcludeProviders
	choices(r, f.password.ID)
	r.ExcludeAnchors = Anchors{f.q}
	r.Action.ExcludeAnchors = r.ExcludeAnchors
	choices(r)
	r.ExcludeAnchors, r.Action.ExcludeAnchors = nil, nil
	// A second factor usable alone is available immediately. It never
	// needs to be requested beside an unrelated primary, and beside a
	// verified primary it still completes, so it is still asked.
	other := f.totp
	other.ID, other.Anchors = "A", Anchors{}
	r.Account.Credentials = append(r.Account.Credentials, other)
	choices(r, other.ID, f.password.ID)
	r.Verified = []Proof{f.password.Proof(r.Now)}
	choices(r, other.ID, f.totp.ID)
	r.Verified = nil
	r.Account.Credentials[1].Unusable = true
	choices(r, other.ID)
}

func TestPendingEnrollmentReplacement(t *testing.T) {
	f := gateFixture()
	r := f.next(t, f.open(f.password, f.totp), Replace)
	r.Carried.Proofs = r.Carried.Proofs[:1]
	r.Policy.Binding = []Requirement{{Scope: AccountScope(), Minimum: AAL2}}
	expectGate(t, r, StepUpRequired)
	r.CheckOnly = ProveHeldFactor
	expectGate(t, r, StepUpRequired)
	r.CheckOnly = EnrollFactor
	v := expectGate(t, r, Restricted).Verdict
	if !v.Allows(EnrollFactor) || v.Allows(SignOutCurrent) || v.Allows(ProveHeldFactor) || v.Allows("") || v.Authority().Met {
		t.Fatal("wrong replacement scope")
	}
	r.PAT = true
	expectGate(t, r, Refused)
	r.PAT = false
	r.Scope = f.x
	r.Policy.Binding[0].Scope = f.x
	expectGate(t, r, StepUpRequired)
}
