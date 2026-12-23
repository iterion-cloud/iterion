package mfa

import (
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

func answerService(t *testing.T) *Service {
	t.Helper()
	svc, err := NewService(NewMemoryStore(credentialtx.NewMemory()), mfaRing(t, "k1"), Options{RecordsArmed: func() bool { return true }})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// Answerable lists what the gate asks a ticket and the ticket accepts: an
// answer that completes, or continues to an answer that completes. Org Y
// requires aal1 where the platform allows the email OTP (W01).
func TestAnswerableOffersOnlyAnswersThatEnd(t *testing.T) {
	w := newOTPWorld(allowEmailOTP(PolicySpec{}), requireRole("org:member", AAL1))
	svc := answerService(t)
	pw := w.password
	pw.ID = "password"
	mailLink := Credential{ID: "L", Version: 1, Method: KindLink, Level: AAL1, Provider: "github", Anchors: Anchors{Mail}}
	google := Credential{ID: "G", Version: 1, Method: KindLink, Level: AAL1, Provider: "google", Anchors: Anchors{}}
	untrusted := mailLink
	untrusted.Anchors = Anchors{"org:elsewhere/github"}
	ticket := func(r Request) Binding {
		return Binding{UserID: "A", Root: "lineage", Use: Open, Scope: r.Scope, Primary: r.Verified[0]}
	}

	// Beside a link carrying mail the mailbox completes nothing alone
	// (Rule 6): the ticket accepts it as a continuation the password ends.
	t.Run("MailboxContinuesToThePassword", func(t *testing.T) {
		r := w.open(w.member(mailLink, pw, w.mailbox), w.y, mailLink)
		b := ticket(r)
		ids, asks := svc.Answerable(b, r)
		if !asks || !slices.Equal(ids, []string{MailboxID, "password"}) {
			t.Fatalf("answerable %v (asks %t), want the mailbox and the password", ids, asks)
		}
		trial := r
		trial.Verified = append(b.Verified(), w.mailbox.Proof(w.now))
		if d := Evaluate(trial); d.Outcome != ChallengeRequired {
			t.Fatalf("the mailbox beside the mail link alone: %s, want a challenge", d.Outcome)
		}
		next, ok := b.With(w.mailbox.Proof(w.now))
		if !ok {
			t.Fatal("no continuation carries the mailbox")
		}
		if ids, _ := svc.Answerable(next, r); !slices.Equal(ids, []string{"password"}) {
			t.Fatalf("the continuation accepts %v, want the password", ids)
		}
	})

	// The gate asks the pair (Google, mailbox), but a sign-in through a
	// primary that carries no mail cannot ask a link: the mailbox would be
	// a dead end, so nothing is answerable.
	t.Run("MailboxWhoseOtherHalfNoTicketAsks", func(t *testing.T) {
		r := w.open(w.member(untrusted, google, w.mailbox), w.y, untrusted)
		d := Evaluate(r)
		if d.Outcome != ChallengeRequired || !slices.Contains(d.Candidates, MailboxID) {
			t.Fatalf("the gate does not ask the mailbox: %s %v", d.Outcome, d.Candidates)
		}
		if ids, asks := svc.Answerable(ticket(r), r); !asks || len(ids) != 0 {
			t.Fatalf("answerable %v (asks %t), want none", ids, asks)
		}
	})

	// An enrolled member of an org that allows the email OTP alone: Rule 11
	// asks the held factor, whose continuation the mailbox ends.
	t.Run("HeldFactorThenMailbox", func(t *testing.T) {
		org := requireRole("org:member", AAL1)
		org.Methods = []Kind{KindEmailOTP}
		w := newOTPWorld(allowEmailOTP(PolicySpec{}), org)
		f := w.member(w.password, w.totp, w.mailbox)
		r := w.open(f, w.y, w.password)
		b := ticket(r)
		if ids, _ := svc.Answerable(b, r); !slices.Equal(ids, []string{"T"}) {
			t.Fatalf("Rule 11's opening accepts %v, want the TOTP", ids)
		}
		next, ok := b.With(w.totp.Proof(w.now))
		if !ok {
			t.Fatal("no continuation carries the TOTP")
		}
		if ids, _ := svc.Answerable(next, r); !slices.Equal(ids, []string{MailboxID}) {
			t.Fatalf("the continuation accepts %v, want the mailbox", ids)
		}
	})

	// Nothing left to ask: not asking, nothing answerable.
	t.Run("NothingAsked", func(t *testing.T) {
		r := w.open(w.member(pw, w.mailbox), w.y, pw)
		b := ticket(r)
		b.Answers = []Proof{w.mailbox.Proof(w.now)}
		if ids, asks := svc.Answerable(b, r); asks || len(ids) != 0 {
			t.Fatalf("a completed set still asks: %v %t", ids, asks)
		}
	})
}

// A sign-in binding's answers are checked like its password: only on a
// sign-in, never a password or the primary again, each credential once,
// each a dated verified proof. A verdict authorizes the binding only when
// it starts with every proof the binding verified, in their order.
func TestBindingAnswers(t *testing.T) {
	org := requireRole("org:member", AAL1)
	org.Methods = []Kind{KindEmailOTP}
	w := newOTPWorld(allowEmailOTP(PolicySpec{}), org)
	f := w.member(w.password, w.totp, w.mailbox)
	primary := w.password.Proof(w.now)
	totp, mailbox := w.totp.Proof(w.now), w.mailbox.Proof(w.now)
	b := Binding{UserID: "A", Root: "lineage", Use: Open, Scope: w.y, Primary: primary, Answers: []Proof{totp}}
	if !b.valid() {
		t.Fatal("a sign-in binding carrying a verified TOTP is invalid")
	}
	undated := totp
	undated.At = time.Time{}
	for name, bad := range map[string][]Proof{
		"Password":  {w.password.Proof(w.now)},
		"Primary":   {primary},
		"Duplicate": {totp, totp},
		"Undated":   {undated},
	} {
		c := b
		c.Answers = bad
		if c.valid() {
			t.Fatalf("%s: an invalid answer passed", name)
		}
	}
	step := b
	step.Use, step.Category = StepUp, ""
	step.Step = &StepBinding{Action: Action{Operation: MeetBinding, Target: "t", Scope: w.y, Use: StepUp}, AccessExpires: w.now.Add(time.Hour)}
	if bare := step; func() bool { bare.Answers = nil; return !bare.valid() }() {
		t.Fatal("the fixture's step-up binding is invalid without answers")
	}
	if !step.valid() {
		t.Fatal("a step-up binding carrying a verified TOTP is invalid")
	}
	link := Credential{ID: "L", Version: 1, Method: KindLink, Level: AAL1, Provider: "github", Anchors: Anchors{}}.Proof(w.now)
	if c := b; func() bool { c.Answers = []Proof{link}; return !c.valid() }() {
		t.Fatal("fixture: a sign-in binding refuses a link answer")
	}
	for _, primary := range []Proof{w.password.Proof(w.now), link} {
		if c := step; func() bool { c.Answers = []Proof{primary}; return c.valid() }() {
			t.Fatalf("a step-up binding carried a %s among its answers", primary.Method)
		}
	}
	if c := step; func() bool { c.Use, c.Step = Open, nil; c.Category = ""; return !c.valid() }() {
		t.Fatal("fixture: the sign-in twin is invalid")
	}
	// A step-up's first answer is its primary, before any other answer; a
	// sign-in's answers never take one.
	if _, ok := step.With(w.password.Proof(w.now)); ok {
		t.Fatal("a step-up took a primary after another answer")
	}
	if next, ok := step.With(mailbox); !ok || !slices.Equal(proofIDs(next.Verified()), []string{totp.FactorID, mailbox.FactorID}) {
		t.Fatalf("a step-up continuation does not verify its answers in order: %t", ok)
	}
	bare := step
	bare.Answers = nil
	if next, ok := bare.With(w.password.Proof(w.now)); !ok || next.Step.First == nil || len(next.Answers) != 0 {
		t.Fatal("a step-up's first primary is not its first answer")
	}

	grant := func(verified ...Proof) Verdict {
		r := w.open(f, w.y)
		r.Verified = verified
		d := Evaluate(r)
		if d.Outcome != Full {
			t.Fatalf("the fixture's sign-in did not grant: %s", d.Outcome)
		}
		return d.Verdict
	}
	if !b.authorized(grant(primary, totp, mailbox)) {
		t.Fatal("the verdict of the binding's proofs and its answer did not authorize it")
	}
	if b.authorized(grant(primary, mailbox, totp)) {
		t.Fatal("a verdict that does not start with the binding's proofs authorized it")
	}
}

func proofIDs(proofs []Proof) []string {
	var ids []string
	for _, p := range proofs {
		ids = append(ids, p.FactorID)
	}
	return ids
}
