package mfa

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// stepCeremony is an enrolled account whose session holds the password,
// and an account_security step-up binding on it.
func stepCeremony(t *testing.T) (*ceremony, Binding) {
	t.Helper()
	tx := credentialtx.NewMemory()
	store := NewMemoryStore(tx)
	c := &ceremony{runner: tx, now: time.Now().UTC().Truncate(time.Minute).Add(time.Hour)}
	c.service = c.instance(t, store, mfaRing(t, "k1"), true)
	c.other = c.service
	c.b = Binding{UserID: rand.Text(), Generation: 7, Root: rand.Text(), Use: Open, Scope: AccountScope(),
		Primary: Proof{FactorID: "pw", FactorVersion: 1, Method: KindPassword, Level: AAL1, At: c.now, Anchors: Anchors{}, Opening: true, Challenge: 1}}
	c.enroll(t, SHA512)
	b := c.b
	b.Use, b.Category = StepUp, AccountSecurity
	b.Step = &StepBinding{Action: Action{Operation: "write", Target: "item", Scope: b.Scope, Destination: b.Scope, Use: StepUp, Category: AccountSecurity},
		AccessExpires: c.now.Add(time.Hour)}
	return c, b
}

// stepVerdict is the step-up evaluation of b's request with verified
// proofs beside the carried primary.
func (c *ceremony) stepVerdict(t *testing.T, b Binding, verified ...Proof) Verdict {
	t.Helper()
	r := Request{AccountID: b.UserID, Root: b.Root, Generation: b.Generation, Scope: b.Scope, Category: b.Category, Use: b.Use,
		Now: c.now, RecordsArmed: true, StepUpArmed: true, Account: c.account(t), Verified: verified, Action: b.Step.Action.Clone(),
		Carried: Assurance{Version: 1, Proofs: []Proof{b.Primary}}}
	d := Evaluate(r)
	if d.Outcome != Full {
		t.Fatalf("fixture: the step-up verdict is %s", d.Outcome)
	}
	return d.Verdict
}

// A step-up commit needs a verdict that carries every answer its ticket
// verified (Binding.Verified), not only the final one: a ticket that
// continued past a TOTP refuses a verdict judged on the recovery code alone.
func TestStepCommitNeedsEveryVerifiedAnswer(t *testing.T) {
	c, b := stepCeremony(t)
	creds, err := c.service.Credentials(t.Context(), b.UserID)
	if err != nil {
		t.Fatal(err)
	}
	var totp Proof
	for _, cr := range creds {
		if cr.Method == KindTOTP {
			totp = cr.Proof(c.now)
		}
	}
	carried, ok := b.With(totp)
	if !ok {
		t.Fatal("a step-up binding does not carry a verified TOTP")
	}
	prompt := c.issue(t, carried)
	p, err := c.other.PrepareVerify(t.Context(), prompt.Ticket, KindRecovery, "", c.codes[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := c.commit(t, p, c.stepVerdict(t, carried, p.Proof())); !errors.Is(err, ErrExpiredChallenge) {
		t.Fatalf("a verdict without the carried TOTP committed: %v", err)
	}
	if err := c.commit(t, p, c.stepVerdict(t, carried, totp, p.Proof())); err != nil {
		t.Fatalf("control: the verdict of both answers did not commit: %v", err)
	}
}

// A last recovery code never continues a step-up: spending it removes the
// credential its proof names, as at a sign-in.
func TestStepContinueRefusesTheLastCode(t *testing.T) {
	c, b := stepCeremony(t)
	prompt := c.issue(t, b)
	p, err := c.other.PrepareVerify(t.Context(), prompt.Ticket, KindRecovery, "", c.codes[0])
	if err != nil {
		t.Fatal(err)
	}
	last := *p
	last.count = 1
	err = c.runner.Run(t.Context(), func(ctx context.Context) error {
		_, err := last.ContinueStep(ctx, b, nil)
		return err
	})
	if !errors.Is(err, ErrLastCodeLeavesChallenge) {
		t.Fatalf("the last recovery code continued a step-up: %v", err)
	}
	err = c.runner.Run(t.Context(), func(ctx context.Context) error {
		_, err := p.ContinueStep(ctx, b, nil)
		return err
	})
	if errors.Is(err, ErrLastCodeLeavesChallenge) {
		t.Fatal("control: a code that is not the last was refused as the last")
	}
}

// A requirement step-up of a session opened through a link org Y does not
// trust, which skipped its held factor under on_risk, at an org that only
// the mailbox meets: it needs a primary Y trusts, the held factor and the
// mailbox. The gate offers a fresh primary first (the password, or the
// link proven afresh: each starts a sequence that completes, and neither
// factor completes without one), then the TOTP or the mailbox, then the
// other; the step binding carries every answer, and Answerable agrees at
// each step.
func TestStepUpOffersASequenceOfThreeAnswers(t *testing.T) {
	org := requireRole("org:member", AAL1)
	org.Methods = []Kind{KindEmailOTP}
	w := newOTPWorld(allowEmailOTP(PolicySpec{}), org)
	pw := w.password
	pw.ID = "password"
	untrusted := Credential{ID: "L", Version: 1, Method: KindLink, Level: AAL1, Provider: "github", Anchors: Anchors{"org:elsewhere/github"}}
	f := w.member(untrusted, pw, w.totp, w.mailbox)
	carried := untrusted.Proof(w.now.Add(-time.Minute))
	carried.AssertedTime, carried.RiskSkipped, carried.Challenge = true, true, 1
	r := Request{AccountID: "A", Root: "lineage", Use: StepUp, Scope: w.y, Account: f.Account, Policy: w.policy(f, w.y),
		RecordsArmed: true, StepUpArmed: true, Now: w.now, Carried: Assurance{Version: AssuranceVersion, Proofs: []Proof{carried}},
		Action: Action{Operation: MeetBinding, Target: "A", Scope: w.y, Destination: w.y, Use: StepUp, Authority: "use"}}
	ask := func(verified []Proof, want ...string) {
		t.Helper()
		q := r
		q.Verified = verified
		d := offerEvaluate(q)
		if d.Outcome != StepUpRequired || !slices.Equal(d.Candidates, want) {
			t.Fatalf("beside %d answers the gate asks %s %v, want %v", len(verified), d.Outcome, d.Candidates, want)
		}
	}
	p, totp, mailbox := pw.Proof(w.now), w.totp.Proof(w.now), w.mailbox.Proof(w.now)
	ask(nil, "L", "password")
	ask([]Proof{p}, "T", MailboxID)
	ask([]Proof{p, totp}, MailboxID)
	ask([]Proof{p, mailbox}, "T")
	q := r
	q.Verified = []Proof{p, totp, mailbox}
	if d := Evaluate(q); d.Outcome != Full {
		t.Fatalf("the three answers do not complete: %s", d.Outcome)
	}

	svc := answerService(t)
	b := Binding{UserID: "A", Root: "lineage", Use: StepUp, Scope: w.y, Primary: carried,
		Step: &StepBinding{Action: r.Action.Clone(), AccessExpires: w.now.Add(time.Hour)}}
	accepts := func(b Binding, want ...string) {
		t.Helper()
		if ids, asks := svc.Answerable(b, r); !asks || !slices.Equal(ids, want) {
			t.Fatalf("the ticket accepts %v (asks %t), want %v", ids, asks, want)
		}
	}
	accepts(b, "L", "password")
	first, ok := b.With(p)
	if !ok {
		t.Fatal("no continuation carries the password")
	}
	accepts(first, "T", MailboxID)
	second, ok := first.With(totp)
	if !ok {
		t.Fatal("no continuation carries the TOTP beside the password")
	}
	accepts(second, MailboxID)
}
