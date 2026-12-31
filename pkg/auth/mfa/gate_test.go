package mfa

import (
	"slices"
	"testing"
	"time"
)

func gateStepWitnesses(t *testing.T) {
	t.Run("W46/Gate", func(t *testing.T) {
		f := gateFixture()
		r := f.open(f.link)
		r.Scope = PlatformScope()
		r.Verified[0].AssertedTime = true
		r = f.next(t, r, StepUp)
		r.Category = Platform
		expectGate(t, r, StepUpRequired)
		r.Scope = AccountScope()
		r.Category = AccountSecurity
		expectGate(t, r, Full)
	})
	t.Run("W63/Gate/Slice1", func(t *testing.T) {
		f := gateFixture()
		r := f.next(t, f.open(f.password, f.totp), StepUp)
		link := AutoLink("G", "google", "", 1)
		r.Account.Credentials = append(r.Account.Credentials, link)
		r.Verified = []Proof{link.Proof(r.Now)}
		r.Category = AccountSecurity
		d := expectGate(t, r, Full)
		if len(d.Changes) > 0 || !d.Verdict.Assurance().Latest()[0].Anchors.Contains(Mail) {
			t.Fatal("old session proof re-anchored new link")
		}
	})
	for _, id := range []string{"W82", "W99"} {
		t.Run(id+"/Gate/Slice1", func(t *testing.T) {
			f := gateFixture()
			r := f.next(t, f.open(f.password, f.totp), StepUp)
			r.Category = AccountSecurity
			r.Policy.MaximumAge = 10 * time.Minute
			r.Now = r.Now.Add(12 * time.Minute)
			r.Verified = []Proof{f.password.Proof(r.Now)}
			expectGate(t, r, StepUpRequired)
			r.Verified = []Proof{f.totp.Proof(r.Now)}
			d := expectGate(t, r, Full)
			if len(d.Verdict.Authority().Proofs) != 1 {
				t.Fatal("authorizing challenge included stale proof")
			}
		})
	}
	t.Run("W96/Gate", func(t *testing.T) {
		f := gateFixture()
		r := f.next(t, f.open(f.password, f.totp), StepUp)
		r.Now = r.Now.Add(72 * time.Hour)
		r.Act = RemoveFactor
		expectGate(t, r, StepUpRequired)
		r.PAT = true
		expectGate(t, r, Refused)
		r.Act = IssueRecoveryCodes
		expectGate(t, r, Refused)
		r.Act = RemoveFactor
		r.PAT = false
		r.Verified = []Proof{f.totp.Proof(r.Now)}
		expectGate(t, r, Full)
		r.Use = Enroll
		r.Act = ""
		r.Verified = nil
		expectGate(t, r, StepUpRequired)
	})
	t.Run("W114/Gate", func(t *testing.T) {
		f := gateFixture()
		r := f.next(t, f.open(f.password, f.totp), StepUp)
		r.Account.Credentials = append(r.Account.Credentials, f.batch)
		r.Carried.Proofs[1].At = r.Now.Add(-time.Hour)
		r.Category = AccountSecurity
		r.Verified = []Proof{f.batch.Proof(r.Now)}
		d := expectGate(t, r, Full)
		if !slices.Equal(d.Consume, []string{"R"}) {
			t.Fatal("no consumption plan")
		}
		r.Scope = PlatformScope()
		r.Category = Platform
		expectGate(t, r, StepUpRequired)
	})
	t.Run("W130/Gate", func(t *testing.T) {
		f := gateFixture()
		r := f.next(t, f.open(f.password), Check)
		r.PAT = true
		r.RecordsArmed = false
		expectGate(t, r, Full)
	})
	t.Run("W203/Gate", func(t *testing.T) {
		f := gateFixture()
		r := f.next(t, f.open(f.password, f.totp), StepUp)
		r.Act = AdminReset
		r.Scope = PlatformScope()
		r.Now = r.Now.Add(72 * time.Hour)
		r.TargetAdmin = true
		expectGate(t, r, StepUpRequired)
		r.RecordsArmed = false
		expectGate(t, r, StepUpRequired)
		r.TargetAdmin = false
		r.TargetEnrolled = true
		expectGate(t, r, Full)
		r.RecordsArmed = true
		expectGate(t, r, StepUpRequired)
		r.Verified = []Proof{f.totp.Proof(r.Now)}
		expectGate(t, r, Full)
	})
	for _, id := range []string{"W270", "W2206", "W2208", "W1700"} {
		t.Run(id+"/Gate", func(t *testing.T) {
			f := gateFixture()
			r := f.next(t, f.open(f.password, f.totp), StepUp)
			r.Category = AccountSecurity
			r.Verified = []Proof{f.totp.Proof(r.Now)}
			d := expectGate(t, r, Full)
			if !d.ReplaceRoot {
				t.Fatal("step-up must replace old root")
			}
			r.Revoked = true
			if id == "W270" {
				r.Act = IssueRecoveryCodes
			}
			expectGate(t, r, Refused)
			r.Act = ""
			r.Scope = PlatformScope()
			r.Category = Platform
			expectGate(t, r, Refused)
		})
	}
	for _, id := range []string{"W263/Gate/Slice1", "W271/Gate", "W273/Gate"} {
		t.Run(id, func(t *testing.T) {
			f := gateFixture()
			r := f.next(t, f.open(f.password), StepUp)
			r.Act = IssueRecoveryCodes
			expectGate(t, r, Refused)
			r = f.next(t, f.open(f.password, f.totp), StepUp)
			r.Act = IssueRecoveryCodes
			r.RecordsArmed = false
			expectGate(t, r, Refused)
			r.RecordsArmed = true
			if !expectGate(t, r, Full).Verdict.Authority().Met {
				t.Fatal("no authorizing challenge")
			}
		})
	}
}

func gateProtectionWitnesses(t *testing.T) {
	for _, id := range []string{"W26", "W40", "W159"} {
		t.Run(id+"/Gate/Slice1", func(t *testing.T) {
			f := gateFixture()
			a := f.account(f.link)
			a.Sticky = true
			pw := a.MailedPassword("P", 1)
			a.Credentials = append(a.Credentials, pw)
			if !a.AccountTrust().Equal(f.link.Anchors) {
				t.Fatal("mail narrowed trust")
			}
			for _, s := range []Scope{AccountScope(), PlatformScope(), f.x} {
				if a.Trusts(s, pw.Anchors) {
					t.Fatal("mail counted")
				}
			}
			if len(a.MailedPassword("P", 2).Anchors) != 1 {
				t.Fatal("second reset laundered mail")
			}
		})
	}
	t.Run("W27/Gate/Slice1", func(t *testing.T) {
		f := gateFixture()
		r := f.open(f.link)
		r.Scope = f.x
		r.Account.Credentials = append(r.Account.Credentials, f.global)
		r = f.next(t, r, Enroll)
		r.Scope = AccountScope()
		expectGate(t, r, StepUpRequired)
	})
	for _, id := range []string{"W43/Gate", "W254/Gate/Slice1", "W806/Gate/Slice1", "W808/Gate/Slice1", "W1203/Gate/Slice1"} {
		t.Run(id, func(t *testing.T) {
			f := gateFixture()
			source := f.batch
			if id == "W806/Gate/Slice1" {
				source = f.totp
			}
			a := f.account(f.link, source)
			tainted := Authority{Met: true, Proofs: []Proof{f.link.Proof(time.Time{})}}
			a = a.AfterRemoval(source, tainted)
			if !a.Protected() || !a.MailedPassword("P", 2).Anchors.Contains(Mail) {
				t.Fatal("lost sticky protection")
			}
			r := f.next(t, f.open(f.password), StepUp)
			r.Category = AccountSecurity
			r.Account.Sticky = true
			if !expectGate(t, r, Full).ClearSticky {
				t.Fatal("unprivileged residue not cleared by clean step-up")
			}
		})
	}
	t.Run("W47/Gate/Slice1", func(t *testing.T) {
		f := gateFixture()
		f.password.Anchors = Anchors{Mail}
		r := f.open(f.password)
		r.Account.Sticky = true
		r.Carried = expectGate(t, r, Restricted).Verdict.Assurance()
		r.Verified = nil
		r.Use = Check
		expectGate(t, r, Restricted)
	})
	for _, id := range []string{"W64", "W251", "W101"} {
		t.Run(id+"/Gate/Slice1", func(t *testing.T) {
			f := gateFixture()
			a := f.account(f.password)
			c := a.SessionPrimary(f.link, []Proof{f.password.Proof(time.Time{})}, false)
			a.Credentials = append(a.Credentials, c, AutoLink("G", "google", "", 1))
			if a.Trusts(AccountScope(), c.Anchors) {
				t.Fatal("session link widened account trust")
			}
			if !a.AfterReset(f.password, true).RecoveryPending() {
				t.Fatal("reset lost remaining mailed link")
			}
		})
	}
	for _, id := range []string{"W100/Gate/Slice1", "W161/Gate", "W197/Gate/Slice1", "W252/Gate/Slice1"} {
		t.Run(id, func(t *testing.T) {
			f := gateFixture()
			f.global.SessionWritten = true
			a := f.account(f.link, f.global)
			a.Marked = true
			f.batch.Anchors = Anchors{f.q}
			a = a.AfterEnrollment(f.totp, f.batch)
			if !a.Enrolled() || a.Marked || !a.Credentials[1].Unproven {
				t.Fatal("first enrolment transition incomplete")
			}
			b, ok := a.find("R")
			if !ok || !b.Anchors.Equal(Anchors{f.q}) {
				t.Fatal("batch provenance lost")
			}
		})
	}
	t.Run("W257/Gate/Slice1", func(t *testing.T) {
		f := gateFixture()
		f.link.Unproven = true
		f.global.Unproven = true
		r := f.open(f.link, f.global)
		if len(expectGate(t, r, Full).Changes) > 0 {
			t.Fatal("two unproven links vouched for each other")
		}
		r = f.open(f.global, f.password)
		if !expectGate(t, r, Full).Changes[0].Proved {
			t.Fatal("clean primary did not prove link")
		}
	})
	t.Run("W260/Gate/Slice1", func(t *testing.T) {
		f := gateFixture()
		r := f.open(f.password)
		r.Account.Marked = true
		v := expectGate(t, r, Restricted).Verdict
		identity := RemovedIdentity{"oidc", "alice"}
		if v.Allows(RelinkIdentity) || v.AllowsRelink(identity, identity, false) || v.AllowsRelink(identity, RemovedIdentity{"oidc", "bob"}, true) || !v.AllowsRelink(identity, identity, true) {
			t.Fatal("relink not bound to exact identity")
		}
	})
	t.Run("W304/Gate/Slice1", func(t *testing.T) {
		claim := time.Unix(1_800_000_000, 0)
		claims := map[string]time.Time{"new": claim}
		if WriterKnown(claim.Add(-5*time.Minute), nil, claims, 5*time.Minute) || !WriterKnown(claim.Add(-7*time.Minute), nil, claims, 5*time.Minute) {
			t.Fatal("skew boundary")
		}
	})
	for _, id := range []string{"W1407/Gate", "W1507/Gate", "W164/Gate/Slice1"} {
		t.Run(id, func(t *testing.T) {
			f := gateFixture()
			r := f.next(t, f.open(f.password, f.totp), StepUp)
			r.Act = RemoveFactor
			auth := expectGate(t, r, Full).Verdict.Authority()
			a := f.account(f.password, f.totp, f.batch)
			a = a.AfterRemoval(f.totp, auth)
			if !a.Enrolled() {
				t.Fatal("forgot remaining batch")
			}
			a = a.AfterRemoval(f.batch, auth)
			if a.Enrolled() || a.Protected() {
				t.Fatal("last source did not leave")
			}
		})
	}
}

func TestVerdictBindings(t *testing.T) {
	checkRejectedInputs(t)
	f := gateFixture()
	r := f.open(f.link)
	v := expectGate(t, r, Full).Verdict
	if (Verdict{}).ValidFor("", "", "", Scope{}) ||
		v.ValidFor("other", r.Root, r.Use, r.Scope) || v.ValidFor(r.AccountID, "other", r.Use, r.Scope) ||
		v.ValidFor(r.AccountID, r.Root, Renew, r.Scope) || v.ValidFor(r.AccountID, r.Root, r.Use, f.y) ||
		v.ValidGeneration(1) || !v.ValidGeneration(0) {
		t.Fatal("verdict replay")
	}
	r.Verified[0].Anchors[0] = "changed"
	v.Assurance().Proofs[0].Anchors[0] = "changed"
	v.Authority().Proofs[0].Anchors[0] = "changed"
	if !v.Assurance().Proofs[0].Anchors.Equal(Anchors{f.q}) || !v.Authority().Proofs[0].Anchors.Equal(Anchors{f.q}) {
		t.Fatal("mutable verdict")
	}
	r = f.open(f.password)
	r.Account.Marked = true
	v = expectGate(t, r, Restricted).Verdict
	if v.Allows("arbitrary") || !v.Allows(ReadOwnProfile) || (Verdict{}).Allows(ReadOwnProfile) {
		t.Fatal("restricted operation allow-list")
	}
}
