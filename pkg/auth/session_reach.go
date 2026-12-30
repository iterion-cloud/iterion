package auth

import (
	"context"
	"errors"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// restrictedAt is ErrRestricted beside the scope that judged the session.
type restrictedAt struct{ scope mfa.Scope }

func (restrictedAt) Error() string { return ErrRestricted.Error() }
func (restrictedAt) Unwrap() error { return ErrRestricted }

// errAccountRestricted refuses an act on the account itself.
var errAccountRestricted = restrictedAt{mfa.AccountScope()}

// RestrictedAtAccount reports a refusal the account level gave. The session
// it refuses can stand in its own team: only its acts on the account wait for
// a factor (ADR-191 W01).
func RestrictedAtAccount(err error) bool {
	var r restrictedAt
	return errors.As(err, &r) && r.scope.Kind == mfa.ScopeAccount
}

// ProfileLanding is where the session an identity was read from works: its
// team, else its organization, else the account level. A team or an
// organization no longer there is passed over, so the account behind the
// session can still be read.
func (s *Service) ProfileLanding(ctx context.Context, id Identity) (mfa.Scope, error) {
	if id.TeamID != "" {
		team, err := s.store.GetTeam(ctx, id.TeamID)
		if err == nil {
			scope := mfa.ScopeForTeam(team.OrgID, team.ID)
			if err = s.verifyLanding(ctx, scope); err == nil {
				return scope, nil
			}
		}
		if !errors.Is(err, identity.ErrNotFound) {
			return mfa.Scope{}, err
		}
	}
	if id.OrgID != "" {
		scope := mfa.ScopeForOrg(id.OrgID)
		err := s.verifyLanding(ctx, scope)
		if err == nil {
			return scope, nil
		}
		if !errors.Is(err, identity.ErrNotFound) {
			return mfa.Scope{}, err
		}
	}
	return mfa.AccountScope(), nil
}

// SessionReach is what a session may do beyond the scope its request landed
// on.
type SessionReach struct {
	// AccountRestricted reports that the account level restricts the session.
	AccountRestricted bool
	// Closed holds the scopes asked that restrict or refuse the session. A
	// scope that asks for a fresher proof is open: the session gives it there.
	Closed map[mfa.Scope]bool
}

// SessionReach judges the session at the account level and at each of scopes.
// It is a preview: it saves no timeline and admits nothing, since every request
// is judged where it lands.
func (s *Service) SessionReach(ctx context.Context, id Identity, scopes ...mfa.Scope) (SessionReach, error) {
	var reach SessionReach
	if !s.RecordsEnabled() || id.Credential != CredentialAccessToken {
		return reach, nil
	}
	err := s.policyRead(ctx, func(tx context.Context) error {
		reach = SessionReach{Closed: map[mfa.Scope]bool{}}
		p, err := s.previewSession(tx, id, scopes...)
		if err != nil {
			return err
		}
		_, account := p.at(mfa.AccountScope())
		reach.AccountRestricted = account == mfa.Restricted
		for _, scope := range scopes {
			if _, outcome := p.at(scope); outcome == mfa.Restricted || outcome == mfa.Refused {
				reach.Closed[scope] = true
			}
		}
		return nil
	})
	return reach, err
}

// sessionPreview is one session read once with its account and the policy that
// binds it, to be judged at several scopes. The timeline it advances is its
// own copy, never saved.
type sessionPreview struct {
	state   policyState
	request mfa.Request
}

func (s *Service) previewSession(tx context.Context, id Identity, scopes ...mfa.Scope) (sessionPreview, error) {
	u, r, err := s.presentationRequest(tx, id, mfa.AccountScope(), mfa.Check)
	if err != nil {
		return sessionPreview{}, err
	}
	st, err := s.loadPolicy(tx, u, r.Account, scopes...)
	return sessionPreview{state: st, request: r}, err
}

func (p sessionPreview) at(scope mfa.Scope) (mfa.Request, mfa.Outcome) {
	st, r := p.state, p.request
	st.current, r.Scope = p.state.current.Clone(), scope
	st.resolve(&r)
	return r, mfa.Evaluate(r).Outcome
}
