package mfa

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// TestLinkProofsOwed: an unmarked account that holds no factor owes its
// flagged links' proofs; a held factor or the marking stands for them.
func TestLinkProofsOwed(t *testing.T) {
	link := Credential{ID: "L", Version: 1, Method: KindLink, Level: AAL1}
	for name, tc := range map[string]struct {
		a    Account
		want bool
	}{
		"Unenrolled":   {Account{Credentials: []Credential{link}}, true},
		"Sticky":       {Account{Sticky: true}, true},
		"FlagKept":     {Account{FlagKept: &KeptFlag{Cause: ProtectionVoid}}, true},
		"Marked":       {Account{Marked: true, Credentials: []Credential{link}}, false},
		"TOTP":         {Account{Credentials: []Credential{link, {ID: "T", Method: KindTOTP}}}, false},
		"RecoveryOnly": {Account{Credentials: []Credential{link, {ID: "R", Method: KindRecovery}}}, false},
		"MailboxOnly":  {Account{Credentials: []Credential{link, {ID: "M", Method: KindEmailOTP}}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			if got := tc.a.LinkProofsOwed(); got != tc.want {
				t.Fatalf("owed %v, want %v", got, tc.want)
			}
		})
	}
}

func TestProofWithin(t *testing.T) {
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		at   time.Time
		want bool
	}{
		"Now":      {now, true},
		"AtTheAge": {now.Add(-time.Minute), true},
		"Older":    {now.Add(-time.Minute - time.Millisecond), false},
		"Future":   {now.Add(time.Millisecond), false},
		"Undated":  {time.Time{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := (Proof{At: tc.at}).Within(time.Minute, now); got != tc.want {
				t.Fatalf("within %v, want %v", got, tc.want)
			}
		})
	}
}

// TestBesideProofMeets: a flagged link's own proof is judged on its identity
// first, then on its signature class, then on the methods it asserts
// (ADR-191 §4).
func TestBesideProofMeets(t *testing.T) {
	trust := testTrust()
	trust.Family = FamilyEntra
	with := func(edit func(*IdPEvidence), amr ...string) *IdPEvidence {
		ev := testEvidence()
		ev.AMR = slices.Sorted(slices.Values(amr))
		if edit != nil {
			edit(&ev)
		}
		return &ev
	}
	unusable := map[string]func(*IdPEvidence){
		"Classical256NotReopened": func(ev *IdPEvidence) { ev.KeyClasses = []Class{ClassClassical256} },
		"Legacy":                  func(ev *IdPEvidence) { ev.KeyClasses = []Class{ClassLegacy} },
		"KeyUseAbsent":            func(ev *IdPEvidence) { ev.KeyUse = "" },
	}
	check := func(t *testing.T, p Policy, tr IdPTrust, ev *IdPEvidence, want bool) {
		t.Helper()
		if got := p.BesideProofMeets(tr, ev); got != want {
			t.Fatalf("met %v, want %v", got, want)
		}
	}
	for name, tc := range map[string]struct {
		amr  []string
		want bool
	}{
		"SecondFactor": {[]string{"fido", "pwd"}, true},
		"Push":         {[]string{"ngcmfa", "pwd"}, true},
		"PasswordOnly": {[]string{"pwd"}, false},
		"Bare":         {[]string{"mfa", "otp", "pwd"}, false},
		"Mailbox":      {[]string{"email", "pwd", "sms"}, false},
		"None":         {nil, false},
	} {
		t.Run("Describes/"+name, func(t *testing.T) { check(t, Policy{}, trust, with(nil, tc.amr...), tc.want) })
	}
	t.Run("Describes/Malformed", func(t *testing.T) {
		check(t, Policy{}, trust, with(func(ev *IdPEvidence) { ev.AMR, ev.AMRMalformed = []string{}, true }), false)
	})
	for name, edit := range unusable {
		t.Run("ClassUnusable/"+name+"/PasswordOnly", func(t *testing.T) { check(t, Policy{}, trust, with(edit, "pwd"), true) })
	}
	t.Run("ClassUnusable/ClassBroken/PasswordOnly", func(t *testing.T) {
		check(t, Policy{broken: []Class{ClassInterim}}, trust, with(nil, "pwd"), true)
	})
	reopened := Policy{reopened: []ProviderReopen{{Key: trust.Key, Issuer: trust.Issuer, Epoch: trust.Epoch, Classes: []Class{ClassClassical256}}}}
	t.Run("Reopened/PasswordOnly", func(t *testing.T) {
		check(t, reopened, trust, with(unusable["Classical256NotReopened"], "pwd"), false)
	})
	t.Run("Reopened/SecondFactor", func(t *testing.T) {
		check(t, reopened, trust, with(unusable["Classical256NotReopened"], "fido"), true)
	})
	for _, required := range [][][]string{nil, {{"fido"}}, {{"hwk"}}} {
		t.Run("RequiredAMRIgnored", func(t *testing.T) {
			tr := trust
			tr.RequiredAMR = required
			check(t, Policy{}, tr, with(nil, "fido"), true)
			check(t, Policy{}, tr, with(nil, "ngcmfa"), true)
			check(t, Policy{}, tr, with(nil, "pwd"), false)
		})
	}
	t.Run("FlagAndTransportIgnored", func(t *testing.T) {
		tr := trust
		tr.Flagged, tr.TransportOK = false, false
		check(t, Policy{}, tr, with(func(ev *IdPEvidence) { ev.ExchangeHTTPS = false }, "fido"), true)
	})
	// A moved identity never falls back to the plain proof, whatever the
	// class or the methods.
	for moved, edit := range map[string]func(*IdPTrust){
		"EpochMoved":   func(tr *IdPTrust) { tr.Epoch++ },
		"BindingMoved": func(tr *IdPTrust) { tr.Binding = "binding-digest-2" },
		"IssuerMoved":  func(tr *IdPTrust) { tr.Issuer = "https://other.example" },
		"KeyMoved":     func(tr *IdPTrust) { tr.Key = OrgKey(idpOrg, "q") },
	} {
		for amr, values := range map[string][]string{"PasswordOnly": {"pwd"}, "SecondFactor": {"fido"}} {
			for class, use := range map[string]func(*IdPEvidence){"ClassUsable": nil, "ClassUnusable": unusable["Legacy"]} {
				t.Run("NotDescribing/"+moved+"/"+amr+"/"+class, func(t *testing.T) {
					tr := trust
					edit(&tr)
					check(t, Policy{}, tr, with(use, values...), false)
				})
			}
		}
	}
	t.Run("NilEvidence", func(t *testing.T) { check(t, Policy{}, trust, nil, false) })
}

// receiptCeremony proves the link L beside a session, on one store.
type receiptCeremony struct {
	*testing.T
	store          Store
	runner         credentialtx.Runner
	service, other *Service
	now            time.Time
	b              Binding
	link           Credential
}

func newReceiptCeremony(t *testing.T, store, other Store, runner credentialtx.Runner, attempts int) *receiptCeremony {
	t.Helper()
	// Keep the database TTL monitor behind our independently controlled clock.
	c := &receiptCeremony{T: t, store: store, runner: runner, now: time.Now().UTC().Truncate(time.Minute).Add(time.Hour)}
	instance := func(store Store) *Service {
		s, err := NewService(store, mfaRing(t, "k1"), Options{Now: func() time.Time { return c.now }, RecordsArmed: func() bool { return true }, MaxAttempts: attempts})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	c.service, c.other = instance(store), instance(other)
	c.link = Credential{ID: "L", Version: 2, Method: KindLink, Level: AAL1, Provider: idpProvider, ProviderAnchor: idpAnchor(), Anchors: Anchors{idpAnchor()}}
	c.b = Binding{UserID: rand.Text(), Generation: 7, Root: rand.Text(), Use: ProveLink, Scope: AccountScope(), Category: AccountSecurity,
		Primary: Proof{FactorID: "pw", FactorVersion: 1, Method: KindPassword, Level: AAL1, At: c.now, Anchors: Anchors{}, Opening: true, Challenge: 1},
		Step: &StepBinding{Action: Action{Operation: "prove-link:unlink", Target: "sso", Scope: AccountScope(), Category: AccountSecurity, Use: StepUp},
			MaximumAge: 15 * time.Minute, AccessExpires: c.now.Add(time.Hour), For: &LinkProofFor{Purpose: ForUnlink, Target: "sso"}}}
	return c
}

func (c *receiptCeremony) run(fn func(context.Context) error) error {
	c.Helper()
	return c.runner.Run(c.Context(), fn)
}

func (c *receiptCeremony) begin(b Binding) string {
	c.Helper()
	var id string
	if err := c.run(func(tx context.Context) (err error) { id, err = c.service.BeginLinkProof(tx, b, c.link); return err }); err != nil {
		c.Fatal(err)
	}
	return id
}

// proof is the link's own, signed in at its provider at that time.
func (c *receiptCeremony) proof(at time.Time) Proof {
	p := c.link.Proof(at)
	p.AssertedTime = true
	ev := testEvidence()
	ev.VerifiedAt = c.now
	p.IdP = &ev
	return p
}

func (c *receiptCeremony) prepare(id string, p Proof) (*PreparedVerification, error) {
	c.Helper()
	return c.other.PrepareLinkProof(c.Context(), id, "L", c.now, func(Binding, Choice) (Proof, error) { return p, nil })
}

func (c *receiptCeremony) prepared(id string, p Proof) *PreparedVerification {
	c.Helper()
	out, err := c.prepare(id, p)
	if err != nil {
		c.Fatal(err)
	}
	return out
}

func (c *receiptCeremony) receipt(p *PreparedVerification) error {
	c.Helper()
	return c.run(func(tx context.Context) error { return p.Receipt(tx, p.Binding()) })
}

// kept runs a whole ceremony for b, at the proof's time.
func (c *receiptCeremony) kept(b Binding, at time.Time) string {
	c.Helper()
	id := c.begin(b)
	if err := c.receipt(c.prepared(id, c.proof(at))); err != nil {
		c.Fatal(err)
	}
	return id
}

func (c *receiptCeremony) list(b Binding) []LinkReceipt {
	c.Helper()
	out, err := c.other.LinkReceipts(c.Context(), b.UserID, b.Root, b.Generation)
	if err != nil {
		c.Fatal(err)
	}
	return out
}

func (c *receiptCeremony) count(b Binding, want int) {
	c.Helper()
	if got := c.list(b); len(got) != want {
		c.Fatalf("%d receipts, want %d", len(got), want)
	}
}

// stored is the flow as its store holds it, expired or exhausted alike.
func (c *receiptCeremony) stored(id string) flow {
	c.Helper()
	if m, ok := c.store.(*MemoryStore); ok {
		view, unlock, err := m.view(c.Context())
		if err != nil {
			c.Fatal(err)
		}
		defer unlock()
		return view.flows[id].clone()
	}
	var f flow
	if err := c.store.(*MongoStore).challenges.FindOne(c.Context(), bson.M{"_id": id}).Decode(&f); err != nil {
		c.Fatal(err)
	}
	return f
}

func (c *receiptCeremony) holds(id string, attempts int, receipt bool) {
	c.Helper()
	if f := c.stored(id); f.Attempts != attempts || (f.Receipt != nil) != receipt {
		c.Fatalf("%d attempts and receipt %v, want %d and %v", f.Attempts, f.Receipt != nil, attempts, receipt)
	}
}

func (c *receiptCeremony) refused(err, want error) {
	c.Helper()
	if !errors.Is(err, want) {
		c.Fatalf("answered %v, want %v", err, want)
	}
}

// runLinkReceipts pins the ceremony of a flagged link's own proof on both
// store twins: one reservation, outside any transaction and never refunded;
// one receipt; one use.
func runLinkReceipts(t *testing.T, store, other Store, runner credentialtx.Runner) {
	fixture := func(t *testing.T) *receiptCeremony {
		t.Helper()
		return newReceiptCeremony(t, store, other, runner, 0)
	}
	limited := func(t *testing.T, attempts int) *receiptCeremony {
		t.Helper()
		return newReceiptCeremony(t, store, other, runner, attempts)
	}
	never := func(t *testing.T) func(Binding, Choice) (Proof, error) {
		return func(Binding, Choice) (Proof, error) {
			t.Error("a proof was minted for a refused reservation")
			return Proof{}, ErrBadCode
		}
	}
	t.Run("Reservation/InTransactionRefused", func(t *testing.T) {
		c := fixture(t)
		id := c.begin(c.b)
		c.refused(c.run(func(tx context.Context) error {
			_, err := c.service.PrepareLinkProof(tx, id, "L", c.now, never(t))
			return err
		}), ErrExpiredChallenge)
		c.holds(id, 0, false)
	})
	t.Run("Reservation/RejectedProofKept", func(t *testing.T) {
		c := fixture(t)
		id := c.begin(c.b)
		for i, tc := range []struct {
			name string
			mint func() (Proof, error)
		}{
			{"VerifyRefused", func() (Proof, error) { return Proof{}, ErrBadCode }},
			{"Untimed", func() (Proof, error) { p := c.proof(c.now); p.AssertedTime = false; return p, nil }},
			{"BeforeStartedMinusAge", func() (Proof, error) { return c.proof(c.now.Add(-15*time.Minute - time.Millisecond)), nil }},
			{"Future", func() (Proof, error) { return c.proof(c.now.Add(time.Millisecond)), nil }},
		} {
			_, err := c.other.PrepareLinkProof(t.Context(), id, "L", c.now, func(Binding, Choice) (Proof, error) { return tc.mint() })
			if !errors.Is(err, ErrBadCode) {
				t.Fatalf("%s answered %v", tc.name, err)
			}
			c.holds(id, i+1, false)
		}
	})
	t.Run("Reservation/AbortedTransactionKept", func(t *testing.T) {
		c := fixture(t)
		id := c.begin(c.b)
		p, before := c.prepared(id, c.proof(c.now)), c.stored(id).ExpiresAt
		aborted := errors.New("aborted")
		c.refused(c.run(func(tx context.Context) error {
			if err := p.Receipt(tx, p.Binding()); err != nil {
				return err
			}
			return aborted
		}), aborted)
		c.holds(id, 1, false)
		if after := c.stored(id).ExpiresAt; !after.Equal(before) {
			t.Fatalf("an aborted receipt moved the expiry from %v to %v", before, after)
		}
		if err := c.receipt(p); err != nil {
			t.Fatal(err)
		}
		c.holds(id, 1, true)
	})
	t.Run("Reservation/LastAttemptStores", func(t *testing.T) {
		c := limited(t, 1)
		c.holds(c.kept(c.b, c.now), 1, true)
		c.count(c.b, 1)
	})
	t.Run("Reservation/ExhaustedRefusedBeforeVerify", func(t *testing.T) {
		c := limited(t, 1)
		id := c.begin(c.b)
		c.prepared(id, c.proof(c.now))
		_, err := c.other.PrepareLinkProof(t.Context(), id, "L", c.now, never(t))
		c.refused(err, ErrExpiredChallenge)
	})
	t.Run("Reservation/LaterReservationSurvivesReceipt", func(t *testing.T) {
		c := fixture(t)
		id := c.begin(c.b)
		first, second := c.prepared(id, c.proof(c.now)), c.prepared(id, c.proof(c.now))
		if err := c.receipt(first); err != nil {
			t.Fatal(err)
		}
		c.holds(id, 2, true)
		c.refused(c.receipt(second), ErrExpiredChallenge)
	})
	t.Run("Reservation/StartedClock", func(t *testing.T) {
		c := fixture(t)
		id := c.begin(c.b)
		for _, started := range []time.Time{{}, c.now.Add(time.Millisecond)} {
			_, err := c.other.PrepareLinkProof(t.Context(), id, "L", started, never(t))
			c.refused(err, ErrExpiredChallenge)
		}
		c.holds(id, 0, false)
	})
	t.Run("Receipt/OutsideTransaction", func(t *testing.T) {
		c := fixture(t)
		p := c.prepared(c.begin(c.b), c.proof(c.now))
		c.refused(p.Receipt(t.Context(), p.Binding()), ErrTransactionRequired)
	})
	t.Run("Receipt/Expiry", func(t *testing.T) {
		c := fixture(t)
		at := c.now.Add(-2 * time.Minute)
		if got := c.stored(c.kept(c.b, at)).ExpiresAt; !got.Equal(at.Add(15 * time.Minute)) {
			t.Fatalf("a receipt of a proof given at %v ends at %v", at, got)
		}
		short := c.b.clone()
		short.Step.AccessExpires = c.now.Add(10 * time.Minute)
		if got := c.stored(c.kept(short, c.now)).ExpiresAt; !got.Equal(short.Step.AccessExpires) {
			t.Fatalf("a receipt ends at %v, its access token at %v", got, short.Step.AccessExpires)
		}
	})
	t.Run("Receipt/DeadOnArrival/AgedOut", func(t *testing.T) {
		c := fixture(t)
		id := c.begin(c.b)
		p := c.prepared(id, c.proof(c.now.Add(-14*time.Minute)))
		c.now = c.now.Add(time.Minute)
		c.refused(c.receipt(p), ErrExpiredChallenge)
		c.holds(id, 1, false)
	})
	t.Run("Receipt/DeadOnArrival/AccessExpired", func(t *testing.T) {
		c := fixture(t)
		short := c.b.clone()
		short.Step.AccessExpires = c.now.Add(time.Minute)
		id := c.begin(short)
		p := c.prepared(id, c.proof(c.now))
		c.now = c.now.Add(time.Minute)
		c.refused(c.receipt(p), ErrExpiredChallenge)
	})
	t.Run("Receipt/DeadOnArrival/CeremonyExpired", func(t *testing.T) {
		c := fixture(t)
		id := c.begin(c.b)
		p := c.prepared(id, c.proof(c.now))
		end := c.stored(id).ExpiresAt
		if age := end.Sub(c.now); age >= c.b.Step.MaximumAge {
			t.Fatalf("premise: the ceremony lasts %s, its proof no longer", age)
		}
		c.now = end
		c.refused(c.receipt(p), ErrExpiredChallenge)
		c.holds(id, 1, false)
	})
	t.Run("Receipt/BindingMoved", func(t *testing.T) {
		c := fixture(t)
		p := c.prepared(c.begin(c.b), c.proof(c.now))
		for name, change := range map[string]func(*Binding){
			"Root":       func(b *Binding) { b.Root += "x" },
			"Generation": func(b *Binding) { b.Generation++ },
			"Purpose":    func(b *Binding) { b.Step.For.Purpose = ForLinkWrite },
			"Target":     func(b *Binding) { b.Step.For.Target = "sso2" },
		} {
			b := p.Binding()
			change(&b)
			if err := c.run(func(tx context.Context) error { return p.Receipt(tx, b) }); !errors.Is(err, ErrExpiredChallenge) {
				t.Fatalf("%s moved: answered %v", name, err)
			}
		}
	})
	t.Run("Receipt/PreparedIsolation", func(t *testing.T) {
		c := fixture(t)
		p := c.prepared(c.begin(c.b), c.proof(c.now))
		for name, spend := range map[string]func(context.Context) error{
			"Commit":   func(tx context.Context) error { return p.Commit(tx, p.Binding(), Verdict{}) },
			"Continue": func(tx context.Context) error { _, err := p.Continue(tx, p.Binding(), Request{}); return err },
			"ContinueStep": func(tx context.Context) error {
				_, err := p.ContinueStep(tx, p.Binding(), []Credential{c.link})
				return err
			},
		} {
			if err := c.run(spend); !errors.Is(err, ErrExpiredChallenge) {
				t.Fatalf("%s answered %v", name, err)
			}
		}
		step := c.b.clone()
		step.Use, step.Step.For = StepUp, nil
		opening := Binding{UserID: c.b.UserID, Root: c.b.Root, Generation: 7, Use: Open, Scope: AccountScope(), Primary: c.b.Primary}
		for name, b := range map[string]Binding{"ReceiptOnStep": step, "ReceiptOnOpening": opening} {
			var prompt Prompt
			if err := c.run(func(tx context.Context) (err error) {
				prompt, err = c.service.Challenge(tx, b, []Credential{c.link}, []string{"L"})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			id := ticketDigest(prompt.Ticket)
			mint := func(Binding, Choice) (Proof, error) { return c.proof(c.now), nil }
			var answered *PreparedVerification
			var err error
			if b.Use == Open {
				answered, err = c.service.PrepareLink(t.Context(), id, "L", mint)
			} else {
				answered, err = c.service.PrepareStepLink(t.Context(), id, "L", c.now, mint)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := c.receipt(answered); !errors.Is(err, ErrExpiredChallenge) {
				t.Fatalf("%s answered %v", name, err)
			}
			if _, _, err := c.service.LinkProofBinding(t.Context(), id, "L"); !errors.Is(err, ErrExpiredChallenge) {
				t.Fatalf("%s: a link proof read another flow: %v", name, err)
			}
		}
		id := c.begin(c.b)
		if _, _, err := c.service.LinkAnswerBinding(t.Context(), id, "L"); !errors.Is(err, ErrExpiredChallenge) {
			t.Fatalf("a sign-in's reader took a link proof: %v", err)
		}
		if _, _, err := c.service.StepLinkBinding(t.Context(), id, "L"); !errors.Is(err, ErrExpiredChallenge) {
			t.Fatalf("a step-up's reader took a link proof: %v", err)
		}
		if b, choice, err := c.service.LinkProofBinding(t.Context(), id, "L"); err != nil || !b.equal(c.b) || choice.ID != "L" || choice.Alone {
			t.Fatalf("its own reader answered %+v %+v %v", b, choice, err)
		}
	})
	t.Run("Issue", func(t *testing.T) {
		c := fixture(t)
		for name, tc := range map[string]struct {
			edit func(*Binding)
			link Credential
			want error
		}{
			"StepUpUse":      {func(b *Binding) { b.Use, b.Step.For = StepUp, nil }, c.link, ErrExpiredChallenge},
			"NoFor":          {func(b *Binding) { b.Step.For = nil }, c.link, ErrExpiredChallenge},
			"UnknownPurpose": {func(b *Binding) { b.Step.For.Purpose = "other" }, c.link, ErrExpiredChallenge},
			"NoTarget":       {func(b *Binding) { b.Step.For.Target = "" }, c.link, ErrExpiredChallenge},
			"NoMaximumAge":   {func(b *Binding) { b.Step.MaximumAge = 0 }, c.link, ErrExpiredChallenge},
			"FirstAnswer":    {func(b *Binding) { p := c.proof(c.now); b.Step.First = &p }, c.link, ErrExpiredChallenge},
			"OpenAction":     {func(b *Binding) { b.Step.Action.Use = Open }, c.link, ErrExpiredChallenge},
			"NotALink":       {func(*Binding) {}, Credential{ID: "password", Version: 1, Method: KindPassword}, ErrFactorChanged},
			"AFactor":        {func(*Binding) {}, Credential{ID: "T", Version: 1, Method: KindTOTP}, ErrFactorChanged},
		} {
			b := c.b.clone()
			tc.edit(&b)
			if err := c.run(func(tx context.Context) error { _, err := c.service.BeginLinkProof(tx, b, tc.link); return err }); !errors.Is(err, tc.want) {
				t.Errorf("%s answered %v, want %v", name, err, tc.want)
			}
		}
		step := c.b.clone()
		step.Use = StepUp
		if step.valid() {
			t.Error("a step-up's binding named what a link proof serves")
		}
	})
	t.Run("Issue/EndsWithTheAccessToken", func(t *testing.T) {
		c := fixture(t)
		short := c.b.clone()
		short.Step.AccessExpires = c.now.Add(time.Minute)
		id := c.begin(short)
		if _, _, err := c.service.LinkProofBinding(t.Context(), id, "L"); err != nil {
			t.Fatal(err)
		}
		c.now = short.Step.AccessExpires
		_, _, err := c.service.LinkProofBinding(t.Context(), id, "L")
		c.refused(err, ErrExpiredChallenge)
	})
	t.Run("List", func(t *testing.T) {
		c := fixture(t)
		c.begin(c.b)
		c.count(c.b, 0)
		older := c.kept(c.b, c.now.Add(-time.Minute))
		newer := c.kept(c.b, c.now)
		got := c.list(c.b)
		if len(got) != 2 || got[0].flow.ID != newer || got[1].flow.ID != older {
			t.Fatalf("listed %d receipts, or the older proof first", len(got))
		}
		if got[0].For != *c.b.Step.For || !sameProof(got[0].Proof, c.proof(c.now)) {
			t.Fatalf("listed %+v", got[0])
		}
		for name, change := range map[string]func(*Binding){
			"OtherRoot":       func(b *Binding) { b.Root += "x" },
			"OtherGeneration": func(b *Binding) { b.Generation++ },
			"OtherAccount":    func(b *Binding) { b.UserID += "x" },
		} {
			b := c.b.clone()
			change(&b)
			if n := len(c.list(b)); n != 0 {
				t.Fatalf("%s: %d receipts", name, n)
			}
		}
		c.now = c.now.Add(14 * time.Minute)
		if got := c.list(c.b); len(got) != 1 || got[0].flow.ID != newer {
			t.Fatalf("%d receipts once the older proof aged out", len(got))
		}
	})
	t.Run("List/NamesNoAct", func(t *testing.T) {
		c := fixture(t)
		b := c.b.clone()
		b.Step.For = nil
		p := c.proof(c.now)
		if err := c.run(func(tx context.Context) error {
			return store.putFlow(tx, flow{ID: rand.Text(), Binding: b, MaxAttempts: 5, ExpiresAt: c.now.Add(time.Minute), Receipt: &p}, c.now)
		}); err != nil {
			t.Fatal(err)
		}
		c.count(b, 0)
	})
	t.Run("Spend", func(t *testing.T) {
		c := fixture(t)
		c.kept(c.b, c.now)
		rc := c.list(c.b)[0]
		c.refused(c.service.SpendLinkReceipt(t.Context(), rc), ErrTransactionRequired)
		aborted := errors.New("aborted")
		c.refused(c.run(func(tx context.Context) error {
			if err := c.service.SpendLinkReceipt(tx, rc); err != nil {
				return err
			}
			return aborted
		}), aborted)
		c.count(c.b, 1)
		spend := func(tx context.Context) error { return c.other.SpendLinkReceipt(tx, rc) }
		if err := c.run(spend); err != nil {
			t.Fatal(err)
		}
		c.count(c.b, 0)
		c.refused(c.run(spend), ErrExpiredChallenge)
	})
	t.Run("Move", func(t *testing.T) {
		c := fixture(t)
		c.kept(c.b, c.now)
		pending := c.begin(c.b)
		elsewhere := c.b.clone()
		elsewhere.Root = rand.Text()
		c.kept(elsewhere, c.now)
		next := c.b.clone()
		next.Root = rand.Text()
		c.refused(c.service.MoveLinkReceipts(t.Context(), c.b.UserID, c.b.Root, next.Root, 7), ErrTransactionRequired)
		if err := c.run(func(tx context.Context) error {
			return c.service.MoveLinkReceipts(tx, c.b.UserID, c.b.Root, next.Root, 7)
		}); err != nil {
			t.Fatal(err)
		}
		c.count(c.b, 0)
		c.count(next, 1)
		c.count(elsewhere, 1)
		if f := c.stored(pending); f.Binding.Root != c.b.Root {
			t.Fatal("a ceremony still open followed the session")
		}
		rc := c.list(next)[0]
		if err := c.run(func(tx context.Context) error { return c.service.SpendLinkReceipt(tx, rc) }); err != nil {
			t.Fatalf("a moved receipt is not spent: %v", err)
		}
	})
	for name, end := range map[string]func(*receiptCeremony, context.Context) error{
		"Invalidate":   func(c *receiptCeremony, tx context.Context) error { return c.store.Invalidate(tx, c.b.UserID, 8) },
		"DeleteByUser": func(c *receiptCeremony, tx context.Context) error { return c.store.DeleteByUser(tx, c.b.UserID) },
	} {
		t.Run("EndedBy/"+name, func(t *testing.T) {
			c := fixture(t)
			c.kept(c.b, c.now)
			if err := c.run(func(tx context.Context) error { return end(c, tx) }); err != nil {
				t.Fatal(err)
			}
			c.count(c.b, 0)
		})
	}
}
