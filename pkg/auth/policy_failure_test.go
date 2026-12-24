package auth

import (
	"context"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// Two roles with the same minimum are still separate requirements. Only
// a later edit to one this deadline actually failed may clear its date.
func TestPolicyFailedRoles(t *testing.T) {
	y := mfa.ScopeForOrg("Y")
	const owner, admin, member = "org:owner", "org:admin", "org:member"
	requirements := func() mfa.PolicySpec {
		p := policyRequirement(owner, mfa.PhishingResistant)
		p.Roles[admin] = p.Roles[owner]
		p.Roles[member] = policyRequirement(member, mfa.AAL2).Roles[member]
		return p
	}
	for _, tc := range []struct {
		name, remove    string
		absent, cleared bool
	}{
		{"Member", member, false, false},
		{"SameMinimum", admin, false, false},
		{"Owner", owner, false, true},
		{"AbsentOther", admin, true, false},
		{"AbsentOwner", owner, true, true},
	} {
		t.Run("W179/"+tc.name, func(t *testing.T) {
			w := newPolicyWorld(t, policyTOTP(mfa.SHA512))
			w.member("Y", "owner")
			w.save(0, y, requirements())
			w.resolve(0, y)
			w.due(y, 7)
			w.member("Y", "member")
			if tc.absent {
				w.facts.Memberships = nil
			}
			w.check(2, mfa.AccountScope(), mfa.Full)
			w.due(y, 7)
			edited := requirements()
			delete(edited.Roles, tc.remove)
			w.save(3, y, edited)
			w.advance(4)
			w.save(5, y, requirements())
			w.advance(5)
			w.member("Y", "owner")
			if tc.cleared {
				w.check(10, y, mfa.Full)
				w.due(y, 17)
			} else {
				w.check(10, y, mfa.Restricted)
				w.due(y, 7)
			}
		})
	}
	t.Run("W212/AnotherFailure", func(t *testing.T) {
		w := newPolicyWorld(t, policyTOTP(mfa.SHA512))
		w.member("Y", "owner")
		w.save(0, y, requirements())
		w.resolve(0, y)
		w.member("Y", "admin")
		w.resolve(1, y)
		p := requirements()
		delete(p.Roles, owner)
		w.save(2, y, p)
		w.check(8, y, mfa.Restricted)
		w.due(y, 7)
		w.member("Y", "member")
		deleteAdmin := requirements()
		delete(deleteAdmin.Roles, admin)
		w.save(9, y, deleteAdmin)
		w.advance(9)
		w.member("Y", "owner")
		w.check(10, y, mfa.Full)
		w.due(y, 17)
	})
}

// A hold whose date passed (Timeline.Ended) dates a deadline a later
// requirement starts, so its filter's reopening cancels it while the
// member is away, as it cancels a running hold: the replay loads its setter
// before the platform advances the shared cursor. Back in org Y, inside a
// second rise of that filter, the account gets the grace from its return,
// not the first rise's hold date.
func TestPolicyDepartureCursorPassedHold(t *testing.T) {
	a, b, _, u := memoryActPods(t)
	enrollChallengeFixture(t, a, u)
	ctx := t.Context()
	users := b.store.(grantGuard).Store
	grant := identity.OrgMembership{UserID: u.ID, OrgID: "Y", Role: identity.OrgRoleMember}
	checkRecord(t, users.UpsertOrgMembership(ctx, grant))
	now := policyDay(1)
	a.sessions.(*MemorySessionStore).SetClock(func() time.Time { return now })
	for _, s := range []*Service{a, b} {
		s.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return policyDay(0), policyDay(0), true })
	}
	edit := func(scope mfa.Scope, n int64, before, after mfa.PolicySpec) {
		t.Helper()
		checkRecord(t, a.records.acts.runner.Run(ctx, func(tx context.Context) error {
			r := mfa.Revision{Key: scope.PolicyKey(), Scope: scope, Revision: n, At: now, Before: before, Policy: after}
			if after.RequirePQTransport != nil && *after.RequirePQTransport {
				r.Fields = []string{"require_pq_transport"}
				r.HoldUntil = now.Add(7 * 24 * time.Hour)
			}
			return a.records.store.CommitPolicy(tx, r)
		}))
	}
	read := func() mfa.Timeline {
		t.Helper()
		checkRecord(t, b.policyRead(ctx, func(tx context.Context) error {
			fresh, account, err := b.facts(tx, u)
			if err != nil {
				return err
			}
			_, err = b.resolvePolicy(tx, fresh, &mfa.Request{Account: account, Scope: mfa.AccountScope()})
			return err
		}))
		line, err := a.records.store.ReadTimeline(ctx, u.ID)
		checkRecord(t, err)
		return line
	}
	y := mfa.ScopeForOrg("Y")
	required := policyRequirement("org:member", mfa.AAL2)
	narrowed := required
	yes := true
	narrowed.RequirePQTransport = &yes
	edit(y, 1, mfa.PolicySpec{}, required)
	now = policyDay(100)
	edit(y, 2, required, narrowed)
	if len(read().Awards) == 0 {
		t.Fatal("missing the hold")
	}
	now = policyDay(102)
	checkRecord(t, users.DeleteOrgMembership(ctx, u.ID, "Y"))
	now = policyDay(108)
	if passed := read(); len(passed.Awards) != 0 || len(passed.Ended) == 0 {
		t.Fatalf("the hold date passed while away: awards %+v, ended %+v", passed.Awards, passed.Ended)
	}
	now = policyDay(109)
	edit(y, 3, narrowed, required)
	edit(mfa.PlatformScope(), 1, mfa.PolicySpec{}, mfa.PolicySpec{})
	if absent := read(); len(absent.Ended) != 0 {
		t.Fatalf("the cursor skipped the reopening of a passed hold during absence: ended %+v", absent.Ended)
	}
	now = policyDay(110)
	edit(y, 4, required, narrowed)
	edit(mfa.PlatformScope(), 2, mfa.PolicySpec{}, mfa.PolicySpec{})
	read()
	now = policyDay(111)
	checkRecord(t, users.UpsertOrgMembership(ctx, grant))
	if back := read(); len(back.Levels) != 1 || !back.Levels[0].Due.Equal(policyDay(118)) {
		t.Fatalf("back inside the second rise: deadlines %+v, want the grace from the return", back.Levels)
	}
}

// Advancing the shared revision cursor via the platform must also
// consume a lowering at an old setter while the member is away.
func TestPolicyDepartureCursor(t *testing.T) {
	for _, hold := range []bool{false, true} {
		name := "W179/AbsentDuringEdit"
		if hold {
			name = "W154/ReopenDuringAbsence"
		}
		t.Run(name, func(t *testing.T) {
			a, b, _, u := memoryActPods(t)
			if hold {
				enrollChallengeFixture(t, a, u)
			}
			ctx := t.Context()
			users := b.store.(grantGuard).Store
			grant := identity.OrgMembership{UserID: u.ID, OrgID: "Y", Role: identity.OrgRoleMember}
			checkRecord(t, users.UpsertOrgMembership(ctx, grant))
			now := policyDay(1)
			a.sessions.(*MemorySessionStore).SetClock(func() time.Time { return now })
			for _, s := range []*Service{a, b} {
				s.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return policyDay(0), policyDay(0), true })
			}
			edit := func(scope mfa.Scope, n int64, before, after mfa.PolicySpec) {
				t.Helper()
				checkRecord(t, a.records.acts.runner.Run(ctx, func(tx context.Context) error {
					r := mfa.Revision{Key: scope.PolicyKey(), Scope: scope, Revision: n, At: now, Before: before, Policy: after}
					if after.RequirePQTransport != nil {
						r.Fields = []string{"require_pq_transport"}
						r.HoldUntil = now.Add(7 * 24 * time.Hour)
					}
					return a.records.store.CommitPolicy(tx, r)
				}))
			}
			read := func() mfa.Timeline {
				t.Helper()
				checkRecord(t, b.policyRead(ctx, func(tx context.Context) error {
					fresh, account, err := b.facts(tx, u)
					if err != nil {
						return err
					}
					_, err = b.resolvePolicy(tx, fresh, &mfa.Request{Account: account, Scope: mfa.AccountScope()})
					return err
				}))
				line, err := a.records.store.ReadTimeline(ctx, u.ID)
				checkRecord(t, err)
				return line
			}
			y := mfa.ScopeForOrg("Y")
			required := policyRequirement("org:member", mfa.AAL2)
			empty := mfa.PolicySpec{}
			edit(y, 1, empty, required)
			if hold {
				narrowed := required
				yes := true
				narrowed.RequirePQTransport = &yes
				now = policyDay(100)
				edit(y, 2, required, narrowed)
				now = policyDay(102)
				checkRecord(t, users.DeleteOrgMembership(ctx, u.ID, "Y"))
				if len(read().Awards) == 0 {
					t.Fatal("missing initial hold")
				}
				now = policyDay(103)
				edit(y, 3, narrowed, required)
				now = policyDay(104)
				edit(y, 4, required, narrowed)
				edit(mfa.PlatformScope(), 1, empty, empty)
				if absent := read(); absent.Through != 5 || len(absent.Awards) > 0 {
					t.Fatal("cursor skipped a reopening during absence")
				}
				now = policyDay(105)
				checkRecord(t, users.UpsertOrgMembership(ctx, grant))
				result := read()
				if len(result.Levels) != 1 || !result.Levels[0].Due.Equal(policyDay(112)) {
					t.Fatal("inherited a hold awarded during absence")
				}
				return
			}
			first := read()
			if len(first.Levels) != 1 || first.Levels[0].Scope != y || !first.Levels[0].Due.Equal(policyDay(8)) || len(first.Levels[0].FailedRoles) != 1 {
				t.Fatal("missing initial failure")
			}
			// A read must not alias the role memory in storage.
			first.Levels[0].FailedRoles[0] = "org:admin"
			now = policyDay(2)
			checkRecord(t, users.DeleteOrgMembership(ctx, u.ID, "Y"))
			now = policyDay(3)
			edit(y, 2, required, empty)
			edit(mfa.PlatformScope(), 1, empty, empty)
			absent := read()
			if absent.Through != 3 || !absent.Levels[0].Due.IsZero() {
				t.Fatal("cursor skipped the lowering during absence")
			}
			now = policyDay(10)
			edit(y, 3, empty, required)
			checkRecord(t, users.UpsertOrgMembership(ctx, grant))
			returned := read()
			if !returned.Levels[0].Due.Equal(policyDay(17)) {
				t.Fatal("returned member inherited a cleared deadline")
			}
		})
	}
}
