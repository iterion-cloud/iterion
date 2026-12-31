package auth

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/mail"
)

// ErrEmailOTPUnavailable is a committed send whose mail did not leave: the
// send counted, nothing is refunded, and the user asks again after the
// resend interval.
var ErrEmailOTPUnavailable = errors.New("auth: the email OTP could not be mailed")

// EmailOTPSent tells the client until when the mailed code is valid and
// from when it may ask for another (zero when the ticket mails no other).
type EmailOTPSent struct {
	ExpiresAt   time.Time  `json:"expires_at"`
	ResendAfter *time.Time `json:"resend_after,omitempty"`
}

// SendEmailOTP mails a code for a sign-in challenge: the ticket is the
// credential, as for VerifySecondFactor.
func (s *Service) SendEmailOTP(ctx context.Context, ticket string) (EmailOTPSent, error) {
	return s.sendMailedCode(ctx, nil, ticket)
}

// SendStepUpEmailOTP mails a code for the caller's requirement step-up
// (MeetBinding); the ticket must name the caller's own lineage.
func (s *Service) SendStepUpEmailOTP(ctx context.Context, id Identity, ticket string) (EmailOTPSent, error) {
	if id.Credential != CredentialAccessToken || id.UserID == "" || id.SessionLineage == "" || id.ExpiresAt.IsZero() {
		return EmailOTPSent{}, ErrNotDerivable
	}
	return s.sendMailedCode(ctx, &id, ticket)
}

// sendMailedCode draws and stores the code in one credential transaction
// that re-reads the account and what the gate offers the ticket now, then
// mails it after the commit. The account document is written in that
// transaction, so an address change or a reset committing alongside
// serialises with the send: the code goes to the mailbox the commit read,
// or the send is refused.
func (s *Service) sendMailedCode(ctx context.Context, actor *Identity, ticket string) (EmailOTPSent, error) {
	if s.records == nil || ticket == "" {
		return EmailOTPSent{}, mfa.ErrExpiredChallenge
	}
	if !s.EmailEnabled() {
		return EmailOTPSent{}, mfa.ErrEmailOTPNotOffered
	}
	factors := s.records.factors
	b, err := factors.BindingFor(ctx, ticket, false)
	if err != nil {
		return EmailOTPSent{}, err
	}
	var sent mfa.MailedCodeSend
	var to string
	err = credentialtx.Retry(ctx, s.records.acts.timeout, func(attempt context.Context) error {
		return s.records.acts.runner.Run(attempt, func(tx context.Context) error {
			u, a, err := s.mailOffer(tx, actor, b)
			if err != nil {
				return err
			}
			// The gate offered the mailbox, so this read has one.
			box, _ := mailboxOf(u, a)
			if sent, err = factors.MailCode(tx, ticket, box); err != nil {
				return err
			}
			to = u.Email
			_, err = s.store.WriteCredential(tx, u.ID, identity.CredentialWrite{IfVersion: &u.CredentialVersion})
			return err
		})
	})
	if err != nil {
		return EmailOTPSent{}, err
	}
	msg := mail.RenderEmailOTP(to, mail.EmailOTPData{Code: sent.Code, ExpiresAt: sent.ExpiresAt, Key: sent.MessageKey})
	detached, cancel := context.WithTimeout(context.WithoutCancel(ctx), noticeSendTimeout)
	defer cancel()
	if err := s.mailer.Send(detached, msg); err != nil {
		if s.logger != nil {
			s.logger.Error("auth: mail the email OTP of user %s: %v (the send counted)", b.UserID, err)
		}
		return EmailOTPSent{}, ErrEmailOTPUnavailable
	}
	out := EmailOTPSent{ExpiresAt: sent.ExpiresAt}
	if !sent.ResendAfter.IsZero() {
		at := sent.ResendAfter
		out.ResendAfter = &at
	}
	return out, nil
}

// mailOffer re-reads the ticket's account and requires the ticket to still
// accept the mailbox's answer as the committing answer will judge it
// (mfa.Answerable): the sign-in's request at its landing beside every proof
// the ticket verified, or the step-up's beside its verified first answer.
// A ticket of the other kind is refused.
func (s *Service) mailOffer(tx context.Context, actor *Identity, b mfa.Binding) (identity.User, mfa.Account, error) {
	var u identity.User
	var r mfa.Request
	if actor == nil {
		var a mfa.Account
		var err error
		if u, a, err = s.challengeAccount(tx, b); err != nil {
			return identity.User{}, mfa.Account{}, err
		}
		lc, err := s.prepareLogin(tx, u, b.Scope.TeamID)
		if err != nil {
			return identity.User{}, mfa.Account{}, err
		}
		if lc.scope() != b.Scope {
			return identity.User{}, mfa.Account{}, mfa.ErrExpiredChallenge
		}
		r = signInRequest(u, a, b, s.now(), s.records.Armed())
		if _, err = s.policyDecision(tx, u, &r); err != nil {
			return identity.User{}, mfa.Account{}, err
		}
	} else {
		var err error
		if u, r, err = s.stepSnapshot(tx, *actor, b); err != nil {
			return identity.User{}, mfa.Account{}, err
		}
	}
	ids, asks := s.records.factors.Answerable(b, r)
	if !asks {
		return identity.User{}, mfa.Account{}, mfa.ErrExpiredChallenge
	}
	if !slices.Contains(ids, mfa.MailboxID) {
		return identity.User{}, mfa.Account{}, mfa.ErrEmailOTPNotOffered
	}
	return u, r.Account, nil
}

// mailboxOf is the account's mailbox as this read sees it: present only
// while the account has an address and a mailer can reach it (facts).
func mailboxOf(u identity.User, a mfa.Account) (mfa.Mailbox, bool) {
	for _, c := range a.Credentials {
		if c.ID == mfa.MailboxID && c.Method == mfa.KindEmailOTP && u.Email != "" {
			return mfa.Mailbox{Address: identity.NormalizeEmail(u.Email), Version: c.Version}, true
		}
	}
	return mfa.Mailbox{}, false
}

// endMailedCodes supersedes the codes mailed to the address an act moves,
// in that act's transaction.
func (s *Service) endMailedCodes(tx context.Context, userID string) error {
	if s.records == nil {
		return nil
	}
	return s.records.factors.EndMailedCodes(tx, userID)
}
