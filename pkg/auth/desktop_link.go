package auth

import (
	"context"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// DeferLinkAnswer checks the connector response against the offered identity.
// The native client must redeem its desktop ticket before the original
// challenge can commit. No session is created for the system browser.
func (s *Service) DeferLinkAnswer(ctx context.Context, pending oidc.LinkAnswer, ext oidc.ExternalUser) (DesktopLogin, error) {
	if s.records == nil || pending.Provider == "" || pending.Provider != ext.Provider || ext.Subject == "" {
		return DesktopLogin{}, mfa.ErrExpiredChallenge
	}
	if !pending.StartedAt.IsZero() {
		return s.deferStepUpLink(ctx, pending, ext)
	}
	if pending.Factor != identity.LinkCredentialID(ext.Provider, ext.Subject) {
		return DesktopLogin{}, mfa.ErrBadCode
	}
	b, choice, err := s.records.factors.LinkAnswerBinding(ctx, pending.Challenge, pending.Factor)
	if err != nil {
		return DesktopLogin{}, err
	}
	_, account, err := s.challengeAccount(ctx, b)
	if err != nil {
		return DesktopLogin{}, err
	}
	credential, err := findCredential(account, choice.ID)
	if err != nil || credential.Provider != ext.Provider || credential.Unusable || credential.Version != choice.Version || credential.Method != mfa.KindLink {
		return DesktopLogin{}, mfa.ErrExpiredChallenge
	}
	proof, err := s.linkProof(credential, account.IdPTrust[credential.ID], ext, s.now())
	if err != nil {
		return DesktopLogin{}, err
	}
	return DesktopLogin{
		UserID: b.UserID, Root: SessionRoot{ID: b.Root, Generation: b.Generation},
		Provider: credential.Provider, PreferredTeamID: b.Scope.TeamID,
		Primary: &proof, LinkChallengeDigest: pending.Challenge,
	}, nil
}

// Rejoin the normal sign-in transaction with the verified link proof and the
// original challenge's primary, scope and prospective session lineage.
func (s *Service) redeemLinkAnswer(ctx context.Context, d DesktopLogin, ua, ip string) (LoginResult, error) {
	if s.records == nil || d.Primary == nil || d.Provider == "" || d.Primary.Provider != d.Provider {
		return LoginResult{}, mfa.ErrExpiredChallenge
	}
	if !d.StepStartedAt.IsZero() {
		return s.redeemStepUpLink(ctx, d, ua, ip)
	}
	prepared, err := s.records.factors.PrepareLink(ctx, d.LinkChallengeDigest, d.Primary.FactorID, func(b mfa.Binding, _ mfa.Choice) (mfa.Proof, error) {
		if b.UserID != d.UserID || b.Scope.TeamID != d.PreferredTeamID || d.Root.ID != b.Root || d.Root.Generation != b.Generation {
			return mfa.Proof{}, mfa.ErrExpiredChallenge
		}
		return d.Primary.Clone(), nil
	})
	if err != nil {
		return LoginResult{}, err
	}
	return s.finishAnswer(ctx, signInAnswer{proof: prepared, userAgent: ua, ip: ip})
}
