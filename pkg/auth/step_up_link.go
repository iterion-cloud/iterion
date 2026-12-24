package auth

import (
	"context"
	"slices"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// BeginStepUpLink can name only the exact existing link chosen by the
// challenge. The exchange never enters provisioning or the linking flow.
func (s *Service) BeginStepUpLink(ctx context.Context, id Identity, ticket, factorID string) (oidc.LinkAnswer, error) {
	if s.records == nil || id.Credential != CredentialAccessToken || id.ExpiresAt.IsZero() {
		return oidc.LinkAnswer{}, mfa.ErrExpiredChallenge
	}
	digest, b, choice, err := s.records.factors.StepLinkChallenge(ctx, ticket, factorID)
	if err != nil {
		return oidc.LinkAnswer{}, err
	}
	c, err := s.offeredLink(ctx, id, b, choice)
	if err != nil {
		return oidc.LinkAnswer{}, err
	}
	return oidc.LinkAnswer{Challenge: digest, Factor: c.ID, Provider: c.Provider,
		StartedAt: s.now().UTC().Truncate(time.Millisecond), MaximumAge: b.Step.MaximumAge}, nil
}

func (s *Service) offeredLink(ctx context.Context, actor Identity, b mfa.Binding, choice mfa.Choice) (mfa.Credential, error) {
	_, req, err := s.stepSnapshot(ctx, actor, b)
	if err != nil {
		return mfa.Credential{}, err
	}
	// The ticket still accepts this link as the commit will judge it.
	ids, _ := s.records.factors.Answerable(b, req)
	c, err := findCredential(req.Account, choice.ID)
	if err != nil || c.Method != mfa.KindLink || c.Provider == "" || c.Unusable || c.Version != choice.Version ||
		!slices.Contains(ids, choice.ID) {
		return mfa.Credential{}, mfa.ErrExpiredChallenge
	}
	return c, nil
}

// A desktop flow returns to the loopback client. Its browser need not
// possess a session. Resolve the starter only from the original ticket.
func stepStarter(b mfa.Binding) Identity {
	return Identity{UserID: b.UserID, SessionLineage: b.Root, SessionGeneration: b.Generation,
		ExpiresAt: b.Step.AccessExpires, Credential: CredentialAccessToken,
		TeamID: b.Step.TeamID, OrgID: b.Step.OrgID, IsSuperAdmin: b.Step.Admin}
}

// CheckStepUpLink refuses a lost starter before the provider exchange.
// Browser flows also require the same session in the returning browser.
func (s *Service) CheckStepUpLink(ctx context.Context, pending oidc.LinkAnswer, browser *Identity) error {
	if s.records == nil || pending.StartedAt.IsZero() || pending.StartedAt.After(s.now()) {
		return mfa.ErrExpiredChallenge
	}
	b, choice, err := s.records.factors.StepLinkBinding(ctx, pending.Challenge, pending.Factor)
	if err != nil {
		return err
	}
	actor := stepStarter(b)
	if browser != nil {
		actor = *browser
	}
	c, err := s.offeredLink(ctx, actor, b, choice)
	if err != nil {
		return err
	}
	if c.Provider != pending.Provider || b.Step.MaximumAge != pending.MaximumAge {
		return mfa.ErrExpiredChallenge
	}
	return nil
}

// Both opening and step-up answers retain the connector's verified time.
// The challenge separately checks the use and any required freshness.
func verifiedLinkProof(c mfa.Credential, ext oidc.ExternalUser, now time.Time) (mfa.Proof, error) {
	if ext.Subject == "" || c.Method != mfa.KindLink || c.Provider != ext.Provider || c.ID != identity.LinkCredentialID(ext.Provider, ext.Subject) {
		return mfa.Proof{}, mfa.ErrBadCode
	}
	if ext.AuthTime.IsZero() {
		return c.Proof(now.UTC().Truncate(time.Millisecond)), nil
	}
	if ext.AuthTime.After(now) {
		return mfa.Proof{}, mfa.ErrBadCode
	}
	proof := c.Proof(ext.AuthTime.UTC().Truncate(time.Millisecond))
	proof.AssertedTime = true
	return proof, nil
}

func (s *Service) FinishStepUpLink(ctx context.Context, actor Identity, pending oidc.LinkAnswer, ext oidc.ExternalUser, ua, ip string) (LoginResult, error) {
	if s.records == nil || actor.ExpiresAt.IsZero() || pending.Provider == "" || pending.Provider != ext.Provider {
		return LoginResult{}, mfa.ErrExpiredChallenge
	}
	p, err := s.records.factors.PrepareStepLink(ctx, pending.Challenge, pending.Factor, pending.StartedAt, func(b mfa.Binding, choice mfa.Choice) (mfa.Proof, error) {
		c, err := s.offeredLink(ctx, actor, b, choice)
		if err != nil {
			return mfa.Proof{}, err
		}
		if b.Step.MaximumAge != pending.MaximumAge {
			return mfa.Proof{}, mfa.ErrExpiredChallenge
		}
		return verifiedLinkProof(c, ext, s.now())
	})
	if err != nil {
		return LoginResult{}, err
	}
	return s.finishAnswer(ctx, signInAnswer{actor: &actor, proof: p, userAgent: ua, ip: ip})
}

func (s *Service) deferStepUpLink(ctx context.Context, pending oidc.LinkAnswer, ext oidc.ExternalUser) (DesktopLogin, error) {
	b, choice, err := s.records.factors.StepLinkBinding(ctx, pending.Challenge, pending.Factor)
	if err != nil {
		return DesktopLogin{}, err
	}
	c, err := s.offeredLink(ctx, stepStarter(b), b, choice)
	if err != nil {
		return DesktopLogin{}, err
	}
	proof, err := verifiedLinkProof(c, ext, s.now())
	if err != nil || pending.StartedAt.After(s.now()) || pending.MaximumAge != b.Step.MaximumAge ||
		pending.MaximumAge > 0 && (!proof.AssertedTime || proof.At.Before(pending.StartedAt.Add(-pending.MaximumAge))) {
		return DesktopLogin{}, mfa.ErrBadCode
	}
	return DesktopLogin{UserID: b.UserID, Root: SessionRoot{ID: b.Root, Generation: b.Generation},
		Provider: c.Provider, PreferredTeamID: b.Step.TeamID, Primary: &proof, StepStartedAt: pending.StartedAt,
		LinkChallengeDigest: pending.Challenge}, nil
}

func (s *Service) redeemStepUpLink(ctx context.Context, d DesktopLogin, ua, ip string) (LoginResult, error) {
	p, err := s.records.factors.PrepareStepLink(ctx, d.LinkChallengeDigest, d.Primary.FactorID, d.StepStartedAt, func(b mfa.Binding, choice mfa.Choice) (mfa.Proof, error) {
		if b.UserID != d.UserID || b.Step.TeamID != d.PreferredTeamID || d.Root.ID != b.Root || d.Root.Generation != b.Generation {
			return mfa.Proof{}, mfa.ErrExpiredChallenge
		}
		c, err := s.offeredLink(ctx, stepStarter(b), b, choice)
		if err != nil {
			return mfa.Proof{}, err
		}
		if c.Provider != d.Provider {
			return mfa.Proof{}, mfa.ErrExpiredChallenge
		}
		return d.Primary.Clone(), nil
	})
	if err != nil {
		return LoginResult{}, err
	}
	actor := stepStarter(p.Binding())
	return s.finishAnswer(ctx, signInAnswer{actor: &actor, proof: p, userAgent: ua, ip: ip})
}
