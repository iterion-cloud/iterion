package mfa

import (
	"slices"
	"testing"
	"time"
)

// These are the gate assertions of the ADR-191 witnesses. A row involving
// storage or a caller is not complete until its companion assertions pass.
func TestProvenance(t *testing.T) {
	t.Run("W02/Gate", func(t *testing.T) {
		f := gateFixture()
		f.totp.Anchors = Anchors{f.p}
		r := f.open(f.password, f.totp)
		r.Scope = f.x
		r.Policy.Binding = []Requirement{{Scope: PlatformScope(), Minimum: AAL2}, {Scope: f.x, Minimum: AAL2}}
		d := expectGate(t, r, Full)
		if len(d.Changes) != 1 || !d.Changes[0].Apply(&f.totp) || len(f.totp.Anchors) != 0 || len(f.password.Anchors) != 0 {
			t.Fatal("wrong re-anchoring")
		}
		r = f.open(f.password, f.totp)
		r.Scope = PlatformScope()
		r.Policy.Binding = []Requirement{{Scope: r.Scope, Minimum: AAL2}}
		expectGate(t, r, Full)
	})
	for _, id := range []string{"W03", "W56"} {
		t.Run(id+"/Gate/Slice1", func(t *testing.T) {
			f := gateFixture()
			if id == "W56" {
				f.global.Provider = "github"
			}
			r := f.next(t, f.open(f.global), Enroll)
			expectGate(t, r, Full)
			r.Carried.Proofs[0].Opening = false
			expectGate(t, r, StepUpRequired)
			r.Carried.Proofs[0].Opening = true
			r.Now = r.Now.Add(15*time.Minute + time.Second)
			expectGate(t, r, StepUpRequired)
		})
	}
	t.Run("W04/Gate", func(t *testing.T) {
		f := gateFixture()
		d := expectGate(t, f.next(t, f.open(f.link), Enroll), Full)
		f.totp.Anchors = ProofAnchors(d.Verdict.Authority().Proofs)
		if !f.totp.Anchors.Equal(Anchors{f.q}) {
			t.Fatal("enrolment did not carry its provider")
		}
		r := f.open(f.link, f.totp)
		r.Scope = f.x
		r.Policy.Binding = []Requirement{{Scope: f.x, Minimum: AAL2}}
		expectGate(t, r, Full)
		r.Verified = r.Verified[:1]
		expectGate(t, r, ChallengeRequired)
	})
	t.Run("W05/Gate/Slice1", func(t *testing.T) {
		f := gateFixture()
		a := Account{Credentials: []Credential{f.link}, Sticky: true, Providers: Anchors{f.q}}
		pw := a.MailedPassword("P", 2)
		a.Credentials = append(a.Credentials, pw)
		if !a.RecoveryPending() || !a.AccountTrust().Equal(Anchors{f.q}) {
			t.Fatal("the mailbox changed account trust")
		}
		r := f.open(pw)
		r.Account = a
		expectGate(t, r, ChallengeRequired)
	})
	for _, id := range []string{"W06", "W08", "W13", "W86"} {
		t.Run(id+"/Gate", func(t *testing.T) {
			f := gateFixture()
			a := Account{}
			if id == "W06" || id == "W86" {
				a.Credentials = []Credential{f.link}
			}
			if id == "W86" {
				r := f.open(f.link)
				r.Scope = PlatformScope()
				r.Policy.Binding = []Requirement{{Scope: PlatformScope(), Minimum: AAL2}}
				expectGate(t, r, Restricted)
			}
			if a.Protected() {
				t.Fatal("unprotected account counted as protected")
			}
			pw := f.password
			if id != "W13" {
				pw = a.MailedPassword("P", 2)
			}
			if len(pw.Anchors) > 0 {
				t.Fatal("untainted mailbox writer was tainted")
			}
			r := f.open(pw)
			r.Account.Credentials = append(r.Account.Credentials, a.Credentials...)
			d := expectGate(t, f.next(t, r, Enroll), Full)
			if !d.Verdict.Authority().Untainted() {
				t.Fatal("first enrolment tainted")
			}
			r = f.open(pw, f.totp)
			r.Scope = PlatformScope()
			if id == "W06" {
				r.Scope = f.x
			}
			r.Policy.Binding = []Requirement{{Scope: r.Scope, Minimum: AAL2}}
			expectGate(t, r, Full)
		})
	}
	for _, id := range []string{"W07", "W31"} {
		t.Run(id+"/Gate/Slice1", func(t *testing.T) {
			f := gateFixture()
			if f.account(f.link).Trusts(PlatformScope(), f.link.Anchors) || !f.account(f.link).Trusts(f.x, f.link.Anchors) {
				t.Fatal("provider trust not scoped")
			}
			r := f.open(f.link, f.totp)
			d := expectGate(t, r, Full)
			if !d.Verdict.Assurance().Proofs[0].Anchors.Equal(f.link.Anchors) {
				t.Fatal("own provider dropped")
			}
		})
	}
	for _, id := range []string{"W09/Gate/Slice1", "W14/Gate", "W121/Gate"} {
		t.Run(id, func(t *testing.T) {
			f := gateFixture()
			r := f.open(f.password, f.totp)
			r.Verified = r.Verified[:1]
			expectGate(t, r, ChallengeRequired)
			a := r.Account.AfterReset(Credential{ID: "P", Version: 2}, true)
			if a.Enrolled() || a.RecoveryPending() || !a.Protected() {
				t.Fatal("reset failed to replace protection")
			}
			pw := a.Credentials[0].RotatedPassword(3, false)
			if !pw.Designated || len(pw.Anchors) != 0 {
				t.Fatal("rotation lost designation")
			}
			r = f.open(pw)
			r.Account.Marked = true
			expectGate(t, f.next(t, r, Enroll), Full)
			r = f.open(a.MailedPassword("P", 4))
			r.Account.Marked = true
			d := expectGate(t, r, Restricted)
			r.Use = Enroll
			r.Carried = d.Verdict.Assurance()
			r.Verified = nil
			expectGate(t, r, Refused)
		})
	}
	for _, id := range []string{"W12", "W15", "W16", "W17", "W18"} {
		t.Run(id+"/Gate", func(t *testing.T) {
			f := gateFixture()
			if id == "W18" {
				f.totp.Anchors = Anchors{f.q}
				f.password = f.link
			}
			factor := f.totp
			if id == "W17" || id == "W18" {
				r := f.next(t, f.open(f.password, f.totp), StepUp)
				r.Act = IssueRecoveryCodes
				d := expectGate(t, r, Full)
				factor = f.batch
				factor.Anchors = ProofAnchors(d.Verdict.Authority().Proofs)
				if !factor.Anchors.Equal(f.totp.Anchors) {
					t.Fatal("batch provenance")
				}
			}
			a := f.account(f.password, f.totp)
			pw := a.MailedPassword("P", 2)
			if id == "W15" {
				pw = AutoLink("G", "google", "", 1)
			}
			if id == "W16" {
				pw = AutoLink("L", "q", f.q, 1)
			}
			r := f.open(pw, factor)
			if id == "W17" || id == "W18" {
				r.Account.Credentials = append(r.Account.Credentials, f.totp)
			}
			if id == "W18" {
				r.Account.Credentials = append(r.Account.Credentials, f.link)
			}
			if !r.Account.RecoveryPending() {
				t.Fatal("missing recovery_pending")
			}
			r.Scope = f.x
			r.Policy.Binding = []Requirement{{Scope: f.x, Minimum: AAL2}}
			all := r.Verified
			r.Verified = all[:1]
			expectGate(t, r, ChallengeRequired)
			r.Verified = all
			if id == "W18" {
				d := expectGate(t, r, ChallengeRequired)
				if len(d.Changes) != 0 || !r.Account.RecoveryPending() {
					t.Fatal("anchored code cleared mail")
				}
				return
			}
			d := expectGate(t, r, Full)
			if len(d.Changes) != 1 || !d.Changes[0].Apply(&r.Account.Credentials[0]) || r.Account.RecoveryPending() {
				t.Fatal("mail did not clear on cleaner proof")
			}
			if id == "W16" && !r.Account.Credentials[0].Anchors.Equal(Anchors{f.q}) {
				t.Fatal("lost own provider")
			}
		})
	}
	t.Run("W20/Gate", func(t *testing.T) {
		f := gateFixture()
		a, b, c, z := f.totp, f.totp, f.totp, f.totp
		a.ID, b.ID, c.ID, z.ID = "a", "b", "c", "z"
		a.Anchors, b.Anchors, c.Anchors = Anchors{f.p}, Anchors{f.q}, Anchors{f.p, f.q}
		e := evaluation{gate: compiled, Request: f.open(c, a, b, z)}
		e.Scope = f.x
		for _, pair := range [][]Credential{{a, b}, {b, a}, {a, z}, {z, b}} {
			p, _ := e.narrow([]Proof{c.Proof(e.Now), pair[0].Proof(e.Now), pair[1].Proof(e.Now)})
			want := c.Anchors
			if pair[0].ID == "z" || pair[1].ID == "z" {
				want = Anchors{}
			}
			if !p[0].Anchors.Equal(want) {
				t.Fatal("proof order affected strict subset")
			}
		}
	})
	t.Run("W21/Gate", func(t *testing.T) {
		f := gateFixture()
		f.password.Anchors = Anchors{Mail}
		r := f.open(f.password, f.totp)
		change := expectGate(t, r, Full).Changes[0]
		next := r.Account.MailedPassword("P", 2)
		if change.Apply(&next) || !next.Anchors.Contains(Mail) {
			t.Fatal("replaced version changed")
		}
		next.Version = 1
		next.Anchors = Anchors{f.p}
		if change.Apply(&next) {
			t.Fatal("moved anchors changed")
		}
	})
	gateScopeWitnesses(t)
	landingWitnesses(t)
	gateStepWitnesses(t)
	gateProtectionWitnesses(t)
}

// Helpers construct resolved store inputs only. Expected outcomes are
// explicit at each call and all decisions come from the production gate.
type fixture struct {
	p, q                                string
	x, y                                Scope
	password, link, global, totp, batch Credential
}

func gateFixture() fixture {
	q := ProviderAnchor("X", "q")
	return fixture{
		p: ProviderAnchor("X", "p"), q: q, x: ScopeForOrg("X"), y: ScopeForOrg("Y"),
		password: Credential{ID: "P", Version: 1, Method: KindPassword, Level: AAL1, Anchors: Anchors{}},
		link:     Credential{ID: "L", Version: 1, Method: KindLink, Level: AAL1, Provider: "q", ProviderAnchor: q, Anchors: Anchors{q}},
		global:   Credential{ID: "G", Version: 1, Method: KindLink, Level: AAL1, Provider: "google", Anchors: Anchors{}},
		totp:     Credential{ID: "T", Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Transport: TransportClassical, Anchors: Anchors{}},
		batch:    Credential{ID: "R", Version: 1, Method: KindRecovery, Level: AAL2, Class: Symmetric, Algorithm: HMACSHA384, Transport: TransportPQ, Anchors: Anchors{}},
	}
}

func (f fixture) account(creds ...Credential) Account {
	return Account{Providers: Anchors{f.p, f.q}, Credentials: creds}
}

func (f fixture) open(creds ...Credential) Request {
	now := time.Unix(1_800_000_000, 0).UTC()
	r := Request{AccountID: "A", Root: "lineage", Use: Open, Scope: AccountScope(), Account: f.account(creds...), RecordsArmed: true, Now: now}
	for _, c := range creds {
		r.Verified = append(r.Verified, c.Proof(now))
	}
	return r
}

func (f fixture) next(t *testing.T, r Request, use Use) Request {
	t.Helper()
	d := expectGate(t, r, Full)
	r.Carried = d.Verdict.Assurance()
	r.Use = use
	r.Verified = nil
	return r
}

func expectGate(t *testing.T, r Request, want Outcome) Decision {
	t.Helper()
	d := Evaluate(r)
	if d.Outcome != want {
		t.Fatalf("gate returned %s for %s, want %s", d.Outcome, r.Use, want)
	}
	granted := want == Full || want == Restricted
	if granted != d.Verdict.ValidFor(r.AccountID, r.Root, r.Use, r.Scope) {
		t.Fatal("verdict validity disagrees with outcome")
	}
	if granted && d.Verdict.Restricted() != (want == Restricted) {
		t.Fatal("restriction disagrees with outcome")
	}
	return d
}

func gateScopeWitnesses(t *testing.T) {
	for _, id := range []string{"W32", "W39"} {
		t.Run(id+"/Gate", func(t *testing.T) {
			f := gateFixture()
			f.totp.Anchors = Anchors{f.q}
			r := f.open(f.link, f.totp)
			r.Scope = ScopeForTeam("Y", "TY")
			level := f.y
			if id == "W39" {
				r.Scope = ScopeForTeam("X", "TX")
				level = PlatformScope()
			}
			r.Policy.Binding = []Requirement{{Scope: level, Minimum: AAL2}}
			expectGate(t, r, Restricted)
			r.Scope = AccountScope()
			r.Policy.Binding = []Requirement{{Scope: r.Scope, Minimum: AAL2}}
			r = f.next(t, r, Rescope)
			r.Scope = ScopeForTeam("X", "TX")
			r.Policy.Binding = []Requirement{{Scope: f.x, Minimum: AAL2}}
			expectGate(t, r, Full)
		})
	}
	for _, id := range []string{"W35/Gate", "W136/Gate/Slice1"} {
		t.Run(id, func(t *testing.T) {
			f := gateFixture()
			r := f.open(f.password)
			r.Scope = ScopeForTeam("L", "TL")
			r = f.next(t, r, Renew)
			if id != "W35/Gate" {
				r.Use = Rescope
			}
			r.Scope = ScopeForTeam("Y", "TY")
			r.Policy.Binding = []Requirement{{Scope: f.y, Minimum: AAL2}}
			expectGate(t, r, Restricted)
		})
	}
	t.Run("W37/Gate", func(t *testing.T) {
		f := gateFixture()
		r := f.open(f.password, f.batch)
		r.Policy.Binding = []Requirement{{Scope: AccountScope(), Minimum: AAL2}}
		d := expectGate(t, r, Restricted)
		r.Use = Enroll
		r.Carried = d.Verdict.Assurance()
		r.Verified = nil
		d = expectGate(t, r, Restricted)
		if !d.Verdict.Authority().Met {
			t.Fatal("code did not prove enrolment")
		}
		got := f.open(f.password, f.totp)
		got.Policy = r.Policy
		expectGate(t, got, Full)
	})
	for _, id := range []string{"W19", "W48", "W54", "W98"} {
		t.Run(id+"/Gate/Slice1", func(t *testing.T) {
			f := gateFixture()
			r := f.next(t, f.open(f.password, f.totp), Check)
			r.Account.Credentials[1].Unusable = true
			expectGate(t, r, Restricted)
			r.PAT = true
			expectGate(t, r, Refused)
			r = f.open(r.Account.MailedPassword("P", 2))
			r.Account.Credentials = append(r.Account.Credentials, Credential{ID: "unknown", Method: "newer"})
			if !r.Account.RecoveryPending() {
				t.Fatal("unknown method treated as absent")
			}
			expectGate(t, r, Restricted)
		})
	}
	for _, id := range []string{"W30", "W33", "W115", "W166"} {
		t.Run(id+"/Gate/Slice1", func(t *testing.T) {
			f := gateFixture()
			primary := f.password
			if id == "W33" {
				primary = f.link
			}
			r := f.open(primary, f.totp)
			r.RecordsArmed = false
			expectGate(t, r, Full)
			r.Verified = r.Verified[:1]
			if !slices.Equal(expectGate(t, r, ChallengeRequired).Candidates, []string{"T"}) {
				t.Fatal("missing TOTP offer")
			}
		})
	}
	for _, id := range []string{"W52", "W61", "W150"} {
		t.Run(id+"/Gate/Slice1", func(t *testing.T) {
			f := gateFixture()
			r := f.open(f.password)
			r.Use = Check
			r.PAT = true
			r.Verified = nil
			r.Carried = LegacyAssurance(nil)
			expectGate(t, r, Full)
			r.Policy.Binding = []Requirement{{Scope: AccountScope(), Minimum: AAL2}}
			expectGate(t, r, Refused)
		})
	}
	for _, id := range []string{"W53", "W246"} {
		t.Run(id+"/Gate/Slice1", func(t *testing.T) {
			f := gateFixture()
			r := f.open(f.password, f.totp)
			r.Policy.Binding = []Requirement{{Scope: AccountScope(), Minimum: PhishingResistant}}
			d := expectGate(t, r, Restricted)
			if len(d.Candidates) > 0 {
				t.Fatal("offered unavailable method")
			}
			r.Policy.Binding[0].Minimum = AAL2
			expectGate(t, r, Full)
		})
	}
	for _, id := range []string{"W55", "W60", "W81", "W97", "W131", "W180"} {
		t.Run(id+"/Gate/Slice1", func(t *testing.T) {
			f := gateFixture()
			r := f.open(f.password, f.batch)
			r.Account.Credentials = append(r.Account.Credentials, f.totp)
			r.Policy.Binding = []Requirement{{Scope: AccountScope(), Minimum: AAL2}}
			expectGate(t, r, Full)
			r.Scope = f.y
			r.Policy.Binding[0].Scope = f.y
			r.Policy.Levels = map[Scope]Acceptance{f.y: {RequirePQTransport: true}}
			expectGate(t, r, Restricted)
			r.Scope = AccountScope()
			r.Policy.Binding[0].Scope = AccountScope()
			r.Account.Credentials = r.Account.Credentials[:2]
			expectGate(t, r, Restricted)
		})
	}
	for _, id := range []string{"W38", "W140", "W152", "W165", "W184"} {
		t.Run(id+"/Gate/Slice1", func(t *testing.T) {
			f := gateFixture()
			f.totp.Class, f.totp.Algorithm = SymmetricLegacy, SHA1
			r := f.open(f.password, f.totp)
			d := expectGate(t, r, Full)
			proof := d.Verdict.Assurance().Proofs[1]
			if proof.Class != SymmetricLegacy || proof.Algorithm != SHA1 || proof.Transport != TransportClassical {
				t.Fatal("method metadata changed")
			}
			r = f.open(f.password, f.batch)
			if expectGate(t, r, Full).Verdict.Assurance().Proofs[1].Transport != TransportPQ {
				t.Fatal("batch lost its transport")
			}
		})
	}
}
