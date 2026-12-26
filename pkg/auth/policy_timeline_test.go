package auth

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// Fixture dates are store instants. Save records only the policy change.
// Read consumes unseen revisions with the account's pre-change facts.
type policyWorld struct {
	t     *testing.T
	snap  mfa.Snapshot
	line  mfa.Timeline
	facts mfa.Facts
	armed time.Time
	seq   int64
}

func policyDay(n int) time.Time { return time.Date(2026, 1, 1+n, 0, 0, 0, 0, time.UTC) }
func policyRequirement(role string, min mfa.Level) mfa.PolicySpec {
	yes := true
	return mfa.PolicySpec{Roles: map[string]mfa.RoleRule{role: {Required: &yes, Minimum: min}}}
}
func policyTOTP(alg string) mfa.Credential {
	class := mfa.Symmetric
	if alg == mfa.SHA1 {
		class = mfa.SymmetricLegacy
	}
	return mfa.Credential{ID: "otp", Version: 1, Method: mfa.KindTOTP, Level: mfa.AAL2, Class: class, Algorithm: alg, Transport: mfa.TransportClassical, Anchors: mfa.Anchors{}}
}
func policyCodes() mfa.Credential {
	return mfa.Credential{ID: "batch", Version: 1, Method: mfa.KindRecovery, Level: mfa.AAL2, Class: mfa.Symmetric, Algorithm: mfa.HMACSHA384, Transport: mfa.TransportPQ, Anchors: mfa.Anchors{}}
}
func newPolicyWorld(t *testing.T, creds ...mfa.Credential) *policyWorld {
	t.Helper()
	w := &policyWorld{t: t, armed: policyDay(-10), line: mfa.Timeline{UserID: "user"}, snap: mfa.Snapshot{Current: map[string]mfa.Revision{}}}
	w.facts.Account.Credentials = append([]mfa.Credential{{ID: "pw", Version: 1, Method: mfa.KindPassword, Level: mfa.AAL1, Anchors: mfa.Anchors{}}}, creds...)
	w.member("Y", "member")
	return w
}
func (w *policyWorld) member(org, role string) {
	w.facts.Memberships = []mfa.Membership{{Scope: mfa.ScopeForOrg(org), Role: "org:" + role}}
}
func (w *policyWorld) save(n int, scope mfa.Scope, p mfa.PolicySpec) {
	w.t.Helper()
	k := scope.PolicyKey()
	old := w.snap.Current[k]
	prev := mfa.Snapshot{Current: maps.Clone(w.snap.Current)}
	grace := w.snap.Effective(mfa.PlatformScope()).Grace()
	w.seq++
	r := mfa.Revision{Key: k, Scope: scope, Revision: old.Revision + 1, Sequence: w.seq, At: policyDay(n), Before: old.Policy, Policy: p}
	w.snap.Current[k] = r
	r.Fields, r.Relaxation = mfa.CompareAt(prev, w.snap, scope, r.At)
	if len(r.Fields) > 0 {
		r.HoldUntil = r.At.Add(grace)
	}
	w.snap.Current[k] = r
	w.snap.Changes = append(w.snap.Changes, r)
}
func (w *policyWorld) advance(n int) {
	w.snap.Replay(&w.line, w.facts, policyDay(n), w.armed)
	w.snap.Changes = nil
}
func (w *policyWorld) resolve(n int, dest mfa.Scope) (mfa.Policy, mfa.Guidance) {
	w.advance(n)
	return w.snap.ResolveFor(&w.line, w.facts, dest, "", policyDay(n), w.armed)
}
func (w *policyWorld) opening(n int, dest mfa.Scope, indices ...int) mfa.Decision {
	w.t.Helper()
	p, _ := w.resolve(n, dest)
	r := mfa.Request{AccountID: "user", Root: "login", Scope: dest, Now: policyDay(n), Account: w.facts.Account, Policy: p, Use: mfa.Open, RecordsArmed: true}
	for _, i := range indices {
		r.Verified = append(r.Verified, r.Account.Credentials[i].Proof(r.Now))
	}
	return mfa.Evaluate(r)
}
func (w *policyWorld) check(n int, dest mfa.Scope, want mfa.Outcome) {
	w.t.Helper()
	ids := []int{0}
	if len(w.facts.Account.Credentials) > 1 {
		ids = append(ids, 1)
	}
	if got := w.opening(n, dest, ids...).Outcome; got != want {
		w.t.Fatalf("day %d in %s got %v want %v", n, dest.PolicyKey(), got, want)
	}
}
func (w *policyWorld) due(scope mfa.Scope, n int) {
	w.t.Helper()
	if !slices.ContainsFunc(w.line.Levels, func(d mfa.Deadline) bool { return d.Key == scope.PolicyKey() && d.Due.Equal(policyDay(n)) }) {
		w.t.Fatalf("missing deadline on day %d for %s", n, scope.PolicyKey())
	}
}
func (w *policyWorld) warn(n int, dest, setter mfa.Scope, day int) {
	w.t.Helper()
	_, info := w.resolve(n, dest)
	if !slices.ContainsFunc(info.Warnings, func(v mfa.Warning) bool { return v.Scope == setter.PolicyKey() && v.Deadline.Equal(policyDay(day)) }) {
		w.t.Fatalf("missing warning at %d for day %d", n, day)
	}
}

// A warning alone does not establish grace. The same account must also
// be able to open a full session and retain that setter's exact due date.
func (w *policyWorld) grace(n int, dest, setter mfa.Scope, day int) {
	w.t.Helper()
	w.warn(n, dest, setter, day)
	w.check(n, dest, mfa.Full)
	w.due(setter, day)
}

// An expired platform factor cannot enter Verified. Exercise Rule 11
// through the remaining path (the primary alone, or a recovery code).
func (w *policyWorld) afterWithdrawal(n int, dest mfa.Scope) {
	w.t.Helper()
	if got := w.opening(n, dest, 0, 1).Outcome; got != mfa.Refused {
		w.t.Fatalf("day %d accepted a withdrawn proof: %v", n, got)
	}
	ids := []int{0}
	if len(w.facts.Account.Credentials) > 2 {
		ids = append(ids, 2)
	}
	if got := w.opening(n, dest, ids...).Outcome; got != mfa.Restricted {
		w.t.Fatalf("day %d after withdrawal got %v, want restricted", n, got)
	}
}

func TestPolicyTimeline(t *testing.T) {
	y, z := mfa.ScopeForOrg("Y"), mfa.ScopeForOrg("Z")
	platform := mfa.PlatformScope()
	member := func() mfa.PolicySpec { return policyRequirement("org:member", mfa.AAL2) }
	owners := func() mfa.PolicySpec {
		p := member()
		p.Roles["org:owner"] = policyRequirement("org:owner", mfa.PhishingResistant).Roles["org:owner"]
		return p
	}
	pq := func() mfa.PolicySpec { p := member(); yes := true; p.RequirePQTransport = &yes; return p }
	legacy := func() mfa.PolicySpec { p := member(); p.TOTPAlgorithms = []string{mfa.SHA512}; return p }
	withdraw := mfa.PolicySpec{Classes: slices.DeleteFunc(mfa.Defaults().Classes, func(c mfa.Class) bool {
		return c == mfa.SymmetricLegacy
	})}
	resistant := func() mfa.PolicySpec { return policyRequirement("org:member", mfa.PhishingResistant) }
	t.Run("W34/BeforeDeadline", func(t *testing.T) {
		w := newPolicyWorld(t)
		w.save(-1, y, member())
		w.check(0, y, mfa.Full)
		w.grace(6, y, y, 7)
		w.check(7, y, mfa.Restricted)
		w.due(y, 7)
	})
	t.Run("W72/UnrelatedWithdrawal", func(t *testing.T) {
		w := newPolicyWorld(t, policyTOTP(mfa.SHA512))
		w.save(0, y, member())
		w.save(0, z, resistant())
		w.check(0, y, mfa.Full)
		w.facts.Memberships = append(w.facts.Memberships, mfa.Membership{Scope: z, Role: "org:member"})
		w.grace(100, z, z, 107)
		w.save(101, platform, withdraw)
		w.grace(101, z, z, 107)
		w.grace(106, z, z, 107)
		w.check(107, z, mfa.Restricted)

		// Also keep an unenrolled member's deadline through an org algorithm edit.
		w = newPolicyWorld(t)
		w.member("Z", "member")
		w.save(0, z, member())
		w.check(100, z, mfa.Full)
		w.save(101, z, legacy())
		w.grace(101, z, z, 107)
		w.check(106, z, mfa.Full)
		w.check(107, z, mfa.Restricted)
	})
	t.Run("W73/RaiseDuringHold", func(t *testing.T) {
		w := newPolicyWorld(t, policyTOTP(mfa.SHA1), policyCodes())
		w.save(0, y, member())
		w.check(0, y, mfa.Full)
		w.save(50, platform, withdraw)
		w.check(51, y, mfa.Full)
		w.save(52, y, resistant())
		w.grace(52, y, y, 59)
		w.grace(56, y, y, 59)
		w.afterWithdrawal(57, y)
		w.due(y, 59)

		// The same constraint holds for an org's own algorithm filter.
		w = newPolicyWorld(t, policyTOTP(mfa.SHA1), policyCodes())
		w.save(0, y, member())
		w.save(50, y, legacy())
		w.check(51, y, mfa.Full)
		p := legacy()
		p.Roles = policyRequirement("org:member", mfa.PhishingResistant).Roles
		w.save(52, y, p)
		w.grace(52, y, y, 59)
		w.grace(56, y, y, 59)
		w.check(57, y, mfa.Restricted)
		w.due(y, 59)
	})
	t.Run("W75/DistinctSetters", func(t *testing.T) {
		w := newPolicyWorld(t)
		w.save(0, y, member())
		w.check(0, y, mfa.Full)
		team := mfa.ScopeForTeam("Y", "team")
		own := []mfa.Scope{mfa.ScopeForTeam("L", "T2"), mfa.ScopeForTeam("", "standalone")}
		w.save(8, z, member())
		for _, level := range own {
			w.save(8, level, policyRequirement("team:member", mfa.AAL2))
		}
		w.advance(10)
		w.facts.Memberships = append(w.facts.Memberships, mfa.Membership{Scope: z, Role: "org:member"}, mfa.Membership{Scope: team, Role: "team:member"})
		w.check(10, team, mfa.Restricted)
		w.due(y, 7)
		w.grace(10, z, z, 17)
		for _, level := range own {
			w.facts.Memberships = append(w.facts.Memberships, mfa.Membership{Scope: level, Role: "team:member"})
			w.grace(10, level, level, 17)
		}
		for _, level := range own {
			w.check(17, level, mfa.Restricted)
		}
		for _, held := range []bool{false, true} {
			w := newPolicyWorld(t)
			if held {
				w.facts.Account.Credentials = append(w.facts.Account.Credentials, policyTOTP(mfa.SHA512))
			}
			w.save(0, y, owners())
			w.check(0, y, mfa.Full)
			w.member("Y", "owner")
			w.resolve(20, y)
			if held {
				w.grace(21, y, y, 27)
			} else {
				w.check(21, y, mfa.Restricted)
				w.due(y, 7)
			}
		}
	})
	t.Run("W95/DemoteAndReturn", func(t *testing.T) {
		for _, leave := range []bool{false, true} {
			w := newPolicyWorld(t)
			w.member("Z", "owner")
			w.save(0, z, policyRequirement("org:owner", mfa.AAL2))
			w.resolve(0, z)
			w.member("Z", "member")
			if leave {
				w.facts.Memberships = nil
			}
			w.resolve(3, mfa.AccountScope())
			w.member("Z", "owner")
			w.check(6, z, mfa.Full)
			w.check(7, z, mfa.Restricted)
		}
	})
	t.Run("W118/RoleChangesShareSetter", func(t *testing.T) {
		w := newPolicyWorld(t)
		roles := policyRequirement("org:admin", mfa.AAL2)
		roles.Roles["org:owner"] = roles.Roles["org:admin"]
		w.save(0, platform, roles)
		w.member("Z", "admin")
		w.grace(0, z, platform, 7)
		w.member("Z", "member")
		w.check(3, z, mfa.Full)
		w.member("Z", "owner")
		w.grace(6, z, platform, 7)
		w.check(7, z, mfa.Restricted)

		w = newPolicyWorld(t)
		t0, t1 := mfa.ScopeForTeam("Y", "T0"), mfa.ScopeForTeam("Y", "T1")
		w.save(0, platform, policyRequirement("team:admin", mfa.AAL2))
		w.facts.Memberships = []mfa.Membership{{Scope: t0, Role: "team:admin"}}
		w.grace(0, t0, platform, 7)
		w.facts.Memberships = nil
		w.resolve(3, mfa.AccountScope())
		w.facts.Memberships = []mfa.Membership{{Scope: t1, Role: "team:admin"}}
		w.grace(6, t1, platform, 7)
		w.check(7, t1, mfa.Restricted)

		// A move directly between organizations also retains the old date.
		w = newPolicyWorld(t)
		w.save(0, platform, owners())
		w.resolve(0, y)
		w.member("Z", "owner")
		w.check(7, z, mfa.Restricted)
		w.due(platform, 7)
		w = newPolicyWorld(t)
		w.save(0, y, member())
		w.save(0, platform, policyRequirement("org:owner", mfa.AAL2))
		w.grace(0, y, y, 7)
		w.facts.Memberships = append(w.facts.Memberships, mfa.Membership{Scope: z, Role: "org:member"})
		w.check(10, z, mfa.Full)
		w.check(10, y, mfa.Restricted)
		w.facts.Memberships[1].Role = "org:owner"
		w.grace(11, z, platform, 18)
		w.check(18, z, mfa.Restricted)
	})
	t.Run("W132/CrossOrgRoleHop", func(t *testing.T) {
		for _, org := range []string{"Y", "Z"} {
			for _, initial := range []string{"admin", "owner"} {
				for _, role := range []string{"admin", "owner"} {
					for _, via := range []string{"member", "absent", "admin", "owner"} {
						w := newPolicyWorld(t)
						p := owners()
						delete(p.Roles, "org:member")
						p.Roles["org:admin"] = policyRequirement("org:admin", mfa.AAL2).Roles["org:admin"]
						w.member("Y", initial)
						w.save(0, platform, p)
						w.grace(0, y, platform, 7)
						w.member("Y", via)
						if via == "absent" {
							w.facts.Memberships = nil
						}
						w.resolve(4, mfa.AccountScope())
						w.member(org, role)
						w.check(8, mfa.ScopeForOrg(org), mfa.Restricted)
						w.due(platform, 7)
					}
				}
			}
		}
	})
	t.Run("W133/LowerAndReopen", func(t *testing.T) {
		w := newPolicyWorld(t, policyTOTP(mfa.SHA512))
		w.armed = policyDay(-31)
		w.save(-30, y, member())
		w.check(-30, y, mfa.Full)
		w.save(0, y, resistant())
		w.grace(0, y, y, 7)
		w.save(3, y, member())
		w.check(3, y, mfa.Full)
		w.save(100, y, resistant())
		w.grace(100, y, y, 107)
		w.grace(101, y, y, 107)
		w.check(107, y, mfa.Restricted)

		w = newPolicyWorld(t, policyTOTP(mfa.SHA1))
		w.armed = policyDay(-31)
		w.save(-30, y, member())
		w.check(-30, y, mfa.Full)
		w.save(0, platform, withdraw)
		w.save(3, platform, mfa.PolicySpec{})
		w.save(100, platform, withdraw)
		w.check(100, y, mfa.Full)
		w.check(106, y, mfa.Full)
		w.afterWithdrawal(107, y)

		// Removing the rule entirely also clears that setter's old date.
		w = newPolicyWorld(t)
		w.save(0, y, member())
		w.resolve(0, y)
		w.save(3, y, mfa.PolicySpec{})
		w.save(100, y, member())
		w.resolve(100, y)
		w.grace(101, y, y, 107)
		w = newPolicyWorld(t, policyTOTP(mfa.SHA1))
		w.save(0, y, member())
		w.save(95, y, legacy())
		w.save(98, y, member())
		w.advance(98)
		if len(w.line.Awards) != 0 {
			t.Fatal("reopened choice retained old award")
		}
		w.save(100, y, legacy())
		w.check(106, y, mfa.Full)
		w.check(107, y, mfa.Restricted)
	})
	t.Run("W154/RejoinDuringHold", func(t *testing.T) {
		w := newPolicyWorld(t, policyTOTP(mfa.SHA512))
		w.save(0, y, member())
		w.save(100, y, pq())
		w.advance(102)
		w.facts.Memberships = nil
		w.advance(102)
		w.member("Y", "member")
		w.check(102, y, mfa.Full)
		w.check(106, y, mfa.Full)
		w.check(107, y, mfa.Restricted)
		w.due(y, 107)
		testGrantBoundary(t, true)
	})
	t.Run("W163/NewOrgDuringHold", func(t *testing.T) {
		w := newPolicyWorld(t, policyTOTP(mfa.SHA1))
		w.save(0, y, member())
		w.save(0, z, member())
		w.check(0, y, mfa.Full)
		w.save(100, platform, withdraw)
		w.advance(102)
		w.facts.Memberships = append(w.facts.Memberships, mfa.Membership{Scope: z, Role: "org:member"})
		w.check(102, y, mfa.Full)
		policyY, info := w.resolve(102, y)
		if !slices.ContainsFunc(policyY.Binding, func(r mfa.Requirement) bool { return r.Scope == y && r.Minimum == mfa.AAL2 }) ||
			slices.ContainsFunc(info.Warnings, func(v mfa.Warning) bool { return v.Scope == y.PolicyKey() }) {
			t.Fatal("Y must meet its binding minimum during the hold, without a new grace period")
		}
		w.grace(102, z, z, 109)
		// The global no-held-factor restriction also applies at day 109.
		// Check the binding at Z independently of that sign-in decision.
		p, _ := w.resolve(109, z)
		if !slices.ContainsFunc(p.Binding, func(r mfa.Requirement) bool { return r.Scope == z && r.Minimum == mfa.AAL2 }) {
			t.Fatal("missing Z requirement after its own grace")
		}
		w.due(z, 109)
		w.afterWithdrawal(109, z)

		// With only local filters there is no global restriction on day 107.
		w = newPolicyWorld(t, policyTOTP(mfa.SHA512))
		w.save(0, y, member())
		w.save(0, z, member())
		w.save(100, y, pq())
		w.save(100, z, pq())
		w.advance(102)
		w.facts.Memberships = append(w.facts.Memberships, mfa.Membership{Scope: z, Role: "org:member"})
		w.check(102, y, mfa.Full)
		w.grace(102, z, z, 109)
		w.check(107, z, mfa.Full)
		w.check(109, z, mfa.Restricted)
		testGrantBoundary(t, false)
	})
	t.Run("W179/HighestFailedMinimum", func(t *testing.T) {
		for _, via := range []string{"demote", "leave", "other"} {
			w := newPolicyWorld(t, policyTOTP(mfa.SHA512))
			w.member("Y", "owner")
			w.save(0, platform, owners())
			if via != "demote" {
				w.facts.Memberships = append(w.facts.Memberships, mfa.Membership{Scope: z, Role: "org:member"})
			}
			if via == "other" {
				w.save(0, z, resistant())
				w.grace(0, z, z, 7)
			}
			w.grace(0, y, platform, 7)
			if via == "leave" {
				w.facts.Memberships = w.facts.Memberships[1:]
			} else {
				w.facts.Memberships[0].Role = "org:member"
			}
			w.resolve(3, mfa.AccountScope())
			if via == "other" {
				w.save(4, z, member())
				w.check(4, z, mfa.Full)
			}
			w.advance(11)
			if via == "leave" {
				w.facts.Memberships = append(w.facts.Memberships, mfa.Membership{Scope: y, Role: "org:owner"})
			} else {
				w.facts.Memberships[0].Role = "org:owner"
			}
			w.check(12, y, mfa.Restricted)
			w.due(platform, 7)

			// Also cover an organization setting its own owner minimum.
			w = newPolicyWorld(t, policyTOTP(mfa.SHA512))
			w.member("Y", "owner")
			w.save(0, y, owners())
			w.save(0, z, owners())
			w.resolve(0, y)
			w.member("Y", "member")
			if via == "leave" {
				w.facts.Memberships = nil
			}
			w.resolve(3, mfa.AccountScope())
			if via == "other" {
				w.save(4, z, mfa.PolicySpec{})
			}
			w.advance(11)
			w.member("Y", "owner")
			w.check(12, y, mfa.Restricted)
			w.due(y, 7)
		}
	})
	t.Run("W181/Dormant", func(t *testing.T) {
		w := newPolicyWorld(t)
		w.armed = time.Time{}
		w.save(0, y, member())
		for _, day := range []int{1, 20} {
			p, g := w.resolve(day, y)
			if len(g.Warnings) != 0 || len(p.Binding) != 0 || len(w.line.Levels) != 0 {
				t.Fatal("dormant policy started a deadline")
			}
		}
	})
	t.Run("W181/ExpiredBeforeArm", func(t *testing.T) {
		for _, first := range []int{20, 37} {
			w := newPolicyWorld(t, policyTOTP(mfa.SHA512))
			w.armed = policyDay(20)
			w.save(-30, y, member())
			w.save(0, y, pq())
			w.grace(first, y, y, first+7)
			w.check(first+7, y, mfa.Restricted)

			w = newPolicyWorld(t, policyTOTP(mfa.SHA1))
			w.armed = policyDay(20)
			w.save(-1, y, member())
			w.save(0, y, legacy())
			w.grace(first, y, y, first+7)
			w.check(first+7, y, mfa.Restricted)
		}
	})
	t.Run("W182/PromoteDuringHold", func(t *testing.T) {
		for _, promote := range []bool{false, true} {
			w := newPolicyWorld(t, policyTOTP(mfa.SHA1), policyCodes())
			w.save(0, y, owners())
			w.check(0, y, mfa.Full)
			w.save(100, platform, withdraw)
			w.advance(102)
			if promote {
				w.member("Y", "owner")
				w.grace(102, y, y, 109)
				w.grace(103, y, y, 109)
			} else {
				w.save(102, y, owners())
				w.check(103, y, mfa.Full)
			}
			w.check(106, y, mfa.Full)
			w.afterWithdrawal(107, y)

			w = newPolicyWorld(t, policyTOTP(mfa.SHA1), policyCodes())
			w.save(0, y, owners())
			p := legacy()
			p.Roles = owners().Roles
			w.save(100, y, p)
			w.advance(102)
			if promote {
				w.member("Y", "owner")
				w.grace(102, y, y, 109)
				w.grace(103, y, y, 109)
			} else {
				w.save(102, y, p)
			}
			w.check(106, y, mfa.Full)
			w.check(107, y, mfa.Restricted)
		}
	})
	t.Run("W183/MethodRemoved", func(t *testing.T) {
		w := newPolicyWorld(t, policyTOTP(mfa.SHA512))
		w.save(0, y, member())
		p := member()
		p.Methods = []mfa.Kind{mfa.KindRecovery}
		w.save(100, y, p)
		w.check(102, y, mfa.Full)
		w.check(107, y, mfa.Restricted)
		w.check(107, mfa.PlatformScope(), mfa.Full)
		w.due(y, 107)
	})
	t.Run("W212/ReSaveDoesNotClear", func(t *testing.T) {
		for _, scope := range []mfa.Scope{y, platform} {
			w := newPolicyWorld(t, policyTOTP(mfa.SHA512))
			w.member("Y", "owner")
			p := owners()
			w.save(0, scope, p)
			w.resolve(0, y)
			w.member("Y", "member")
			w.resolve(3, y)
			w.save(4, scope, p)
			w.advance(4)
			w.member("Y", "owner")
			w.check(12, y, mfa.Restricted)
			w.due(scope, 7)
		}
		w := newPolicyWorld(t)
		w.facts.Admin = true
		w.save(0, platform, member())
		w.resolve(0, y)
		w.save(4, platform, mfa.PolicySpec{})
		w.check(7, platform, mfa.Restricted)
		w.due(platform, 7)
	})
	t.Run("W221/TakeBackBounds", func(t *testing.T) {
		for _, lower := range []bool{true, false} {
			w := newPolicyWorld(t)
			w.save(0, y, owners())
			w.resolve(0, y)
			if lower {
				w.save(2, y, mfa.PolicySpec{})
			} else {
				w.facts.Account.Credentials = append(w.facts.Account.Credentials, policyTOTP(mfa.SHA512))
			}
			w.check(2, y, mfa.Full)
			w.member("Y", "owner")
			w.save(3, y, owners())
			w.resolve(3, y)
			w.grace(8, y, y, 10)
			w.check(10, y, mfa.Restricted)
		}
	})
	t.Run("W250/UnrelatedPreArmRise", func(t *testing.T) {
		w := newPolicyWorld(t, policyTOTP(mfa.SHA512), policyCodes())
		w.armed = policyDay(20)
		w.save(-1, y, member())
		w.save(0, platform, withdraw)
		w.save(21, y, pq())
		w.check(27, y, mfa.Full)
		w.check(28, y, mfa.Restricted)
		w.due(y, 28)

		// Also cover reopening a local algorithm while narrowing transport.
		w = newPolicyWorld(t, policyTOTP(mfa.SHA512))
		w.armed = policyDay(20)
		w.save(-1, y, member())
		w.save(0, y, legacy())
		w.save(21, y, pq())
		w.check(27, y, mfa.Full)
		w.check(28, y, mfa.Restricted)
		w.due(y, 28)
	})
	t.Run("W74/RaiseWithNewMembers", func(t *testing.T) {
		w := newPolicyWorld(t)
		w.member("Z", "member")
		w.save(100, z, member())
		w.resolve(100, z)
		w.save(101, z, policyRequirement("org:member", mfa.PhishingResistant))
		w.grace(101, z, z, 107)
		w.check(106, z, mfa.Full)
		w.check(107, z, mfa.Restricted)
	})
	t.Run("W185/IndependentPlatformRules", func(t *testing.T) {
		w := newPolicyWorld(t, policyTOTP(mfa.SHA512))
		w.facts.Admin = true
		w.save(0, platform, policyRequirement("org:member", mfa.PhishingResistant))
		w.check(0, y, mfa.Full)
		w.grace(1, y, platform, 7)
		w.check(7, y, mfa.Restricted)
		w.check(7, platform, mfa.Full)
		w.facts.Admin = false
		w.check(8, y, mfa.Restricted)
		w.check(8, platform, mfa.Full)
	})
	t.Run("W223/RememberPastDue", func(t *testing.T) {
		w := newPolicyWorld(t)
		w.save(0, y, owners())
		w.resolve(0, y)
		w.member("Y", "owner")
		w.check(9, y, mfa.Restricted)
		w.facts.Account.Credentials = append(w.facts.Account.Credentials, policyTOTP(mfa.SHA512))
		w.check(10, y, mfa.Restricted)
		w.member("Y", "member")
		w.check(11, y, mfa.Full)
		w.member("Y", "owner")
		w.check(20, y, mfa.Restricted)
		w.due(y, 7)
	})
}

// A direct identity writer on a different pod consumes the rise with
// the old membership. No sign-in between the edit and the switch.
func testGrantBoundary(t *testing.T, returning bool) {
	t.Helper()
	a, b, _, u := memoryActPods(t)
	ctx := t.Context()
	enrollChallengeFixture(t, a, u)
	grant := identity.OrgMembership{UserID: u.ID, OrgID: "Y", Role: identity.OrgRoleMember}
	users := b.store.(grantGuard).Store
	if returning {
		checkRecord(t, users.UpsertOrgMembership(ctx, grant))
	}
	scope := mfa.ScopeForOrg("Y")
	a.sessions.(*MemorySessionStore).SetClock(func() time.Time { return policyDay(102) })
	for _, svc := range []*Service{a, b} {
		svc.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return policyDay(0), policyDay(0), true })
	}
	prior := policyRequirement("org:member", mfa.AAL2)
	next := prior
	yes := true
	next.RequirePQTransport = &yes
	checkRecord(t, a.records.acts.runner.Run(ctx, func(tx context.Context) error {
		if err := a.records.store.CommitPolicy(tx, mfa.Revision{Key: scope.PolicyKey(), Scope: scope, Revision: 1, At: policyDay(1), Policy: prior}); err != nil {
			return err
		}
		return a.records.store.CommitPolicy(tx, mfa.Revision{Key: scope.PolicyKey(), Scope: scope, Revision: 2, At: policyDay(100), Policy: next, Before: prior, Fields: []string{"require_pq_transport"}, HoldUntil: policyDay(107)})
	}))
	if returning {
		checkRecord(t, users.DeleteOrgMembership(ctx, u.ID, "Y"))
	}
	checkRecord(t, users.UpsertOrgMembership(ctx, grant))
	line, err := a.records.store.ReadTimeline(ctx, u.ID)
	checkRecord(t, err)
	if line.Through != 2 || (len(line.Awards) > 0) != returning {
		t.Fatal("withdrawal eligibility used the post-change membership")
	}
}
