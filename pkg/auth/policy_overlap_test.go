package auth

import (
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

func TestPolicyOverlaps(t *testing.T) {
	y, p, z := mfa.ScopeForOrg("Y"), mfa.PlatformScope(), mfa.ScopeForOrg("Z")
	member := func() mfa.PolicySpec { return policyRequirement("org:member", mfa.AAL2) }
	legacy := mfa.PolicySpec{TOTPAlgorithms: []string{mfa.SHA512}}
	t.Run("W62/RemoveLocalMinimum", func(t *testing.T) {
		for _, inherited := range []bool{false, true} {
			w := newPolicyWorld(t, policyTOTP(mfa.SHA1))
			w.save(0, p, member())
			own := member()
			own.TOTPAlgorithms = legacy.TOTPAlgorithms
			if inherited {
				own.Roles["org:member"] = mfa.RoleRule{Minimum: mfa.AAL2}
			}
			w.save(1, y, own)
			w.resolve(1, y)
			w.check(10, y, mfa.Restricted)
			w.save(11, y, legacy)
			w.check(11, y, mfa.Full)
			if !w.snap.Current[y.PolicyKey()].Relaxation {
				t.Fatal("independent requirement dropped under the same display minimum")
			}
		}
	})
	t.Run("W97/SeparateAccountProofs", func(t *testing.T) {
		a, b := policyTOTP(mfa.SHA1), policyTOTP(mfa.SHA512)
		b.ID = "newer"
		w := newPolicyWorld(t, a, b)
		w.facts.Memberships = append(w.facts.Memberships, mfa.Membership{Scope: z, Role: "org:member"})
		py, pz := member(), member()
		py.TOTPAlgorithms = []string{a.Algorithm}
		pz.TOTPAlgorithms = []string{b.Algorithm}
		w.save(0, y, py)
		w.save(0, z, pz)
		account := mfa.AccountScope()
		w.check(0, account, mfa.Full)
		yes := true
		w.save(1, p, mfa.PolicySpec{RequirePQTransport: &yes})
		w.check(2, y, mfa.Full)
		if w.opening(2, z, 0, 2).Outcome != mfa.Full || w.opening(2, account, 0, 1, 2).Outcome != mfa.Full {
			t.Fatal("different held proofs must satisfy separate setters")
		}
		for _, factor := range []int{1, 2} {
			if w.opening(2, account, 0, factor).Outcome == mfa.Full {
				t.Fatal("one proof inherited another setter's hold")
			}
		}
	})
	t.Run("W163/NoTransfer", func(t *testing.T) {
		w := newPolicyWorld(t, policyTOTP(mfa.SHA1))
		w.save(0, y, member())
		w.save(0, z, member())
		w.save(1, p, legacy)
		w.check(2, mfa.AccountScope(), mfa.Full)
		zero := int64(0)
		w.save(2, p, mfa.PolicySpec{GraceSeconds: &zero, TOTPAlgorithms: legacy.TOTPAlgorithms})
		w.facts.Memberships = append(w.facts.Memberships, mfa.Membership{Scope: z, Role: "org:member"})
		w.check(2, y, mfa.Full)
		w.check(2, mfa.AccountScope(), mfa.Restricted)
	})
	t.Run("W97/TransportPerAlgorithm", func(t *testing.T) {
		w := newPolicyWorld(t)
		w.facts.Memberships = append(w.facts.Memberships, mfa.Membership{Scope: z, Role: "org:member"})
		a, b := member(), member()
		yes := true
		a.TOTPAlgorithms = []string{mfa.SHA1}
		b.TOTPAlgorithms = []string{mfa.SHA512}
		b.RequirePQTransport = &yes
		w.save(0, y, a)
		w.save(0, z, b)
		pol, g := w.resolve(1, mfa.AccountScope())
		if len(g.AllowedTOTP) != 2 || g.RequirePQTransport || !slices.Equal(g.TOTPRequiresPQ, []string{mfa.SHA512}) || pol.TOTPAllowed(mfa.SHA512, mfa.TransportClassical) || !pol.TOTPAllowed(mfa.SHA1, mfa.TransportClassical) {
			t.Fatal("transport hint must describe each allowed tuple")
		}
	})
	t.Run("W163/AccountHold", func(t *testing.T) {
		w := newPolicyWorld(t, policyTOTP(mfa.SHA1))
		w.save(0, y, member())
		w.save(0, z, member())
		w.save(1, p, legacy)
		w.check(2, y, mfa.Full)
		w.check(2, mfa.AccountScope(), mfa.Full)
		w.facts.Memberships = append(w.facts.Memberships, mfa.Membership{Scope: z, Role: "org:member"})
		w.warn(2, z, z, 9)
		w.check(2, mfa.AccountScope(), mfa.Full)
		if w.opening(9, mfa.AccountScope(), 0).Outcome != mfa.Restricted {
			t.Fatal("expired factor opened the account")
		}
	})
	t.Run("W182/OverlappingFilters", func(t *testing.T) {
		for _, at := range []int{1, 3} {
			w := newPolicyWorld(t, policyTOTP(mfa.SHA1), policyCodes())
			w.save(0, y, member())
			w.save(1, p, legacy)
			own := member()
			own.TOTPAlgorithms = legacy.TOTPAlgorithms
			w.save(at, y, own)
			w.check(4, y, mfa.Full)
			if w.opening(8, y, 0, 2).Outcome != mfa.Restricted {
				t.Fatal("second withdrawal extended the first hold")
			}
			w.due(y, 8)
		}
	})
	t.Run("W181/ZeroHoldAfterArm", func(t *testing.T) {
		w := newPolicyWorld(t, policyTOTP(mfa.SHA1))
		w.save(0, y, member())
		zero := int64(0)
		w.save(1, p, mfa.PolicySpec{GraceSeconds: &zero})
		own := member()
		own.TOTPAlgorithms = legacy.TOTPAlgorithms
		w.save(2, y, own)
		w.save(3, p, mfa.PolicySpec{})
		w.check(5, y, mfa.Restricted)
		w.due(y, 2)
	})
	t.Run("W133/HoldDisplay", func(t *testing.T) {
		a, _, actor, _ := memoryActPods(t)
		edit := func(rev int64, policy mfa.PolicySpec) mfa.PolicyView {
			v, err := a.PutMFAPolicy(policyRequest(t, a, actor), actor, p, mfa.PolicyChange{Revision: rev, Policy: &policy})
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
		one := edit(0, mfa.PolicySpec{TOTPAlgorithms: legacy.TOTPAlgorithms, Methods: []mfa.Kind{mfa.KindTOTP}})
		if len(one.Holds) != 1 || len(one.Holds[0].Fields) != 2 {
			t.Fatal("missing rise")
		}
		two := edit(1, legacy)
		if len(two.Holds) != 1 || !slices.Equal(two.Holds[0].Fields, []string{"totp_algorithms"}) || !two.Holds[0].Until.Equal(one.Holds[0].Until) {
			t.Fatal("reopened method still listed or date moved")
		}
		if len(edit(2, mfa.PolicySpec{}).Holds) != 0 {
			t.Fatal("reopened algorithm still listed")
		}
	})
}
