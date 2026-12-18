package auth

import (
	"context"
	"errors"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

var (
	ErrMFAUnknown     = errors.New("auth: MFA enforcement state unknown")
	ErrPolicyInvalid  = errors.New("auth: invalid MFA policy")
	ErrPolicyConflict = errors.New("auth: MFA policy revision changed")
	ErrPolicyNotMet   = errors.New("auth: MFA policy cannot be met")
	ErrPATPolicy      = errors.New("auth: this personal access token does not meet the MFA policy")
)

type enforcementObserver func() (claim, armedAt time.Time, known bool)

// SetEnforcementObserver connects the cloud process to the shared migration
// observer. An explicitly configured but missing observer is unavailable.
func (s *Service) SetEnforcementObserver(observe func() (time.Time, time.Time, bool)) {
	f := enforcementObserver(observe)
	s.enforcement.Store(&f)
}

func (s *Service) enforcementState() (time.Time, time.Time, error) {
	if f := s.enforcement.Load(); f != nil {
		if *f != nil {
			claim, armed, known := (*f)()
			if known && claim.IsZero() == armed.IsZero() && (armed.IsZero() || s.RecordsArmed()) {
				return claim, armed, nil
			}
		}
		return time.Time{}, time.Time{}, ErrMFAUnknown
	}
	// Embedded services have no cloud migration ledger.
	return time.Time{}, time.Time{}, nil
}

func (s *Service) MFAAvailable() bool {
	_, _, err := s.enforcementState()
	return err == nil
}

type landingKey struct{}

// WithLanding carries the destination resolved by the server, never a
// client assertion. An explicit platform authority check still overrides it.
func WithLanding(ctx context.Context, scope mfa.Scope) context.Context {
	return context.WithValue(ctx, landingKey{}, scope)
}
func resolvedLanding(ctx context.Context, id Identity) mfa.Scope {
	if scope, ok := ctx.Value(landingKey{}).(mfa.Scope); ok {
		return scope
	}
	return landing(id.OrgID, id.TeamID)
}

// AdmissionStanding authenticates the principal before resolving the request.
// It cannot authorize any operation. The consumer must still call StandingAt.
func (s *Service) AdmissionStanding(ctx context.Context, id Identity) (identity.User, error) {
	if id.Credential == CredentialDevMode {
		return devModeDerivation(id).User, nil
	}
	if !s.MFAAvailable() {
		return identity.User{}, ErrMFAUnknown
	}
	if id.Credential == CredentialWSTicket {
		id.Credential = id.MintedBy
		id.MintedBy = ""
	}
	if id.Credential != CredentialAccessToken && id.Credential != CredentialPAT {
		return identity.User{}, ErrTokenInvalid
	}
	u, err := s.standing(ctx, id)
	if err != nil {
		return identity.User{}, err
	}
	if id.Credential == CredentialPAT {
		if s.readPAT != nil {
			row, err := s.readPAT(ctx, id.CredentialID, s.now().UTC())
			if err != nil {
				return identity.User{}, err
			}
			if !row.stands(u) || row.TeamID != "" && row.TeamID != id.TeamPin {
				return identity.User{}, ErrTokenRevoked
			}
		} else if s.records != nil {
			return identity.User{}, ErrTokenInvalid
		}
	}
	return u, nil
}
func (row PATSnapshot) stands(u identity.User) bool {
	return row.Usable && row.UserID == u.ID && row.Floor == u.TokenFloor && row.RevocationFloor == u.TokenRevocationFloor
}

// admitSwitch authenticates the lineage before the destination is known.
// rescope gates the mint at the selected destination after the lookup.
func (s *Service) admitSwitch(ctx context.Context, id Identity) (Derivation, error) {
	if id.Credential == CredentialDevMode {
		return devModeDerivation(id), nil
	}
	if id.Credential != CredentialAccessToken {
		return s.CheckDerivation(ctx, id, MintAccessToken)
	}
	u, err := s.AdmissionStanding(ctx, id)
	if err != nil {
		return Derivation{}, err
	}
	return Derivation{User: s.effectiveTarget(u), NotAfter: id.ExpiresAt}, nil
}

func (s *Service) StandingAt(ctx context.Context, id Identity, scope mfa.Scope, op mfa.Operation) (identity.User, mfa.Verdict, error) {
	if id.Credential == CredentialDevMode {
		return devModeDerivation(id).User, mfa.Verdict{}, nil
	}
	if !scope.Valid() {
		return identity.User{}, mfa.Verdict{}, ErrNotDerivable
	}
	u, v, err := s.presentation(ctx, id, scope, mfa.Check)
	if err != nil {
		return identity.User{}, mfa.Verdict{}, err
	}
	if !v.Allows(op) {
		return identity.User{}, mfa.Verdict{}, ErrRestricted
	}
	return u, v, nil
}

type categoryError struct{ category mfa.Category }

func (e categoryError) Error() string { return ErrStepUp.Error() }
func (e categoryError) Unwrap() error { return ErrStepUp }

func StepUpCategory(err error) mfa.Category {
	var e categoryError
	if errors.As(err, &e) {
		return e.category
	}
	return ""
}
