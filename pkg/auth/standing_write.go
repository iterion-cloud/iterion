package auth

import (
	"context"
	"errors"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// PATSnapshot is the exact current row read for standing, independent
// of the session that minted it and of the actor's current generation.
type PATSnapshot struct {
	ID, TeamID             string
	UserID                 string
	Usable                 bool
	Expires                *time.Time // nil for never
	Floor, RevocationFloor int64
	Assurance              *mfa.Assurance
	Stamp                  *identity.ProvenanceStamp
}
type PATLister func(context.Context, string, time.Time) ([]PATSnapshot, error)

func (s *Service) SetPATLister(list PATLister) { s.listPAT = list }

type PATReader func(context.Context, string, time.Time) (PATSnapshot, error)
type PATWriter interface {
	Touch(ctx context.Context, id, userID string) error
	RevokeAllByUser(context.Context, string, time.Time) (int64, error)
}

func (s *Service) SetPATReader(read PATReader, write PATWriter) { s.readPAT = read; s.writePAT = write }

func (s *Service) patProof(row PATSnapshot, user, id string) mfa.Assurance {
	return s.carriedProof("pat", row.Assurance, row.Stamp, user, id)
}

// carriedProof is the proof frozen in a stored credential's row, trusted only
// under a stamp that binds it to that kind of credential, account and row.
func (s *Service) carriedProof(kind string, proof *mfa.Assurance, stamp *identity.ProvenanceStamp, user, id string) mfa.Assurance {
	if proof != nil && s.trustedStamp(stamp) && stamp.Matches(kind, user, id) {
		return proof.Clone()
	}
	if s.records != nil {
		return mfa.MissingAssurance()
	}
	return mfa.LegacyAssurance(nil)
}

func (s *Service) presentation(ctx context.Context, id Identity, scope mfa.Scope, use mfa.Use) (identity.User, mfa.Verdict, error) {
	return s.presentOperation(ctx, id, scope, use, "")
}

func (s *Service) presentOperation(ctx context.Context, id Identity, scope mfa.Scope, use mfa.Use, op mfa.Operation) (identity.User, mfa.Verdict, error) {
	var u identity.User
	var v mfa.Verdict
	err := s.policyRead(ctx, func(tx context.Context) error {
		var r mfa.Request
		var err error
		u, r, err = s.presentationRequest(tx, id, scope, use)
		if err != nil {
			return err
		}
		r.CheckOnly = op
		v, err = s.evaluatePresentation(tx, u, r)
		return err
	})
	return u, v, err
}

// presentationRequest authenticates the exact row, independently of
// whether its assurance already meets the destination's policy.
func (s *Service) presentationRequest(ctx context.Context, id Identity, scope mfa.Scope, use mfa.Use) (identity.User, mfa.Request, error) {
	if !s.MFAAvailable() {
		return identity.User{}, mfa.Request{}, ErrMFAUnknown
	}
	if id.Credential == CredentialWSTicket {
		id.Credential = id.MintedBy
		id.MintedBy = ""
	}
	if id.Credential != CredentialAccessToken && id.Credential != CredentialPAT {
		return identity.User{}, mfa.Request{}, ErrTokenInvalid
	}
	u, err := s.standing(ctx, id)
	if err != nil {
		return identity.User{}, mfa.Request{}, err
	}
	u, a, err := s.facts(ctx, u)
	if err != nil {
		return identity.User{}, mfa.Request{}, err
	}
	if err = sessionRefusal(u); err != nil {
		return identity.User{}, mfa.Request{}, err
	}
	id.IsSuperAdmin = id.IsSuperAdmin && u.IsSuperAdmin
	if scope.Kind == mfa.ScopeTeam && id.PinRefusesTeam(scope.TeamID) || scope.Kind == mfa.ScopeOrg && id.PinRefusesOrg(scope.OrgID) {
		return identity.User{}, mfa.Request{}, ErrNotDerivable
	}
	carried := mfa.LegacyAssurance(nil)
	root := SessionRoot{ID: id.SessionLineage, Generation: id.SessionGeneration}
	pat := id.Credential == CredentialPAT
	if pat {
		root = SessionRoot{ID: id.CredentialID}
		if s.readPAT != nil {
			row, err := s.readPAT(ctx, id.CredentialID, s.now().UTC())
			if err != nil {
				return identity.User{}, mfa.Request{}, err
			}
			if !row.stands(u) || row.ID != id.CredentialID || row.TeamID != id.TeamPin || id.TeamPin == "" && id.OrgPin != "" {
				return identity.User{}, mfa.Request{}, ErrTokenRevoked
			}
			if row.TeamID != "" {
				team, err := s.store.GetTeam(ctx, row.TeamID)
				if err != nil {
					return identity.User{}, mfa.Request{}, err
				}
				if team.OrgID != id.OrgPin {
					return identity.User{}, mfa.Request{}, ErrTokenRevoked
				}
				if _, err := s.store.GetMembership(ctx, u.ID, row.TeamID); err != nil {
					return identity.User{}, mfa.Request{}, err
				}
			}
			if !u.IsSuperAdmin && row.TeamID != "" && scope.Kind == mfa.ScopeTeam && row.TeamID != scope.TeamID {
				return identity.User{}, mfa.Request{}, ErrTokenRevoked
			}
			carried = s.patProof(row, u.ID, id.CredentialID)
		} else if s.records != nil {
			return identity.User{}, mfa.Request{}, ErrTokenInvalid
		}
	} else if s.records != nil {
		live, state, err := s.sessions.StandingSession(ctx, u.ID, id.SessionLineage, s.rotationStandingWindow())
		if err != nil {
			return identity.User{}, mfa.Request{}, err
		}
		if state == LineageDead || live.Generation != root.Generation {
			return identity.User{}, mfa.Request{}, ErrSessionRevoked
		}
		carried = s.carriedSession(live)
	}
	return u, mfa.Request{AccountID: u.ID, Root: root.ID, Generation: root.Generation, Use: use, Scope: scope, Account: a, Carried: carried, Now: s.now().UTC(), RecordsArmed: s.records.Armed(), PAT: pat}, nil
}

func (s *Service) StandingFor(ctx context.Context, id Identity, op mfa.Operation) (identity.User, mfa.Verdict, error) {
	return s.StandingAt(ctx, id, resolvedLanding(ctx, id), op)
}

func (s *Service) rescope(ctx context.Context, actor, dest Identity) (mfa.Verdict, error) {
	if actor.Credential == CredentialDevMode {
		return mfa.Verdict{}, nil
	}
	scope := landing(dest.OrgID, dest.TeamID)
	stepIn := dest.IsSuperAdmin && (dest.TeamID != "" && dest.Role == "" || dest.OrgID != "" && dest.OrgRole == "")
	if stepIn {
		// The platform check below replaces the destination policy.
		// Resolve the team and its declared parent before changing scope.
		if s.RecordsEnabled() {
			if err := s.verifyLanding(ctx, scope); err != nil {
				return mfa.Verdict{}, err
			}
		}
		d, err := s.CheckDerivation(ctx, actor, ExercisePlatformAuthority)
		if err != nil {
			return mfa.Verdict{}, err
		}
		if !actor.IsSuperAdmin || !d.User.IsSuperAdmin {
			return mfa.Verdict{}, ErrNotDerivable
		}
		scope = mfa.PlatformScope()
	}
	u, v, err := s.presentation(ctx, actor, scope, mfa.Rescope)
	if err != nil {
		return mfa.Verdict{}, err
	}
	if stepIn && !u.IsSuperAdmin {
		return mfa.Verdict{}, ErrNotDerivable
	}
	if u.ID != dest.UserID || actor.SessionLineage != dest.SessionLineage || actor.SessionGeneration != dest.SessionGeneration {
		return mfa.Verdict{}, ErrTokenInvalid
	}
	if v.Restricted() {
		return mfa.Verdict{}, restrictedAt{scope}
	}
	return v, nil
}

// Write is valid only for the synchronous callback inside StandingWrite.
type Write struct {
	ctx     context.Context
	actor   identity.User
	verdict mfa.Verdict
}

func (w Write) Context() context.Context {
	if w.ctx == nil || !credentialtx.InTransaction(w.ctx) {
		panic("auth: inactive standing write")
	}
	return w.ctx
}
func (w Write) Account() identity.User   { return w.actor }
func (w Write) Assurance() mfa.Assurance { return w.verdict.Assurance() }

func (s *Service) touch(ctx context.Context, id Identity, w identity.CredentialWrite) error {
	// All actor touches run in the write transaction. The pod can lose
	// its view of the arms while a caller is staging the mutation.
	if !s.MFAAvailable() {
		return ErrMFAUnknown
	}
	if _, err := s.store.WriteCredential(ctx, id.UserID, w); err != nil {
		return err
	}
	if id.Credential == CredentialPAT {
		if s.writePAT == nil {
			return ErrTokenInvalid
		}
		return s.writePAT.Touch(ctx, id.CredentialID, id.UserID)
	}
	return nil
}

func (s *Service) StandingWrite(ctx context.Context, actor Identity, kind string, inputs []string, fn func(Write) error) (bool, error) {
	return s.standingWrite(ctx, actor, kind, inputs, nil, fn)
}

func (s *Service) standingWrite(ctx context.Context, actor Identity, kind string, inputs []string, dispatch *dispatchRecord, fn func(Write) error) (bool, error) {
	return s.standingAct(ctx, actor, kind, inputs, dispatch, nil, fn)
}

// standingAct is a write under the platform's authority. put, when there is
// one, is the trust PUT it makes: its effect decides what the step-up asks,
// the same at admission and in the transaction, whose first statement is
// its fence. One that takes the flag away judges the accounts linked to the
// provider once, before the act.
func (s *Service) standingAct(ctx context.Context, actor Identity, kind string, inputs []string, dispatch *dispatchRecord, put *TrustPut, fn func(Write) error) (bool, error) {
	if s.records == nil {
		return false, errors.New("auth: records required for standing write")
	}
	var taking *providerTaking
	if put != nil && put.effect().Takes {
		var err error
		if taking, err = s.judgeTaking(ctx, put.Key, put.Prev); err != nil {
			return false, err
		}
	}
	authorize := func(ctx context.Context) (identity.User, mfa.Request, mfa.Verdict, error) {
		a := platformActionOf(kind, actor.UserID)
		if put != nil {
			var err error
			if a, err = s.deploymentTrustAction(*put, taking.takesOthers(actor.UserID)); err != nil {
				return identity.User{}, mfa.Request{}, mfa.Verdict{}, err
			}
		}
		return s.authorizeRequest(ctx, actor, a)
	}
	write := permanentMiss(ErrProviderChanged, func(tx context.Context) error {
		if put != nil {
			var err error
			if tx, err = s.fenceActTrust(tx, *put.fence(taking)); err != nil {
				return err
			}
		}
		u, r, v, err := authorize(tx)
		if err != nil {
			return err
		}
		if !u.IsSuperAdmin || v.Restricted() {
			return ErrNotDerivable
		}
		var losses []accountLoss
		if taking != nil {
			if tx, losses, err = s.takeSources(tx, taking, takingVerdict{request: r, authority: v.Authority()}); err != nil {
				return err
			}
		}
		if err = fn(Write{ctx: withGrantProofs(tx, mfa.ProofAnchors(v.Authority().Proofs)), actor: u, verdict: v}); err != nil {
			return err
		}
		if err = s.settleLosses(tx, losses); err != nil {
			return err
		}
		if !actor.ExpiresAt.IsZero() && !s.now().Before(actor.ExpiresAt) {
			return ErrTokenExpired
		}
		return s.touch(tx, actor, identity.CredentialWrite{})
	})
	return s.records.acts.forTaking(taking).run(ctx, func(attempt context.Context) (actBinding, prepareAct, error) {
		b := actBinding{dispatch: dispatch, actor: actor.UserID, target: actor.UserID, kind: kind, inputs: inputs}
		if !actor.IsSuperAdmin {
			return b, nil, ErrNotDerivable
		}
		u, r, v, err := authorize(attempt)
		if err != nil {
			return b, nil, err
		}
		if !u.IsSuperAdmin || v.Restricted() {
			return b, nil, ErrNotDerivable
		}
		if taking != nil {
			if err := s.admitTaking(attempt, taking, takingVerdict{request: r, authority: v.Authority()}); err != nil {
				return b, nil, err
			}
		}
		return b, func(context.Context) (func(context.Context) error, error) { return write, nil }, nil
	})
}

func (s *Service) raiseInTransaction(ctx context.Context, id string, floorLinks bool) (int64, error) {
	if !credentialtx.InTransaction(ctx) {
		return 0, errActOutsideTransaction
	}
	now := s.now().UTC()
	generation, err := s.sessions.RecordAccountRevocation(ctx, id, now, floorLinks)
	if err != nil {
		return 0, err
	}
	if _, err = s.DeleteEmailChanges(ctx, id); err != nil {
		return 0, err
	}
	if _, err = s.sessions.RevokeAccountSessions(ctx, id, generation, now); err != nil {
		return 0, err
	}
	if s.records != nil {
		if err = s.records.store.Invalidate(ctx, id, generation); err != nil {
			return 0, err
		}
	}
	return generation, nil
}

// endBootstrap shares the caller's transaction, including all endings.
// The reconcile has already advanced the PAT revocation floor.
func (s *Service) endBootstrap(ctx context.Context, id string) error {
	if _, err := s.raiseInTransaction(ctx, id, true); err != nil {
		return err
	}
	if _, err := s.RemoveAllSSOLinks(ctx, id); err != nil {
		return err
	}
	if _, err := s.store.DeletePendingSessionInvitations(ctx, id); err != nil {
		return err
	}
	if _, err := s.devices.account(ctx, id, s.now().UTC()); err != nil {
		return err
	}
	if s.writePAT != nil {
		_, err := s.writePAT.RevokeAllByUser(ctx, id, s.now().UTC())
		return err
	}
	return nil
}

// PlatformReplay is the preflight for an operation that needs a single-use
// authorization code. A negative answer grants no authority to write.
func (s *Service) PlatformReplay(ctx context.Context, actor Identity, kind string, inputs []string) (bool, error) {
	if !s.RecordsEnabled() || !actor.IsSuperAdmin {
		return false, ErrNotDerivable
	}
	ctx, cancel := s.records.acts.bounded(ctx)
	defer cancel()
	u, v, err := s.platformAction(ctx, actor, kind, actor.UserID)
	if err != nil {
		return false, err
	}
	if !u.IsSuperAdmin || v.Restricted() {
		return false, ErrNotDerivable
	}
	if ActID(ctx) == "" {
		return false, nil
	}
	return s.records.acts.prior(ctx, actBinding{actor: u.ID, target: u.ID, kind: kind, inputs: inputs})
}
