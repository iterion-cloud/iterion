package mfa

import (
	"testing"
	"time"
)

// These are the gate portions of mixed witnesses. The binding requirements
// are resolved inputs. No policy repository or trusted IdP flag is assumed.
func landingWitnesses(t *testing.T) {
	t.Run("W176/Grants", func(t *testing.T) {
		f := gateFixture()
		link := f.global
		link.SessionWritten = true
		a := f.account(link).AfterEnrollment(f.totp, f.batch).AfterReset(f.password, true)
		if !a.Credentials[1].Unproven {
			t.Fatal("first enrollment left session link proven")
		}
		r := f.open(a.Credentials[1])
		r.Account = a
		expectGate(t, r, ChallengeRequired)
		r.Verified = append(r.Verified, a.Credentials[0].Proof(r.Now))
		d := expectGate(t, r, Full)
		if len(d.Changes) != 1 || !d.Changes[0].Apply(&a.Credentials[1]) || a.Credentials[1].Unproven {
			t.Fatal("link not proven beside designated password")
		}
		// The opening password is still designated but no longer fresh. Even
		// a fresh timed assertion of the now-proven link cannot replace it.
		r.Carried = d.Verdict.Assurance()
		r.Now = r.Now.Add(time.Hour * 24)
		r.Use = Enroll
		r.Verified = []Proof{a.Credentials[1].Proof(r.Now)}
		r.Verified[0].AssertedTime = true
		expectGate(t, r, StepUpRequired)
		a.Credentials[0] = a.Credentials[0].RotatedPassword(2, false)
		r = f.open(a.Credentials[0])
		r.Account = a
		expectGate(t, f.next(t, r, Enroll), Full)
	})

	t.Run("W25/Admin/Slice1", func(t *testing.T) {
		f := gateFixture()
		first := f.open(f.global)
		first.Verified[0].AssertedTime = true
		r := f.next(t, first, StepUp)
		r.Scope = PlatformScope()
		r.Category = Platform
		expectGate(t, r, Full)
		r.ExcludeProviders = []string{"google"}
		expectGate(t, r, StepUpRequired)
		r = f.next(t, f.open(f.password), StepUp)
		r.Scope = PlatformScope()
		r.Category = Platform
		r.ExcludeProviders = []string{"google"}
		expectGate(t, r, Full)
	})
	t.Run("W71/Admin/Slice1", func(t *testing.T) {
		f := gateFixture()
		r := f.next(t, f.open(f.link), Check)
		r.Scope = f.x
		expectGate(t, r, Full)
		r.Scope = PlatformScope()
		r.Use = StepUp
		r.Category = Platform
		r.Carried.Proofs[0].AssertedTime = true
		expectGate(t, r, StepUpRequired)
		fresh := f.next(t, f.open(f.password), StepUp)
		fresh.Scope = r.Scope
		fresh.Category = Platform
		expectGate(t, fresh, Full)
	})
	t.Run("W102/Admin/Slice1", func(t *testing.T) {
		f := gateFixture()
		r := f.next(t, f.open(f.link), Rescope)
		r.Scope = PlatformScope()
		r.Policy.Binding = []Requirement{{Scope: PlatformScope(), Minimum: AAL2}}
		expectGate(t, r, Restricted)
		r = f.next(t, f.open(f.password), StepUp)
		r.Scope = PlatformScope()
		r.Category = Platform
		expectGate(t, r, Full)
	})
	t.Run("W239/Admin/Slice1", func(t *testing.T) {
		f := gateFixture()
		f.global.Unproven = true
		r := f.next(t, f.open(f.global), Enroll)
		expectGate(t, r, StepUpRequired)
		r.Account.Credentials[0].Unproven = false
		expectGate(t, r, StepUpRequired)
	})
	t.Run("W240/Admin/Slice1", func(t *testing.T) {
		f := gateFixture()
		r := f.next(t, f.open(f.password), Check)
		r.PAT = true
		r.Scope = PlatformScope()
		expectGate(t, r, Full)
		r.Use = StepUp
		for _, act := range []Act{AdminReset, WritePlatformRole, ChangeAdminStatus, ChangeAdminAddress, EraseAdmin, EndOtherSessions} {
			r.Act = act
			r.TargetAdmin = true
			r.TargetEnrolled = true
			expectGate(t, r, Refused)
		}
	})
	t.Run("W290/Admin/Slice1", func(t *testing.T) {
		f := gateFixture()
		r := f.next(t, f.open(f.password), StepUp)
		r.Scope = PlatformScope()
		r.Category = Platform
		expectGate(t, r, Full)
		r.Now = r.Now.Add(72 * time.Hour)
		expectGate(t, r, StepUpRequired)
	})
	t.Run("W238/Grants/Slice1", func(t *testing.T) {
		f := gateFixture()
		a := f.account(f.link)
		if !a.AccountTrust().Equal(Anchors{f.q}) {
			t.Fatal("unexpected initial account trust")
		}
		a.UnknownPrimary = true
		if len(a.AccountTrust()) != 0 || a.Trusts(AccountScope(), f.link.Anchors) {
			t.Fatal("unknown primary widened account trust")
		}
	})
	for _, test := range []string{"W65", "W66"} {
		t.Run(test+"/Grants/Slice1", func(t *testing.T) {
			f := gateFixture()
			held := f.batch
			if test == "W66" {
				held = f.totp
			}
			held.Anchors = Anchors{f.q}
			r := f.next(t, f.open(f.link, held), StepUp)
			r.Act = RemoveFactor
			auth := expectGate(t, r, Full).Verdict.Authority()
			after := r.Account.AfterRemoval(held, auth)
			after.Providers = nil
			if !after.Sticky || !after.MailedPassword("P", 1).Anchors.Contains(Mail) {
				t.Fatal("provider change lost retained protection")
			}
		})
	}
	for _, test := range []string{"W23", "W104", "W122"} {
		t.Run(test+"/Grants/Slice1", func(t *testing.T) {
			f := gateFixture()
			f.totp.Anchors = Anchors{f.q}
			r := f.next(t, f.open(f.link, f.totp), Rescope)
			r.PAT = test == "W23"
			if r.PAT {
				r.Use = Check
			}
			r.Scope = ScopeForTeam("X", "TX")
			r.Policy.Binding = []Requirement{{Scope: f.x, Minimum: AAL2}}
			expectGate(t, r, Full)
			r.Scope = ScopeForTeam("Y", "TY")
			r.Policy.Binding = []Requirement{{Scope: f.y, Minimum: AAL2}}
			if r.PAT {
				expectGate(t, r, Refused)
			} else {
				expectGate(t, r, Restricted)
			}
		})
	}
}

func checkRejectedInputs(t *testing.T) {
	f := gateFixture()
	r := f.next(t, f.open(f.password), Check)
	r.Carried.PostClaim = true
	expectGate(t, r, Restricted)
	r = f.next(t, f.open(f.password), Enroll)
	r.RecordsArmed = false
	expectGate(t, r, Refused)
	r = f.open(f.password)
	r.Scope = f.x
	r.Policy.Binding = []Requirement{{Scope: f.y, Minimum: AAL1}}
	expectGate(t, r, Refused)
	f.password.Designated = true
	r = f.open(f.global)
	r.Account.Marked = true
	r.Account.Credentials = append(r.Account.Credentials, f.password)
	d := expectGate(t, r, ChallengeRequired)
	if len(d.Candidates) != 1 || d.Candidates[0] != f.password.ID {
		t.Fatal("wrong designation challenge")
	}
}
