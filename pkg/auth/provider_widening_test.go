package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// TestWideningTaintedGrant: whoever holds a grant that rests on an identity
// provider of an org widens no provider of that org, whatever proofs the
// session holds and whichever authority it acts under (ADR-191 §3).
func TestWideningTaintedGrant(t *testing.T)      { wideningTaintedGrant(t, memoryActPods) }
func TestMongoWideningTaintedGrant(t *testing.T) { wideningTaintedGrant(t, mongoActPods) }

func wideningTaintedGrant(t *testing.T, pods atomicPods) {
	// widening is a widening of q in the roster's org, or of the deployment's
	// connector.
	widening := func(r *standingRoster, key mfa.ProviderKey) mfa.Action {
		a := mfa.Action{Operation: "widen", Target: "q", Scope: mfa.ScopeForOrg(r.org), Category: mfa.SignInConfig, Grant: mfa.ManageOrg, Always: true, Untainted: true}
		if !a.ExcludeProvider(key) {
			r.Fatalf("%s names no provider", key)
		}
		return a
	}
	authorize := func(r *standingRoster, actor Identity, a mfa.Action) error {
		r.Helper()
		_, _, err := r.a.authorizeAction(r.Context(), actor, a)
		return err
	}
	// allowed takes a step-up still owed as an admission: the grant was not
	// what refused.
	allowed := func(r *standingRoster, err error, who string) {
		r.Helper()
		if err != nil && !refusedFor(err, ErrStepUp) {
			r.Fatalf("%s: %v", who, err)
		}
	}
	refused := func(r *standingRoster, err error, who string) {
		r.Helper()
		if !errors.Is(err, ErrWideningTaintedGrant) || !StepUpNeedsSuperAdmin(err) || StepUpCategory(err) != mfa.SignInConfig {
			r.Fatalf("%s: %v, want ErrWideningTaintedGrant, of the act's category", who, err)
		}
		if a, ok := StepUpAction(err); ok {
			r.Fatalf("%s: a refusal no proof lifts asks one for %+v", who, a)
		}
	}
	roster := func(t *testing.T) (*standingRoster, mfa.ProviderKey) {
		t.Helper()
		r := newStandingRoster(t, pods)
		return r, mfa.OrgKey(r.org, standingSlug("q"))
	}

	t.Run("CleanOwner", func(t *testing.T) {
		r, q := roster(t)
		allowed(r, authorize(r, r.owner, widening(r, q)), "an owner no provider vouches for")
	})
	t.Run("OwnerThroughAnotherProvider", func(t *testing.T) {
		r, q := roster(t)
		actor := r.providerOwner()
		row, err := r.b.store.GetOrgMembership(t.Context(), actor.UserID, r.org)
		checkRecord(t, err)
		checkRecord(t, r.b.store.UpsertOrgMembership(withGrantProofs(t.Context(), r.anchor("p")), row))
		r.verify(actor.UserID, identity.OrgRoleOwner, r.anchor("p"))
		a := widening(r, q)
		refused(r, authorize(r, actor, a), "an owner another provider of the org vouches for")
		a.Untainted = false
		allowed(r, authorize(r, actor, a), "the same act, widening nothing")
	})
	t.Run("TeamGrantTheActRestsOn", func(t *testing.T) {
		// The org membership is clean; the team grant that authorizes is not.
		r, q := roster(t)
		actor := r.register("lead")
		checkRecord(t, r.b.store.UpsertOrgMembership(t.Context(), identity.OrgMembership{UserID: actor.UserID, OrgID: r.org, Role: identity.OrgRoleMember, JoinedAt: r.b.now()}))
		lead := identity.Membership{UserID: actor.UserID, TeamID: r.team, Role: identity.RoleOwner, JoinedAt: r.b.now()}
		checkRecord(t, r.b.store.UpsertMembership(withGrantProofs(t.Context(), r.anchor("p")), lead))
		r.verify(actor.UserID, identity.OrgRoleMember, mfa.Anchors{})
		actor = signInForAct(t, r.a, standingAccount(t, r.a, actor.UserID), challengeFixturePassword)
		a := widening(r, q)
		a.Scope, a.Grant = mfa.ScopeForTeam(r.org, r.team), mfa.Manage
		refused(r, authorize(r, actor, a), "a team owner another provider of the org vouches for")
	})
	t.Run("PlatformAuthority", func(t *testing.T) {
		// The platform's authority names no grant: the super-admin's own
		// membership of the provider's org is read beside it.
		r, q := roster(t)
		platform := widening(r, q)
		platform.Grant = mfa.RequirePlatform
		allowed(r, authorize(r, r.admin, platform), "a super-admin outside the org")
		member := identity.OrgMembership{UserID: r.admin.UserID, OrgID: r.org, Role: identity.OrgRoleMember, JoinedAt: r.b.now()}
		checkRecord(t, r.b.store.UpsertOrgMembership(withGrantProofs(t.Context(), r.anchor("p")), member))
		r.admin = signInForAct(t, r.a, standingAccount(t, r.a, r.admin.UserID), challengeFixturePassword)
		refused(r, authorize(r, r.admin, platform), "a super-admin a provider of the org vouches for")
		deployment := widening(r, mfa.DeploymentKey("sso"))
		deployment.Scope, deployment.Category, deployment.Grant = mfa.PlatformScope(), mfa.Platform, mfa.RequirePlatform
		allowed(r, authorize(r, r.admin, deployment), "the same super-admin on the deployment's connector")
	})
	t.Run("StoreFailure", func(t *testing.T) {
		r, q := roster(t)
		platform := widening(r, q)
		platform.Grant = mfa.RequirePlatform
		down := errors.New("the store is down")
		r.a.store = orgMembershipDown{Store: r.a.store, err: down}
		if err := authorize(r, r.admin, platform); !errors.Is(err, down) {
			t.Fatalf("a membership that cannot be read answered %v", err)
		}
	})
}

type orgMembershipDown struct {
	identity.Store
	err error
}

func (s orgMembershipDown) GetOrgMembership(context.Context, string, string) (identity.OrgMembership, error) {
	return identity.OrgMembership{}, s.err
}

// refusedFor reports err as want. A refusal only a super-admin lifts is a
// step-up refusal too, and never the one a proof answers.
func refusedFor(err, want error) bool {
	return errors.Is(err, want) && (want != ErrStepUp || !StepUpNeedsSuperAdmin(err))
}
