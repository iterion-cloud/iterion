package auth

import (
	"context"
	"errors"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

const (
	sessionPassword = "password.change"
	forcedPassword  = "password.rotate"
	mailPassword    = "password.reset"
)

// passwordAct lives only for the request. The binding contains the reset
// record id or the normalized address, never the submitted passwords.
type passwordAct struct {
	kind, user, email, current, next, userAgent, ip string
	actor                                           Identity
	reset                                           PasswordReset
}

func (p passwordAct) binding(s *Service) actBinding {
	b := actBinding{actor: p.user, target: p.user, kind: p.kind, recheck: s.verifyReplacement(p.user, p.next)}
	switch p.kind {
	case mailPassword:
		b.inputs = []string{p.reset.ID}
	case forcedPassword:
		b.inputs = []string{p.email}
	}
	return b
}

func (s *Service) runPasswordAct(ctx context.Context, p passwordAct) (LoginResult, error) {
	if p.kind == sessionPassword {
		id, ok := FromContext(ctx)
		if !ok || id.Credential != CredentialAccessToken || id.UserID != p.user {
			return LoginResult{}, ErrNotDerivable
		}
		p.actor = id
	}
	if !s.records.Armed() {
		bounded, release, err := s.claimCredentialChange(ctx, p.user)
		if err != nil {
			return LoginResult{}, err
		}
		defer release()
		ctx = bounded
	}
	initial, admissionPresent := ctx.Value(admissionKey{}).(admission)
	var result LoginResult
	var prompt *ChallengeError
	replayed, err := s.records.acts.run(ctx, func(attempt context.Context) (actBinding, prepareAct, error) {
		b := p.binding(s)
		u, err := s.passwordAccount(attempt, p)
		if err != nil {
			return b, nil, err
		}
		version := u.CredentialVersion
		if p.kind == sessionPassword && admissionPresent {
			admissionPresent = false
			if initial.id != p.user {
				return b, nil, ErrTokenInvalid
			}
			version = initial.version
		}
		return b, func(pre context.Context) (func(context.Context) error, error) {
			if u.CredentialVersion != version {
				return nil, ErrCredentialConflict
			}
			replaced, err := s.checkPasswordAct(pre, p, u)
			if err != nil {
				return nil, err
			}
			if s.PasswordManaged(u.Email) {
				return nil, ErrPasswordManaged
			}
			// A user's newly chosen password can itself be a replaced
			// declaration. Check it with the same budget before the write.
			nextReplaced := false
			if p.kind != sessionPassword {
				err = s.checkReplaced(pre, u, p.next)
				if err != nil && !errors.Is(err, ErrBootstrapReplaced) {
					return nil, err
				}
				nextReplaced = err != nil
			}
			hash, err := s.passwords.Hash(pre, p.user, p.next)
			if err != nil {
				return nil, err
			}
			return func(tx context.Context) error {
				result = LoginResult{}
				prompt = nil
				updated, err := s.commitPasswordAct(tx, p, u, hash, replaced, nextReplaced)
				if errors.As(err, &prompt) {
					// The password and its challenge are one commit. No session
					// is issued before the pending challenge is completed.
					result = updated
					return nil
				}
				if err != nil {
					return err
				}
				if p.kind == sessionPassword && !p.actor.ExpiresAt.IsZero() && !s.now().Before(p.actor.ExpiresAt) {
					return ErrTokenExpired
				}
				result = updated
				return nil
			}, nil
		}, nil
	})
	if err != nil || replayed {
		return LoginResult{Replayed: replayed}, err
	}
	if prompt != nil {
		return result, prompt
	}
	return result, nil
}

func (s *Service) passwordAccount(ctx context.Context, p passwordAct) (identity.User, error) {
	if p.kind == sessionPassword {
		u, _, err := s.StandingFor(ctx, p.actor, "")
		return u, err
	}
	u, err := s.store.GetUser(ctx, p.user)
	if errors.Is(err, identity.ErrNotFound) {
		return identity.User{}, refused(ErrInvalidCredentials, ReasonUnknownAccount)
	}
	return u, err
}

func (s *Service) checkPasswordAct(ctx context.Context, p passwordAct, u identity.User) (bool, error) {
	if p.kind == mailPassword {
		return false, s.resetStillValid(ctx, p.reset, u)
	}
	if p.kind == forcedPassword && (u.Status != identity.UserStatusPendingPasswordChange || u.Email != p.email) {
		return false, s.refuseProof(ctx, p.current, refused(ErrInvalidCredentials, ReasonWrongStatus))
	}
	if err := s.provePassword(ctx, u, p.current); err != nil {
		return false, err
	}
	err := s.checkReplaced(ctx, u, p.current)
	if errors.Is(err, ErrBootstrapReplaced) {
		return true, nil
	}
	return false, err
}

func (s *Service) resetStillValid(ctx context.Context, before PasswordReset, u identity.User) error {
	if u.Status == identity.UserStatusErased {
		return refused(ErrInvalidCredentials, ReasonErased)
	}
	if u.Status.SignInRefused() {
		return refused(ErrInvalidCredentials, ReasonDisabled)
	}
	row, err := s.resets.GetByTokenHash(ctx, before.TokenHash)
	if err != nil && !errors.Is(err, ErrResetNotFound) {
		return err
	}
	if err != nil || row.ID != before.ID || row.UserID != u.ID || row.ConsumedAt != nil || !s.now().Before(row.ExpiresAt) ||
		row.Email != "" && identity.NormalizeEmail(row.Email) != u.Email {
		return refused(ErrInvalidCredentials, ReasonResetTokenInvalid)
	}
	return nil
}

func (s *Service) commitPasswordAct(ctx context.Context, p passwordAct, before identity.User, hash string, replaced, nextReplaced bool) (LoginResult, error) {
	var carried mfa.Verdict
	var err error
	if p.kind == sessionPassword {
		_, carried, err = s.authorizeAction(ctx, p.actor, accountAction("change-password", p.user))
		if err != nil {
			return LoginResult{}, err
		}
	}
	u, a, err := s.facts(ctx, before)
	if err != nil {
		return LoginResult{}, err
	}
	if u.PasswordHash != before.PasswordHash && u.CredentialVersion == before.CredentialVersion {
		return LoginResult{}, refused(ErrInvalidCredentials, ReasonCredentialReplaced)
	}
	if u.CredentialVersion != before.CredentialVersion || u.Status != before.Status || u.Email != before.Email {
		return LoginResult{}, ErrCredentialConflict
	}
	now := s.now().UTC().Truncate(time.Millisecond)
	active := identity.UserStatusActive
	next := u.Provenance.Clone()
	current := next.Password
	patch := identity.UserPatch{PasswordHash: &hash, IfPasswordHash: &before.PasswordHash, IfEmail: &before.Email,
		IfProvenance: &u.Provenance, Provenance: next, Lockout: &identity.UserLockout{}, IfNotStatus: identity.SignInRefusingStatuses()}
	var password mfa.Credential
	switch p.kind {
	case mailPassword:
		if err = s.resetStillValid(ctx, p.reset, u); err != nil {
			return LoginResult{}, err
		}
		consumed, err := s.resets.Consume(ctx, p.reset.ID, now)
		if err != nil {
			return LoginResult{}, err
		}
		if !consumed {
			return LoginResult{}, refused(ErrInvalidCredentials, ReasonResetTokenInvalid)
		}
		password = a.MailedPassword("password", current.Version+1)
		patch.Status = &active
		patch.LastLoginAt = &now
	case forcedPassword:
		password = current.RotatedPassword(current.Version+1, replaced)
		patch.IfNotLockedAt = &now
		patch.IfNotStatus = append(patch.IfNotStatus, identity.UserStatusActive)
		patch.Status = &active
		patch.LastLoginAt = &now
	case sessionPassword:
		proof := current.Proof(now)
		proof.Replaced = replaced
		auth := carried.Authority()
		password = a.SessionPrimary(bootstrapPassword(current.Version+1, false), append(auth.Proofs, proof), auth.Met)
		// The actual current-password proof controls inheritance, including
		// when a carried proof named the same password before a rotation.
		password.Designated = current.Designated && !replaced
		patch.IfNotLockedAt = &now
		patch.IfNotStatus = append(patch.IfNotStatus, identity.UserStatusPendingPasswordChange)
	default:
		return LoginResult{}, ErrInvalidCredentials
	}
	prior, err := s.beforeFactsChange(ctx, u, a, mfa.AccountScope())
	if err != nil {
		return LoginResult{}, err
	}
	next.SetPassword(hash, password, now)
	_, err = s.store.WriteCredential(ctx, u.ID, identity.CredentialWrite{
		IfVersion: &before.CredentialVersion, Advance: true, Standing: p.kind != sessionPassword,
	})
	if err != nil {
		return LoginResult{}, err
	}
	u, err = s.store.PatchUser(ctx, u.ID, patch)
	if errors.Is(err, identity.ErrUserLocked) {
		return LoginResult{}, refused(ErrInvalidCredentials, ReasonLocked)
	}
	if err != nil {
		return LoginResult{}, bootstrapConflict(err)
	}
	if err = s.afterChange(ctx, prior, mfa.UnprovedRemoval); err != nil {
		return LoginResult{}, err
	}
	if err = s.reportRecovery(ctx, u, a); err != nil {
		return LoginResult{}, err
	}
	if p.kind == sessionPassword {
		return s.replaceSession(ctx, p.actor, u, carried.Assurance(), mfa.Proof{}, false, p.userAgent, p.ip)
	}
	generation, err := s.raiseInTransaction(ctx, u.ID, false)
	if err != nil {
		return LoginResult{}, err
	}
	lc, err := s.prepareLogin(ctx, u, "")
	if err != nil {
		return LoginResult{}, err
	}
	primary := password.Proof(now)
	primary.Replaced = nextReplaced
	lc, err = s.opening(ctx, lc, RevokedAccountRoot(generation), primary)
	if err != nil {
		return LoginResult{User: u}, err
	}
	return s.commitLogin(ctx, lc, u, p.userAgent, p.ip)
}
