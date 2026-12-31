package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/agora"
	"github.com/iterion-cloud/iterion/pkg/agora/devicetoken"
	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/pat"
)

// agoraTable is what the server mounts for a device token: its routes under
// agoraPrefix.
func agoraTable(t *testing.T, s *Server) []RouteInfo {
	t.Helper()
	var table []RouteInfo
	for _, r := range s.mux.MountedRoutes() {
		if strings.HasPrefix(r.Pattern, agoraPrefix) {
			table = append(table, r)
		}
	}
	if len(table) == 0 {
		t.Fatal("no Agora route is mounted")
	}
	return table
}

// A device token opens every route of the Agora table, and no other route the
// server mounts: the walk reads the real inventory, public routes included.
func TestDeviceTokenOpensTheAgoraTableAndNothingElse(t *testing.T) {
	f := newAgoraFixture(t, agoraMemory(false))
	token := f.grant().Token

	table := map[RouteInfo]bool{}
	for _, r := range agoraTable(t, f.s) {
		table[r] = true
		// Past the door, the relay judges the request, which names nothing.
		w := f.call(token, r.Method, probePath(r.Pattern), "")
		switch code := agora.Code(agoraErrorCode(w)); {
		case w.Code < 300, code == agora.CodeMalformed, code == agora.CodeUnknownLog:
		default:
			t.Errorf("%s refuses a live device token: %d %s", routeInfoString(r), w.Code, w.Body)
		}
	}

	refused := 0
	for _, r := range f.s.mux.MountedRoutes() {
		if table[r] {
			continue
		}
		methods := []string{r.Method}
		if r.Method == "" {
			methods = []string{"GET", "POST"}
		}
		for _, method := range methods {
			w := f.call(token, method, probePath(r.Pattern), "")
			if method == http.MethodOptions {
				// A preflight carries no credential and reaches the
				// responder alone.
				if plain := f.call("", method, probePath(r.Pattern), ""); w.Code != plain.Code || w.Body.String() != plain.Body.String() {
					t.Errorf("%s answers a device token %d, and nobody %d", routeInfoString(r), w.Code, plain.Code)
				}
				continue
			}
			refused++
			if w.Code != http.StatusUnauthorized || agoraErrorCode(w) != agoraTokenRefused {
				t.Errorf("%s %s answers a device token %d %q, want 401 %q", method, r.Pattern, w.Code, agoraErrorCode(w), agoraTokenRefused)
			}
		}
	}
	if refused < restAnnexPairFloor {
		t.Fatalf("the walk judged %d routes, floor %d", refused, restAnnexPairFloor)
	}
	t.Logf("a live device token is refused on %d other routes", refused)

	// The gateway mux answers run tokens on a listener of its own, past the
	// middleware.
	gateway := f.s.hostMCPMux(f.s.runs.RunStore())
	routes := gateway.MountedRoutes()
	if len(routes) == 0 {
		t.Fatal("the gateway mux mounts nothing")
	}
	for _, r := range routes {
		method := r.Method
		if method == "" {
			method = "POST"
		}
		req := httptest.NewRequest(method, probePath(r.Pattern), strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized && w.Code != http.StatusMethodNotAllowed {
			t.Errorf("the gateway's %s answers a device token %d", routeInfoString(r), w.Code)
		}
	}
}

// requireAuth refuses the kind by itself, whatever stands in front of it, and
// before it reads anything: the refusal of a live token and of a made-up one
// are the same, and neither reaches a store.
func TestRequireAuthRefusesADeviceTokenByName(t *testing.T) {
	f := newAgoraFixture(t, agoraMemory(false))
	token := f.grant().Token
	broken := errors.New("a store was read")
	f.devices.fail.Store(&broken)
	f.users.fail.Store(&broken)
	reached := false
	h := f.s.requireAuth(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	var bodies []string
	for _, bearer := range []string{token, "iag_made-up"} {
		r := httptest.NewRequest("GET", "/api/teams/some-slug/members", nil)
		r.Header.Set("Authorization", "Bearer "+bearer)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		f.want(w, http.StatusUnauthorized, agoraTokenRefused)
		bodies = append(bodies, w.Body.String())
	}
	if reached || bodies[0] != bodies[1] {
		t.Fatalf("reached the handler: %v; answers %q", reached, bodies)
	}
}

// Agora's routes accept a device token from the Authorization header alone.
func TestAgoraRoutesRefuseEveryOtherCredential(t *testing.T) {
	f := newAgoraFixture(t, agoraMemory(false))
	device := f.grant().Token
	pending := f.approve("")
	personal := agoraDecode[patCreatedView](t, f.call(f.member.AccessToken, "POST", "/api/me/tokens", `{"name":"fixture"}`), http.StatusCreated).Token
	if w := f.call(personal, "GET", "/api/me/tokens", ""); w.Code != http.StatusOK {
		t.Fatalf("the personal token does not work anywhere: %d %s", w.Code, w.Body)
	}
	ticket := agoraDecode[struct {
		Ticket string `json:"ticket"`
	}](t, f.call(f.member.AccessToken, "POST", "/api/ws/ticket", ""), http.StatusOK).Ticket
	header := func(value string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("Authorization", value) }
	}
	query := func(name, value string) func(*http.Request) {
		return func(r *http.Request) {
			q := r.URL.Query()
			q.Set(name, value)
			r.URL.RawQuery = q.Encode()
		}
	}
	cookie := func(value string) func(*http.Request) {
		return func(r *http.Request) {
			for _, name := range []string{authCookieName, hostCookiePrefix + authCookieName} {
				r.AddCookie(&http.Cookie{Name: name, Value: value})
			}
		}
	}
	for name, edit := range map[string]func(*http.Request){
		"nothing":                      func(*http.Request) {},
		"a session":                    header("Bearer " + f.member.AccessToken),
		"a super-admin's session":      header("Bearer " + f.admin.AccessToken),
		"a session cookie":             cookie(f.member.AccessToken),
		"a personal token":             header("Bearer " + personal),
		"a refresh token":              header("Bearer " + f.member.RefreshToken),
		"a WebSocket ticket":           query("ticket", ticket),
		"a WebSocket ticket as bearer": header("Bearer " + ticket),
		"an approval code":             header("Bearer " + pending.code),
		"a made-up device token":       header("Bearer iag_" + strings.Repeat("a", 43)),
		"the prefix alone":             header("Bearer iag_"),
		"a device token in the query":  query("t", device),
		"a device token in a cookie":   cookie(device),
		"a device token, basic":        header("Basic " + device),
		"a device token, no scheme":    header(device),
	} {
		for _, route := range agoraTable(t, f.s) {
			method, pattern := route.Method, route.Pattern
			f.want(f.call("", method, probePath(pattern), "", edit), http.StatusUnauthorized, agoraTokenRefused)
			// The route carries the wrapper itself, whatever stands in front.
			r := httptest.NewRequest(method, probePath(pattern), nil)
			edit(r)
			w := httptest.NewRecorder()
			f.s.mux.ServeHTTP(w, r)
			if w.Code != http.StatusUnauthorized || agoraErrorCode(w) != agoraTokenRefused {
				t.Errorf("%s: the route %s itself answers %d %q", name, routeInfoString(route), w.Code, agoraErrorCode(w))
			}
		}
		// A path of the prefix that no route serves is behind the same door.
		for _, path := range []string{"/api/agora", "/api/agora/", "/api/agora/nothing"} {
			f.want(f.call("", "GET", path, "", edit), http.StatusUnauthorized, agoraTokenRefused)
		}
	}
	f.alive(device)
}

func TestAgoraVersionsAnswersTheContract(t *testing.T) {
	f := newAgoraFixture(t, agoraMemory(false))
	w := f.call(f.grant().Token, "GET", agoraVersions, "")
	if got := strings.TrimSpace(w.Body.String()); got != `{"relay":["agora.relay/0"]}` {
		t.Fatalf("answered %s", got)
	}
}

// Off, the server has none of the routes: not the relay's, not the approval's.
func TestAgoraIsOffByDefault(t *testing.T) {
	f := newAgoraFixture(t, agoraMemory(false), func(c *Config) { c.AgoraEnabled = false })
	for _, r := range f.s.mux.MountedRoutes() {
		if strings.Contains(r.Pattern, "agora") {
			t.Errorf("%s is mounted", routeInfoString(r))
		}
	}
	for _, c := range [][2]string{{"GET", agoraVersions}, {"GET", agoraDevicesPath}, {"POST", agoraDevicesPath}, {"POST", agoraExchange}} {
		if w := f.call(f.member.AccessToken, c[0], c[1], ""); w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s answers %d", c[0], c[1], w.Code)
		}
	}
	info := func(f *agoraFixture) bool {
		return agoraDecode[struct {
			On bool `json:"agora_enabled"`
		}](t, f.call("", "GET", "/api/server/info", ""), http.StatusOK).On
	}
	if info(f) || !info(newAgoraFixture(t, agoraMemory(false))) {
		t.Fatal("the server's info does not say whether Agora is on")
	}
}

// An organisation where Agora is off gives no code, no token, and refuses the
// tokens it gave; they work again once it is back on.
func TestAgoraOffForAnOrganisation(t *testing.T) {
	f := newAgoraFixture(t, agoraMemory(true))
	device, pending := f.grant(), f.approve("")
	set := func(on bool) {
		t.Helper()
		if w := f.call(f.admin.AccessToken, "PATCH", "/api/orgs/"+f.org+"/settings", fmt.Sprintf(`{"agora_enabled":%v}`, on)); w.Code != http.StatusOK {
			t.Fatalf("the organisation's setting: %d %s", w.Code, w.Body)
		}
	}
	set(false)
	f.want(f.call(device.Token, "GET", agoraVersions, ""), http.StatusForbidden, agoraNotEnabled)
	f.want(f.redeem(pending), http.StatusForbidden, agoraNotEnabled)
	_, challenge := agoraPair()
	f.want(f.call(f.member.AccessToken, "POST", agoraDevicesPath, f.approval(challenge, "")), http.StatusForbidden, agoraNotEnabled)
	list := agoraDecode[agoraDevicesView](t, f.call(f.member.AccessToken, "GET", agoraDevicesPath, ""), http.StatusOK)
	if len(list.Organizations) != 0 || len(list.Devices) != 1 || list.Devices[0].Active {
		t.Fatalf("the owner's page reads %+v", list)
	}
	set(true)
	f.alive(device.Token)

	org, err := f.s.authStore().GetOrg(t.Context(), f.org)
	agoraCheck(t, err)
	org.Status = identity.TeamStatusSuspended
	agoraCheck(t, f.s.authStore().UpdateOrg(t.Context(), org))
	f.want(f.call(device.Token, "GET", agoraVersions, ""), http.StatusForbidden, agoraNotEnabled)

	// The setting is the organisation's administrators'.
	if w := f.call(f.member.AccessToken, "PATCH", "/api/orgs/"+f.org+"/settings", `{"agora_enabled":true}`); w.Code != http.StatusForbidden {
		t.Fatalf("a member changes the setting: %d", w.Code)
	}
}

// What ends the account's access ends its devices, over both stores, with
// MFA records and without — and an event that is undone brings none back.
func TestAgoraDeviceEndsWithItsAccessMemoryAndMongo(t *testing.T) {
	backends := newAgoraBackends(t)
	admin := func(method, path, body string) func(*agoraFixture) *httptest.ResponseRecorder {
		return func(f *agoraFixture) *httptest.ResponseRecorder {
			return f.call(f.admin.AccessToken, method, strings.NewReplacer("{id}", f.member.User.ID, "{org}", f.org).Replace(path), body)
		}
	}
	rejoin := func(f *agoraFixture) { seedOrgRow(f.T, f.s, f.member.User.ID, f.org, identity.OrgRoleMember) }
	for _, event := range []struct {
		name string
		// records keeps the event to the mode that has it.
		records bool
		run     func(*agoraFixture) *httptest.ResponseRecorder
		undo    func(*agoraFixture)
		erased  bool
	}{
		{name: "sign out everywhere", run: func(f *agoraFixture) *httptest.ResponseRecorder {
			return f.call(f.member.AccessToken, "POST", "/api/me/sessions/revoke-all", "")
		}},
		{name: "account disabled", run: admin("PATCH", "/api/admin/users/{id}", `{"status":"disabled"}`), undo: func(f *agoraFixture) {
			if w := admin("PATCH", "/api/admin/users/{id}", `{"status":"active"}`)(f); w.Code != http.StatusOK {
				f.Fatalf("enable the account again: %d %s", w.Code, w.Body)
			}
		}},
		{name: "sessions ended by an administrator", records: true, run: admin("POST", "/api/admin/users/{id}/sessions/revoke-all", "")},
		{name: "account erased", run: admin("POST", "/api/admin/users/{id}/erase", ""), erased: true},
		{name: "removed from the organisation", run: admin("DELETE", "/api/orgs/{org}/members/{id}", ""), undo: rejoin},
		{name: "membership deleted", run: func(f *agoraFixture) *httptest.ResponseRecorder {
			agoraCheck(f.T, f.s.authStore().DeleteOrgMembership(f.Context(), f.member.User.ID, f.org))
			return httptest.NewRecorder()
		}, undo: rejoin},
	} {
		t.Run(event.name, func(t *testing.T) {
			backends.each(t, func(t *testing.T, f *agoraFixture) {
				if event.records && !f.records {
					t.Skip("the act exists with records only")
				}
				device, pending := f.grant(), f.approve("")
				if w := event.run(f); w.Code >= 300 {
					t.Fatalf("the event answers %d: %s", w.Code, w.Body)
				}
				f.dead(device.Token)
				f.want(f.redeem(pending), http.StatusUnauthorized, "agora_code_refused")
				if row, ok := f.row(device.Device); ok == event.erased || ok && row.RevokedAt == nil {
					t.Fatalf("the row afterwards: present %v, %+v", ok, row)
				}
				if event.undo != nil {
					event.undo(f)
					f.dead(device.Token)
				}
			})
		})
	}
}

// A server that dies between the end of a membership and the revocation of its
// devices leaves their rows as they were. They do not work again when the
// account comes back, until their owner approves them again.
func TestAgoraDeviceEndsWithItsMembershipMemoryAndMongo(t *testing.T) {
	newAgoraBackends(t).each(t, func(t *testing.T, f *agoraFixture) {
		device, pending := f.grant(), f.approve("")
		agoraCheck(t, f.users.DeleteOrgMembership(t.Context(), f.member.User.ID, f.org))
		f.dead(device.Token)
		seedOrgRow(t, f.s, f.member.User.ID, f.org, identity.OrgRoleMember)
		if row, ok := f.row(device.Device); !ok || row.RevokedAt != nil {
			t.Fatalf("something ended the device: present %v, %+v", ok, row)
		}
		f.dead(device.Token)
		f.want(f.redeem(pending), http.StatusUnauthorized, "agora_code_refused")
		f.alive(agoraDecode[agoraExchangeView](t, f.redeem(f.approve(device.Device)), http.StatusCreated).Token)
	})
}

// Whatever refuses the personal tokens of an account refuses its devices, for
// as long: each path is driven with one of each, and the device never works
// where the other does not.
func TestAgoraDeviceEndsWithPersonalTokensMemoryAndMongo(t *testing.T) {
	backends := newAgoraBackends(t)
	admin := func(method, path, body string) func(*agoraFixture) {
		return func(f *agoraFixture) {
			if w := f.call(f.admin.AccessToken, method, strings.ReplaceAll(path, "{id}", f.member.User.ID), body); w.Code >= 300 {
				f.Fatalf("the event answers %d: %s", w.Code, w.Body)
			}
		}
	}
	for name, end := range map[string]func(*agoraFixture){
		"password reset by an administrator": admin("POST", "/api/admin/users/{id}/reset-password", ""),
		"platform role given":                admin("PATCH", "/api/admin/users/{id}", `{"is_super_admin":true}`),
		"password changed": func(f *agoraFixture) {
			w := f.call(f.member.AccessToken, "POST", "/api/me/password", fmt.Sprintf(`{"current_password":%q,"new_password":"another-long-password-1"}`, fixturePassword))
			if w.Code >= 300 {
				f.Fatalf("the event answers %d: %s", w.Code, w.Body)
			}
		},
		"account reconciled at boot": func(f *agoraFixture) {
			if f.records {
				f.Skip("the ledger's own path, driven by pkg/auth")
			}
			_, err := f.s.authSvc.GrantUnderRevocation(f.Context(), f.member.User.ID, f.s.pats, func(context.Context) error { return nil })
			agoraCheck(f.T, err)
		},
		"second factor enrolled": func(f *agoraFixture) {
			if !f.records {
				f.Skip("factors exist with records only")
			}
			p := &policyFixture{T: f.T, a: f.s, b: f.s}
			p.enrollAccount(f.member, false)
		},
	} {
		t.Run(name, func(t *testing.T) {
			backends.each(t, func(t *testing.T, f *agoraFixture) {
				device := f.grant()
				personal := agoraDecode[patCreatedView](t, f.call(f.member.AccessToken, "POST", "/api/me/tokens", `{"name":"fixture"}`), http.StatusCreated).Token
				works := func() bool { return f.call(personal, "GET", "/api/auth/me", "").Code == http.StatusOK }
				if !works() {
					t.Fatal("the personal token does not work before the event")
				}
				end(f)
				if works() {
					t.Log("a personal token survives this event")
					return
				}
				f.dead(device.Token)
			})
		})
	}
}

// Each condition of a device's standing refuses by itself, with every other
// one met, and a read that fails is not a refusal.
func TestAgoraDeviceStandingRefusesOnEachCondition(t *testing.T) {
	f := newAgoraFixture(t, agoraMemory(true))
	d, ok := f.row(f.grant().Device)
	if !ok {
		t.Fatal("no row")
	}
	standing := func(change func(*auth.DeviceSnapshot)) error {
		snapshot := auth.DeviceSnapshot{
			ID: d.ID, UserID: d.UserID, OrgID: d.OrgID, Membership: d.Membership, ProofKind: devicetoken.ProofKind, Usable: true,
			Floor: d.TokenFloor, RevocationFloor: d.TokenRevocationFloor, Assurance: d.Assurance, Stamp: d.ProofStamp,
		}
		change(&snapshot)
		_, err := f.s.authSvc.DeviceStanding(t.Context(), snapshot)
		return err
	}
	same := func(*auth.DeviceSnapshot) {}
	agoraCheck(t, standing(same))
	seedOrg(t, f.s, "org-without-them", "org-without-them")
	refused := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, auth.ErrTokenRevoked) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, change := range map[string]func(*auth.DeviceSnapshot){
		"revoked or expired":           func(s *auth.DeviceSnapshot) { s.Usable = false },
		"another token floor":          func(s *auth.DeviceSnapshot) { s.Floor++ },
		"another token revocation":     func(s *auth.DeviceSnapshot) { s.RevocationFloor++ },
		"no such account":              func(s *auth.DeviceSnapshot) { s.UserID = "nobody" },
		"an organisation without them": func(s *auth.DeviceSnapshot) { s.OrgID = "org-without-them" },
		"another membership":           func(s *auth.DeviceSnapshot) { s.Membership = "another" },
		"no membership":                func(s *auth.DeviceSnapshot) { s.Membership = "" },
		"no organisation":              func(s *auth.DeviceSnapshot) { s.OrgID = "" },
	} {
		refused(name, standing(change))
	}
	u, err := f.users.GetUser(t.Context(), d.UserID)
	agoraCheck(t, err)
	for _, status := range []identity.UserStatus{identity.UserStatusDisabled, identity.UserStatusPendingPasswordChange} {
		agoraStatus(f, u.ID, status)
		refused(string(status), standing(same))
	}
	agoraStatus(f, u.ID, identity.UserStatusActive)
	agoraCheck(t, standing(same))

	down := errors.New("the store is down")
	f.users.fail.Store(&down)
	if err := standing(same); !errors.Is(err, down) || errors.Is(err, auth.ErrTokenRevoked) {
		t.Errorf("a failed read: %v", err)
	}
	f.users.fail.Store(nil)

	_, err = f.users.MarkUserErased(t.Context(), u.ID)
	agoraCheck(t, err)
	refused("erased", standing(same))
}

// The proofs of the approval meet the organisation's sign-in policy as it is
// now: a requirement raised since refuses the device, and so do proofs whose
// stamp is not the approval's own.
func TestAgoraDeviceStandingFollowsTheSignInPolicy(t *testing.T) {
	require := `{"roles":{"org:member":{"required":true,"minimum":"aal2"}}}`
	snapshot := func(f *policyFixture) auth.DeviceSnapshot {
		f.Helper()
		id, err := f.a.signer.Verify(f.member.AccessToken)
		agoraCheck(f.T, err)
		m, err := f.a.authStore().IdentifyOrgMembership(f.Context(), id.UserID, "oy")
		agoraCheck(f.T, err)
		s := auth.DeviceSnapshot{ID: "ad_fixture", UserID: id.UserID, OrgID: "oy", Membership: m.ID, ProofKind: devicetoken.ProofKind, Usable: true}
		starter, err := f.a.authSvc.PlanAction(f.Context(), id, mfa.Action{
			Operation: "approve-agora-device", Target: "oy", Scope: mfa.ScopeForOrg("oy"), Category: mfa.Credentials, Grant: mfa.View,
		})
		agoraCheck(f.T, err)
		_, err = f.a.authSvc.WriteStarter(f.Context(), starter, []string{s.ID}, func(act auth.Write) error {
			u, proof := act.Account(), act.Assurance()
			s.Floor, s.RevocationFloor, s.Assurance = u.TokenFloor, u.TokenRevocationFloor, &proof
			s.Stamp = identity.StampProvenance(time.Now().UTC(), s.ProofKind, s.UserID, s.ID)
			return nil
		})
		agoraCheck(f.T, err)
		return s
	}
	check := func(f *policyFixture, name string, s auth.DeviceSnapshot, refused bool) {
		f.Helper()
		_, err := f.b.authSvc.DeviceStanding(f.Context(), s)
		if refused != errors.Is(err, auth.ErrTokenRevoked) || !refused && err != nil {
			f.Errorf("%s: %v", name, err)
		}
	}
	policyWitness(t, "a requirement raised since", func(f *policyFixture) {
		s := snapshot(f)
		f.put(policyPlatform, `{"grace_seconds":0}`)
		f.put(policyOrg, require)
		check(f, "not in force yet", s, false)
		f.arm()
		check(f, "in force", s, true)
	})
	policyWitness(t, "a second factor behind the approval", func(f *policyFixture) {
		f.enroll(false)
		s := snapshot(f)
		f.put(policyPlatform, `{"grace_seconds":0}`)
		f.put(policyOrg, require)
		f.arm()
		check(f, "the approval's own proofs", s, false)
		for name, stamp := range map[string]*identity.ProvenanceStamp{
			"no stamp":                 nil,
			"another device's stamp":   identity.StampProvenance(time.Now().UTC(), s.ProofKind, s.UserID, "ad_other"),
			"a personal token's stamp": identity.StampProvenance(time.Now().UTC(), "pat", s.UserID, s.ID),
		} {
			other := s
			other.Stamp = stamp
			check(f, name, other, true)
		}
	})
}

// agoraStatus writes an account's status and nothing else.
func agoraStatus(f *agoraFixture, id string, status identity.UserStatus) {
	f.Helper()
	_, err := f.users.PatchUser(f.Context(), id, identity.UserPatch{Status: &status})
	agoraCheck(f.T, err)
}

// The approval races what ends the account's access, at each point where a
// device could slip through. In every interleaving the client ends without a
// live token, and undoing the event brings none back.
func TestAgoraGrantRacesTheEndOfAccessMemoryAndMongo(t *testing.T) {
	backends := newAgoraBackends(t)
	signOut := func(f *agoraFixture) func() {
		return func() {
			if w := f.call(f.member.AccessToken, "POST", "/api/me/sessions/revoke-all", ""); w.Code >= 300 {
				f.Errorf("sign out everywhere: %d %s", w.Code, w.Body)
			}
		}
	}
	remove := func(f *agoraFixture) func() {
		return func() {
			if w := f.call(f.admin.AccessToken, "DELETE", "/api/orgs/"+f.org+"/members/"+f.member.User.ID, ""); w.Code >= 300 {
				f.Errorf("remove from the organisation: %d %s", w.Code, w.Body)
			}
		}
	}
	disable := func(f *agoraFixture) func() {
		return func() {
			if w := f.call(f.admin.AccessToken, "PATCH", "/api/admin/users/"+f.member.User.ID, `{"status":"disabled"}`); w.Code >= 300 {
				f.Errorf("disable the account: %d %s", w.Code, w.Body)
			}
		}
	}
	erase := func(f *agoraFixture) func() {
		return func() {
			if w := f.call(f.admin.AccessToken, "POST", "/api/admin/users/"+f.member.User.ID+"/erase", ""); w.Code >= 300 {
				f.Errorf("erase the account: %d %s", w.Code, w.Body)
			}
		}
	}
	for name, event := range map[string]func(*agoraFixture) func(){
		"sign out everywhere": signOut, "removal": remove, "disable": disable, "erasure": erase,
	} {
		for _, renewal := range []bool{false, true} {
			for _, when := range []string{"before the write", "after the write"} {
				t.Run(fmt.Sprintf("%s/renewal %v/%s", name, renewal, when), func(t *testing.T) {
					backends.each(t, func(t *testing.T, f *agoraFixture) {
						device := ""
						if renewal {
							device = f.grant().Device
						}
						pending, run := f.approve(device), event(f)
						if when == "before the write" {
							f.devices.before.Store(&run)
						} else {
							f.devices.after.Store(&run)
						}
						w := f.redeem(pending)
						f.want(w, http.StatusUnauthorized, "agora_code_refused")
						if f.devices.before.Load() != nil || f.devices.after.Load() != nil {
							t.Fatal("the event did not run")
						}
						rows, err := f.devices.ListByUser(t.Context(), f.member.User.ID)
						agoraCheck(t, err)
						for _, d := range rows {
							if d.RevokedAt == nil {
								t.Fatalf("a live row is left: %+v", d)
							}
						}
						if !renewal && len(rows) != 0 {
							t.Fatalf("the row of a device nobody has seen is left: %+v", rows)
						}
					})
				})
			}
		}
	}

	// A whole exchange between the first revocation of the devices and the
	// write that ends the access.
	t.Run("exchange inside sign out everywhere", func(t *testing.T) {
		f := newAgoraFixture(t, agoraMemory(false))
		// The approval sits in a store the first pass has already swept.
		inside(f, &f.sessions.beforeRaise, signOut(f), nil)
	})
	t.Run("exchange inside a removal", func(t *testing.T) {
		f := newAgoraFixture(t, agoraMemory(false))
		inside(f, &f.users.beforeRemoval, remove(f), func() {
			seedOrgRow(t, f.s, f.member.User.ID, f.org, identity.OrgRoleMember)
		})
	})

	t.Run("at random", func(t *testing.T) {
		backends.each(t, func(t *testing.T, f *agoraFixture) {
			for i := range 12 {
				f.member = f.login(f.memberEmail)
				pending := f.approve("")
				var wg sync.WaitGroup
				var answer *httptest.ResponseRecorder
				wg.Go(func() { time.Sleep(time.Duration(i%4) * time.Millisecond); signOut(f)() })
				wg.Go(func() { time.Sleep(time.Duration(i%3) * time.Millisecond); answer = f.redeem(pending) })
				wg.Wait()
				if answer.Code == http.StatusCreated {
					f.dead(agoraDecode[agoraExchangeView](t, answer, http.StatusCreated).Token)
				}
			}
		})
	})
}

// inside runs an approval and its exchange at hook, a point inside end: past
// the pass that revokes the account's devices first.
func inside(f *agoraFixture, hook interface{ Store(*func()) }, end, undo func()) {
	f.Helper()
	var got agoraExchangeView
	exchange := func() { got = f.grant() }
	hook.Store(&exchange)
	end()
	if got.Token == "" {
		f.Fatal("the exchange did not run")
	}
	f.dead(got.Token)
	if undo != nil {
		undo()
		f.dead(got.Token)
	}
}

// The code serves once, under its verifier, for a few minutes.
func TestAgoraCodeServesOnce(t *testing.T) {
	f := newAgoraFixture(t, agoraMemory(true))
	refused := func(p agoraPending) {
		t.Helper()
		f.want(f.redeem(p), http.StatusUnauthorized, "agora_code_refused")
	}
	t.Run("a second exchange is refused", func(t *testing.T) {
		p := f.approve("")
		token := agoraDecode[agoraExchangeView](t, f.redeem(p), http.StatusCreated).Token
		refused(p)
		f.alive(token)
	})
	t.Run("a wrong verifier uses the code up", func(t *testing.T) {
		p := f.approve("")
		other, _ := agoraPair()
		refused(agoraPending{p.code, other})
		refused(p)
	})
	t.Run("concurrent exchanges get one token", func(t *testing.T) {
		p := f.approve("")
		var wg sync.WaitGroup
		codes := make([]int, 12)
		for i := range codes {
			wg.Go(func() { codes[i] = f.redeem(p).Code })
		}
		wg.Wait()
		slices.Sort(codes)
		if codes[0] != http.StatusCreated || codes[1] != http.StatusUnauthorized || codes[11] != http.StatusUnauthorized {
			t.Fatalf("answers %v", codes)
		}
	})
	t.Run("nothing is read before a well-formed body", func(t *testing.T) {
		for _, body := range []string{"", "{}", "[]", `{"code":"iagc_x"}`, `{"code_verifier":"x"}`} {
			f.want(f.call("", "POST", agoraExchange, body), http.StatusBadRequest, agoraMalformed)
		}
	})
	t.Run("an unknown code", func(t *testing.T) { refused(agoraPending{"iagc_unknown", strings.Repeat("a", 43)}) })
	t.Run("an approver signed out", func(t *testing.T) {
		f := newAgoraFixture(t, agoraMemory(true))
		device := f.grant()
		p, renewal := f.approve(""), f.approve(device.Device)
		if w := f.call(f.member.AccessToken, "POST", "/api/auth/logout", "", func(r *http.Request) {
			for _, name := range []string{refreshCookieName, hostCookiePrefix + refreshCookieName} {
				r.AddCookie(&http.Cookie{Name: name, Value: f.member.RefreshToken})
			}
		}); w.Code >= 300 {
			t.Fatalf("sign out: %d %s", w.Code, w.Body)
		}
		f.want(f.redeem(p), http.StatusUnauthorized, "agora_code_refused")
		// The renewal is refused before it writes: the device keeps its token.
		f.want(f.redeem(renewal), http.StatusUnauthorized, "agora_code_refused")
		f.alive(device.Token)
	})
}

func TestAgoraExchangeIsThrottledLikeASignIn(t *testing.T) {
	f := newAgoraFixture(t, agoraMemory(false))
	same := func(r *http.Request) { r.RemoteAddr = "203.0.113.9:4000" }
	body := `{"code":"iagc_unknown","code_verifier":"` + strings.Repeat("a", 43) + `"}`
	var last *httptest.ResponseRecorder
	for range int(loginRouteBucket.burst) {
		if last = f.call("", "POST", agoraExchange, body, same); last.Code != http.StatusUnauthorized {
			t.Fatalf("within the burst: %d", last.Code)
		}
	}
	if last = f.call("", "POST", agoraExchange, body, same); last.Code != http.StatusTooManyRequests || last.Header().Get("Retry-After") == "" {
		t.Fatalf("past the burst: %d", last.Code)
	}
	// Someone behind the same address still signs in.
	login := `{"email":"nobody@example.invalid","password":"wrong"}`
	if w := f.call("", "POST", "/api/auth/login", login, same); w.Code != http.StatusUnauthorized {
		t.Fatalf("a sign-in after the exchanges: %d", w.Code)
	}
}

// A personal token approves no device. Without MFA records the route's gate is
// the only thing that says so: no starter is judged at the write.
func TestAgoraApprovalTakesASession(t *testing.T) {
	for _, records := range []bool{false, true} {
		f := newAgoraFixture(t, agoraMemory(records))
		_, challenge := agoraPair()
		b, err := json.Marshal(agoraApprovalReq{OrgID: f.org, Label: "laptop", CodeChallenge: challenge})
		agoraCheck(t, err)
		personal := agoraDecode[patCreatedView](t, f.call(f.member.AccessToken, "POST", "/api/me/tokens", `{"name":"fixture"}`), http.StatusCreated).Token
		if w := f.call(personal, "POST", agoraDevicesPath, string(b)); w.Code != http.StatusForbidden {
			t.Errorf("records %v: a personal token approves a device: %d", records, w.Code)
		}
	}
}

// Only a member approves, from a session, for an organisation of theirs.
func TestAgoraApprovalIsAPersons(t *testing.T) {
	f := newAgoraFixture(t, agoraMemory(true))
	seedOrg(t, f.s, "elsewhere", "elsewhere")
	yes := true
	_, err := f.s.authStore().PatchOrg(t.Context(), "elsewhere", identity.OrgPatch{AgoraEnabled: &yes})
	agoraCheck(t, err)
	_, challenge := agoraPair()
	body := func(org, label, challenge, device string) string {
		b, err := json.Marshal(agoraApprovalReq{OrgID: org, Label: label, CodeChallenge: challenge, DeviceID: device})
		agoraCheck(t, err)
		return string(b)
	}
	good := body(f.org, "laptop", challenge, "")
	if w := f.call("", "POST", agoraDevicesPath, good); w.Code != http.StatusUnauthorized {
		t.Errorf("nobody approves a device: %d", w.Code)
	}
	// The platform role stands in for no membership.
	for _, access := range []string{f.member.AccessToken, f.admin.AccessToken} {
		f.want(f.call(access, "POST", agoraDevicesPath, body("elsewhere", "laptop", challenge, "")), http.StatusForbidden, "not_a_member")
		f.want(f.call(access, "POST", agoraDevicesPath, body("nowhere", "laptop", challenge, "")), http.StatusForbidden, "not_a_member")
	}
	for name, bad := range map[string]string{
		"no organisation":                    body("", "laptop", challenge, ""),
		"no challenge":                       body(f.org, "laptop", "", ""),
		"a plain challenge":                  body(f.org, "laptop", strings.Repeat("a", 42), ""),
		"no label":                           body(f.org, "  ", challenge, ""),
		"a label of two lines":               body(f.org, "a\nb", challenge, ""),
		"a label that turns the text around": body(f.org, "a\u202eb", challenge, ""),
		"a label too long":                   body(f.org, strings.Repeat("a", maxAgoraLabel+1), challenge, ""),
	} {
		if w := f.call(f.member.AccessToken, "POST", agoraDevicesPath, bad); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}

// A renewal keeps the device and ends its former token; a revoked device, or
// somebody else's, takes none.
func TestAgoraRenewalKeepsTheDevice(t *testing.T) {
	f := newAgoraFixture(t, agoraMemory(true))
	first := f.grant()
	second := agoraDecode[agoraExchangeView](t, f.redeem(f.approve(first.Device)), http.StatusCreated)
	if second.Device != first.Device || second.Token == first.Token {
		t.Fatalf("renewed %s into %s", first.Device, second.Device)
	}
	f.dead(first.Token)
	f.alive(second.Token)

	_, challenge := agoraPair()
	other := f.approval(challenge, first.Device)
	f.want(f.call(f.admin.AccessToken, "POST", agoraDevicesPath, other), http.StatusNotFound, "agora_device_unknown")
	f.want(f.call(f.admin.AccessToken, "DELETE", agoraDevicesPath+"/"+first.Device, ""), http.StatusNotFound, "agora_device_unknown")
	f.alive(second.Token)

	pending := f.approve(first.Device)
	for range 2 {
		if w := f.call(f.member.AccessToken, "DELETE", agoraDevicesPath+"/"+first.Device, ""); w.Code != http.StatusNoContent {
			t.Fatalf("revoke: %d %s", w.Code, w.Body)
		}
	}
	f.dead(second.Token)
	f.want(f.redeem(pending), http.StatusUnauthorized, "agora_code_refused")
	f.want(f.call(f.member.AccessToken, "POST", agoraDevicesPath, other), http.StatusConflict, "agora_device_revoked")
	if list := agoraDecode[agoraDevicesView](t, f.call(f.member.AccessToken, "GET", agoraDevicesPath, ""), http.StatusOK); len(list.Devices) != 0 {
		t.Fatalf("the owner's page still shows %+v", list.Devices)
	}

	for action, want := range map[string]int{"agora.device_granted": 1, "agora.device_renewed": 1, "agora.device_revoked": 1} {
		for _, e := range waitForTenantAuditRows(t, f.audit, f.org, action, want) {
			if e.TargetID != first.Device || e.ActorID != f.member.User.ID {
				t.Errorf("%s names %s by %s", action, e.TargetID, e.ActorID)
			}
		}
	}
}

// A renewal refused after its write shows no token and leaves the device to be
// renewed again: only what ends a device revokes it for good.
func TestAgoraRefusedRenewalLeavesTheDeviceMemoryAndMongo(t *testing.T) {
	backends := newAgoraBackends(t)
	for name, event := range map[string]func(*agoraFixture, context.CancelFunc){
		"the approver signs out of one session": func(f *agoraFixture, _ context.CancelFunc) {
			refresh := f.member.RefreshToken
			f.member = f.login(f.memberEmail)
			w := f.call("", "POST", "/api/auth/logout", "", func(r *http.Request) {
				for _, name := range []string{refreshCookieName, hostCookiePrefix + refreshCookieName} {
					r.AddCookie(&http.Cookie{Name: name, Value: refresh})
				}
			})
			if w.Code >= 300 {
				f.Errorf("sign out: %d %s", w.Code, w.Body)
			}
		},
		"the organisation turns Agora off": func(f *agoraFixture, _ context.CancelFunc) { f.openOrg(false) },
		"the client hangs up":              func(_ *agoraFixture, hangUp context.CancelFunc) { hangUp() },
	} {
		t.Run(name, func(t *testing.T) {
			backends.each(t, func(t *testing.T, f *agoraFixture) {
				first := f.grant()
				pending := f.approve(first.Device)
				ctx, hangUp := context.WithCancel(t.Context())
				defer hangUp()
				run := func() { event(f, hangUp) }
				f.devices.after.Store(&run)
				body := fmt.Sprintf(`{"code":%q,"code_verifier":%q}`, pending.code, pending.verifier)
				w := f.call("", "POST", agoraExchange, body, func(r *http.Request) { *r = *r.WithContext(ctx) })
				if w.Code < 400 || strings.Contains(w.Body.String(), devicetoken.TokenPrefix) {
					t.Fatalf("the exchange answered %d: %s", w.Code, w.Body)
				}
				f.openOrg(true)
				f.dead(first.Token)
				again := agoraDecode[agoraExchangeView](t, f.redeem(f.approve(first.Device)), http.StatusCreated)
				if again.Device != first.Device {
					t.Fatalf("renewed %s into %s", first.Device, again.Device)
				}
				f.alive(again.Token)
			})
		})
	}
}

// A store that fails once a new device is written leaves no device whose token
// nobody was shown.
func TestAgoraFailedExchangeLeavesNoDeviceMemoryAndMongo(t *testing.T) {
	backends := newAgoraBackends(t)
	broken := errors.New("the store is down")
	for name, failing := range map[string]func(*agoraFixture){
		"the answer to the write is lost": func(f *agoraFixture) { f.devices.lost.Store(&broken) },
		"the read that follows fails": func(f *agoraFixture) {
			run := func() { f.devices.fail.Store(&broken) }
			f.devices.after.Store(&run)
		},
	} {
		t.Run(name, func(t *testing.T) {
			backends.each(t, func(t *testing.T, f *agoraFixture) {
				pending := f.approve("")
				failing(f)
				w := f.redeem(pending)
				f.devices.fail.Store(nil)
				if w.Code < http.StatusInternalServerError || strings.Contains(w.Body.String(), devicetoken.TokenPrefix) {
					t.Fatalf("the exchange answered %d: %s", w.Code, w.Body)
				}
				rows, err := f.devices.ListByUser(t.Context(), f.member.User.ID)
				agoraCheck(t, err)
				if len(rows) != 0 {
					t.Fatalf("a device nobody has seen is left: %+v", rows)
				}
			})
		})
	}
}

// Every exchange, of a new device and of a renewal, with up to two events
// between its steps. Whatever the order: a token that was shown works until
// something ends the device or a later approval replaces it, nothing that was
// ended comes back, and a device that nothing ended can be renewed.
func TestAgoraExchangeInEveryOrder(t *testing.T) {
	f := newAgoraFixture(t, agoraMemory(false))
	member := "/api/admin/users/" + f.member.User.ID
	send := func(bearer, method, path, body string, edit ...func(*http.Request)) {
		if w := f.call(bearer, method, path, body, edit...); w.Code >= 300 {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
	}
	// One history: the device, once there is one, an approval given before the
	// one that is followed, the tokens in the order they were shown, whether
	// something ended the device, whether the approval that is followed no
	// longer counts, and what tells how another exchange must answer.
	var (
		title          string
		device         string
		earlier        *agoraPending
		replaces       string
		shown          []string
		ended, void    bool
		off, signedOut bool
		hangUp         context.CancelFunc
	)
	exchange := func(p agoraPending, want bool) {
		w := f.redeem(p)
		if (w.Code == http.StatusCreated) != want {
			t.Errorf("%s: another exchange answered %d %q", title, w.Code, agoraErrorCode(w))
		}
		if w.Code == http.StatusCreated {
			shown = append(shown, agoraDecode[agoraExchangeView](t, w, http.StatusCreated).Token)
		}
		void = void || want
	}
	// find names a new device as its owner's page does.
	find := func() bool {
		if device == "" {
			for _, d := range agoraDecode[agoraDevicesView](t, f.call(f.member.AccessToken, "GET", agoraDevicesPath, ""), http.StatusOK).Devices {
				device = d.ID
			}
		}
		return device != ""
	}
	renew := func() {
		if !find() {
			return
		}
		verifier, challenge := agoraPair()
		w := f.call(f.member.AccessToken, "POST", agoraDevicesPath, f.approval(challenge, device))
		if want := !ended && !off; (w.Code == http.StatusCreated) != want {
			t.Errorf("%s: another approval answered %d %q", title, w.Code, agoraErrorCode(w))
		}
		if w.Code == http.StatusCreated {
			exchange(agoraPending{agoraDecode[agoraApprovalView](t, w, http.StatusCreated).Code, verifier}, true)
		}
	}
	// end says that the devices there are, and every approval, count no more.
	end := func() { ended, void = ended || find(), true }
	// again signs the person in once the sessions of before are over.
	again := func() { f.member, signedOut = f.login(f.memberEmail), true }
	type event struct {
		name string
		run  func()
	}
	events := []event{
		{"approved and renewed", renew},
		{"renewed by an earlier approval", func() {
			if earlier != nil {
				d, _ := f.row(device)
				exchange(*earlier, !ended && !off && !signedOut && d.TokenHash == replaces)
				earlier = nil
			}
		}},
		{"revoked by its owner", func() {
			if find() {
				send(f.member.AccessToken, "DELETE", agoraDevicesPath+"/"+device, "")
				ended, void = true, true
			}
		}},
		{"signed out of one session", func() {
			refresh := f.member.RefreshToken
			again()
			void = true
			send("", "POST", "/api/auth/logout", "", func(r *http.Request) {
				for _, name := range []string{refreshCookieName, hostCookiePrefix + refreshCookieName} {
					r.AddCookie(&http.Cookie{Name: name, Value: refresh})
				}
			})
		}},
		{"signed out everywhere", func() {
			end()
			send(f.member.AccessToken, "POST", "/api/me/sessions/revoke-all", "")
			again()
		}},
		{"disabled for a while", func() {
			end()
			send(f.admin.AccessToken, "PATCH", member, `{"status":"disabled"}`)
			send(f.admin.AccessToken, "PATCH", member, `{"status":"active"}`)
			again()
		}},
		{"out of the organisation for a while", func() {
			end()
			send(f.admin.AccessToken, "DELETE", "/api/orgs/"+f.org+"/members/"+f.member.User.ID, "")
			seedOrgRow(t, f.s, f.member.User.ID, f.org, identity.OrgRoleMember)
		}},
		{"Agora turned off", func() { f.openOrg(false); off, void = true, true }},
		{"the client hung up", func() { hangUp(); void = true }},
	}
	const approved, before, after = 0, 1, 2
	works := func(token string) bool { return f.call(token, "GET", agoraVersions, "").Code == http.StatusOK }

	history := func(name string, renewal bool, at map[int]event) {
		title, device, earlier, shown = name, "", nil, nil
		ended, void, off, signedOut = false, false, false, false
		_, err := f.devices.DeleteByUser(t.Context(), f.member.User.ID)
		agoraCheck(t, err)
		if renewal {
			first := f.grant()
			device, shown = first.Device, []string{first.Token}
			d, _ := f.row(device)
			p := f.approve(device)
			earlier, replaces = &p, d.TokenHash
		}
		pending := f.approve(device)
		var ctx context.Context
		ctx, hangUp = context.WithCancel(t.Context())
		defer hangUp()
		happens := func(point int) {
			if e, ok := at[point]; ok {
				e.run()
			}
		}
		// An event can be an exchange too: it runs with no hook left.
		last := func() { happens(after) }
		first := func() { happens(before); f.devices.after.Store(&last) }
		happens(approved)
		f.devices.before.Store(&first)
		body := fmt.Sprintf(`{"code":%q,"code_verifier":%q}`, pending.code, pending.verifier)
		w := f.call("", "POST", agoraExchange, body, func(r *http.Request) { *r = *r.WithContext(ctx) })
		f.devices.before.Store(nil)
		f.devices.after.Store(nil)
		f.openOrg(true)
		off = false
		if answered := w.Code == http.StatusCreated; answered == void {
			t.Errorf("%s: answered %d %q", name, w.Code, agoraErrorCode(w))
		}

		// A refused exchange can have replaced the token, with one that nobody
		// was shown.
		wrote := false
		if w.Code == http.StatusCreated {
			token := agoraDecode[agoraExchangeView](t, w, http.StatusCreated).Token
			if !works(token) {
				t.Errorf("%s: the answer gives a dead token", name)
			}
			shown = append(shown, token)
		} else {
			if strings.Contains(w.Body.String(), devicetoken.TokenPrefix) {
				t.Errorf("%s: a refusal shows a token", name)
			}
			rows, err := f.devices.ListByUser(t.Context(), f.member.User.ID)
			agoraCheck(t, err)
			for _, d := range rows {
				wrote = !slices.ContainsFunc(shown, func(token string) bool { return devicetoken.VerifyToken(token, d.TokenHash) })
			}
			if wrote && !renewal {
				t.Errorf("%s: the row of a device nobody has seen is left", name)
			}
		}
		for i, token := range shown {
			// The approval of this exchange is older than any other renewal:
			// it can only replace the token there was before them.
			want := !ended && i == len(shown)-1 && (i > 0 || !wrote)
			if works(token) != want {
				t.Errorf("%s: token %d of %d works: %v", name, i+1, len(shown), !want)
			}
		}
		// What nothing ended can be renewed, and what ended cannot.
		if _, left := f.row(device); left {
			renew()
		}
	}

	histories := 0
	run := func(renewal bool, at map[int]event) {
		histories++
		name := fmt.Sprintf("renewal %v", renewal)
		for point, when := range []string{"once approved", "before the write", "after the write"} {
			if e, ok := at[point]; ok {
				name += ", " + when + ": " + e.name
			}
		}
		history(name, renewal, at)
	}
	for _, renewal := range []bool{true, false} {
		run(renewal, nil)
		for point := range 3 {
			for _, e := range events {
				run(renewal, map[int]event{point: e})
				for next := point + 1; next < 3; next++ {
					for _, then := range events {
						run(renewal, map[int]event{point: e, next: then})
					}
				}
			}
		}
	}
	t.Logf("%d histories", histories)
}

// The owner's page: the devices, their last use, and the organisations that
// take one; never a token, nor its hash.
func TestAgoraOwnersPage(t *testing.T) {
	f := newAgoraFixture(t, agoraMemory(false))
	device := f.grant()
	deadline := time.Now().Add(5 * time.Second)
	for {
		w := f.call(f.member.AccessToken, "GET", agoraDevicesPath, "")
		row, _ := f.row(device.Device)
		if strings.Contains(w.Body.String(), device.Token) || strings.Contains(w.Body.String(), row.TokenHash) {
			t.Fatal("the page holds the token or its hash")
		}
		list := agoraDecode[agoraDevicesView](t, w, http.StatusOK)
		if len(list.Devices) != 1 || !list.Devices[0].Active || list.Devices[0].Label != "laptop" || list.Devices[0].ExpiresAt == nil ||
			!slices.Equal(list.Organizations, []agoraOrgView{{ID: f.org, Name: f.org}}) {
			t.Fatalf("the page reads %+v", list)
		}
		if list.Devices[0].LastUsedAt != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the last use never reached the page")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if list := agoraDecode[agoraDevicesView](t, f.call(f.admin.AccessToken, "GET", agoraDevicesPath, ""), http.StatusOK); len(list.Devices) != 0 {
		t.Fatal("the page shows somebody else's device")
	}
}

// A personal token pinned to one organisation neither sees nor ends the devices
// of another, nor learns that its owner belongs to it.
func TestAgoraPinnedTokenStaysInItsOrganisation(t *testing.T) {
	f := newAgoraFixture(t, agoraMemory(true))
	seedOrgTreeFor(t, f.s, f.member.User.ID)
	device := f.grant()
	pinned := agoraDecode[patCreatedView](t, f.call(f.member.AccessToken, "POST", "/api/me/tokens", `{"name":"fixture","team_id":"ta"}`), http.StatusCreated).Token
	view := agoraDecode[agoraDevicesView](t, f.call(pinned, "GET", agoraDevicesPath, ""), http.StatusOK)
	if len(view.Devices) != 0 {
		t.Errorf("it lists %d devices of another organisation", len(view.Devices))
	}
	if len(view.Organizations) != 0 {
		t.Errorf("it lists another organisation: %+v", view.Organizations)
	}
	f.want(f.call(pinned, "DELETE", agoraDevicesPath+"/"+device.Device, ""), http.StatusNotFound, "agora_device_unknown")
	f.alive(device.Token)
}

func TestAgoraTokenExpires(t *testing.T) {
	b := agoraMemory(false)
	token := newAgoraFixture(t, b).grant().Token
	short := &Server{cfg: Config{AgoraEnabled: true, AgoraTokenMaxTTL: time.Nanosecond}, agoraDevices: b.devices}
	r := httptest.NewRequest("GET", agoraVersions, nil)
	r.Header.Set("Authorization", "Bearer "+token)
	time.Sleep(2 * time.Millisecond)
	if _, err := short.verifyAgoraToken(r); !errors.Is(err, errAgoraToken) {
		t.Fatalf("an expired token: %v", err)
	}
	short.cfg.AgoraTokenMaxTTL = pat.NoMaxTTL
	if _, err := short.verifyAgoraToken(r); err != nil {
		t.Fatalf("no limit: %v", err)
	}
}

// A store that fails says nothing of the token: the client keeps it, and no
// error, log line or audit row holds the token, the code or the verifier.
func TestAgoraSecretsStayOutOfErrorsLogsAndAudit(t *testing.T) {
	f := newAgoraFixture(t, agoraMemory(true))
	device := f.grant()
	renewed := f.approve(device.Device)
	secrets := []string{device.Token, renewed.code, renewed.verifier}
	var bodies strings.Builder
	record := func(w *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		bodies.WriteString(w.Body.String())
		fmt.Fprint(&bodies, w.Header())
		return w
	}

	broken := errors.New("the store is down")
	fails := func(w *httptest.ResponseRecorder) {
		t.Helper()
		if record(w).Code < 500 {
			t.Errorf("a failed read answers %d %s", w.Code, w.Body)
		}
	}
	f.devices.fail.Store(&broken)
	fails(f.call(device.Token, "GET", agoraVersions, ""))
	fails(f.redeem(renewed))
	f.devices.fail.Store(nil)
	f.users.fail.Store(&broken)
	fails(f.call(device.Token, "GET", agoraVersions, ""))
	f.users.fail.Store(nil)
	f.alive(device.Token)

	record(f.call(device.Token, "GET", "/api/runs", ""))
	record(f.call(device.Token, "GET", "/api/ws?t="+device.Token, ""))
	record(f.call("", "GET", agoraVersions, "", func(r *http.Request) { r.Header.Set("Authorization", device.Token) }))
	record(f.redeem(agoraPending{renewed.code, strings.Repeat("b", 43)}))
	record(f.redeem(renewed))
	again := f.approve(device.Device)
	secrets = append(secrets, again.code, again.verifier)
	token := agoraDecode[agoraExchangeView](t, f.redeem(again), http.StatusCreated).Token
	secrets = append(secrets, token)
	record(f.call(f.member.AccessToken, "DELETE", agoraDevicesPath+"/"+device.Device, ""))
	record(f.call(token, "GET", agoraVersions, ""))

	waitForTenantAuditRows(t, f.audit, f.org, "agora.device_revoked", 1)
	rows, err := f.audit.ListByTenant(t.Context(), f.org, audit.Page{Limit: 500})
	agoraCheck(t, err)
	trail, err := json.Marshal(rows)
	agoraCheck(t, err)
	if len(rows) < 3 || !strings.Contains(f.log.String(), broken.Error()) {
		t.Fatalf("the scenario left %d audit rows and its failure in the log: %v", len(rows), strings.Contains(f.log.String(), broken.Error()))
	}
	for place, text := range map[string]string{"an answer": bodies.String(), "the log": f.log.String(), "the audit": string(trail)} {
		for i, secret := range secrets {
			// What is random may hold a "_" itself: only a known prefix goes.
			random := strings.TrimPrefix(strings.TrimPrefix(secret, devicetoken.TokenPrefix), devicetoken.CodePrefix)
			if strings.Contains(text, random) {
				t.Errorf("%s holds secret %d", place, i)
			}
		}
	}
}
