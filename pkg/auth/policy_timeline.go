package auth

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

type policyDirtyKey struct{}

func markPolicyWrite(ctx context.Context) {
	if dirty, _ := ctx.Value(policyDirtyKey{}).(*bool); dirty != nil {
		*dirty = true
	}
}

// A denied gate decision may still owe a durable timeline transition.
// Business writes always run in the caller's own transaction.
func (s *Service) policyRead(ctx context.Context, read func(context.Context) error) error {
	if s.records == nil || credentialtx.InTransaction(ctx) {
		return read(ctx)
	}
	var refusal error
	readOnly := errors.New("auth: abort clean policy snapshot")
	a := s.records.acts
	b := s.records.backfill
	b.configure()
	err := credentialtx.Retry(ctx, a.timeout, func(attempt context.Context) error {
		refusal = nil
		return b.Transactions.Run(attempt, func(tx context.Context) error {
			var dirty bool
			err := read(context.WithValue(tx, policyDirtyKey{}, &dirty))
			if errors.Is(err, ErrStepUp) || errors.Is(err, ErrRestricted) || errors.Is(err, ErrPATPolicy) || errors.Is(err, ErrResetPathRequired) || errors.Is(err, ErrLinkProofRequired) {
				refusal = err
				err = nil
			}
			if err == nil && !dirty && tx.Err() == nil {
				return readOnly
			}
			return err
		})
	})
	if err != nil && err != readOnly {
		return err
	}
	return refusal
}

func (s *Service) roleFacts(ctx context.Context, u identity.User, a mfa.Account) (mfa.Facts, error) {
	// Step-up arming is read once here: the gate, the floors and the
	// replay judge a link's multi-factor proof on this one observation.
	// An administrator of the LLM gateway owes what the role they stand in for
	// owes: the platform's here, an organization's below.
	f := mfa.Facts{Admin: u.HasPlatformRole(), Account: a, StepUpArmed: s.StepUpArmed()}
	orgs, err := s.store.ListOrgMembershipsByUser(ctx, u.ID)
	if err != nil {
		return f, err
	}
	for _, g := range orgs {
		f.Memberships = append(f.Memberships, mfa.Membership{Scope: mfa.ScopeForOrg(g.OrgID), Role: "org:" + string(g.Role)})
		if g.GatewayAdmin && !g.Role.AtLeast(identity.OrgRoleAdmin) {
			f.Memberships = append(f.Memberships, mfa.Membership{Scope: mfa.ScopeForOrg(g.OrgID), Role: "org:" + string(identity.OrgRoleAdmin)})
		}
	}
	teams, err := s.store.ListMembershipsByUser(ctx, u.ID)
	if err != nil {
		return f, err
	}
	for _, g := range teams {
		row, err := s.store.GetTeam(ctx, g.TeamID)
		if errors.Is(err, identity.ErrNotFound) {
			continue
		}
		if err != nil {
			return f, err
		}
		f.Memberships = append(f.Memberships, mfa.Membership{Scope: mfa.ScopeForTeam(row.OrgID, g.TeamID), Role: "team:" + string(g.Role)})
	}
	return f, nil
}

type policyState struct {
	snapshot     mfa.Snapshot
	keys         []string
	facts        mfa.Facts
	before       mfa.Timeline
	current      mfa.Timeline
	now, armedAt time.Time
}

func (s *Service) loadPolicy(tx context.Context, u identity.User, a mfa.Account, dests ...mfa.Scope) (policyState, error) {
	var state policyState
	_, armedAt, err := s.enforcementState()
	if err != nil {
		return state, err
	}
	state.armedAt = armedAt
	state.now, err = s.sessions.Now(tx)
	if err != nil {
		return state, err
	}
	state.facts, err = s.roleFacts(tx, u, a)
	if err != nil {
		return state, err
	}
	state.before, err = s.records.store.ReadTimeline(tx, u.ID)
	if err != nil {
		return state, err
	}
	state.current = state.before.Clone()
	keys := state.facts.Keys()
	// Departures do not erase a debt. Consume edits on those setters
	// before advancing the shared revision cursor past their changes.
	// An earned hold survives departure, but reopening its filter
	// cancels it even while the member is absent, a hold whose date passed
	// (Ended) included.
	for _, award := range slices.Concat(state.current.Awards, state.current.Ended) {
		if !slices.Contains(keys, award.Setter) {
			keys = append(keys, award.Setter)
		}
	}
	for _, d := range state.current.Levels {
		if d.Due.IsZero() {
			continue
		}
		for _, k := range append(scopeKeys(d.Scope), d.Key) {
			if k != "" && !slices.Contains(keys, k) {
				keys = append(keys, k)
			}
		}
	}
	for _, dest := range dests {
		for _, scope := range dest.PolicyPath() {
			if !slices.Contains(keys, scope.PolicyKey()) {
				keys = append(keys, scope.PolicyKey())
			}
		}
	}
	state.snapshot, err = s.records.store.PolicySnapshot(tx, keys, state.current.Through)
	if err != nil {
		return state, err
	}
	// The trust changes of the linked providers replay with the revisions:
	// a provider whose record moved past both the cursor and a link's birth
	// is pending, read from the records facts() already read, so nothing
	// pending costs no query. Every linked provider's trust fence joins the
	// keys a drain fences, so no drain commits between a trust change and
	// its replay into this account.
	var pending []mfa.ProviderKey
	for _, c := range a.Credentials {
		t, ok := a.IdPTrust[c.ID]
		if c.Method != mfa.KindLink || !ok {
			continue
		}
		if fence := mfa.TrustFenceKey(t.Key); !slices.Contains(keys, fence) {
			keys = append(keys, fence)
		}
		if t.ChangeSeq > max(state.current.Through, t.From) && !slices.Contains(pending, t.Key) {
			pending = append(pending, t.Key)
		}
	}
	state.keys = keys
	if len(pending) > 0 {
		if state.snapshot.Trust, err = s.records.store.TrustChanges(tx, pending, state.current.Through); err != nil {
			return state, err
		}
	}
	state.snapshot.Replay(&state.current, state.facts, state.now, armedAt)
	return state, nil
}

// resolve gives r the policy that binds it at its scope, advancing the
// timeline of st as that policy requires.
func (st *policyState) resolve(r *mfa.Request) mfa.Guidance {
	var info mfa.Guidance
	r.StepUpArmed = st.facts.StepUpArmed
	r.Policy, info = st.snapshot.ResolveFor(&st.current, st.facts, r.Scope, r.Category, st.now, st.armedAt)
	if !r.RiskFixed {
		r.Risk = r.RiskFailed || r.Signals.Matches(r.Policy.RiskRules)
	}
	if !r.StepUpArmed || r.Use == mfa.Enroll {
		r.Policy.Minimum = ""
	}
	return info
}

func (s *Service) savePolicyState(tx context.Context, state policyState) error {
	if reflect.DeepEqual(state.before, state.current) {
		return nil
	}
	// A concurrent personal change or a first insert must invalidate this
	// snapshot, even when the timeline did not yet exist at admission.
	if err := s.records.store.FencePolicy(tx, state.keys); err != nil {
		return err
	}
	if _, err := s.store.WriteCredential(tx, state.current.UserID, identity.CredentialWrite{}); err != nil {
		return err
	}
	markPolicyWrite(tx)
	return s.records.store.SaveTimeline(tx, state.current)
}

// Only an authoritative team row with an empty parent describes a
// standalone team. A missing row or a stale parent cannot select one.
func (s *Service) verifyLanding(ctx context.Context, scope mfa.Scope) error {
	if !scope.Valid() {
		return ErrNotDerivable
	}
	if scope.Kind == mfa.ScopeTeam {
		team, err := s.store.GetTeam(ctx, scope.TeamID)
		if err != nil {
			return err
		}
		if team.OrgID != scope.OrgID {
			return ErrNotDerivable
		}
	}
	if scope.OrgID != "" {
		if _, err := s.store.GetOrg(ctx, scope.OrgID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) resolvePolicy(tx context.Context, u identity.User, r *mfa.Request) (mfa.Guidance, error) {
	if !s.MFAAvailable() {
		return mfa.Guidance{}, ErrMFAUnknown
	}
	if s.records == nil {
		return mfa.Guidance{}, nil
	}
	if err := s.verifyLanding(tx, r.Scope); err != nil {
		return mfa.Guidance{}, err
	}
	st, err := s.loadPolicy(tx, u, r.Account, r.Scope)
	if err != nil {
		return mfa.Guidance{}, err
	}
	info := st.resolve(r)
	if len(info.Warnings) > 0 && s.announces() {
		for _, w := range info.Warnings {
			if slices.ContainsFunc(st.current.Warnings, func(n mfa.Notice) bool { return n.Scope == w.Scope && n.Deadline.Equal(w.Deadline) }) {
				continue
			}
			risk, lookupErr := s.risk(tx, u, st, w)
			if risk.any() || lookupErr != nil {
				st.current.Schedule([]mfa.Warning{w}, st.now)
			}
		}
	}
	if err = s.savePolicyState(tx, st); err != nil {
		return info, err
	}
	return info, nil
}

func (s *Service) policyDecision(ctx context.Context, u identity.User, r *mfa.Request) (mfa.Decision, error) {
	var d mfa.Decision
	err := s.policyRead(ctx, func(tx context.Context) error {
		if _, err := s.resolvePolicy(tx, u, r); err != nil {
			return err
		}
		d = mfa.Evaluate(*r)
		return nil
	})
	return d, err
}

// MyMFAPolicy is the guidance of the account behind the session: the policy of
// the account level, and why the session is restricted, at the scope it works
// in or, when it stands there, for its acts on the account.
func (s *Service) MyMFAPolicy(ctx context.Context, id Identity) (mfa.Guidance, error) {
	if id.Credential != CredentialAccessToken || s.records == nil {
		return mfa.Guidance{}, ErrNotDerivable
	}
	var info mfa.Guidance
	err := s.policyRead(ctx, func(tx context.Context) error {
		u, v, err := s.StandingAt(tx, id, mfa.AccountScope(), mfa.ReadOwnProfile)
		if err != nil {
			return err
		}
		u, a, err := s.facts(tx, u)
		if err != nil {
			return err
		}
		req := mfa.Request{Account: a, Scope: mfa.AccountScope()}
		info, err = s.resolvePolicy(tx, u, &req)
		if err != nil {
			return err
		}
		info.Lineage = id.SessionLineage
		if v.Restricted() {
			info.Reason = req.Policy.Restriction(a)
		}
		// Where the session works comes first: a restriction there closes
		// more than the account's own acts.
		land, err := s.ProfileLanding(tx, id)
		if err != nil || land == mfa.AccountScope() {
			return err
		}
		preview, err := s.previewSession(tx, id, land)
		if err != nil {
			return err
		}
		if at, outcome := preview.at(land); outcome == mfa.Restricted {
			info.Reason = at.Policy.Restriction(at.Account)
		}
		return nil
	})
	return info, err
}
