package auth

import (
	"context"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// GatewayRight returns nil if an account may, now, do at dest what grant takes at
// the LLM gateway: mfa.ManageGateway to administer it there, mfa.Participate for a
// key of one's own. ErrNotDerivable says no. A write that owes a second factor
// asks PlanAction the same question, and the same function answers.
func (s *Service) GatewayRight(ctx context.Context, id Identity, dest mfa.Scope, grant string) error {
	switch id.Credential {
	case CredentialDevMode:
		if !id.IsSuperAdmin {
			return ErrNotDerivable
		}
		return nil
	case CredentialAccessToken, CredentialPAT:
	default:
		return ErrNotDerivable
	}
	u, err := s.store.GetUser(ctx, id.UserID)
	if err != nil {
		return err
	}
	if u.Status.SignInRefused() {
		return ErrNotDerivable
	}
	if dest.Kind == mfa.ScopeTeam && dest.OrgID == "" {
		team, err := s.store.GetTeam(ctx, dest.TeamID)
		if err != nil {
			return err
		}
		dest.OrgID = team.OrgID
	}
	_, _, err = s.selectAuthority(ctx, id, s.effectiveTarget(u), dest, grant)
	return err
}

// SetGatewayAdmin gives or takes the role that administers the LLM gateway: of the
// members of organization org, or of the whole platform when org is empty. Only a
// super-admin does, as they would the platform's own role: from a session, with
// the same proof. It reports whether the same request did it before.
func (s *Service) SetGatewayAdmin(ctx context.Context, actor Identity, target identity.User, org string, on bool) (replayed bool, err error) {
	if !actor.IsSuperAdmin || actor.Credential == CredentialPAT {
		return false, ErrNotDerivable
	}
	write := func(ctx context.Context) error {
		if org != "" {
			return s.store.SetOrgGatewayAdmin(ctx, target.ID, org, on)
		}
		_, err := s.store.PatchUser(ctx, target.ID, identity.UserPatch{GatewayAdmin: &on})
		return err
	}
	if !s.RecordsEnabled() {
		return false, write(ctx)
	}
	kind := "gateway-admin-revoke"
	if on {
		kind = "gateway-admin-grant"
	}
	return s.adminAct(ctx, actor, target, adminPlan{
		kind: kind, inputs: []string{org},
		operation: func(identity.User) mfa.Act { return mfa.WritePlatformRole },
		prepare: func(context.Context, identity.User) (func(context.Context, identity.User) error, error) {
			return func(tx context.Context, _ identity.User) error { return write(tx) }, nil
		},
	})
}
