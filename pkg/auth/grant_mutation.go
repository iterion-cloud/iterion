package auth

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// GrantChange describes the authority used by a roster or invitation
// operation. A team operation may depend on both its own and its parent
// grant. OrgOnly operations require the parent's authority independently.
type GrantChange struct {
	OrgID, TeamID, MemberID, InvitationID, Role   string
	Kind                                          string
	Provider                                      string
	InvitationOrgRole                             identity.OrgRole
	BindingFields                                 []string
	OrgOnly, PlatformOnly, Accept, Remove, Demote bool
	// Trust is the trust PUT of the kind provider_trust, and of no other.
	Trust *TrustPut
	// Repoint marks an update_provider that moves the provider's binding
	// (RepointsProvider): it takes the flag away.
	Repoint bool

	// taking is GrantMutation's judgement of the accounts linked to the
	// provider, on a change that may take its flag away.
	taking *providerTaking
}

// judgeGrantTaking reads the accounts the change may take a source of protection
// from; nil for a change that takes none. A GitHub team gate keeps no trust
// record: only an OIDC provider's flag protects anyone.
func (s *Service) judgeGrantTaking(ctx context.Context, c GrantChange) (*providerTaking, error) {
	if c.Trust != nil {
		if !c.Trust.effect().Takes {
			return nil, nil
		}
		return s.judgeTaking(ctx, c.Trust.Key, c.Trust.Prev)
	}
	_, oidcSlug := orgsso.ParseOIDCSlug(c.Provider)
	if takes := c.Kind == "delete_provider" || c.Kind == "update_provider" && c.Repoint; !takes || !oidcSlug {
		return nil, nil
	}
	trust, err := s.trustRecords()
	if err != nil {
		return nil, err
	}
	key := mfa.OrgKey(c.OrgID, c.Provider)
	rec, err := trust.Get(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("auth: read the trust record of %s: %w", key, err)
	}
	return s.judgeTaking(ctx, key, rec)
}

// fence is the trust fence of the change's transaction; nil for one that
// depends on no trust record.
func (c GrantChange) fence() *actTrustFence {
	switch {
	case c.Trust != nil:
		return c.Trust.fence(c.taking)
	case c.taking != nil:
		return c.taking.fence()
	}
	return nil
}

// kindProviderTrust is the act of an org's trust PUT, whatever it changes:
// the act's identity is its request, never the state it finds.
const kindProviderTrust = "provider_trust"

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

// The HTTP rank checks can rely on a platform override even when a
// local manager could perform a smaller edit. Resolve both ranks on the
// transaction snapshot so the proof check uses the authority that covers
// this edit, including the target's current rank on removal or demotion.
func (s *Service) rosterAuthority(ctx context.Context, actor, org string, c GrantChange, grant string) (string, mfa.Anchors, error) {
	if grant == mfa.RequirePlatform {
		return grant, nil, nil
	}
	var teamRole identity.Role
	var orgRole identity.OrgRole
	switch c.Kind {
	case "delete_team":
		// Compare every membership against the actor's current parent
		// role below, including on the transaction's fresh snapshot.
	case "mint_invitation":
		teamRole = identity.Role(c.Role)
		orgRole = identity.InvitationOrgRole(teamRole, c.InvitationOrgRole)
		if orgRole == "" {
			return grant, nil, nil
		}
	case "write_team_member", "remove_team_member", "write_org_member", "remove_org_member":
		if c.TeamID != "" {
			teamRole = identity.Role(c.Role)
			current, err := s.store.GetMembership(ctx, c.MemberID, c.TeamID)
			if err != nil && !errors.Is(err, identity.ErrNotFound) {
				return "", nil, err
			}
			if errors.Is(err, identity.ErrNotFound) && c.Remove {
				return grant, nil, nil
			}
			if current.Role.AtLeast(identity.RoleViewer) && !teamRole.AtLeast(current.Role) {
				teamRole = current.Role
			}
		} else {
			orgRole = identity.OrgRole(c.Role)
		}
		if org != "" {
			current, err := s.store.GetOrgMembership(ctx, c.MemberID, org)
			if err != nil && !errors.Is(err, identity.ErrNotFound) {
				return "", nil, err
			}
			if current.Role.Valid() && !orgRole.AtLeast(current.Role) {
				orgRole = current.Role
			}
		}
	default:
		return grant, nil, nil
	}
	var parent identity.OrgMembership
	if org != "" {
		row, err := s.store.GetOrgMembership(ctx, actor, org)
		if err != nil && !errors.Is(err, identity.ErrNotFound) {
			return "", nil, err
		}
		parent = row
		if orgRole.Valid() && !parent.Role.AtLeast(orgRole) {
			return mfa.RequirePlatform, nil, nil
		}
	}
	if c.Kind == "delete_team" && org != "" {
		members, err := s.store.ListMembershipsByTeam(ctx, c.TeamID)
		if err != nil {
			return "", nil, err
		}
		for _, member := range members {
			row, err := s.store.GetOrgMembership(ctx, member.UserID, org)
			if errors.Is(err, identity.ErrNotFound) {
				continue
			}
			if err != nil {
				return "", nil, err
			}
			if !parent.Role.AtLeast(row.Role) {
				return mfa.RequirePlatform, nil, nil
			}
		}
	}
	if grant == mfa.ManageOrg || c.TeamID == "" {
		return grant, nil, nil
	}
	// Manage already requires at least admin, so only a rank above it
	// can require a different team authority.
	if teamRole.AtLeast(identity.RoleViewer) && !identity.RoleAdmin.AtLeast(teamRole) {
		team, err := s.store.GetMembership(ctx, actor, c.TeamID)
		if err != nil && !errors.Is(err, identity.ErrNotFound) {
			return "", nil, err
		}
		if !team.Role.AtLeast(teamRole) {
			if parent.Role.AtLeast(identity.OrgRoleAdmin) {
				return mfa.ManageOrg, nil, nil
			}
			return mfa.RequirePlatform, nil, nil
		}
	}
	// The team's own grant covers local management. It does not by itself
	// authorize the parent role awarded or the org rank being edited.
	if orgRole.Valid() && parent.Role.Valid() {
		writers, err := s.writerEpoch()
		if err != nil {
			return "", nil, err
		}
		return grant, writers.grant(parent.Provenance).Resolve(string(parent.Role), nil), nil
	}
	return grant, nil, nil
}

// grantAuthority authorizes change in the caller's snapshot. It answers the
// context its writes run in, and what authorized it.
func (s *Service) grantAuthority(ctx context.Context, actor Identity, change GrantChange) (context.Context, takingVerdict, error) {
	var none takingVerdict
	org, team := change.OrgID, change.TeamID
	if team != "" {
		row, err := s.store.GetTeam(ctx, team)
		if err != nil {
			return nil, none, err
		}
		if org != "" && row.OrgID != org {
			return nil, none, ErrNotDerivable
		}
		org = row.OrgID
	}
	target := change.MemberID
	if target == "" {
		target = change.InvitationID
	}
	if target == "" {
		target = team
	}
	if target == "" {
		target = org
	}
	if target == "" {
		target = actor.UserID
	}
	a := mfa.Action{Operation: change.Kind, Target: target, Scope: landing(org, team), Category: mfa.Members, Grant: mfa.Manage}
	if change.OrgOnly {
		a.Grant = mfa.ManageOrg
	}
	if (change.Kind == kindProviderTrust) != (change.Trust != nil) {
		return nil, none, ErrNotDerivable
	}
	switch change.Kind {
	case "create_provider", "update_provider", "delete_provider", "create_domain", "update_domain", "delete_domain", kindProviderTrust:
		a.Category = mfa.SignInConfig
		a.Scope = mfa.ScopeForOrg(org)
		if change.Provider != "" {
			a.Target = change.Provider
			if !a.ExcludeProvider(mfa.OrgKey(org, change.Provider)) {
				return nil, none, ErrNotDerivable
			}
		}
		if f := change.fence(); f != nil && f.Key != mfa.OrgKey(org, change.Provider) {
			return nil, none, ErrNotDerivable
		}
		a.TakesOthers = change.taking.takesOthers(actor.UserID)
		if change.Trust != nil {
			if err := s.authorizeTrustPut(&a, *change.Trust); err != nil {
				return nil, none, err
			}
		}
	case "patch_org":
		a.Category = mfa.OrgSettings
	}
	if change.PlatformOnly {
		a.Grant = mfa.RequirePlatform
		if org == "" && team == "" {
			a.Scope = mfa.PlatformScope()
			a.Category = mfa.Platform
		}
	}
	if change.Accept {
		if actor.Credential != CredentialAccessToken || actor.UserID != change.MemberID {
			return nil, none, ErrNotDerivable
		}
		a.Grant = mfa.AcceptInvitation
	}
	var out takingVerdict
	err := s.policyRead(ctx, func(tx context.Context) error {
		selected, parent, err := s.rosterAuthority(tx, actor.UserID, org, change, a.Grant)
		if err != nil {
			return err
		}
		resolved := a
		resolved.Grant = selected
		u, r, _, anchors, err := s.actionRequest(tx, actor, resolved)
		if err != nil {
			return err
		}
		if before, ok := ctx.Value(admissionKey{}).(admission); !change.Accept && r.Scope != mfa.PlatformScope() &&
			(!ok || before.id != u.ID || before.grantsFor(org, team) != u.Grants(org, team)) {
			return ErrNotDerivable
		}
		v, err := evaluateAction(r)
		if err != nil {
			return err
		}
		out = takingVerdict{request: r, authority: v.Authority(), grant: mfa.Union(parent, anchors)}
		return nil
	})
	if err != nil {
		return nil, none, err
	}
	return withGrantProofs(ctx, mfa.Union(out.grant, mfa.ProofAnchors(out.authority.Proofs))), out, nil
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
	account, target, inputs := change.names(actor.UserID)
	if change.taking, err = s.judgeGrantTaking(ctx, change); err != nil {
		return false, err
	}
	targetChanged := false
	do := permanentMiss(ErrProviderChanged, func(tx context.Context) error {
		if targetChanged {
			return errGrantChanged
		}
		if f := change.fence(); f != nil {
			var err error
			if tx, err = s.fenceActTrust(tx, *f); err != nil {
				return err
			}
		}
		authorized, verdict, err := s.grantAuthority(tx, actor, change)
		if err != nil {
			return err
		}
		var losses []accountLoss
		if change.taking != nil {
			if authorized, losses, err = s.takeSources(authorized, change.taking, verdict); err != nil {
				return err
			}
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
			// A promotion can be the first access to a legacy grant. The
			// store must see its prior provenance before binding the new role.
			if err == nil && (change.Kind == "write_team_member" || change.Kind == "write_org_member") {
				if _, _, err = s.facts(tx, u); err != nil {
					return err
				}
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
		if err = s.settleLosses(tx, losses); err != nil {
			return err
		}
		if !actor.ExpiresAt.IsZero() && !s.now().Before(actor.ExpiresAt) {
			return ErrTokenExpired
		}
		return s.touch(tx, actor, identity.CredentialWrite{})
	})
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
	return s.records.acts.forTaking(change.taking).run(ctx, func(attempt context.Context) (actBinding, prepareAct, error) {
		b := change.binding(actor.UserID)
		_, verdict, err := s.grantAuthority(attempt, actor, change)
		if err != nil {
			return b, nil, err
		}
		if change.taking != nil {
			if err := s.admitTaking(attempt, change.taking, verdict); err != nil {
				return b, nil, err
			}
		}
		return b, func(context.Context) (func(context.Context) error, error) { return do, nil }, nil
	})
}

// names is what a change is about: the account and the target it names,
// and the public fields that tell it from another. It is a function of the
// request alone, never of the state it finds, so that a retry names the same
// act.
func (c GrantChange) names(actor string) (account, target string, inputs []string) {
	account = cmp.Or(c.MemberID, actor)
	target = cmp.Or(c.InvitationID, c.TeamID, c.OrgID)
	return account, target, append([]string{c.OrgID, c.TeamID, c.MemberID, c.InvitationID}, c.BindingFields...)
}

func (c GrantChange) binding(actor string) actBinding {
	account, target, inputs := c.names(actor)
	return actBinding{actor: actor, target: account, kind: c.Kind, inputs: append([]string{target}, inputs...)}
}

// GrantReplay reports whether the request already committed change. It
// answers a retry that finds nothing left to change, a provider its own act
// deleted; a negative answer grants no authority to write.
func (s *Service) GrantReplay(ctx context.Context, actor Identity, change GrantChange) (bool, error) {
	if !s.RecordsEnabled() {
		return false, nil
	}
	ctx, cancel := s.records.acts.bounded(ctx)
	defer cancel()
	if _, err := s.CheckStanding(ctx, actor); err != nil {
		return false, err
	}
	return s.records.acts.prior(ctx, change.binding(actor.UserID))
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
