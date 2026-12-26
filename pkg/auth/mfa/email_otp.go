package mfa

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha512"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"
)

// MailboxID names the account's mailbox as a credential. The mailbox is
// never stored as a factor: the service presents it beside the stored
// credentials while the account has an address and a mailer can reach it.
const MailboxID = "mailbox"

// The mailed code's limits (ADR-191 §1 leaves every value open; these are
// the slice's decision). A code has EmailOTPDigits decimal digits drawn
// uniformly; it lives EmailOTPLifetime from its send, never past its
// ticket; a ticket mails at most EmailOTPSendsPerTicket codes, at least
// EmailOTPResendInterval apart; an account receives at most
// EmailOTPSendsPerWindow codes per rolling EmailOTPWindow, whatever the
// ticket. Answers spend the ticket's attempt budget like every method's.
const (
	EmailOTPDigits         = 8
	EmailOTPLifetime       = 10 * time.Minute
	EmailOTPSendsPerTicket = 3
	EmailOTPResendInterval = time.Minute
	EmailOTPSendsPerWindow = 10
	EmailOTPWindow         = time.Hour

	// emailOTPLabel labels the key ring derivation of the pepper a mailed
	// code's digest and its address digest are keyed with. A code below
	// 128 bits is never stored under a bare hash (ADR-191 §1, ADR-156).
	emailOTPLabel = "iterion/email-otp/v1"
)

var (
	// errNotEnrollable refuses an enrolment act for a method that has none:
	// the email OTP needs no enrolment, its credential is the mailbox
	// (ADR-191 §2, the writers table).
	errNotEnrollable = errors.New("mfa: this method has no enrolment")
	// ErrEmailOTPNotOffered refuses to mail a code for a challenge that
	// does not offer the mailbox, or no longer would.
	ErrEmailOTPNotOffered = errors.New("mfa: the email OTP is not offered on this challenge")
	// ErrMailThrottled refuses a send past a ticket's or an account's
	// limits; MailThrottle carries when the next send may succeed.
	ErrMailThrottled = errors.New("mfa: email OTP sends throttled")
	// ErrMailSendsExhausted refuses a send on a ticket that mailed its last
	// code: no wait makes it mail another. Its last code still answers until
	// the ticket expires; more codes take a new sign-in or step-up.
	ErrMailSendsExhausted = errors.New("mfa: this challenge mailed its last code")
)

// MailThrottle is a refused send and the wait before another may succeed.
type MailThrottle struct{ RetryAfter time.Duration }

func (*MailThrottle) Error() string { return ErrMailThrottled.Error() }
func (*MailThrottle) Unwrap() error { return ErrMailThrottled }

// emailOTP is the code mailed to the account's address: level aal1, beside
// the second factors without being one, never held, and always anchored on
// `mail` (ADR-191 §1, §2 Rules 5, 6 and 8). The compiled gate builds its
// profile from these declarations; the challenge store keeps the mailed
// code's keyed digest on the challenge.
type emailOTP struct{ ring KeyRing }

var (
	_ Method = emailOTP{}
	_ Beside = emailOTP{}
)

func (emailOTP) Kind() Kind         { return KindEmailOTP }
func (emailOTP) Level() Level       { return AAL1 }
func (emailOTP) Class() Class       { return Symmetric }
func (emailOTP) Held() bool         { return false }
func (emailOTP) MailAnchored() bool { return true }
func (emailOTP) Algorithm() string  { return HMACSHA384 }

func (emailOTP) Enroll(EnrollRequest) (Enrollment, error) { return Enrollment{}, errNotEnrollable }

// Challenge offers the mailbox and mails nothing: the user picks the
// method, then asks for the code (Service.MailCode). Only a sign-in and
// the requirement step-up (MeetBinding) ask for it; a category step-up's
// held-factor condition never accepts it (ADR-191 §3).
func (emailOTP) Challenge(req ChallengeRequest) (Prompt, error) {
	if req.Credential.ID != MailboxID || !req.Binding.mailable() {
		return Prompt{}, ErrExpiredChallenge
	}
	return req.prompt(KindEmailOTP)
}

// Verify checks an answer against the code the ticket last mailed: its
// lifetime, the mailbox it was mailed to (version and address) and its
// keyed digest, compared in constant time. A code whose key left the ring
// fails closed.
func (m emailOTP) Verify(req VerifyRequest) (Verification, error) {
	a := req.mailed
	if a == nil || req.Confirm || a.code == nil || a.code.KeyID == "" || len(a.code.Digest) == 0 || !codeShaped(req.Code) {
		return Verification{}, ErrBadCode
	}
	c := a.code
	if !req.At.Before(c.SentAt.Add(EmailOTPLifetime)) {
		return Verification{}, ErrExpiredChallenge
	}
	if c.MailboxVersion != a.box.Version || c.MailboxVersion != a.choice {
		return Verification{}, ErrFactorChanged
	}
	pepper, err := emailOTPPepper(m.ring, c.KeyID)
	if err != nil {
		return Verification{}, err
	}
	defer clear(pepper)
	if !hmac.Equal(addressDigest(pepper, a.box.Address), c.Address) {
		return Verification{}, ErrFactorChanged
	}
	if !hmac.Equal(codeDigest(pepper, a.flow, a.user, req.Code), c.Digest) {
		return Verification{}, ErrBadCode
	}
	return Verification{Proof: mailboxCredential(c.MailboxVersion).Proof(req.At)}, nil
}

// MailboxCredential is the account's mailbox as the gate reads it. Its
// version follows the account's credential version: a mailbox proof made
// before any credential act, an address change included, is refused when it
// is presented fresh, since the gate compares a fresh proof's version with
// the credential's. A session's carried proofs are not compared again. A
// rise's hold on the mailbox names the mailbox, not that version
// (Award.names): no credential act ends it before its hold date.
func MailboxCredential(credentialVersion int64) Credential {
	return mailboxCredential(credentialVersion + 1)
}

func mailboxCredential(version int64) Credential {
	return Credential{
		ID: MailboxID, Version: version, Method: KindEmailOTP,
		Class: Symmetric, Algorithm: HMACSHA384, Transport: TransportUnknown, Level: AAL1,
		Anchors: Anchors{Mail},
	}
}

// Mailbox is the account's mailbox as the caller reads it in the act that
// mails or checks a code: the address and the mailbox credential's version.
type Mailbox struct {
	Address string
	Version int64
}

// mailedCode is the code a challenge last mailed. Only keyed digests are
// stored: of the code, bound to the challenge and the account, and of the
// address it went to. Revision grows with every send and every clear, so a
// verification prepared against a code that a resend or an invalidation
// superseded cannot consume the challenge. A clear keeps the send count
// and time: the ticket's limits survive it.
type mailedCode struct {
	KeyID          string    `bson:"key_id,omitempty"`
	Digest         []byte    `bson:"digest,omitempty"`
	Address        []byte    `bson:"address,omitempty"`
	MailboxVersion int64     `bson:"mailbox_version"`
	SentAt         time.Time `bson:"sent_at"`
	Sends          int       `bson:"sends"`
	Revision       int64     `bson:"revision"`
}

func (c mailedCode) clone() mailedCode {
	c.Digest = slices.Clone(c.Digest)
	c.Address = slices.Clone(c.Address)
	return c
}

// cleared drops the code material and supersedes the code.
func (c mailedCode) cleared() mailedCode {
	c.KeyID, c.Digest, c.Address = "", nil, nil
	c.Revision++
	return c
}

func (c *mailedCode) revision() int64 {
	if c == nil {
		return 0
	}
	return c.Revision
}

// mailedAnswer is what Verify checks an answer against.
type mailedAnswer struct {
	flow, user string
	code       *mailedCode
	box        Mailbox
	choice     int64
}

// mailable reports a binding whose challenge may offer and mail the code:
// a sign-in, or a step-up for the binding's requirement.
func (b Binding) mailable() bool {
	return b.Use == Open || b.Use == StepUp && b.Step != nil && b.Step.Action.Operation == MeetBinding
}

func emailOTPPepper(ring KeyRing, kid string) ([]byte, error) {
	if ring == nil || kid == "" {
		return nil, ErrKeyUnavailable
	}
	key, err := ring.DeriveKey(kid, emailOTPLabel)
	if err != nil || len(key) < sha512.Size384 {
		clear(key)
		return nil, ErrKeyUnavailable
	}
	return key, nil
}

// codeDigest binds a code to its challenge and its account, so a digest
// copied onto another challenge validates nothing.
func codeDigest(pepper []byte, flowID, userID, code string) []byte {
	mac := hmac.New(sha512.New384, pepper)
	mac.Write([]byte(flowID))
	mac.Write([]byte{0})
	mac.Write([]byte(userID))
	mac.Write([]byte{0})
	mac.Write([]byte(code))
	return mac.Sum(nil)
}

// addressDigest is keyed too: an address is guessable, a bare hash of it
// on the challenge would disclose it to a reader of the store.
func addressDigest(pepper []byte, address string) []byte {
	mac := hmac.New(sha512.New384, pepper)
	mac.Write([]byte("address"))
	mac.Write([]byte{0})
	mac.Write([]byte(address))
	return mac.Sum(nil)
}

var codeSpace = big.NewInt(100_000_000) // 10^EmailOTPDigits

func newCode() (string, error) {
	n, err := rand.Int(rand.Reader, codeSpace)
	if err != nil {
		return "", fmt.Errorf("mfa: draw an email OTP: %w", err)
	}
	return fmt.Sprintf("%0*d", EmailOTPDigits, n), nil
}

func codeShaped(code string) bool {
	if len(code) != EmailOTPDigits {
		return false
	}
	for i := 0; i < len(code); i++ {
		if code[i] < '0' || code[i] > '9' {
			return false
		}
	}
	return true
}

// MailedCodeSend is a code to mail, once its act committed. Code is the
// only copy of the raw code: the caller mails it and keeps it nowhere.
// MessageKey names this send for a deterministic message id. ResendAfter
// is zero when the ticket can mail no other code.
type MailedCodeSend struct {
	Code        string
	MessageKey  string
	ExpiresAt   time.Time
	ResendAfter time.Time
}

// MailCode draws a new code for the ticket's mailbox and stores its digest
// in the caller's credential transaction; the caller mails the code after
// the commit, never before. The ticket must offer the mailbox at the
// version the caller read in the same transaction, to the address read
// with it. A send before the resend interval or past the account's
// rolling-hour cap is refused (MailThrottle), one past the ticket's last
// code for good (ErrMailSendsExhausted); a refused or
// failed delivery refunds nothing. The first send extends the challenge to
// the code's lifetime, never past a step-up's access expiry; a resend
// supersedes the earlier code and extends nothing.
func (s *Service) MailCode(ctx context.Context, ticket string, box Mailbox) (MailedCodeSend, error) {
	if err := inAct(ctx); err != nil {
		return MailedCodeSend{}, err
	}
	now := s.now()
	f, err := s.store.getFlow(ctx, ticketDigest(ticket), false, false, now)
	if err != nil {
		return MailedCodeSend{}, err
	}
	if !f.Binding.valid() || !f.Binding.mailable() {
		return MailedCodeSend{}, ErrExpiredChallenge
	}
	choice, err := f.choice(KindEmailOTP, MailboxID)
	if err != nil {
		return MailedCodeSend{}, ErrEmailOTPNotOffered
	}
	if box.Address == "" || box.Version != choice.Version {
		return MailedCodeSend{}, ErrFactorChanged
	}
	prev := f.Mailed
	if prev != nil {
		if prev.Sends >= EmailOTPSendsPerTicket {
			return MailedCodeSend{}, ErrMailSendsExhausted
		}
		if next := prev.SentAt.Add(EmailOTPResendInterval); now.Before(next) {
			return MailedCodeSend{}, &MailThrottle{RetryAfter: next.Sub(now)}
		}
	}
	if retry, err := s.store.claimMailedCode(ctx, f.Binding.UserID, now); err != nil {
		return MailedCodeSend{}, err
	} else if retry > 0 {
		return MailedCodeSend{}, &MailThrottle{RetryAfter: retry}
	}
	kid := s.ring.CurrentKeyID()
	pepper, err := emailOTPPepper(s.ring, kid)
	if err != nil {
		return MailedCodeSend{}, err
	}
	defer clear(pepper)
	code, err := newCode()
	if err != nil {
		return MailedCodeSend{}, err
	}
	next := mailedCode{KeyID: kid, Digest: codeDigest(pepper, f.ID, f.Binding.UserID, code), Address: addressDigest(pepper, box.Address),
		MailboxVersion: box.Version, SentAt: now, Sends: 1, Revision: prev.revision() + 1}
	expires := f.ExpiresAt
	if prev == nil {
		extended := now.Add(EmailOTPLifetime)
		if step := f.Binding.Step; step != nil && step.AccessExpires.Before(extended) {
			extended = step.AccessExpires.UTC().Truncate(time.Millisecond)
		}
		if extended.After(expires) {
			expires = extended
		}
	} else {
		next.Sends = prev.Sends + 1
	}
	if err := s.store.putMailed(ctx, f, next, expires, now); err != nil {
		return MailedCodeSend{}, err
	}
	out := MailedCodeSend{Code: code, MessageKey: fmt.Sprintf("%s/%d", f.ID, next.Revision), ExpiresAt: now.Add(EmailOTPLifetime)}
	if expires.Before(out.ExpiresAt) {
		out.ExpiresAt = expires
	}
	if resend := now.Add(EmailOTPResendInterval); next.Sends < EmailOTPSendsPerTicket && resend.Before(out.ExpiresAt) {
		out.ResendAfter = resend
	}
	return out, nil
}

// PrepareMailedCode reserves an attempt, then checks the answer against
// the code the ticket last mailed to box, the mailbox the caller read for
// the ticket's account. Commit consumes the challenge only while no resend
// or invalidation superseded that code.
func (s *Service) PrepareMailedCode(ctx context.Context, ticket, factorID, code string, box Mailbox) (*PreparedVerification, error) {
	f, err := s.attempt(ctx, ticket, false)
	if err != nil {
		return nil, err
	}
	if !f.Binding.mailable() {
		return nil, ErrExpiredChallenge
	}
	choice, err := f.choice(KindEmailOTP, factorID)
	if err != nil {
		return nil, err
	}
	var mailed *mailedCode
	if f.Mailed != nil {
		c := f.Mailed.clone()
		mailed = &c
	}
	request := VerifyRequest{At: s.now(), Code: code, mailed: &mailedAnswer{flow: f.ID, user: f.Binding.UserID, code: mailed, box: box, choice: choice.Version}}
	candidate, err := s.methods[KindEmailOTP].Verify(request)
	if err != nil {
		return nil, err
	}
	return &PreparedVerification{service: s, f: f, candidate: candidate}, nil
}

// EndMailedCodes supersedes every code the account's live challenges
// mailed, in the caller's credential transaction: the act that moves or
// replaces the mailbox ends what was sent to it (ADR-191 §2, Rule 6).
func (s *Service) EndMailedCodes(ctx context.Context, userID string) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	return s.store.endMailed(ctx, userID)
}
