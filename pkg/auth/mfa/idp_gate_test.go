package mfa

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

var mfNow = evidenceAt.Add(time.Hour)

// consumerWorld is org Y requiring aal2 of its members, an account holding
// the password and link L to Y's flagged provider p, with step-ups armed.
// A link proof carrying the test evidence is multi-factor there; a hint
// row for L lends it to projections.
type consumerWorld struct {
	y      Scope
	snap   Snapshot
	facts  Facts
	policy Policy
	// deployment makes L a link to the deployment provider sso, whose
	// proofs carry no anchor and so count at the account level too.
	deployment bool
}

// deploymentTrust and deploymentEvidence are the fixture's trust and
// evidence for the deployment provider sso.
func deploymentTrust() IdPTrust {
	t := testTrust()
	t.Key = DeploymentKey("sso")
	return t
}

func deploymentEvidence() IdPEvidence {
	ev := testEvidence()
	ev.Provider, ev.TrustKey = "sso", DeploymentKey("sso")
	return ev
}

func (w consumerWorld) link() Credential {
	if w.deployment {
		return Credential{ID: "L", Version: 1, Method: KindLink, Level: AAL1, Provider: "sso", Anchors: Anchors{}}
	}
	return openingLink("L")
}

func (w consumerWorld) evidence() IdPEvidence {
	if w.deployment {
		return deploymentEvidence()
	}
	return testEvidence()
}

// proof is a fresh proof of L, with the world's evidence when ev holds.
func (w consumerWorld) proof(ev bool) Proof {
	p := w.link().Proof(mfNow.Add(-time.Minute))
	p.AssertedTime = true
	if ev {
		e := w.evidence()
		p.IdP = &e
	}
	return p
}

func newConsumerWorld(t *testing.T, hint bool, extra ...Credential) consumerWorld {
	t.Helper()
	return buildConsumerWorld(t, false, hint, extra...)
}

func newDeploymentWorld(t *testing.T, hint bool, extra ...Credential) consumerWorld {
	t.Helper()
	return buildConsumerWorld(t, true, hint, extra...)
}

func buildConsumerWorld(t *testing.T, deployment, hint bool, extra ...Credential) consumerWorld {
	t.Helper()
	w := consumerWorld{deployment: deployment}
	y := ScopeForOrg(idpOrg)
	snap := Snapshot{Current: map[string]Revision{
		"platform":    {Key: "platform", Scope: PlatformScope(), Policy: PolicySpec{}},
		y.PolicyKey(): {Key: y.PolicyKey(), Scope: y, Policy: requireRole("org:member", AAL2)},
	}}
	pw := Credential{ID: "password", Version: 1, Method: KindPassword, Level: AAL1, Anchors: Anchors{}}
	lt := testTrust()
	if deployment {
		lt = deploymentTrust()
	}
	a := Account{Credentials: append([]Credential{pw, w.link()}, extra...), Providers: Anchors{idpAnchor()},
		IdPTrust: map[string]IdPTrust{"L": lt}}
	if hint {
		ev := w.evidence()
		a.IdPEvidence = map[string]LinkEvidence{"L": {Version: 1, Evidence: ev, FirstSeen: ev.VerifiedAt}}
	}
	f := Facts{Account: a, Memberships: []Membership{{y, "org:member"}}, StepUpArmed: true}
	w.y, w.snap, w.facts = y, snap, f
	w.policy = resolved(snap, f, y, "", mfNow)
	if len(w.policy.Binding) == 0 {
		t.Fatal("fixture: org Y binds nothing")
	}
	return w
}

// linkProof is a fresh proof of the org world's L.
func linkProof(ev bool) Proof { return consumerWorld{}.proof(ev) }

func (w consumerWorld) open(primary Proof) Request {
	return Request{AccountID: "A", Root: "lineage", Use: Open, Scope: w.y, Account: w.facts.Account, Policy: w.policy,
		RecordsArmed: true, StepUpArmed: w.facts.StepUpArmed, Now: mfNow, Verified: []Proof{primary}}
}

func passwordProof() Proof {
	return Proof{FactorID: "password", FactorVersion: 1, Method: KindPassword, Level: AAL1, At: mfNow.Add(-time.Minute), Anchors: Anchors{}}
}

// TestMultiFactorConsumers holds every consumer of the derived
// multi-factor level (ADR-191 §2 Rule 8; W145, W33, W100, W158, W88,
// W244), each against its flag-off or unarmed twin, and pins the
// deliberate non-consumers.
func TestMultiFactorConsumers(t *testing.T) {
	t.Run("Landing", func(t *testing.T) {
		w := newConsumerWorld(t, false)
		if d := Evaluate(w.open(linkProof(true))); d.Outcome != Full {
			t.Fatalf("a multi-factor link sign-in into an aal2 org lands %s", d.Outcome)
		}
		if d := Evaluate(w.open(linkProof(false))); d.Outcome == Full {
			t.Fatal("a link sign-in without evidence lands full")
		}
		unarmed := w.open(linkProof(true))
		unarmed.StepUpArmed = false
		if d := Evaluate(unarmed); d.Outcome == Full {
			t.Fatal("a link proof counts multi-factor before step-ups are armed")
		}
	})
	t.Run("W145/Opening", func(t *testing.T) {
		totp := Credential{ID: "T", Version: 1, Method: KindTOTP, Class: Symmetric, Algorithm: SHA512, Level: AAL2, Anchors: Anchors{}}
		w := newDeploymentWorld(t, false, totp)
		if d := Evaluate(w.open(w.proof(true))); d.Outcome != Full {
			t.Fatalf("a multi-factor link sign-in of an enrolled account asks Rule 11's factor: %s %v", d.Outcome, d.Candidates)
		}
		org := newConsumerWorld(t, false, totp)
		if d := Evaluate(org.open(org.proof(true))); d.Outcome != ChallengeRequired {
			t.Fatalf("an org provider's link, which counts nowhere at the account level, skips Rule 11: %s", d.Outcome)
		}
		d := Evaluate(w.open(w.proof(false)))
		if d.Outcome != ChallengeRequired || !slices.Equal(d.Candidates, []string{"T"}) {
			t.Fatalf("a link sign-in without evidence: %s %v, want the held factor asked", d.Outcome, d.Candidates)
		}
		for _, p := range d.Verdict.Assurance().Proofs {
			if p.RiskSkipped {
				t.Fatal("a multi-factor opening marks a skipped factor")
			}
		}
	})
	t.Run("W244/Offers", func(t *testing.T) {
		w := newConsumerWorld(t, true)
		d := Evaluate(w.open(passwordProof()))
		if d.Outcome != ChallengeRequired || !slices.Contains(d.Candidates, "L") || !slices.Equal(d.Alone, []string{"L"}) {
			t.Fatalf("a password sign-in with a describing hint: %s %v alone %v, want L offered alone", d.Outcome, d.Candidates, d.Alone)
		}
		t.Run("AloneWithinCandidates", func(t *testing.T) {
			for _, id := range d.Alone {
				if !slices.Contains(d.Candidates, id) {
					t.Fatalf("alone %v outside candidates %v", d.Alone, d.Candidates)
				}
			}
		})
		noHint := newConsumerWorld(t, false)
		if d := Evaluate(noHint.open(passwordProof())); len(d.Alone) != 0 || slices.Contains(d.Candidates, "L") {
			t.Fatalf("without a hint the link is offered: %v alone %v", d.Candidates, d.Alone)
		}
		unarmed := w.open(passwordProof())
		unarmed.StepUpArmed = false
		if d := Evaluate(unarmed); len(d.Alone) != 0 {
			t.Fatalf("a link is offered alone before step-ups are armed: %v", d.Alone)
		}
	})
	t.Run("W88/Authorize", func(t *testing.T) {
		w := newDeploymentWorld(t, false)
		step := func(ev bool) Request {
			r := w.open(w.proof(ev))
			r.Use, r.Category = StepUp, AccountSecurity
			r.Scope = AccountScope()
			r.Policy.Binding = nil
			r.Policy.Minimum = AAL2
			r.Carried = Assurance{Version: AssuranceVersion, Proofs: []Proof{{FactorID: "password", FactorVersion: 1, Method: KindPassword, Level: AAL1, At: mfNow.Add(-time.Hour), Anchors: Anchors{}, Challenge: 1, Opening: true}}}
			return r
		}
		if d := Evaluate(step(true)); d.Outcome != Full {
			t.Fatalf("an aal2 step-up through a multi-factor link answers %s", d.Outcome)
		}
		if d := Evaluate(step(false)); d.Outcome == Full {
			t.Fatal("an aal2 step-up through a link without evidence passes")
		}
	})
	t.Run("W158/StepCandidates", func(t *testing.T) {
		for _, hint := range []bool{false, true} {
			w := newDeploymentWorld(t, hint)
			r := w.open(passwordProof())
			r.Use, r.Category, r.Scope, r.Verified = StepUp, AccountSecurity, AccountScope(), nil
			r.Policy.Binding, r.Policy.Minimum = nil, AAL2
			r.Carried = Assurance{Version: AssuranceVersion, Proofs: []Proof{{FactorID: "password", FactorVersion: 1, Method: KindPassword, Level: AAL1, At: mfNow.Add(-time.Hour), Anchors: Anchors{}, Challenge: 1, Opening: true}}}
			d := Evaluate(r)
			if d.Outcome != StepUpRequired || slices.Contains(d.Candidates, "L") != hint {
				t.Fatalf("hint %t: %s %v, want L asked only through its hint", hint, d.Outcome, d.Candidates)
			}
		}
	})
	t.Run("Meets", func(t *testing.T) {
		w := newConsumerWorld(t, false)
		e := evaluation{Request: w.open(linkProof(true)), gate: compiled}
		p := linkProof(true)
		if !e.meets(Requirement{Scope: w.y, Minimum: AAL2}, []Proof{p}) {
			t.Fatal("a multi-factor link alone does not meet aal2")
		}
		if e.meets(Requirement{Scope: w.y, Minimum: PhishingResistant}, []Proof{p}) {
			t.Fatal("a multi-factor link alone meets phishing_resistant")
		}
	})
	t.Run("InventoryFloor", func(t *testing.T) {
		w := newConsumerWorld(t, true)
		if got := w.policy.inventoryFloor(w.facts, w.y, mfNow, AAL2); got != AAL2 {
			t.Fatalf("the floor with a describing hint is %q, want aal2", got)
		}
		unarmed := w.facts
		unarmed.StepUpArmed = false
		if got := w.policy.inventoryFloor(unarmed, w.y, mfNow, AAL2); got == AAL2 {
			t.Fatal("the floor counts the link before step-ups are armed")
		}
	})
	t.Run("Deadline", func(t *testing.T) {
		w := newConsumerWorld(t, true)
		after := w.facts
		after.Account = after.Account.withIdPTrust(func(_ string, lt IdPTrust) (IdPTrust, bool) {
			lt.Flagged = false
			return lt, true
		})
		var line Timeline
		w.snap.ApplyLoss(&line, w.facts, after, mfNow, EligibilityLoss)
		d := line.deadline(w.y.PolicyKey())
		if !d.Since.Equal(mfNow) {
			t.Fatalf("a flag-off dated its loss at %v, want %v", d.Since, mfNow)
		}
		var quiet Timeline
		unarmed, unarmedAfter := w.facts, after
		unarmed.StepUpArmed, unarmedAfter.StepUpArmed = false, false
		w.snap.ApplyLoss(&quiet, unarmed, unarmedAfter, mfNow, EligibilityLoss)
		if d := quiet.deadline(w.y.PolicyKey()); !d.Since.IsZero() {
			t.Fatalf("a flag-off before step-ups are armed dated a loss at %v", d.Since)
		}
	})
	t.Run("NonConsumers", func(t *testing.T) {
		t.Run("HeldSecond", func(t *testing.T) {
			w := newConsumerWorld(t, true)
			e := evaluation{Request: w.open(linkProof(true)), gate: compiled}
			if e.heldSecond(Requirement{Scope: w.y, Minimum: AAL2}) {
				t.Fatal("a multi-factor link stands for a held second factor")
			}
		})
		t.Run("LandingWithoutAHeldFactor", func(t *testing.T) {
			unusable := Credential{ID: "T", Version: 1, Method: KindTOTP, Class: Symmetric, Algorithm: SHA512, Level: AAL2, Anchors: Anchors{}, Unusable: true}
			w := newConsumerWorld(t, false, unusable)
			if d := Evaluate(w.open(linkProof(true))); d.Outcome != Restricted {
				t.Fatalf("an enrolled account with no usable held factor lands %s through a multi-factor link", d.Outcome)
			}
		})
		t.Run("StoredLevel", func(t *testing.T) {
			w := newConsumerWorld(t, false)
			d := Evaluate(w.open(linkProof(true)))
			proofs := d.Verdict.Assurance().Proofs
			if len(proofs) == 0 || proofs[0].Level != AAL1 || proofs[0].IdP == nil {
				t.Fatalf("the verdict's link proof %+v, want aal1 carrying its evidence", proofs)
			}
		})
	})
}

// TestLinkProofLevelNeverStored: a link proof's level is aal1 whatever the
// credential says; aal2 exists only as the evaluation's level (I1).
func TestLinkProofLevelNeverStored(t *testing.T) {
	c := openingLink("L")
	c.Level = AAL2
	if p := c.Proof(mfNow); p.Level != AAL1 || p.IdP != nil {
		t.Fatalf("a link credential's proof is %+v, want aal1 without evidence", p)
	}
}

// TestReadPathRefusesEvidence: evidence rides only on a link proof, in its
// minted shape, of the verified credential's provider, and projected only
// in a trial; a stored assurance or binding never carries otherwise.
func TestReadPathRefusesEvidence(t *testing.T) {
	w := newConsumerWorld(t, false)
	for _, tc := range []struct {
		name string
		edit func(*Request)
	}{
		{"OnPassword", func(r *Request) { ev := testEvidence(); r.Verified[0] = passwordProof(); r.Verified[0].IdP = &ev }},
		{"Invalid", func(r *Request) { r.Verified[0].IdP.AMR = nil }},
		{"OtherProvider", func(r *Request) { r.Verified[0].IdP.Provider = "q" }},
		{"OtherTrustKey", func(r *Request) { r.Verified[0].IdP.TrustKey = OrgKey(idpOrg, "q") }},
		{"ProjectedOutsideATrial", func(r *Request) { r.Verified[0].IdP.Projected = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := w.open(linkProof(true))
			tc.edit(&r)
			if d := Evaluate(r); d.Outcome != Refused {
				t.Fatalf("an evaluation accepts it: %s", d.Outcome)
			}
		})
	}
	t.Run("ProjectedInATrial", func(t *testing.T) {
		r := w.open(linkProof(true))
		r.Verified[0].IdP.Projected = true
		r.projection = true
		if d := Evaluate(r); d.Outcome != Full {
			t.Fatalf("a trial refuses projected evidence: %s", d.Outcome)
		}
	})
	t.Run("Carried", func(t *testing.T) {
		for name, edit := range map[string]func(*IdPEvidence){
			"Invalid":   func(e *IdPEvidence) { e.Binding = "" },
			"Projected": func(e *IdPEvidence) { e.Projected = true },
		} {
			r := w.open(linkProof(true))
			r.Use, r.Verified = Renew, nil
			p := linkProof(true)
			p.Challenge, p.Opening = 1, true
			edit(p.IdP)
			r.Carried = Assurance{Version: AssuranceVersion, Proofs: []Proof{p}}
			if d := Evaluate(r); d.Outcome != Refused {
				t.Fatalf("%s carried evidence accepted: %s", name, d.Outcome)
			}
		}
		r := w.open(linkProof(true))
		r.Use, r.Verified = Renew, nil
		p := passwordProof()
		p.Challenge, p.Opening = 1, true
		ev := testEvidence()
		p.IdP = &ev
		r.Carried = Assurance{Version: AssuranceVersion, Proofs: []Proof{p}}
		if d := Evaluate(r); d.Outcome != Refused {
			t.Fatalf("evidence carried on a password proof accepted: %s", d.Outcome)
		}
	})
	t.Run("Binding", func(t *testing.T) {
		b := Binding{UserID: "A", Root: "lineage", Use: Open, Scope: w.y, Primary: linkProof(true)}
		if !b.valid() {
			t.Fatal("a link primary with evidence is refused")
		}
		pw := passwordProof()
		ev := testEvidence()
		pw.IdP = &ev
		b.Primary = pw
		if b.valid() {
			t.Fatal("a password primary with evidence is accepted")
		}
		b.Primary = linkProof(true)
		b.Primary.IdP.KeyClasses = nil
		if b.valid() {
			t.Fatal("invalid evidence on a binding is accepted")
		}
	})
	t.Run("SameProofComparesEvidence", func(t *testing.T) {
		a, b := linkProof(true), linkProof(true)
		if !sameProof(a, b) {
			t.Fatal("equal evidence differs")
		}
		b.IdP.AMR = []string{"hwk"}
		if sameProof(a, b) {
			t.Fatal("other evidence content is the same proof")
		}
		b = linkProof(false)
		if sameProof(a, b) {
			t.Fatal("a proof without evidence is the same proof")
		}
	})
}

// TestContinueCarriesAlone: a continuation offers its own evaluation's
// alone links (I-O4). A sign-in through link L1, whose provider is not
// flagged, owes the designated password, then org Y's aal2: only L2, a
// flagged link whose hint describes its provider, meets it alone.
func TestContinueCarriesAlone(t *testing.T) {
	for _, tc := range []struct {
		name    string
		armed   bool
		carried bool
	}{{"Carried", true, true}, {"Dropped", false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			now := mfNow
			coord := credentialtx.SharedMemory()
			store := NewMemoryStore(coord)
			svc, err := NewService(store, mfaRing(t, "k1"), Options{Now: func() time.Time { return now }, RecordsArmed: func() bool { return true }})
			if err != nil {
				t.Fatal(err)
			}
			l1 := Credential{ID: "L1", Version: 1, Method: KindLink, Level: AAL1, Provider: "q", ProviderAnchor: ProviderAnchor(idpOrg, "q"), Anchors: Anchors{ProviderAnchor(idpOrg, "q")}}
			l2 := openingLink("L2")
			w := newConsumerWorld(t, false, l1, l2)
			w.facts.Account.IdPTrust = map[string]IdPTrust{"L2": testTrust()}
			ev := testEvidence()
			w.facts.Account.IdPEvidence = map[string]LinkEvidence{"L2": {Version: 1, Evidence: ev, FirstSeen: ev.VerifiedAt}}
			w.facts.Account.Providers = Anchors{idpAnchor(), ProviderAnchor(idpOrg, "q")}
			w.facts.StepUpArmed = tc.armed
			w.policy = resolved(w.snap, w.facts, w.y, "", now)
			primary := l1.Proof(now.Add(-time.Minute))
			primary.AssertedTime, primary.Opening, primary.Challenge = true, true, 1
			b := Binding{UserID: "A", Root: "lineage", Use: Open, Scope: w.y, Primary: primary}
			pw := w.facts.Account.Credentials[0]
			var first Prompt
			if err := coord.Run(t.Context(), func(ctx context.Context) error {
				first, err = svc.Challenge(ctx, b, []Credential{pw}, nil)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			prepared, err := svc.PreparePassword(t.Context(), first.Ticket, "password", func(Binding, Choice) (Proof, error) {
				return passwordProof(), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			r := Request{AccountID: "A", Root: "lineage", Use: Open, Scope: w.y, Account: w.facts.Account, Policy: w.policy,
				RecordsArmed: true, StepUpArmed: tc.armed, Now: now}
			var next Prompt
			err = coord.Run(t.Context(), func(ctx context.Context) error {
				next, err = prepared.Continue(ctx, prepared.Binding(), r)
				return err
			})
			if !tc.carried {
				if err == nil {
					t.Fatalf("a continuation offers %v without an alone link", next.Factors)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(next.Factors) != 1 || next.Factors[0].ID != "L2" {
				t.Fatalf("the continuation offers %+v, want L2", next.Factors)
			}
			if _, _, _, err := svc.LinkChallenge(t.Context(), next.Ticket, "L2"); err != nil {
				t.Fatalf("the continuation's alone link is refused at its reader: %v", err)
			}
		})
	}
}

// TestMultiFactorConsumersEnrolled holds row 2 (owed): an enrolled
// account owes a held factor, which a multi-factor link proof stands for.
func TestMultiFactorConsumersEnrolled(t *testing.T) {
	totp := Credential{ID: "T", Version: 1, Method: KindTOTP, Class: Symmetric, Algorithm: SHA512, Level: AAL2, Anchors: Anchors{}}
	w := newDeploymentWorld(t, false, totp)
	step := func(ev bool) Request {
		r := w.open(w.proof(ev))
		r.Use, r.Category, r.Scope = StepUp, AccountSecurity, AccountScope()
		r.Policy.Binding, r.Policy.Minimum = nil, AAL2
		r.Carried = Assurance{Version: AssuranceVersion, Proofs: []Proof{{FactorID: "password", FactorVersion: 1, Method: KindPassword, Level: AAL1, At: mfNow.Add(-time.Hour), Anchors: Anchors{}, Challenge: 1, Opening: true}}}
		return r
	}
	t.Run("W88/AuthorizeEnrolled", func(t *testing.T) {
		if d := Evaluate(step(true)); d.Outcome != Full {
			t.Fatalf("an enrolled account's step-up through a multi-factor link answers %s", d.Outcome)
		}
		if d := Evaluate(step(false)); d.Outcome == Full {
			t.Fatal("an enrolled account's step-up through a single-factor link passes")
		}
	})
}

// TestMultiFactorConsumersProfiles: the offer search groups credentials
// by profile, which reads each link's trust and hint by value: two links
// alike but for their hint are judged apart.
func TestMultiFactorConsumersProfiles(t *testing.T) {
	l2 := Credential{ID: "L2", Version: 1, Method: KindLink, Level: AAL1, Provider: "sso", Anchors: Anchors{}}
	w := newDeploymentWorld(t, true, l2)
	w.facts.Account.IdPTrust = map[string]IdPTrust{"L": deploymentTrust(), "L2": deploymentTrust()}
	w.policy = resolved(w.snap, w.facts, w.y, "", mfNow)
	t.Run("W244/ProfileReadsTheHint", func(t *testing.T) {
		d := Evaluate(w.open(passwordProof()))
		if !slices.Equal(d.Alone, []string{"L"}) {
			t.Fatalf("alone %v, want L, the only link whose hint describes its provider", d.Alone)
		}
	})
}

// TestIssueRefusesProjectedBinding: no ticket is issued on a binding that
// holds projected evidence (a trial's continuation).
func TestIssueRefusesProjectedBinding(t *testing.T) {
	coord := credentialtx.SharedMemory()
	svc, err := NewService(NewMemoryStore(coord), mfaRing(t, "k1"), Options{Now: func() time.Time { return mfNow }, RecordsArmed: func() bool { return true }})
	if err != nil {
		t.Fatal(err)
	}
	w := newDeploymentWorld(t, false)
	primary := w.proof(true)
	primary.IdP.Projected = true
	primary.Opening, primary.Challenge = true, 1
	b := Binding{UserID: "A", Root: "lineage", Use: Open, Scope: w.y, Primary: primary}
	pw := Credential{ID: "password", Version: 1, Method: KindPassword, Level: AAL1, Anchors: Anchors{}}
	err = coord.Run(t.Context(), func(ctx context.Context) error {
		_, err := svc.Challenge(ctx, b, []Credential{pw}, nil)
		return err
	})
	if !errors.Is(err, ErrExpiredChallenge) {
		t.Fatalf("a ticket issued on projected evidence: %v", err)
	}
}

// TestCredentialProfileReadsWhatDecides: two links alike for every
// decision are one profile whatever their hints' watermarks and first
// sights, their birth cursors or their on-history; a different content
// or flag splits them (the search's work stays linear in its links).
func TestCredentialProfileReadsWhatDecides(t *testing.T) {
	w := newDeploymentWorld(t, true)
	r := w.open(passwordProof())
	link := w.link()
	base := credentialProfile(r, link, "", nil)
	edit := func(f func(*Account)) string {
		r := w.open(passwordProof())
		a := r.Account
		a.IdPTrust = map[string]IdPTrust{"L": a.IdPTrust["L"]}
		a.IdPEvidence = map[string]LinkEvidence{"L": a.IdPEvidence["L"].Clone()}
		f(&a)
		r.Account = a
		return credentialProfile(r, link, "", nil)
	}
	same := map[string]func(*Account){
		"Watermark": func(a *Account) {
			h := a.IdPEvidence["L"]
			h.Evidence.VerifiedAt = h.Evidence.VerifiedAt.Add(time.Hour)
			a.IdPEvidence["L"] = h
		},
		"FirstSeen": func(a *Account) {
			h := a.IdPEvidence["L"]
			h.FirstSeen = h.FirstSeen.Add(-time.Hour)
			a.IdPEvidence["L"] = h
		},
		"SigningKey": func(a *Account) {
			h := a.IdPEvidence["L"]
			h.Evidence.KeyID, h.Evidence.Alg, h.Evidence.JWKSURL, h.Evidence.ACR = "k2", "RS512", "https://idp.example/keys2", "urn:acr"
			a.IdPEvidence["L"] = h
		},
		"Cursors": func(a *Account) {
			lt := a.IdPTrust["L"]
			lt.From, lt.ChangeSeq, lt.OnHistory, lt.Assessable = 9, 12, true, false
			a.IdPTrust["L"] = lt
		},
	}
	for name, f := range same {
		if got := edit(f); got != base {
			t.Errorf("%s splits the profile", name)
		}
	}
	apart := map[string]func(*Account){
		"Content":   func(a *Account) { h := a.IdPEvidence["L"]; h.Evidence.AMR = []string{"hwk"}; a.IdPEvidence["L"] = h },
		"Flag":      func(a *Account) { lt := a.IdPTrust["L"]; lt.Flagged = false; a.IdPTrust["L"] = lt },
		"Epoch":     func(a *Account) { lt := a.IdPTrust["L"]; lt.Epoch++; a.IdPTrust["L"] = lt },
		"NoHint":    func(a *Account) { a.IdPEvidence = nil },
		"Transport": func(a *Account) { lt := a.IdPTrust["L"]; lt.TransportOK = false; a.IdPTrust["L"] = lt },
		"Vouched":   func(a *Account) { lt := a.IdPTrust["L"]; lt.PlaintextAllowed = true; a.IdPTrust["L"] = lt },
		"Shape":     func(a *Account) { h := a.IdPEvidence["L"]; h.Evidence.AMRMalformed = true; a.IdPEvidence["L"] = h },
	}
	for name, f := range apart {
		if got := edit(f); got == base {
			t.Errorf("%s does not split the profile", name)
		}
	}
	// A verified proof's evidence in its minted shape and out of it (a
	// sub-millisecond mint clock, which prepare refuses) are two set keys.
	ps := newProfiles(r, "")
	minted := w.proof(true)
	off := w.proof(true)
	off.IdP.VerifiedAt = off.IdP.VerifiedAt.Add(time.Microsecond)
	if ps.proof(minted) == ps.proof(off) {
		t.Error("a verified proof's evidence out of its minted shape shares its set key")
	}
}

// TestOfferReadsEachEvidenceField: of two links of one provider whose hints
// differ in one field, only the one whose evidence stands is offered alone.
// A profile that dropped the field would offer both.
func TestOfferReadsEachEvidenceField(t *testing.T) {
	for name, edit := range map[string]func(*IdPEvidence){
		"Issuer":     func(ev *IdPEvidence) { ev.Issuer = "https://former.example" },
		"Binding":    func(ev *IdPEvidence) { ev.Binding = "binding-digest-former" },
		"Epoch":      func(ev *IdPEvidence) { ev.Epoch-- },
		"KeyUse":     func(ev *IdPEvidence) { ev.KeyUse = "" },
		"KeyClasses": func(ev *IdPEvidence) { ev.KeyClasses = []Class{ClassLegacy} },
		"AMR":        func(ev *IdPEvidence) { ev.AMR = []string{"pwd"} },
		"Transport":  func(ev *IdPEvidence) { ev.ExchangeHTTPS = false },
	} {
		w := newDeploymentWorld(t, true, Credential{ID: "L2", Version: 1, Method: KindLink, Level: AAL1, Provider: "sso", Anchors: Anchors{}})
		w.facts.Account.IdPTrust = map[string]IdPTrust{"L": deploymentTrust(), "L2": deploymentTrust()}
		stands := w.facts.Account.IdPEvidence["L"]
		other := stands.Clone()
		edit(&other.Evidence)
		if !other.Evidence.valid() {
			t.Fatalf("%s: the fixture is out of its minted shape", name)
		}
		w.facts.Account.IdPEvidence = map[string]LinkEvidence{"L": stands, "L2": other}
		w.policy = resolved(w.snap, w.facts, w.y, "", mfNow)
		if d := Evaluate(w.open(passwordProof())); !slices.Equal(d.Alone, []string{"L"}) {
			t.Errorf("%s: offered alone %v, want L", name, d.Alone)
		}
	}
}

// TestProjectionLendsTheLinksOwnEvidence: whatever holds it, the request's
// proofs or the hint row, evidence of another provider or trust key is not
// lent to a link's fresh answer.
func TestProjectionLendsTheLinksOwnEvidence(t *testing.T) {
	w := newDeploymentWorld(t, true)
	link := w.link()
	for name, edit := range map[string]func(*IdPEvidence){
		"Own":      func(*IdPEvidence) {},
		"Provider": func(ev *IdPEvidence) { ev.Provider = "other" },
		"TrustKey": func(ev *IdPEvidence) { ev.TrustKey = DeploymentKey("other") },
	} {
		p := w.proof(true)
		edit(p.IdP)
		hint := LinkEvidence{Version: link.Version, Evidence: *p.IdP.Clone()}
		for holder, r := range map[string]Request{
			"Verified": {Verified: []Proof{p}},
			"Carried":  {Carried: Assurance{Proofs: []Proof{p}}},
			"Hint":     {Account: Account{IdPEvidence: map[string]LinkEvidence{link.ID: hint}}},
		} {
			r.Now = mfNow
			if lent := (evaluation{Request: r}).projected(link).IdP != nil; lent != (name == "Own") {
				t.Errorf("%s evidence held by %s: lent %t", name, holder, lent)
			}
		}
	}
}

// TestProjectionAndCarriedEvidenceShape: a hint lends no evidence outside
// its minted shape, and no carried assurance, a post-claim one included,
// hands a verdict misplaced, invalid or projected evidence (I5).
func TestProjectionAndCarriedEvidenceShape(t *testing.T) {
	t.Run("InvalidHintLendsNothing", func(t *testing.T) {
		w := newDeploymentWorld(t, true)
		row := w.facts.Account.IdPEvidence["L"]
		row.Evidence.KeyClasses = nil
		w.facts.Account.IdPEvidence = map[string]LinkEvidence{"L": row}
		w.policy = resolved(w.snap, w.facts, w.y, "", mfNow)
		if d := Evaluate(w.open(passwordProof())); len(d.Alone) != 0 {
			t.Fatalf("an invalid hint offers the link alone: %v", d.Alone)
		}
		if got := w.policy.inventoryFloor(w.facts, w.y, mfNow, AAL2); got == AAL2 {
			t.Fatal("an invalid hint floors the account at aal2")
		}
		if p := (evaluation{Request: w.open(passwordProof())}).projected(w.link()); p.IdP != nil {
			t.Fatalf("an invalid hint is projected: %+v", p.IdP)
		}
	})
	t.Run("HintOfAnotherKeyLendsNothing", func(t *testing.T) {
		for name, edit := range map[string]func(*IdPEvidence){
			"Provider": func(ev *IdPEvidence) { ev.Provider = "q" },
			"TrustKey": func(ev *IdPEvidence) { ev.TrustKey = OrgKey(idpOrg, "q") },
		} {
			w := newDeploymentWorld(t, true)
			row := w.facts.Account.IdPEvidence["L"].Clone()
			edit(&row.Evidence)
			w.facts.Account.IdPEvidence = map[string]LinkEvidence{"L": row}
			r := w.open(passwordProof())
			if p := (evaluation{Request: r}).projected(w.link()); p.IdP != nil {
				t.Fatalf("%s: a hint of another key is projected: %+v", name, p.IdP)
			}
		}
	})
	t.Run("PostClaimCarriesNoProjectedEvidence", func(t *testing.T) {
		w := newDeploymentWorld(t, false)
		for name, edit := range map[string]func(*Proof){
			"Projected": func(p *Proof) { p.IdP.Projected = true },
			"Invalid":   func(p *Proof) { p.IdP.Binding = "" },
			"OnPassword": func(p *Proof) {
				ev := *p.IdP
				*p = passwordProof()
				p.IdP = &ev
			},
		} {
			r := w.open(w.proof(false))
			r.Use, r.Verified = Renew, nil
			p := w.proof(true)
			p.Challenge, p.Opening = 1, true
			edit(&p)
			r.Carried = Assurance{Version: AssuranceVersion, PostClaim: true, Proofs: []Proof{p}}
			if d := Evaluate(r); d.Outcome != Refused {
				t.Fatalf("%s evidence in a post-claim assurance: %s", name, d.Outcome)
			}
		}
	})
}

// TestAnswerableLinkAnswerContinues: a step-up ticket accepts a link
// whose projected answer carries evidence and needs a held factor after
// it: the continuation that verifies the projected proof is a trial.
func TestAnswerableLinkAnswerContinues(t *testing.T) {
	totp := Credential{ID: "T", Version: 1, Method: KindTOTP, Class: Symmetric, Algorithm: SHA512, Level: AAL2, Anchors: Anchors{}}
	w := newDeploymentWorld(t, true, totp)
	lt := deploymentTrust()
	lt.Flagged = false
	w.facts.Account.IdPTrust = map[string]IdPTrust{"L": lt}
	// Under org Y's aal2 the TOTP completes alone and is a completion, so
	// the link is offered as a first answer the TOTP continues.
	action := Action{Operation: "op", Target: "t", Scope: w.y, Use: StepUp, Category: AccountSecurity}
	carried := Proof{FactorID: "password", FactorVersion: 1, Method: KindPassword, Level: AAL1, At: mfNow.Add(-time.Hour), Anchors: Anchors{}, Challenge: 1, Opening: true}
	r := Request{AccountID: "A", Root: "lineage", Use: StepUp, Category: AccountSecurity, Scope: w.y, Action: action, Policy: w.policy,
		Account: w.facts.Account, RecordsArmed: true, StepUpArmed: true, Now: mfNow,
		Carried: Assurance{Version: AssuranceVersion, Proofs: []Proof{carried}}}
	b := Binding{UserID: "A", Root: "lineage", Use: StepUp, Scope: w.y, Category: AccountSecurity, Primary: carried,
		Step: &StepBinding{Action: action, AccessExpires: mfNow.Add(time.Hour)}}
	if p := (evaluation{Request: r}).projected(w.link()); p.IdP == nil {
		t.Fatal("fixture: the link's projection carries no evidence")
	}
	svc, err := NewService(NewMemoryStore(credentialtx.SharedMemory()), mfaRing(t, "k1"), Options{Now: func() time.Time { return mfNow }, RecordsArmed: func() bool { return true }})
	if err != nil {
		t.Fatal(err)
	}
	ids, _ := svc.Answerable(b, r)
	if !slices.Contains(ids, "L") || !slices.Contains(ids, "T") {
		t.Fatalf("the ticket accepts %v, want the link (continued by the TOTP) and the TOTP", ids)
	}
}
