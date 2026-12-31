package mfa

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha512"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// mailCeremony is one account of org Y, where the platform allows the
// email OTP and the org requires aal1: the mailbox is offered and its
// proof counts (ADR-191 W01, W51). Two service instances share the store.
type mailCeremony struct {
	*ceremony
	store Store
	w     otpWorld
	b     Binding
	box   Mailbox
}

func newMailCeremony(t *testing.T, store, other Store, runner credentialtx.Runner, opts ...func(*Options)) *mailCeremony {
	t.Helper()
	c := &ceremony{runner: runner, now: time.Now().UTC().Truncate(time.Minute).Add(time.Hour)}
	instance := func(s Store, ring KeyRing) *Service {
		o := Options{Now: func() time.Time { return c.now }, RecordsArmed: func() bool { return true }}
		for _, f := range opts {
			f(&o)
		}
		svc, err := NewService(s, ring, o)
		if err != nil {
			t.Fatal(err)
		}
		return svc
	}
	c.service, c.other = instance(store, mfaRing(t, "k1")), instance(other, mfaRing(t, "k1"))
	w := newOTPWorld(allowEmailOTP(PolicySpec{}), requireRole("org:member", AAL1))
	user := rand.Text()
	primary := Proof{FactorID: "pw", FactorVersion: 1, Method: KindPassword, Level: AAL1, At: c.now, Anchors: Anchors{}, Opening: true, Challenge: 1}
	c.b = Binding{UserID: user, Generation: 7, Root: rand.Text(), Use: Open, Scope: AccountScope(), Primary: primary}
	b := c.b
	b.Scope = w.y
	return &mailCeremony{ceremony: c, store: store, w: w, b: b, box: Mailbox{Address: "otp-" + strings.ToLower(rand.Text()) + "@example.org", Version: MailboxCredential(4).Version}}
}

func (m *mailCeremony) facts() Facts {
	f := m.w.member(Credential{ID: "pw", Version: 1, Method: KindPassword, Level: AAL1, Anchors: Anchors{}}, mailboxCredential(m.box.Version))
	return f
}

func (m *mailCeremony) issueFor(t *testing.T, b Binding) Prompt {
	t.Helper()
	var prompt Prompt
	err := m.runner.Run(t.Context(), func(ctx context.Context) error {
		var err error
		prompt, err = m.service.Challenge(ctx, b, []Credential{mailboxCredential(m.box.Version)}, nil)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return prompt
}

func (m *mailCeremony) issue(t *testing.T) Prompt {
	t.Helper()
	return m.issueFor(t, m.b)
}

func (m *mailCeremony) sendAs(t *testing.T, svc *Service, ticket string, box Mailbox) (MailedCodeSend, error) {
	t.Helper()
	var sent MailedCodeSend
	err := credentialtx.Retry(t.Context(), time.Minute, func(attempt context.Context) error {
		return m.runner.Run(attempt, func(ctx context.Context) error {
			var err error
			sent, err = svc.MailCode(ctx, ticket, box)
			return err
		})
	})
	return sent, err
}

func (m *mailCeremony) send(t *testing.T, ticket string) MailedCodeSend {
	t.Helper()
	sent, err := m.sendAs(t, m.service, ticket, m.box)
	if err != nil {
		t.Fatal(err)
	}
	return sent
}

func (m *mailCeremony) prepare(t *testing.T, ticket, code string) (*PreparedVerification, error) {
	t.Helper()
	return m.other.PrepareMailedCode(t.Context(), ticket, MailboxID, code, m.box)
}

func (m *mailCeremony) verdict(t *testing.T, p Proof) Verdict {
	t.Helper()
	f := m.facts()
	r := Request{AccountID: m.b.UserID, Root: m.b.Root, Generation: m.b.Generation, Scope: m.w.y, Use: Open, Account: f.Account,
		Policy: m.w.policy(f, m.w.y), Verified: []Proof{m.b.Primary, p}, RecordsArmed: true, Now: m.now}
	d := Evaluate(r)
	if d.Outcome != Full {
		t.Fatalf("the email OTP answer did not open a full session: %s", d.Outcome)
	}
	return d.Verdict
}

func (m *mailCeremony) commit(t *testing.T, p *PreparedVerification) error {
	t.Helper()
	v := m.verdict(t, p.Proof())
	return m.runner.Run(t.Context(), func(ctx context.Context) error { return p.Commit(ctx, p.Binding(), v) })
}

func (m *mailCeremony) end(t *testing.T, user string) {
	t.Helper()
	if err := m.runner.Run(t.Context(), func(ctx context.Context) error { return m.other.EndMailedCodes(ctx, user) }); err != nil {
		t.Fatal(err)
	}
}

func (m *mailCeremony) flow(t *testing.T, ticket string) flow {
	t.Helper()
	f, err := m.store.getFlow(t.Context(), ticketDigest(ticket), false, false, m.now)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func throttledFor(t *testing.T, err error, want time.Duration) {
	t.Helper()
	var throttle *MailThrottle
	if !errors.As(err, &throttle) || !errors.Is(err, ErrMailThrottled) || throttle.RetryAfter != want {
		t.Fatalf("want a throttle of %s, got %v (%+v)", want, err, throttle)
	}
}

func wrongCode(code string) string {
	if code == "00000000" {
		return "00000001"
	}
	return "00000000"
}

func runMailedCodeStore(t *testing.T, store, other Store, runner credentialtx.Runner) {
	fixture := func(t *testing.T, opts ...func(*Options)) *mailCeremony {
		t.Helper()
		return newMailCeremony(t, store, other, runner, opts...)
	}
	t.Run("offers without mailing then mails a code stored only as keyed digests", func(t *testing.T) {
		m := fixture(t)
		prompt := m.issue(t)
		if len(prompt.Factors) != 1 || prompt.Factors[0].ID != MailboxID || prompt.Factors[0].Kind != KindEmailOTP || prompt.Methods[0] != KindEmailOTP {
			t.Fatalf("the mailbox was not offered: %+v", prompt)
		}
		if f := m.flow(t, prompt.Ticket); f.Mailed != nil {
			t.Fatal("issuing the challenge mailed a code")
		}
		sent := m.send(t, prompt.Ticket)
		if !codeShaped(sent.Code) || !sent.ExpiresAt.Equal(m.now.Add(EmailOTPLifetime)) || !sent.ResendAfter.Equal(m.now.Add(EmailOTPResendInterval)) {
			t.Fatalf("unexpected send: expires %s resend %s", sent.ExpiresAt, sent.ResendAfter)
		}
		f := m.flow(t, prompt.Ticket)
		c := f.Mailed
		if c == nil || c.KeyID != "k1" || len(c.Digest) != 48 || len(c.Address) != 48 || c.Sends != 1 || c.Revision != 1 ||
			c.MailboxVersion != m.box.Version || !c.SentAt.Equal(m.now) || !f.ExpiresAt.Equal(m.now.Add(EmailOTPLifetime)) {
			t.Fatalf("unexpected mailed record: %+v expires %s", c, f.ExpiresAt)
		}
		// The digest is HMAC-SHA-384 under the ring's email OTP pepper,
		// bound to the challenge and the account: never a bare or
		// otherwise keyed hash.
		pepper, err := mfaRing(t, "k1").DeriveKey("k1", "iterion/email-otp/v1")
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(c.Digest, codeDigest(pepper, f.ID, m.b.UserID, sent.Code)) || bytes.Equal(c.Digest, codeDigest(nil, f.ID, m.b.UserID, sent.Code)) {
			t.Fatal("the code digest is not keyed with the email OTP pepper")
		}
		encoded, err := bson.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(encoded, []byte(sent.Code)) || bytes.Contains(encoded, []byte(m.box.Address)) || bytes.Contains(encoded, []byte(prompt.Ticket)) {
			t.Fatal("the challenge row disclosed the code, the address or the ticket")
		}
		p, err := m.prepare(t, prompt.Ticket, sent.Code)
		if err != nil {
			t.Fatal(err)
		}
		proof := p.Proof()
		if proof.FactorID != MailboxID || proof.FactorVersion != m.box.Version || proof.Method != KindEmailOTP || !proof.Anchors.Equal(Anchors{Mail}) ||
			proof.Level != AAL1 || proof.Class != Symmetric || proof.Algorithm != HMACSHA384 || !proof.At.Equal(m.now) {
			t.Fatalf("unexpected email OTP proof: %+v", proof)
		}
		if err := p.Commit(t.Context(), p.Binding(), m.verdict(t, proof)); !errors.Is(err, ErrTransactionRequired) {
			t.Fatalf("committed outside a transaction: %v", err)
		}
		if err := m.commit(t, p); err != nil {
			t.Fatal(err)
		}
		if err := m.commit(t, p); !errors.Is(err, ErrExpiredChallenge) {
			t.Fatalf("the challenge was consumed twice: %v", err)
		}
	})
	t.Run("an answer spends an attempt that is never refunded", func(t *testing.T) {
		m := fixture(t)
		prompt := m.issue(t)
		if _, err := m.prepare(t, prompt.Ticket, "12345678"); !errors.Is(err, ErrBadCode) {
			t.Fatalf("an answer before any send: %v", err)
		}
		sent := m.send(t, prompt.Ticket)
		for range 3 {
			if _, err := m.prepare(t, prompt.Ticket, wrongCode(sent.Code)); !errors.Is(err, ErrBadCode) {
				t.Fatalf("wrong code: %v", err)
			}
		}
		if f := m.flow(t, prompt.Ticket); f.Attempts != 4 || f.MaxAttempts != 5 {
			t.Fatalf("attempts = %d of %d, want four of five reserved", f.Attempts, f.MaxAttempts)
		}
		if _, err := m.prepare(t, prompt.Ticket, sent.Code[:7]+"a"); !errors.Is(err, ErrBadCode) {
			t.Fatalf("malformed code: %v", err)
		}
		if _, err := m.prepare(t, prompt.Ticket, sent.Code); !errors.Is(err, ErrExpiredChallenge) {
			t.Fatalf("the right code after the budget: %v", err)
		}
	})
	t.Run("the ticket's five answers span every code it mails, across resends and an end", func(t *testing.T) {
		m := fixture(t)
		prompt := m.issue(t)
		first := m.send(t, prompt.Ticket)
		for range 2 {
			if _, err := m.prepare(t, prompt.Ticket, wrongCode(first.Code)); !errors.Is(err, ErrBadCode) {
				t.Fatalf("wrong code on the first send: %v", err)
			}
		}
		m.now = m.now.Add(EmailOTPResendInterval)
		second := m.send(t, prompt.Ticket)
		for range 2 {
			if _, err := m.prepare(t, prompt.Ticket, wrongCode(second.Code)); !errors.Is(err, ErrBadCode) {
				t.Fatalf("wrong code on the resend: %v", err)
			}
		}
		m.end(t, m.b.UserID)
		m.now = m.now.Add(EmailOTPResendInterval)
		third := m.send(t, prompt.Ticket)
		if f := m.flow(t, prompt.Ticket); f.Attempts != 4 {
			t.Fatalf("attempts after a resend and an end = %d, want 4", f.Attempts)
		}
		if _, err := m.prepare(t, prompt.Ticket, wrongCode(third.Code)); !errors.Is(err, ErrBadCode) {
			t.Fatalf("fifth answer: %v", err)
		}
		if _, err := m.prepare(t, prompt.Ticket, third.Code); !errors.Is(err, ErrExpiredChallenge) {
			t.Fatalf("a sixth answer was checked: %v", err)
		}
	})
	t.Run("the stored address digest is keyed by the email OTP pepper", func(t *testing.T) {
		m := fixture(t)
		prompt := m.issue(t)
		m.send(t, prompt.Ticket)
		c := m.flow(t, prompt.Ticket).Mailed
		pepper, err := mfaRing(t, "k1").DeriveKey("k1", "iterion/email-otp/v1")
		if err != nil {
			t.Fatal(err)
		}
		keyed := func(key []byte) []byte {
			mac := hmac.New(sha512.New384, key)
			mac.Write([]byte("address"))
			mac.Write([]byte{0})
			mac.Write([]byte(m.box.Address))
			return mac.Sum(nil)
		}
		bare := sha512.Sum384([]byte(m.box.Address))
		if bytes.Equal(c.Address, bare[:]) || bytes.Equal(c.Address, keyed(nil)) {
			t.Fatal("the address digest is testable without the pepper")
		}
		if !bytes.Equal(c.Address, keyed(pepper)) {
			t.Fatal("the address digest is not the pepper-keyed HMAC")
		}
	})
	t.Run("the mailed code writers refuse to run outside a credential transaction", func(t *testing.T) {
		m := fixture(t)
		prompt := m.issue(t)
		f := m.flow(t, prompt.Ticket)
		ctx := t.Context()
		if err := store.putMailed(ctx, f, mailedCode{MailboxVersion: m.box.Version, SentAt: m.now, Sends: 1, Revision: 1}, f.ExpiresAt, m.now); !errors.Is(err, ErrTransactionRequired) {
			t.Errorf("putMailed outside a transaction: %v", err)
		}
		if err := store.endMailed(ctx, m.b.UserID); !errors.Is(err, ErrTransactionRequired) {
			t.Errorf("endMailed outside a transaction: %v", err)
		}
		if _, err := store.claimMailedCode(ctx, m.b.UserID, m.now); !errors.Is(err, ErrTransactionRequired) {
			t.Errorf("claimMailedCode outside a transaction: %v", err)
		}
		if g := m.flow(t, prompt.Ticket); g.Mailed != nil {
			t.Fatalf("a refused write stored a code: %+v", g.Mailed)
		}
	})
	t.Run("a code lives ten minutes from its send whatever the challenge", func(t *testing.T) {
		m := fixture(t, func(o *Options) { o.ChallengeTTL = 30 * time.Minute })
		prompt := m.issue(t)
		sent := m.send(t, prompt.Ticket)
		if f := m.flow(t, prompt.Ticket); !f.ExpiresAt.Equal(m.now.Add(30 * time.Minute)) {
			t.Fatalf("the send shortened the challenge: %s", f.ExpiresAt)
		}
		start := m.now
		m.now = start.Add(EmailOTPLifetime - time.Millisecond)
		p, err := m.prepare(t, prompt.Ticket, sent.Code)
		if err != nil {
			t.Fatal(err)
		}
		v := m.verdict(t, p.Proof())
		m.now = start.Add(EmailOTPLifetime)
		if err := m.runner.Run(t.Context(), func(ctx context.Context) error { return p.Commit(ctx, p.Binding(), v) }); !errors.Is(err, ErrExpiredChallenge) {
			t.Fatalf("a code committed past its lifetime: %v", err)
		}
		if _, err := m.prepare(t, prompt.Ticket, sent.Code); !errors.Is(err, ErrExpiredChallenge) {
			t.Fatalf("a code verified past its lifetime: %v", err)
		}
	})
	t.Run("the first send extends the challenge, never past the step's access", func(t *testing.T) {
		m := fixture(t)
		m.b.Use, m.b.Category = StepUp, ""
		m.b.Step = &StepBinding{Action: Action{Operation: MeetBinding, Target: m.b.UserID, Scope: m.b.Scope, Use: StepUp, Destination: m.b.Scope}, AccessExpires: m.now.Add(7 * time.Minute)}
		prompt := m.issue(t)
		if !prompt.ExpiresAt.Equal(m.now.Add(5 * time.Minute)) {
			t.Fatalf("issued until %s", prompt.ExpiresAt)
		}
		sent := m.send(t, prompt.Ticket)
		if f := m.flow(t, prompt.Ticket); !f.ExpiresAt.Equal(m.now.Add(7*time.Minute)) || !sent.ExpiresAt.Equal(f.ExpiresAt) {
			t.Fatalf("challenge until %s, code until %s, want the access expiry", f.ExpiresAt, sent.ExpiresAt)
		}
	})
	t.Run("a resend waits a minute, supersedes the code and stops at three", func(t *testing.T) {
		m := fixture(t)
		prompt := m.issue(t)
		first := m.send(t, prompt.Ticket)
		start := m.now
		m.now = start.Add(30 * time.Second)
		_, err := m.sendAs(t, m.other, prompt.Ticket, m.box)
		throttledFor(t, err, 30*time.Second)
		m.now = start.Add(EmailOTPResendInterval)
		second, err := m.sendAs(t, m.other, prompt.Ticket, m.box)
		if err != nil {
			t.Fatal(err)
		}
		if c := m.flow(t, prompt.Ticket); c.Mailed.Sends != 2 || c.Mailed.Revision != 2 || !c.ExpiresAt.Equal(start.Add(EmailOTPLifetime)) {
			t.Fatalf("after the resend: %+v until %s", c.Mailed, c.ExpiresAt)
		}
		if !second.ExpiresAt.Equal(start.Add(EmailOTPLifetime)) {
			t.Fatalf("the resend's code outlives its challenge: %s", second.ExpiresAt)
		}
		if first.Code != second.Code {
			if _, err := m.prepare(t, prompt.Ticket, first.Code); !errors.Is(err, ErrBadCode) {
				t.Fatalf("a superseded code verified: %v", err)
			}
		}
		m.now = start.Add(2 * EmailOTPResendInterval)
		third := m.send(t, prompt.Ticket)
		if !third.ResendAfter.IsZero() {
			t.Fatal("the third send announced a fourth")
		}
		m.now = start.Add(3 * EmailOTPResendInterval)
		_, err = m.sendAs(t, m.service, prompt.Ticket, m.box)
		var throttle *MailThrottle
		if !errors.Is(err, ErrMailSendsExhausted) || errors.As(err, &throttle) {
			t.Fatalf("a fourth send: %v, want %v and no wait", err, ErrMailSendsExhausted)
		}
		p, err := m.prepare(t, prompt.Ticket, third.Code)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.commit(t, p); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("ten sends per account per rolling hour across tickets", func(t *testing.T) {
		m := fixture(t)
		start := m.now
		for i := range EmailOTPSendsPerWindow {
			m.now = start.Add(time.Duration(i) * time.Minute)
			m.send(t, m.issue(t).Ticket)
		}
		prompt := m.issue(t)
		_, err := m.sendAs(t, m.other, prompt.Ticket, m.box)
		throttledFor(t, err, start.Add(EmailOTPWindow).Sub(m.now))
		if f := m.flow(t, prompt.Ticket); f.Mailed != nil {
			t.Fatal("a refused send stored a code")
		}
		// Another account keeps its own window.
		other := newMailCeremony(t, m.store, m.store, m.runner)
		other.now = m.now
		other.send(t, other.issue(t).Ticket)
		m.now = start.Add(EmailOTPWindow)
		late := m.issue(t)
		if _, err := m.sendAs(t, m.other, late.Ticket, m.box); err != nil {
			t.Fatalf("the oldest send left the window: %v", err)
		}
		_, err = m.sendAs(t, m.other, m.issue(t).Ticket, m.box)
		throttledFor(t, err, time.Minute)
	})
	t.Run("the mailbox read with the send must be the one offered", func(t *testing.T) {
		m := fixture(t)
		prompt := m.issue(t)
		moved := m.box
		moved.Version++
		if _, err := m.sendAs(t, m.service, prompt.Ticket, moved); !errors.Is(err, ErrFactorChanged) {
			t.Fatalf("a send to a mailbox of another version: %v", err)
		}
		if _, err := m.sendAs(t, m.service, prompt.Ticket, Mailbox{Version: m.box.Version}); !errors.Is(err, ErrFactorChanged) {
			t.Fatalf("a send without an address: %v", err)
		}
		sent := m.send(t, prompt.Ticket)
		if _, err := m.other.PrepareMailedCode(t.Context(), prompt.Ticket, MailboxID, sent.Code, moved); !errors.Is(err, ErrFactorChanged) {
			t.Fatalf("an answer for a mailbox of another version: %v", err)
		}
		elsewhere := m.box
		elsewhere.Address = "elsewhere@example.org"
		if _, err := m.other.PrepareMailedCode(t.Context(), prompt.Ticket, MailboxID, sent.Code, elsewhere); !errors.Is(err, ErrFactorChanged) {
			t.Fatalf("an answer for another address: %v", err)
		}
		if _, err := m.other.PrepareVerify(t.Context(), prompt.Ticket, KindEmailOTP, MailboxID, sent.Code); !errors.Is(err, ErrBadCode) {
			t.Fatalf("the stored-factor path checked a mailed code: %v", err)
		}
		if _, err := m.prepare(t, prompt.Ticket, sent.Code); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a challenge that does not offer the mailbox mails nothing", func(t *testing.T) {
		m := fixture(t)
		m.enroll(t, SHA512)
		factors, err := m.service.Credentials(t.Context(), m.b.UserID)
		if err != nil {
			t.Fatal(err)
		}
		var prompt Prompt
		if err := m.runner.Run(t.Context(), func(ctx context.Context) error {
			var err error
			prompt, err = m.service.Challenge(ctx, m.b, factors, nil)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.sendAs(t, m.service, prompt.Ticket, m.box); !errors.Is(err, ErrEmailOTPNotOffered) {
			t.Fatalf("a TOTP challenge mailed a code: %v", err)
		}
		// A category step-up never offers it (ADR-191 §3).
		step := m.b
		step.Use, step.Scope, step.Category = StepUp, AccountScope(), AccountSecurity
		step.Step = &StepBinding{Action: Action{Operation: "op", Target: m.b.UserID, Scope: AccountScope(), Use: StepUp, Category: AccountSecurity}, MaximumAge: time.Minute, AccessExpires: m.now.Add(time.Hour)}
		if err := m.runner.Run(t.Context(), func(ctx context.Context) error {
			_, err := m.service.Challenge(ctx, step, []Credential{mailboxCredential(m.box.Version)}, nil)
			return err
		}); !errors.Is(err, ErrFactorChanged) {
			t.Fatalf("a category step-up offered the mailbox: %v", err)
		}
		if _, err := m.service.MailCode(t.Context(), prompt.Ticket, m.box); !errors.Is(err, ErrTransactionRequired) {
			t.Fatalf("mailed outside a transaction: %v", err)
		}
	})
	t.Run("ending the account's codes supersedes them on every live challenge of that account only", func(t *testing.T) {
		m := fixture(t)
		first, second := m.issue(t), m.issue(t)
		a, b := m.send(t, first.Ticket), m.send(t, second.Ticket)
		other := newMailCeremony(t, m.store, m.store, m.runner)
		other.now = m.now
		kept := other.issue(t)
		keptCode := other.send(t, kept.Ticket)
		if err := m.other.EndMailedCodes(t.Context(), m.b.UserID); !errors.Is(err, ErrTransactionRequired) {
			t.Fatalf("ended outside a transaction: %v", err)
		}
		m.end(t, m.b.UserID)
		for _, tc := range []struct {
			ticket, code string
		}{{first.Ticket, a.Code}, {second.Ticket, b.Code}} {
			f := m.flow(t, tc.ticket)
			if f.Mailed == nil || len(f.Mailed.Digest) != 0 || f.Mailed.KeyID != "" || len(f.Mailed.Address) != 0 || f.Mailed.Revision != 2 || f.Mailed.Sends != 1 {
				t.Fatalf("the code was not superseded: %+v", f.Mailed)
			}
			if _, err := m.prepare(t, tc.ticket, tc.code); !errors.Is(err, ErrBadCode) {
				t.Fatalf("an ended code verified: %v", err)
			}
		}
		m.end(t, m.b.UserID) // idempotent: nothing left to supersede
		if f := m.flow(t, first.Ticket); f.Mailed.Revision != 2 {
			t.Fatalf("a second end bumped a cleared code: %d", f.Mailed.Revision)
		}
		// The ticket's limits survive the end.
		_, err := m.sendAs(t, m.service, first.Ticket, m.box)
		throttledFor(t, err, EmailOTPResendInterval)
		if _, err := other.prepare(t, kept.Ticket, keptCode.Code); err != nil {
			t.Fatalf("another account's code was ended: %v", err)
		}
	})
	t.Run("only a sign-in or a requirement step-up mails or answers", func(t *testing.T) {
		// A flow listing the mailbox under a category step-up's binding, as
		// no issuance writes it: neither a send nor an answer accepts it.
		m := fixture(t)
		step := m.b
		step.Use, step.Scope, step.Category = StepUp, AccountScope(), AccountSecurity
		step.Step = &StepBinding{Action: Action{Operation: "op", Target: m.b.UserID, Scope: AccountScope(), Use: StepUp, Category: AccountSecurity}, MaximumAge: time.Minute, AccessExpires: m.now.Add(time.Hour)}
		ticket := rand.Text() + "." + rand.Text()
		if err := m.store.putFlow(t.Context(), flow{ID: ticketDigest(ticket), Binding: step.clone(), MaxAttempts: 5, ExpiresAt: m.now.Add(5 * time.Minute),
			Factors: []Choice{{ID: MailboxID, Kind: KindEmailOTP, Version: m.box.Version}}}, m.now); err != nil {
			t.Fatal(err)
		}
		if _, err := m.sendAs(t, m.service, ticket, m.box); !errors.Is(err, ErrExpiredChallenge) {
			t.Fatalf("a category step-up's flow mailed: %v", err)
		}
		if _, err := m.prepare(t, ticket, "12345678"); !errors.Is(err, ErrExpiredChallenge) {
			t.Fatalf("a category step-up's flow took a mailed answer: %v", err)
		}
	})
	t.Run("a digest copied to another challenge validates nothing", func(t *testing.T) {
		m := fixture(t)
		source, target := m.issue(t), m.issue(t)
		sent := m.send(t, source.Ticket)
		copied := m.flow(t, source.Ticket).Mailed.clone()
		into := m.flow(t, target.Ticket)
		if err := m.runner.Run(t.Context(), func(ctx context.Context) error { return m.store.putMailed(ctx, into, copied, into.ExpiresAt, m.now) }); err != nil {
			t.Fatal(err)
		}
		if _, err := m.prepare(t, target.Ticket, sent.Code); !errors.Is(err, ErrBadCode) {
			t.Fatalf("a code verified on a challenge it was not mailed for: %v", err)
		}
	})
	t.Run("a mailed code is replaced only under the revision read", func(t *testing.T) {
		m := fixture(t)
		prompt := m.issue(t)
		stale := m.flow(t, prompt.Ticket)
		m.send(t, prompt.Ticket)
		next := mailedCode{MailboxVersion: m.box.Version, SentAt: m.now, Sends: 1, Revision: 1}
		err := m.runner.Run(t.Context(), func(ctx context.Context) error { return m.store.putMailed(ctx, stale, next, stale.ExpiresAt, m.now) })
		if !errors.Is(err, credentialtx.ErrConflict) {
			t.Fatalf("a send read before another replaced its code: %v", err)
		}
		if f := m.flow(t, prompt.Ticket); len(f.Mailed.Digest) == 0 || f.Mailed.Revision != 1 {
			t.Fatalf("the stale write landed: %+v", f.Mailed)
		}
	})
	t.Run("a code whose key left the ring fails closed", func(t *testing.T) {
		m := fixture(t)
		prompt := m.issue(t)
		sent := m.send(t, prompt.Ticket)
		rotated := func(keys map[string][]byte, current string) *Service {
			ring, err := secrets.NewKeyRingSealer(keys, current)
			if err != nil {
				t.Fatal(err)
			}
			svc, err := NewService(m.store, ring, Options{Now: func() time.Time { return m.now }})
			if err != nil {
				t.Fatal(err)
			}
			return svc
		}
		k1, k2 := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
		if _, err := rotated(map[string][]byte{"k2": k2}, "k2").PrepareMailedCode(t.Context(), prompt.Ticket, MailboxID, sent.Code, m.box); !errors.Is(err, ErrKeyUnavailable) {
			t.Fatalf("a code verified without its key: %v", err)
		}
		if _, err := rotated(map[string][]byte{"k1": k1, "k2": k2}, "k2").PrepareMailedCode(t.Context(), prompt.Ticket, MailboxID, sent.Code, m.box); err != nil {
			t.Fatalf("a code under a retained key: %v", err)
		}
	})
	runMailedCodeRaces(t, fixture)
}

// runMailedCodeRaces builds each pair of acts in both commit orders, then
// truly concurrently: the second instance acts on what the first prepared.
func runMailedCodeRaces(t *testing.T, fixture func(*testing.T, ...func(*Options)) *mailCeremony) {
	for _, resendFirst := range []bool{false, true} {
		name := "F7 verify then resend"
		if resendFirst {
			name = "F7 resend then verify"
		}
		t.Run(name, func(t *testing.T) {
			m := fixture(t)
			prompt := m.issue(t)
			sent := m.send(t, prompt.Ticket)
			m.now = m.now.Add(EmailOTPResendInterval)
			p, err := m.prepare(t, prompt.Ticket, sent.Code)
			if err != nil {
				t.Fatal(err)
			}
			v := m.verdict(t, p.Proof())
			commit := func() error {
				return m.runner.Run(t.Context(), func(ctx context.Context) error { return p.Commit(ctx, p.Binding(), v) })
			}
			resend := func() error {
				_, err := m.sendAs(t, m.service, prompt.Ticket, m.box)
				return err
			}
			if resendFirst {
				first, second := orderedCommits(resend, commit)
				if first != nil || !errors.Is(second, ErrExpiredChallenge) {
					t.Fatalf("resend %v; then the superseded verification committed: %v", first, second)
				}
				return
			}
			first, second := orderedCommits(commit, resend)
			if first != nil || !errors.Is(second, ErrExpiredChallenge) {
				t.Fatalf("verification %v; then a resend on the consumed challenge: %v", first, second)
			}
		})
	}
	for _, endFirst := range []bool{false, true} {
		name := "consume then end"
		if endFirst {
			name = "end then consume"
		}
		t.Run(name, func(t *testing.T) {
			m := fixture(t)
			prompt := m.issue(t)
			sent := m.send(t, prompt.Ticket)
			p, err := m.prepare(t, prompt.Ticket, sent.Code)
			if err != nil {
				t.Fatal(err)
			}
			v := m.verdict(t, p.Proof())
			commit := func() error {
				return m.runner.Run(t.Context(), func(ctx context.Context) error { return p.Commit(ctx, p.Binding(), v) })
			}
			end := func() error {
				return m.runner.Run(t.Context(), func(ctx context.Context) error { return m.other.EndMailedCodes(ctx, m.b.UserID) })
			}
			if endFirst {
				first, second := orderedCommits(end, commit)
				if first != nil || !errors.Is(second, ErrExpiredChallenge) {
					t.Fatalf("end %v; then the ended code committed: %v", first, second)
				}
				return
			}
			first, second := orderedCommits(commit, end)
			if first != nil || second != nil {
				t.Fatalf("commit %v, end %v", first, second)
			}
		})
	}
	t.Run("send against send at the account cap", func(t *testing.T) {
		for _, order := range []string{"in order", "reversed", "concurrent"} {
			t.Run(order, func(t *testing.T) {
				m := fixture(t)
				for range EmailOTPSendsPerWindow - 1 {
					m.send(t, m.issue(t).Ticket)
				}
				a, b := m.issue(t), m.issue(t)
				sendA := func() error { _, err := m.sendAs(t, m.service, a.Ticket, m.box); return err }
				sendB := func() error { _, err := m.sendAs(t, m.other, b.Ticket, m.box); return err }
				var errA, errB error
				switch order {
				case "in order":
					errA, errB = orderedCommits(sendA, sendB)
				case "reversed":
					errB, errA = orderedCommits(sendB, sendA)
				default:
					var wg sync.WaitGroup
					start := make(chan struct{})
					wg.Add(2)
					go func() { defer wg.Done(); <-start; errA = sendA() }()
					go func() { defer wg.Done(); <-start; errB = sendB() }()
					close(start)
					wg.Wait()
				}
				if (errA == nil) == (errB == nil) || !errors.Is(errA, ErrMailThrottled) && !errors.Is(errB, ErrMailThrottled) {
					t.Fatalf("the cap's last send went to both or neither: %v / %v", errA, errB)
				}
				mailed := 0
				for _, ticket := range []string{a.Ticket, b.Ticket} {
					if m.flow(t, ticket).Mailed != nil {
						mailed++
					}
				}
				if mailed != 1 {
					t.Fatalf("%d codes stored for one claim", mailed)
				}
			})
		}
	})
}

// TestEmailOTPCodeSpansItsSpace draws 64 codes: all below 10^7 has
// probability 10^-64, a digit position stuck on one value 8·10^-63.
func TestEmailOTPCodeSpansItsSpace(t *testing.T) {
	seen := make([]map[byte]bool, EmailOTPDigits)
	for i := range seen {
		seen[i] = map[byte]bool{}
	}
	high := false
	for range 64 {
		code, err := newCode()
		if err != nil {
			t.Fatal(err)
		}
		if !codeShaped(code) {
			t.Fatalf("not code-shaped: %q", code)
		}
		if code[0] != '0' {
			high = true
		}
		for i := range EmailOTPDigits {
			seen[i][code[i]] = true
		}
	}
	for i, s := range seen {
		if len(s) < 2 {
			t.Fatalf("digit %d never varied over 64 draws: %v", i, s)
		}
	}
	if !high {
		t.Fatal("64 draws all below 10^7")
	}
}

func TestMemoryMailedCodeStore(t *testing.T) {
	tx := credentialtx.NewMemory()
	store := NewMemoryStore(tx)
	runMailedCodeStore(t, store, store, tx)
}

func TestMongoMailedCodeStore(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set")
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal("connect to test Mongo")
	}
	db := client.Database("iterion_mfa_otp_" + rand.Text())
	t.Cleanup(func() {
		teardown, done := mongotest.TeardownCtx()
		defer done()
		if err := db.Drop(teardown); err != nil {
			t.Error("could not drop test database")
		}
		if err := client.Disconnect(teardown); err != nil {
			t.Error("could not close test client")
		}
	})
	store := NewMongoStore(db)
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	runMailedCodeStore(t, store, NewMongoStore(db), credentialtx.NewMongo(db))
}
