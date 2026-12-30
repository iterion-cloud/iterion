package auth

import (
	"context"
	"errors"
	"slices"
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
	// ErrWideningTaintedGrant refuses to widen what a provider asserts to an
	// actor whose grant in the provider's org, or the grant it acts under,
	// carries an anchor (ADR-191 §3).
	ErrWideningTaintedGrant = errors.New("auth: a grant that rests on an identity provider widens no provider's trust")
	// ErrEmailOTPNotArmed refuses a platform policy write that allows the
	// email OTP before this pod reads the apply record of the step that
	// proves every pod of the fleet counts it (ADR-191 §9).
	ErrEmailOTPNotArmed = errors.New("auth: allowing the email OTP awaits the migration step " + mfa.IdPTrustStep)
)

type enforcementObserver func() (claim, armedAt time.Time, known bool)

// SetEnforcementObserver connects the cloud process to the shared migration
// observer. An explicitly configured but missing observer is unavailable.
func (s *Service) SetEnforcementObserver(observe func() (time.Time, time.Time, bool)) {
	f := enforcementObserver(observe)
	s.enforcement.Store(&f)
}

// SetStepUpObserver supplies the independent claim and freshness of the
// step-up arm. This step starts no grace period, so its two dates coincide.
func (s *Service) SetStepUpObserver(observe func() (time.Time, time.Time, bool)) {
	f := enforcementObserver(observe)
	s.stepUpObserver.Store(&f)
}

// SetIdPTrustObserver supplies the claim and freshness of the step
// mfa.IdPTrustStep. Until it reads the step's apply record, the platform
// policy never starts allowing the email OTP; a service with no observer
// reads the step unarmed.
func (s *Service) SetIdPTrustObserver(observe func() (time.Time, time.Time, bool)) {
	f := enforcementObserver(observe)
	s.idpTrustObserver.Store(&f)
}

// emailOTPAllowance refuses a platform policy that starts allowing the
// email OTP while mfa.IdPTrustStep is not read armed: until the step's
// fleet check passed, a pod of an earlier slice, which does not know the
// method, may still serve.
func (s *Service) emailOTPAllowance(prior, proposed mfa.PolicySpec) error {
	if slices.Contains(prior.Methods, mfa.KindEmailOTP) || !slices.Contains(proposed.Methods, mfa.KindEmailOTP) {
		return nil
	}
	return s.idpTrustGate(ErrEmailOTPNotArmed)
}

// idpTrustGate is the one reading of mfa.IdPTrustStep for the acts it arms
// (TestIdPTrustGateSingleRead): an unknown arming, or one the earlier steps
// contradict, refuses with ErrMFAUnknown; an unarmed step refuses with
// refusal. It reads the arming from observedArms, so the ordering check and
// the gate share one observation.
func (s *Service) idpTrustGate(refusal error) error {
	arms, err := s.observedArms()
	if err != nil {
		return ErrMFAUnknown
	}
	if !arms.idpTrustArmed {
		return refusal
	}
	return nil
}

func (f *enforcementObserver) read() (claim, armedAt time.Time, known bool) {
	if f == nil {
		// Embedded services have no cloud migration ledger.
		return time.Time{}, time.Time{}, true
	}
	if *f == nil {
		return time.Time{}, time.Time{}, false
	}
	claim, armedAt, known = (*f)()
	return claim, armedAt, known && claim.IsZero() == armedAt.IsZero()
}

// StepUpArmed reports the latch even during an outage. Admission still
// requires MFAAvailable so unknown state cannot be treated as dormant.
func (s *Service) StepUpArmed() bool {
	_, armed, _ := s.stepUpObserver.Load().read()
	return !armed.IsZero()
}

// IdPTrustArmed reports mfa.IdPTrustStep's latch even during an outage, as
// StepUpArmed does. Only the writes that follow trust in effect read it;
// every act the step arms goes through idpTrustGate.
func (s *Service) IdPTrustArmed() bool {
	_, armed, _ := s.idpTrustObserver.Load().read()
	return !armed.IsZero()
}

type mfaArms struct {
	enforcementClaim, enforcementStart, stepUpClaim time.Time
	// idpTrustClaim is the idp-trust step's claim; idpTrustArmed whether
	// it is read armed.
	idpTrustClaim time.Time
	idpTrustArmed bool
}

// Read the later step first. Seeing it armed requires a known, armed
// predecessor, even if they were polled on opposite sides of a claim:
// idp-trust requires step-up, which requires enforcement (D-31).
func (s *Service) observedArms() (mfaArms, error) {
	idp, idpArmed, idpKnown := s.idpTrustObserver.Load().read()
	step, _, stepKnown := s.stepUpObserver.Load().read()
	claim, armed, known := s.enforcement.Load().read()
	if !idpKnown || !stepKnown || !known || (!idp.IsZero() && step.IsZero()) || (!step.IsZero() && armed.IsZero()) || (!armed.IsZero() && !s.RecordsArmed()) {
		return mfaArms{}, ErrMFAUnknown
	}
	return mfaArms{enforcementClaim: claim, enforcementStart: armed, stepUpClaim: step, idpTrustClaim: idp, idpTrustArmed: !idpArmed.IsZero()}, nil
}

func (s *Service) enforcementState() (time.Time, time.Time, error) {
	arms, err := s.observedArms()
	return arms.enforcementClaim, arms.enforcementStart, err
}

func (s *Service) MFAAvailable() bool {
	_, err := s.observedArms()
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
	u, v, err := s.presentOperation(ctx, id, scope, mfa.Check, op)
	if err != nil {
		return identity.User{}, mfa.Verdict{}, err
	}
	if !v.Allows(op) {
		return identity.User{}, mfa.Verdict{}, restrictedAt{scope}
	}
	return u, v, nil
}

type categoryError struct{ category mfa.Category }

func (e categoryError) Error() string { return ErrStepUp.Error() }
func (e categoryError) Unwrap() error { return ErrStepUp }

// superAdminRefusal is a step-up refusal no proof of the actor lifts: only a
// super-admin whose own access does not rest on the provider may act. It is
// never a proofNeeded, so no challenge is issued for it.
type superAdminRefusal struct {
	category mfa.Category
	cause    error
}

func (e superAdminRefusal) Error() string { return e.cause.Error() }
func (e superAdminRefusal) Unwrap() []error {
	return []error{categoryError{e.category}, e.cause}
}

// StepUpNeedsSuperAdmin reports a step-up refusal that another account, a
// super-admin's, must act on.
func StepUpNeedsSuperAdmin(err error) bool {
	var e superAdminRefusal
	return errors.As(err, &e)
}

func StepUpCategory(err error) mfa.Category {
	var e categoryError
	if errors.As(err, &e) {
		return e.category
	}
	return ""
}
