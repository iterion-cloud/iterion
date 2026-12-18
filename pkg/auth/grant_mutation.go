package auth

import (
	"context"
	"errors"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// GrantChange describes the authority used by a roster or invitation
// operation. A team operation may depend on both its own and its parent
// grant. OrgOnly operations require the parent's authority independently.
type GrantChange struct {
	OrgID, TeamID, MemberID, InvitationID, Role   string
	Kind                                          string
	BindingFields                                 []string
	OrgOnly, PlatformOnly, Accept, Remove, Demote bool
}

type grantProofKey struct{}

func grantProofs(ctx context.Context) mfa.Anchors {
	a, _ := ctx.Value(grantProofKey{}).(mfa.Anchors)
	return a
}

func withGrantProofs(ctx context.Context, anchors mfa.Anchors) context.Context {
	return context.WithValue(ctx, grantProofKey{}, mfa.Union(grantProofs(ctx), anchors))
}

func (a admission) grantsFor(org, team string) identity.GrantVersions {
	return (identity.User{GrantVersions: a.grants}).Grants(org, team)
}

func (s *Service) grantAuthority(ctx context.Context, actor Identity, change GrantChange) (context.Context, error) {
	org, team := change.OrgID, change.TeamID
	if team != "" {
		row, err := s.store.GetTeam(ctx, team)
		if err != nil {
			return nil, err
		}
		if org != "" && row.OrgID != org {
			return nil, ErrNotDerivable
		}
		org = row.OrgID
	}
	if team != "" && actor.PinRefusesTeam(team) || org != "" && actor.PinRefusesOrg(org) {
		return nil, ErrNotDerivable
	}
	scope := landing(org, team)
	if !change.Accept && actor.IsSuperAdmin {
		granted := false
		if !change.PlatformOnly && org != "" {
			g, err := s.store.GetOrgMembership(ctx, actor.UserID, org)
			if err != nil && !errors.Is(err, identity.ErrNotFound) {
				return nil, err
			}
			granted = err == nil && g.Role.AtLeast(identity.OrgRoleAdmin)
		}
		if !change.PlatformOnly && !change.OrgOnly && team != "" && !granted {
			g, err := s.store.GetMembership(ctx, actor.UserID, team)
			if err != nil && !errors.Is(err, identity.ErrNotFound) {
				return nil, err
			}
			granted = err == nil && g.Role.AtLeast(identity.RoleAdmin)
		}
		if !granted {
			scope = mfa.PlatformScope()
		}
	}
	u, v, err := s.presentation(ctx, actor, scope, mfa.Check)
	if err != nil {
		return nil, err
	}
	if v.Restricted() {
		return nil, ErrRestricted
	}
	ctx = withGrantProofs(ctx, mfa.ProofAnchors(v.Assurance().Proofs))
	if change.Accept {
		if actor.Credential != CredentialAccessToken || u.ID != change.MemberID {
			return nil, ErrNotDerivable
		}
		return ctx, nil
	}
	if scope == mfa.PlatformScope() {
		if !actor.IsSuperAdmin || !u.IsSuperAdmin {
			return nil, ErrNotDerivable
		}
		return ctx, nil
	}
	if change.PlatformOnly {
		return nil, ErrNotDerivable
	}
	a, ok := ctx.Value(admissionKey{}).(admission)
	if !ok || a.id != u.ID || a.grantsFor(org, team) != u.Grants(org, team) {
		return nil, ErrNotDerivable
	}
	allowed := false
	if org != "" {
		grant, err := s.store.GetOrgMembership(ctx, u.ID, org)
		if err != nil && !errors.Is(err, identity.ErrNotFound) {
			return nil, err
		}
		if err == nil {
			allowed = grant.Role.AtLeast(identity.OrgRoleAdmin)
			ctx = withGrantProofs(ctx, grant.Provenance.Resolve(string(grant.Role), nil))
		}
	}
	if !change.OrgOnly && team != "" {
		grant, err := s.store.GetMembership(ctx, u.ID, team)
		if err != nil && !errors.Is(err, identity.ErrNotFound) {
			return nil, err
		}
		if err == nil {
			allowed = allowed || grant.Role.AtLeast(identity.RoleAdmin)
			ctx = withGrantProofs(ctx, grant.Provenance.Resolve(string(grant.Role), nil))
		}
	}
	if !allowed {
		return nil, ErrNotDerivable
	}
	return ctx, nil
}

// A changed target admission is permanent for this request. Reserve
// transient conflicts for writes that can succeed on a fresh snapshot.
var errGrantChanged = errors.New("auth: grant target changed since admission")

// GrantMutation rechecks the grant observed at admission in the same
// transaction as the write and actor touch. Dropping another tenant's
// seat cannot invalidate this tenant's grant. A retry resolves the same
// target and same public parameters, even after a primary change.
func (s *Service) GrantMutation(ctx context.Context, actor Identity, change GrantChange, write func(context.Context) error) (replayed bool, err error) {
	defer func() {
		if errors.Is(err, errGrantChanged) {
			err = ErrCredentialConflict
		}
	}()
	if !s.RecordsEnabled() {
		return false, write(ctx)
	}
	if actor.UserID == "" || change.Kind == "" {
		return false, ErrNotDerivable
	}
	account := change.MemberID
	if account == "" {
		account = actor.UserID
	}
	target := change.InvitationID
	if target == "" {
		target = change.TeamID
	}
	if target == "" {
		target = change.OrgID
	}
	inputs := append([]string{change.OrgID, change.TeamID, change.MemberID, change.InvitationID}, change.BindingFields...)
	targetChanged := false
	do := func(tx context.Context) error {
		if targetChanged {
			return errGrantChanged
		}
		authorized, err := s.grantAuthority(tx, actor, change)
		if err != nil {
			return err
		}
		if change.MemberID != "" && !change.Accept {
			before, ok := ctx.Value(targetKey{}).(admission)
			if account == actor.UserID {
				before, ok = ctx.Value(admissionKey{}).(admission)
			}
			u, err := s.store.GetUser(tx, account)
			if err != nil && (!change.Remove || !errors.Is(err, identity.ErrNotFound)) {
				return err
			}
			if err == nil && (!ok || before.id != u.ID || before.status != u.Status ||
				before.grantsFor(change.OrgID, change.TeamID) != u.Grants(change.OrgID, change.TeamID)) {
				// Another replica may have committed this same act. Read
				// its receipt on a new attempt before rejecting the stale
				// admission. Never write on this target again.
				targetChanged = true
				return ErrCredentialConflict
			}
		}
		// The receipt belongs to the access it ends. An invitation
		// already accepted no longer authorizes joining. Keep the audit
		// row, including when acceptance races the withdrawal.
		if change.Remove {
			gone, err := s.store.AccessGone(tx, account, change.OrgID, change.TeamID, change.InvitationID, false)
			if err != nil {
				return err
			}
			if gone {
				return errAccessEnded
			}
		}
		if err = write(authorized); err != nil {
			return err
		}
		if !actor.ExpiresAt.IsZero() && !s.now().Before(actor.ExpiresAt) {
			return ErrTokenExpired
		}
		return s.touch(tx, actor, identity.CredentialWrite{})
	}
	if change.Remove || change.Demote {
		r := accessRemoval{actor: actor.UserID, account: account, kind: change.Kind, target: target, inputs: inputs,
			remove: func(tx context.Context, _ time.Time) error { return do(tx) }}
		if change.Remove {
			r.ended = func(read context.Context, majority bool) (bool, error) {
				return s.store.AccessGone(read, account, change.OrgID, change.TeamID, change.InvitationID, majority)
			}
		}
		if change.Demote && change.Role != "" {
			r.ended = func(read context.Context, majority bool) (bool, error) {
				return s.store.GrantHasRole(read, account, change.OrgID, change.TeamID, change.Role, majority)
			}
		}
		return s.removeAccess(ctx, r)
	}
	return s.records.acts.run(ctx, func(attempt context.Context) (actBinding, prepareAct, error) {
		b := actBinding{actor: actor.UserID, target: account, kind: change.Kind, inputs: append([]string{target}, inputs...)}
		if _, err := s.grantAuthority(attempt, actor, change); err != nil {
			return b, nil, err
		}
		return b, func(context.Context) (func(context.Context) error, error) { return do, nil }, nil
	})
}

// Sign-in grants carry the provider's anchor even when the previous
// membership had a manual source. Each team resolves its own organization.
func (s *Service) providerGrant(ctx context.Context, team, provider string) (context.Context, error) {
	if !s.RecordsEnabled() {
		return ctx, nil
	}
	t, err := s.store.GetTeam(ctx, team)
	if err != nil {
		return nil, err
	}
	return withGrantProofs(ctx, mfa.Anchors{mfa.ProviderAnchor(t.OrgID, provider)}), nil
}

func invitationProofs(ctx context.Context, inv identity.Invitation) context.Context {
	role := string(inv.Role) + "/" + string(inv.OrgRole)
	return withGrantProofs(ctx, inv.Provenance.Resolve(role, nil))
}
