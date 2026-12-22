package mfa

import "errors"

// MailboxID names the account's mailbox as a credential. The mailbox is
// never stored as a factor: the service presents it beside the stored
// credentials while the account has an address and a mailer can reach it.
const MailboxID = "mailbox"

// errNotEnrollable refuses an enrolment act for a method that has none:
// the email OTP needs no enrolment, its credential is the mailbox (ADR-191
// §2, the writers table).
var errNotEnrollable = errors.New("mfa: this method has no enrolment")

// emailOTP is the code mailed to the account's address: level aal1, beside
// the second factors without being one, never held, and always anchored on
// `mail` (ADR-191 §1, §2 Rules 5, 6 and 8). The compiled gate builds its
// profile from these declarations; issuing, mailing and checking a code
// belong to the challenge store, which keeps the code's digest on the
// challenge.
type emailOTP struct{}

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

// Challenge and Verify refuse: a mailed code is neither offered nor checked
// through the stored-factor path, whose request carries no mailed digest.
func (emailOTP) Challenge(ChallengeRequest) (Prompt, error) { return Prompt{}, ErrFactorChanged }
func (emailOTP) Verify(VerifyRequest) (Verification, error) { return Verification{}, ErrBadCode }

// MailboxCredential is the account's mailbox as the gate reads it. Its
// version follows the account's credential version: a mailbox proof made
// before any credential act, an address change included, is refused when it
// is presented fresh, since the gate compares a fresh proof's version with
// the credential's. A session's carried proofs are not compared again. A
// rise's hold on the mailbox names the mailbox, not that version
// (Award.names): no credential act ends it before its hold date.
func MailboxCredential(credentialVersion int64) Credential {
	return Credential{
		ID: MailboxID, Version: credentialVersion + 1, Method: KindEmailOTP,
		Class: Symmetric, Algorithm: HMACSHA384, Transport: TransportUnknown, Level: AAL1,
		Anchors: Anchors{Mail},
	}
}
