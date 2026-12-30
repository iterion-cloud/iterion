package auth

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// TestSessionReachWritesNothing: the preview starts no deadline, which the
// session's next request does.
func TestSessionReachWritesNothing(t *testing.T) {
	for _, backend := range []struct {
		name string
		pods atomicPods
	}{{"Memory", memoryActPods}, {"Mongo", mongoActPods}} {
		t.Run(backend.name, func(t *testing.T) {
			a, b, admin, u := backend.pods(t)
			ctx := t.Context()
			scope := mfa.ScopeForTeam("reach-org", "reach-team")
			_, err := a.store.CreateOrg(ctx, identity.Org{ID: scope.OrgID, Name: "Reach", Slug: "reach-org", CreatedAt: time.Now()})
			checkRecord(t, err)
			_, err = a.store.CreateTeam(ctx, identity.Team{ID: scope.TeamID, OrgID: scope.OrgID, Name: "Reach", Slug: "reach-team", CreatedAt: time.Now()})
			checkRecord(t, err)
			checkRecord(t, a.store.UpsertOrgMembership(ctx, identity.OrgMembership{OrgID: scope.OrgID, UserID: u.ID, Role: identity.OrgRoleMember, JoinedAt: time.Now()}))
			checkRecord(t, a.store.UpsertMembership(ctx, identity.Membership{TeamID: scope.TeamID, UserID: u.ID, Role: identity.RoleMember, JoinedAt: time.Now()}))
			armProofs(time.Now(), a, b)
			required := true
			id := signInForAct(t, b, u, challengeFixturePassword)
			putPolicySpec(t, a, admin, scope, mfa.PolicySpec{Roles: map[string]mfa.RoleRule{"team:member": {Required: &required, Minimum: mfa.AAL2}}})
			read := func() mfa.Timeline {
				line, err := b.records.store.ReadTimeline(ctx, u.ID)
				checkRecord(t, err)
				return line
			}
			before := read()
			reach, err := a.SessionReach(ctx, id, scope)
			checkRecord(t, err)
			if reach.AccountRestricted || reach.Closed[scope] {
				t.Fatalf("a requirement no deadline binds yet closes %+v", reach)
			}
			if after := read(); !reflect.DeepEqual(before, after) {
				t.Fatalf("the preview wrote %+v over %+v", after, before)
			}
			if _, _, err := a.StandingAt(ctx, id, scope, ""); err != nil {
				t.Fatal(err)
			}
			if len(read().Levels) != len(before.Levels)+1 {
				t.Fatal("the request started no deadline: the preview proves nothing")
			}
		})
	}
}

// TestSessionReachJudgesTheSessionAlone: only a session's own reach is
// judged; another credential is answered nothing, and a session that no
// longer stands is refused.
func TestSessionReachJudgesTheSessionAlone(t *testing.T) {
	a, b, _, u := memoryActPods(t)
	id := signInForAct(t, b, u, challengeFixturePassword)
	checkRecord(t, a.RevokeUserSessions(t.Context(), u.ID))
	if _, err := a.SessionReach(t.Context(), id); !errors.Is(err, ErrSessionRevoked) && !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("a revoked session answered %v", err)
	}
	var none *Service
	if reach, err := none.SessionReach(t.Context(), id); err != nil || reach.AccountRestricted {
		t.Fatalf("without records the reach reads %+v, %v", reach, err)
	}
	id.Credential = CredentialPAT
	if reach, err := a.SessionReach(t.Context(), id, mfa.AccountScope()); err != nil || reach.AccountRestricted || len(reach.Closed) != 0 {
		t.Fatalf("a token's reach reads %+v, %v", reach, err)
	}
}

// TestRestrictedAtAccount: a refusal names the level that judged it, and
// stays ErrRestricted for every reader.
func TestRestrictedAtAccount(t *testing.T) {
	for _, c := range []struct {
		err     error
		account bool
	}{
		{restrictedAt{mfa.AccountScope()}, true}, {errAccountRestricted, true},
		{restrictedAt{mfa.ScopeForTeam("o", "t")}, false}, {restrictedAt{mfa.PlatformScope()}, false},
		{ErrRestricted, false}, {nil, false},
	} {
		if RestrictedAtAccount(c.err) != c.account || c.err != nil && (!errors.Is(c.err, ErrRestricted) || c.err.Error() != ErrRestricted.Error()) {
			t.Errorf("%#v reads account=%t", c.err, RestrictedAtAccount(c.err))
		}
	}
}
