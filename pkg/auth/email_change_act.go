package auth

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// A pending address change opens a door for its own lineage only. The
// request owns no credential version bump, but the touch must serialize
// with any standing change before the mail is sent.
func (s *Service) putEmailAct(ctx context.Context, before identity.User, rec EmailChange) error {
	id, ok := FromContext(ctx)
	if !ok || id.UserID != before.ID || id.Credential != CredentialAccessToken {
		return ErrNotDerivable
	}
	rec.Lineage = id.SessionLineage
	rec.RequestID = uuid.NewString()
	rec.StandingStamp = before.StandingStamp
	return credentialtx.Retry(ctx, s.records.acts.timeout, func(attempt context.Context) error {
		return s.records.acts.runner.Run(attempt, func(tx context.Context) error {
			u, v, err := s.authorizeAction(tx, id, accountAction("change-email", id.UserID))
			if err != nil {
				return err
			}
			if v.Restricted() {
				return errAccountRestricted
			}
			if u.Email != before.Email || u.PasswordHash != before.PasswordHash || u.StandingStamp != before.StandingStamp ||
				u.CredentialVersion != before.CredentialVersion || rec.Generation != id.SessionGeneration {
				return refused(ErrInvalidCredentials, ReasonCredentialReplaced)
			}
			if passwordProofLocked(s.now(), u) {
				return refused(ErrInvalidCredentials, ReasonLocked)
			}
			if err = s.emailChanges.Put(tx, rec); err != nil {
				return err
			}
			if !id.ExpiresAt.IsZero() && !s.now().Before(id.ExpiresAt) {
				return ErrTokenExpired
			}
			return s.touch(tx, id, identity.CredentialWrite{})
		})
	})
}

// The one-time mailbox proof authenticates the link. It does not replace
// the original session's standing, and no new session is minted. The door
// outlives the access token that asked for it: the confirmation is judged
// on the requesting lineage's standing until the link's own expiry, and
// once step-ups are armed on the current account_security policy (D8).
func (s *Service) confirmEmailAct(ctx context.Context, rec EmailChange) (EmailChangeResult, error) {
	if rec.Lineage == "" || rec.RequestID == "" {
		return EmailChangeResult{}, ErrEmailChangeLinkInvalid
	}
	if s.declaredBootstrapEmail(rec.ToEmail) || s.declaredBootstrapEmail(rec.FromEmail) {
		return EmailChangeResult{}, ErrEmailDeclaredByOperator
	}
	if !s.records.Armed() {
		bounded, release, err := s.claimCredentialChange(ctx, rec.UserID)
		if err != nil {
			return EmailChangeResult{}, err
		}
		defer release()
		ctx = bounded
	}
	actor := Identity{UserID: rec.UserID, Credential: CredentialAccessToken, SessionLineage: rec.Lineage, SessionGeneration: rec.Generation}
	b := actBinding{actor: actor.UserID, target: actor.UserID, kind: "email.confirm", inputs: []string{rec.RequestID, rec.FromEmail, rec.ToEmail}}
	var updated identity.User
	replayed, err := s.records.acts.run(ctx, func(attempt context.Context) (actBinding, prepareAct, error) {
		before, err := s.store.GetUser(attempt, actor.UserID)
		if errors.Is(err, identity.ErrNotFound) {
			return b, nil, ErrEmailChangeLinkInvalid
		}
		if err != nil {
			return b, nil, err
		}
		return b, func(context.Context) (func(context.Context) error, error) {
			return func(tx context.Context) error {
				var err error
				updated, err = s.commitEmailAct(tx, actor, before.CredentialVersion, rec)
				return err
			}, nil
		}, nil
	})
	if err != nil || replayed {
		return EmailChangeResult{Replayed: replayed}, err
	}
	s.notifyEmailChanged(ctx, rec.FromEmail, rec.ToEmail, false)
	renamed, renameErr := s.FollowAddressInPersonalSpace(ctx, updated.ID, rec.FromEmail, rec.ToEmail)
	return EmailChangeResult{User: updated, PreviousEmail: rec.FromEmail, PersonalSpaceRenamed: renamed, PersonalSpaceErr: renameErr}, nil
}

func (s *Service) commitEmailAct(ctx context.Context, actor Identity, version int64, rec EmailChange) (identity.User, error) {
	live, err := s.emailChanges.GetByTokenHash(ctx, rec.TokenHash)
	if err != nil && !errors.Is(err, ErrEmailChangeNotFound) {
		return identity.User{}, err
	}
	if err != nil || live.RequestID != rec.RequestID || live.Lineage != rec.Lineage || live.FromEmail != rec.FromEmail || live.ToEmail != rec.ToEmail ||
		live.Generation != rec.Generation || live.UserID != rec.UserID || live.StandingStamp != rec.StandingStamp || live.ConsumedAt != nil {
		return identity.User{}, ErrEmailChangeLinkInvalid
	}
	// The link names the requesting lineage. Recheck that lineage's
	// current account policy before consuming the link. A public caller
	// cannot answer a challenge on the requester's behalf.
	u, v, err := s.authorizeAction(ctx, actor, accountAction("change-email", actor.UserID))
	if errors.Is(err, ErrStepUp) || errors.Is(err, ErrRestricted) || errors.Is(err, ErrNotDerivable) {
		return identity.User{}, ErrEmailChangeLinkInvalid
	}
	if errors.Is(err, ErrTokenExpired) || errors.Is(err, ErrSessionRevoked) || errors.Is(err, ErrSessionNotFound) || errors.Is(err, ErrAccountDisabled) || errors.Is(err, ErrPasswordChangeRequired) {
		return identity.User{}, ErrEmailChangeLinkInvalid
	}
	if err != nil {
		return identity.User{}, err
	}
	if v.Restricted() || u.StandingStamp != rec.StandingStamp || u.Email != rec.FromEmail {
		return identity.User{}, ErrEmailChangeLinkInvalid
	}
	if u.CredentialVersion != version {
		return identity.User{}, ErrCredentialConflict
	}
	now := s.now().UTC().Truncate(time.Millisecond)
	if !now.Before(live.ExpiresAt) {
		return identity.User{}, ErrEmailChangeLinkInvalid
	}
	ok, err := s.emailChanges.Consume(ctx, rec.ID, rec.TokenHash, now)
	if err != nil {
		return identity.User{}, err
	}
	if !ok {
		return identity.User{}, ErrEmailChangeLinkInvalid
	}
	if err = s.endPasswordResets(ctx, u.ID); err != nil {
		return identity.User{}, err
	}
	if err = s.endMailedCodes(ctx, u.ID); err != nil {
		return identity.User{}, err
	}
	if err = s.touch(ctx, actor, identity.CredentialWrite{IfVersion: &version, Advance: true}); err != nil {
		return identity.User{}, err
	}
	next, err := s.store.PatchUser(ctx, u.ID, identity.UserPatch{Email: &rec.ToEmail, IfEmail: &rec.FromEmail,
		IfNotStatus: append(identity.SignInRefusingStatuses(), identity.UserStatusPendingPasswordChange)})
	if errors.Is(err, identity.ErrUserEmailChanged) || errors.Is(err, identity.ErrUserStatusChanged) {
		return identity.User{}, ErrEmailChangeLinkInvalid
	}
	return next, err
}
