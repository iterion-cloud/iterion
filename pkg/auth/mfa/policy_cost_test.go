package mfa

import (
	"fmt"
	"testing"
	"time"
)

// linkWorld is an account at org Y, which requires aal2 of its members:
// the password, links SSO links and totps TOTPs, all trusted at every
// level.
func linkWorld(links, totps int) (Snapshot, Facts, time.Time) {
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	y := ScopeForOrg("Y")
	snap := Snapshot{Current: map[string]Revision{
		"platform":    {Key: "platform", Scope: PlatformScope()},
		y.PolicyKey(): {Key: y.PolicyKey(), Scope: y, Policy: PolicySpec{Roles: memberRule("org:member")}},
	}}
	creds := []Credential{{ID: "password", Version: 1, Method: KindPassword, Level: AAL1, Anchors: Anchors{}}}
	for j := range links {
		creds = append(creds, Credential{ID: fmt.Sprintf("link-%04d", j), Version: 1, Method: KindLink, Level: AAL1, Provider: "github", Anchors: Anchors{}})
	}
	for j := range totps {
		creds = append(creds, Credential{ID: fmt.Sprintf("T%d", j), Version: 1, Method: KindTOTP, Level: AAL2, Class: Symmetric, Algorithm: SHA512, Transport: TransportPQ, Anchors: Anchors{}})
	}
	return snap, Facts{Account: Account{Credentials: creds}, Memberships: []Membership{{y, "org:member"}}}, now
}

// resolutionVisits counts the credentials and holds the replay and the
// resolution of linkWorld visit, and each call of the held predicate, which
// eachPair's second credentials ask wherever a walk asks it; rise first has org Y require the
// post-quantum transport, which the TOTPs lack, an hour before now, so the
// replay awards them holds.
func resolutionVisits(t *testing.T, links, totps int, rise bool) int {
	t.Helper()
	snap, f, now := linkWorld(links, totps)
	if rise {
		y := ScopeForOrg("Y")
		before := snap.Current[y.PolicyKey()]
		raised := before
		raised.Policy.RequirePQTransport = ptr(true)
		raised.Revision, raised.At, raised.HoldUntil = 1, now.Add(-time.Hour), now.Add(48*time.Hour)
		raised.Before, raised.Fields = before.Policy, []string{"require_pq_transport"}
		snap.Current[y.PolicyKey()], snap.Changes = raised, []Revision{raised}
		for i := range f.Account.Credentials {
			if f.Account.Credentials[i].Method == KindTOTP {
				f.Account.Credentials[i].Transport = TransportClassical
			}
		}
	}
	visits := 0
	visitHook = func(n int) { visits += n }
	defer func() { visitHook = nil }()
	var line Timeline
	start := now.Add(-30 * 24 * time.Hour)
	snap.Replay(&line, f, now, start.Add(-time.Hour))
	p, _ := snap.ResolveFor(&line, f, ScopeForOrg("Y"), "", now, start.Add(-time.Hour))
	if totps > 0 && len(p.Binding) == 0 {
		t.Fatalf("fixture: the account holding TOTPs owes no requirement")
	}
	if rise && len(line.Awards) == 0 {
		t.Fatalf("fixture: the rise awarded no hold")
	}
	return visits
}

// Policy resolution walks an account in work linear in its SSO links: with
// the second factors fixed, doubling the links at most doubles (within
// linearSlack) what the replay and the resolution visit, with no second
// factor, with three TOTPs, and with a rise that awards them holds.
// Pairing every primary with every credential quadruples it.
func TestPolicyResolutionWorkIsLinearInLinks(t *testing.T) {
	const linearSlack = 2.2
	for _, tc := range []struct {
		totps int
		rise  bool
	}{{0, false}, {3, false}, {3, true}} {
		small, large := resolutionVisits(t, 150, tc.totps, tc.rise), resolutionVisits(t, 300, tc.totps, tc.rise)
		t.Logf("totps=%d rise=%t: %d visits at 150 links, %d at 300", tc.totps, tc.rise, small, large)
		if float64(large) > linearSlack*float64(small) {
			t.Fatalf("totps=%d rise=%t: doubling the links took the visits from %d to %d, beyond %.1f times", tc.totps, tc.rise, small, large, linearSlack)
		}
	}
}
