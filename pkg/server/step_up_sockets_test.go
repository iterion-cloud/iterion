package server

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/wsticket"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/pat"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The peers stay idle across replacement so no client message can explain
// the two closures. A ticket minted earlier cannot reopen either stream.
func TestStepUpSockets(t *testing.T) {
	t.Setenv("ITERION_RUN_WS_STANDING_TICK", "40ms")
	f := &policyFixture{T: t, users: identity.NewMemoryStore(), known: true}
	f.a, f.b, _, _ = platformTestPods(t, "", pat.NewMemoryStore(), platformTestConfig{users: f.users, evidence: &f.evidence})
	t.Cleanup(f.a.hub.Stop)
	t.Cleanup(f.b.hub.Stop)
	f.a.wsTickets = wsticket.NewMemoryStore(time.Minute)
	var err error
	f.admin, err = f.b.authSvc.Login(t.Context(), fixtureEmail, fixturePassword, "ua", "ip")
	if err != nil {
		t.Fatal("failed to sign in administrator")
	}
	f.member, err = f.a.authSvc.Register(t.Context(), policyMemberEmail, fixturePassword, "Member", "", "ua", "ip")
	if err != nil {
		t.Fatal("failed to register member")
	}
	seedOrg(t, f.a, "org-1", "org-one")
	seedTeamInOrg(t, f.a, "tenant-A", "org-1")
	seedTeamGrant(t, f.a, f.member.User.ID, "tenant-A", identity.RoleMember)
	seedOrgRow(t, f.a, f.member.User.ID, "org-1", identity.OrgRoleMember)
	for _, s := range []*Server{f.a, f.b} {
		f.armRecords(s)
		s.authSvc.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return f.claim, f.armed, true })
		s.authSvc.SetStepUpObserver(func() (time.Time, time.Time, bool) { return f.claim, f.armed, true })
	}
	f.selectTeam("tenant-A")
	f.put(policyPlatform, `{"floor_seconds":1,"categories":{"account_security":{"max_age_seconds":1}}}`)
	f.arm()
	login := f.signIn("tenant-A", "", "", false)
	runs, guard := newRunScopeServer(t)
	f.a.runs = runs.runs
	if err := guard.UpdateRunStatus(store.WithTenant(t.Context(), "tenant-A"), "run-1", store.RunStatusPausedWaitingHuman, ""); err != nil {
		t.Fatal("cannot park run")
	}
	ts := fullStack(t, f.a)
	mint := func(access string) string {
		t.Helper()
		ticket := policyResult[struct {
			Ticket string `json:"ticket"`
		}](t, f.do(f.a, access, "POST", "/api/ws/ticket", "", 200))
		if ticket.Ticket == "" {
			t.Fatal("missing ticket")
		}
		return ticket.Ticket
	}
	dial := func(path, ticket string, want int) *websocket.Conn {
		t.Helper()
		addr := "ws" + strings.TrimPrefix(ts.URL, "http") + path + "?ticket=" + url.QueryEscape(ticket)
		c, r, err := websocket.DefaultDialer.Dial(addr, nil)
		if c != nil {
			t.Cleanup(func() { _ = c.Close() })
		}
		if r == nil {
			t.Fatal("socket did not receive an HTTP response")
		}
		defer r.Body.Close()
		if r.StatusCode != want || (err == nil) != (want == http.StatusSwitchingProtocols) {
			t.Fatalf("socket status %d, want %d", r.StatusCode, want)
		}
		return c
	}
	type stream struct {
		path, held string
		old        *websocket.Conn
		closed     <-chan error
	}
	paths := []stream{{path: "/api/ws"}, {path: "/api/ws/runs/run-1"}}
	for i := range paths {
		paths[i].held = mint(login.AccessToken)
		paths[i].old = dial(paths[i].path, mint(login.AccessToken), http.StatusSwitchingProtocols)
	}
	// Real HTTP upgrades need the wall clock. Wait past the configured age
	// and several standing ticks while both credentials are still live.
	time.Sleep(1100 * time.Millisecond)
	for i := range paths {
		paths[i].closed = watchStepSocket(t, paths[i].old)
	}
	w := f.do(f.b, login.AccessToken, "POST", stepUpBegin, "", 403)
	step := policyResult[stepUpResponse](t, w)
	if step.Challenge == nil || step.MaximumAgeSeconds != 1 {
		t.Fatal("missing step-up")
	}
	reply := policyResult[AuthSessionResponse](t, f.do(f.b, login.AccessToken, "POST", stepUpVerify, stepBody(t, *step.Challenge, mfa.KindPassword, fixturePassword), 200))
	if reply.User.ID != f.member.User.ID || reply.SessionLineage == "" || reply.Restricted {
		t.Fatal("lost the proving member")
	}
	for _, p := range paths {
		select {
		case err := <-p.closed:
			var frame *websocket.CloseError
			if !errors.As(err, &frame) || frame.Code != websocket.ClosePolicyViolation || !strings.HasPrefix(frame.Text, wsCloseCredentialRefused) {
				t.Fatal("old connection did not close for the retired credential")
			}
		case <-time.After(4 * time.Second):
			t.Fatal("old socket still open after replacement")
		}
		dial(p.path, p.held, http.StatusUnauthorized)
		next := dial(p.path, mint(reply.AccessToken), http.StatusSwitchingProtocols)
		watchStepSocket(t, next)
	}
}

// A pong establishes that this socket was alive. The same reader can
// then observe a server-initiated close without sending another message.
func watchStepSocket(t *testing.T, c *websocket.Conn) <-chan error {
	t.Helper()
	pong, closed := make(chan struct{}, 1), make(chan error, 1)
	c.SetPongHandler(func(string) error {
		select {
		case pong <- struct{}{}:
		default:
		}
		return nil
	})
	go func() {
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				closed <- err
				return
			}
		}
	}()
	if c.WriteControl(websocket.PingMessage, nil, time.Now().Add(4*time.Second)) != nil {
		t.Fatal("could not write ping")
	}
	select {
	case <-pong:
	case <-closed:
		t.Fatal("connection already closed")
	case <-time.After(4 * time.Second):
		t.Fatal("missing server pong")
	}
	return closed
}
