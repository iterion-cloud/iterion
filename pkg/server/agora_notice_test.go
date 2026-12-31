package server

import (
	"net/http"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)

// A policy that will refuse a device is announced to its owner, who may meet
// it first with a session. A server with Agora off serves no device and
// announces none.
func TestAgoraDeviceDeadlineIsAnnouncedMemoryAndMongo(t *testing.T) {
	visit := func(f *agoraFixture) {
		f.Helper()
		if w := f.call(f.member.AccessToken, "GET", "/api/orgs/"+f.org, ""); w.Code != http.StatusOK {
			f.Fatalf("the member reads the organisation: %d %s", w.Code, w.Body)
		}
	}
	newAgoraBackends(t).each(t, func(t *testing.T, f *agoraFixture) {
		if !f.records {
			t.Skip("no policy without second-factor records")
		}
		device := f.grant()
		f.s.authSvc.SetStepUpObserver(func() (time.Time, time.Time, bool) { return time.Time{}, time.Time{}, true })
		w := f.call(f.admin.AccessToken, "PUT", "/api/orgs/"+f.org+"/mfa/policy", policyBody(0, `{"roles":{"org:member":{"required":true,"minimum":"aal2"}}}`))
		if w.Code != http.StatusOK {
			t.Fatalf("the policy: %d %s", w.Code, w.Body)
		}
		announced := func() bool {
			t.Helper()
			row, err := f.factors.ReadTimeline(t.Context(), f.member.User.ID)
			agoraCheck(t, err)
			for _, n := range row.Warnings {
				if n.Scope == mfa.ScopeForOrg(f.org).PolicyKey() && !n.Sent {
					return true
				}
			}
			return false
		}

		f.s.cfg.AgoraEnabled = false
		visit(f)
		if announced() {
			t.Fatal("a server with Agora off announced a device's deadline")
		}
		f.s.cfg.AgoraEnabled = true
		lifetime := f.s.cfg.AgoraTokenMaxTTL
		f.s.cfg.AgoraTokenMaxTTL = 24 * time.Hour
		visit(f)
		if announced() {
			t.Fatal("a device that expires before the deadline is announced for it")
		}
		f.s.cfg.AgoraTokenMaxTTL = lifetime
		visit(f)
		if !announced() {
			t.Fatal("a session of the account did not announce its device's deadline")
		}
		f.alive(device.Token)
	})
}

// A personal token that ends before the deadline has a date of its own: the
// policy's is not announced for it.
func TestTokenThatExpiresFirstIsNotAnnounced(t *testing.T) {
	var factors *mfa.MemoryStore
	policyScenarioOn(t, "memory", true, "", func(m *mfa.MemoryStore) mfa.Store { factors = m; return m }, func(f *policyFixture) {
		warned := func() int {
			f.Helper()
			row, err := factors.ReadTimeline(f.Context(), f.member.User.ID)
			agoraCheck(f.T, err)
			return len(row.Warnings)
		}
		w := f.do(f.a, f.member.AccessToken, http.MethodPost, "/api/me/tokens", `{"name":"short","team_id":"tx","expires_in_days":1}`, http.StatusCreated)
		short := policyResult[patCreatedView](f.T, w)
		f.put(policyX, `{"roles":{"team:member":{"required":true,"minimum":"aal2"}}}`)
		f.arm()
		f.access(short.Token, "/api/me/api-keys", http.StatusOK)
		if n := warned(); n != 0 {
			f.Fatalf("%d notices for a token that expires first", n)
		}
		long := f.mint(f.member.AccessToken, "tx")
		f.access(long.Token, "/api/me/api-keys", http.StatusOK)
		if n := warned(); n != 1 {
			f.Fatalf("%d notices for a token that reaches the deadline, want 1", n)
		}
	})
}
