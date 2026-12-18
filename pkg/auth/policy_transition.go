package auth

import (
	"context"
	"errors"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// Drain pending changes before replacing the facts which qualified for
// them. Include the incoming scope in the frontier, but never among the
// account's pre-change assignments. Otherwise a new member could inherit a
// hold awarded to someone already present at the withdrawal.
func (s *Service) grantTransition(tx context.Context, user, org, team string, write func(context.Context) error) error {
	u, err := s.store.GetUser(tx, user)
	if errors.Is(err, identity.ErrNotFound) || err == nil && u.Status == identity.UserStatusErased {
		return write(tx)
	}
	if err != nil {
		return err
	}
	if team != "" {
		row, err := s.store.GetTeam(tx, team)
		if err != nil && !errors.Is(err, identity.ErrNotFound) {
			return err
		}
		org = row.OrgID
	}
	dest := landing(org, team)
	pre, err := s.beforeChange(tx, u, dest)
	if err != nil {
		return err
	}
	if err = write(tx); err != nil {
		return err
	}
	return s.afterChange(tx, pre, mfa.Evaluation)
}

func (s *Service) beforeChange(tx context.Context, u identity.User, dest mfa.Scope) (policyState, error) {
	if s.records == nil || u.Status == identity.UserStatusErased {
		return policyState{}, nil
	}
	u, a, err := s.facts(tx, u)
	if err != nil {
		return policyState{}, err
	}
	return s.beforeFactsChange(tx, u, a, dest)
}

func (s *Service) beforeFactsChange(tx context.Context, u identity.User, a mfa.Account, dest mfa.Scope) (policyState, error) {
	if s.records == nil {
		return policyState{}, nil
	}
	st, err := s.loadPolicy(tx, u, a, dest)
	if err != nil {
		return st, err
	}
	keys := st.keys
	if u.IsSuperAdmin {
		keys = append(keys, "admin-primaries")
	}
	if err = s.records.store.FencePolicy(tx, keys); err != nil {
		return st, err
	}
	if err = s.savePolicyState(tx, st); err != nil {
		return st, err
	}
	return st, nil
}

func (s *Service) afterChange(tx context.Context, pre policyState, cause mfa.Loss) error {
	if pre.before.UserID == "" || pre.armedAt.IsZero() {
		return nil
	}
	u, a, err := s.facts(tx, identity.User{ID: pre.before.UserID})
	if err != nil {
		return err
	}
	after, err := s.roleFacts(tx, u, a)
	if err != nil {
		return err
	}
	pre.before, err = s.records.store.ReadTimeline(tx, u.ID)
	if err != nil {
		return err
	}
	pre.current = pre.before.Clone()
	pre.snapshot.ApplyLoss(&pre.current, pre.facts, after, pre.now, cause)
	pre.facts = after
	return s.savePolicyState(tx, pre)
}
