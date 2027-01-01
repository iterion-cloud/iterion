package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" // Test only: an older authenticator ignoring the preferred algorithm.
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/agora"
	"github.com/iterion-cloud/iterion/pkg/agora/devicetoken"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/mfatest"
	gatewayadmin "github.com/iterion-cloud/iterion/pkg/llmgateway/admin"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/usage"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/mail"
	"github.com/iterion-cloud/iterion/pkg/pat"
	"github.com/iterion-cloud/iterion/pkg/platformcfg"
	"github.com/iterion-cloud/iterion/pkg/pricefeed"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// Only provider I/O is local. The real start, binding, state consumption,
// callback, linking and session handlers run behind the browser.
type studioConnector struct{ stubSSO }

func (studioConnector) AuthorizeURL(_ context.Context, redirect, state, _ string) (string, error) {
	return redirect + "?" + url.Values{"state": {state}, "code": {rand.Text()}}.Encode(), nil
}

// Move the issuance time of one real pending flow to exercise the store's
// expiry check without sleeping or changing the production TTL.
type studioStates struct {
	*oidc.MemoryStateStore
	expireNext atomic.Bool
	orgNext    atomic.Pointer[orgsso.OrgSSOProvider]
}

func (s *studioStates) Put(ctx context.Context, p oidc.PendingAuth) error {
	if s.expireNext.Swap(false) {
		p.IssuedAt = time.Now().Add(-time.Hour)
	}
	// The offline connector stands in for provider discovery. Supply
	// the resolved scope at the same state-store boundary as /start.
	// Callback, org provider recheck, grant and MFA run unchanged.
	if row := s.orgNext.Swap(nil); row != nil {
		p.TenantID, p.OrgProviderID = row.TenantID, row.ID
	}
	return s.MemoryStateStore.Put(ctx, p)
}

// Emulate the RFC 6238 compatibility case separately from the preferred
// authenticator in mfatest. No live secret or external generator is involved.
func studioLegacyCode(t *testing.T, uri string, now time.Time) string {
	t.Helper()
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatal("invalid authenticator URI")
	}
	seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(u.Query().Get("secret"))
	if err != nil {
		t.Fatal("invalid authenticator key")
	}
	defer clear(seed)
	h := hmac.New(sha1.New, seed)
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(now.Unix()/30)))
	digest := h.Sum(nil)
	code := binary.BigEndian.Uint32(digest[digest[len(digest)-1]&15:]) & 0x7fffffff
	return fmt.Sprintf("%06d", code%1000000)
}

type studioMail struct{ reset, code atomic.Pointer[string] }

func (*studioMail) Enabled() bool { return true }

var studioMailedCode = regexp.MustCompile(`^[0-9]{8}$`)

func (m *studioMail) Send(_ context.Context, msg mail.Message) error {
	for _, field := range strings.Fields(msg.TextBody) {
		if strings.Contains(field, "/auth/reset?") {
			m.reset.Store(&field)
		}
		if code := strings.TrimRight(field, "."); msg.Confidential && studioMailedCode.MatchString(code) {
			m.code.Store(&code)
		}
	}
	return nil
}

// studioPolicy replaces one MFA policy level through the real routes, as
// the platform super-admin.
func studioPolicy(t *testing.T, h http.Handler, access, path, raw string) {
	t.Helper()
	call := func(method, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+access)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	read := call("GET", "")
	var view struct{ Revision int64 }
	if read.Code != http.StatusOK || json.Unmarshal(read.Body.Bytes(), &view) != nil {
		t.Fatalf("Studio fixture: GET %s answered %d", path, read.Code)
	}
	if w := call("PUT", fmt.Sprintf(`{"revision":%d,"policy":%s}`, view.Revision, raw)); w.Code != http.StatusOK {
		t.Fatalf("Studio fixture: PUT %s answered %d %s", path, w.Code, w.Body.String())
	}
}

// TestStudioAuthenticationServer is run by studio/e2e/auth in a fresh test
// process for each scenario. Its only control channel is stdin / inherited
// fd 3. No HTTP test endpoints, files with login material, or stdout protocol.
func TestStudioAuthenticationServer(t *testing.T) {
	if os.Getenv("ITERION_STUDIO_AUTH_FIXTURE") != "1" {
		return
	}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal("Studio authentication fixture failed")
		}
	}
	out := os.NewFile(3, "studio-fixture")
	defer out.Close()
	in, replies := json.NewDecoder(os.Stdin), json.NewEncoder(out)
	hs := httptest.NewUnstartedServer(nil)
	origin := "http://" + hs.Listener.Addr().String()
	var key, signing [32]byte
	rand.Read(key[:])
	rand.Read(signing[:])
	ring, err := secrets.NewKeyRingSealer(map[string][]byte{"r": key[:]}, "r")
	must(err)
	signer, err := auth.NewJWTSigner(base64.RawStdEncoding.EncodeToString(signing[:]), 15*time.Minute)
	must(err)
	users, sessions, pats := identity.NewMemoryStore(), auth.NewMemorySessionStore(), pat.NewMemoryStore()
	// The fixture's clock follows wall time and shifts only when a command
	// advances it: the auth service stamps a link proof on the wall clock,
	// and the MFA store judges its freshness on this one.
	var offset atomic.Int64
	now := func() time.Time { return time.Now().UTC().Add(time.Duration(offset.Load()) * time.Millisecond) }
	records, err := auth.NewRecords(mfa.NewMemoryStore(), ring, auth.NewMemoryCredentialActs(nil, ring, 0, 0), auth.Backfill{Sessions: sessions}, mfa.Options{Now: now})
	must(err)
	mailbox := new(studioMail)
	providers := orgsso.NewMemoryStore()
	svc, err := auth.NewService(auth.Config{
		Store: users, Sessions: sessions, Records: records, OrgSSO: providers, Signer: signer, SignupMode: auth.SignupOpen, RefreshTTL: time.Hour,
		Resets: auth.NewMemoryPasswordResetStore(), Mailer: mailbox, PublicURL: origin, PasswordSealer: ring,
	})
	must(err)
	svc.SetPATReader(nil, pats)
	var enforced, step, idpTrust atomic.Pointer[time.Time]
	var unknown atomic.Bool
	// The fixture reads mfa-idp-trust-armed through the service's observer
	// seam, as the route tests do.
	svc.SetIdPTrustObserver(func() (time.Time, time.Time, bool) {
		if at := idpTrust.Load(); at != nil {
			return *at, *at, !unknown.Load()
		}
		return time.Time{}, time.Time{}, !unknown.Load()
	})
	svc.SetStepUpObserver(func() (time.Time, time.Time, bool) {
		if at := step.Load(); at != nil {
			return *at, *at, !unknown.Load()
		}
		return time.Time{}, time.Time{}, !unknown.Load()
	})
	svc.SetEnforcementObserver(func() (time.Time, time.Time, bool) {
		if at := enforced.Load(); at != nil {
			return *at, *at, !unknown.Load()
		}
		return time.Time{}, time.Time{}, !unknown.Load()
	})
	password, adminPassword := rand.Text(), rand.Text()
	member, err := svc.Register(ctx, "member@example.test", password, "Member", "", "browser", "127.0.0.1")
	must(err)
	admin, err := svc.Register(ctx, "manager@example.test", adminPassword, "Manager", "", "browser", "127.0.0.1")
	must(err)
	owner, err := users.GetUser(ctx, admin.User.ID)
	must(err)
	enabled := true
	owner.Provenance.SetPlatformRole(enabled, now())
	_, err = users.PatchUser(ctx, owner.ID, identity.UserPatch{IsSuperAdmin: &enabled, Provenance: owner.Provenance})
	must(err)
	ext := oidc.ExternalUser{Provider: "testsso", Subject: "synthetic", Email: member.User.Email}
	states := &studioStates{MemoryStateStore: oidc.NewMemoryStateStore(time.Minute)}
	registry := oidc.NewRegistry()
	registry.Register(studioConnector{stubSSO{ext: ext}})
	gateway := &gatewayadmin.Admin{Ledger: ledger.NewMemory(), Catalog: catalog.NewMemory(), Feeds: pricefeed.NewMemoryConfigStore(),
		Directory: gatewayadmin.Identities{Store: users}, Sealer: ring, Transport: nobodyAnswers{}, Log: iterlog.Nop()}
	gateway.Books, err = ledger.New(gateway.Ledger, ledger.Options{Location: time.UTC})
	must(err)
	gateway.Usage = usage.NewMemory(gateway.Ledger, gateway.Books.Kept(), time.UTC)
	s := New(Config{
		WorkDir: t.TempDir(), Bind: "127.0.0.1", SkipProjectRegistration: true, Mode: "cloud",
		LLMGateway:  gatewayadmin.LinkForTest(gateway, platformcfg.LLMGatewayMark{Store: platformcfg.NewMemoryStore[platformcfg.LLMGateway]()}),
		DisableAuth: false, AuthService: svc, AuthSigner: signer, PATs: pats, PublicURL: origin,
		OIDCRegistry: registry, OIDCStates: states,
		AgoraEnabled: true, AgoraDevices: devicetoken.NewMemoryStore(), AgoraStore: agora.NewMemoryStore(), AgoraLimits: agoraTestLimits,
	}, iterlog.New(iterlog.LevelError, nil))
	hs.Config.Handler = s.Handler()
	hs.Start()
	t.Cleanup(hs.Close)
	must(replies.Encode(map[string]string{"origin": origin, "password": password, "adminPassword": adminPassword}))
	for {
		var command struct {
			Op      string
			URI     string
			Seconds int64
		}
		if in.Decode(&command) != nil {
			return
		}
		var value string
		switch command.Op {
		case "arm":
			must(svc.ArmRecords(ctx, now(), map[string]bool{owner.ID: true}))
		case "enforce":
			at := now()
			enforced.Store(&at)
		case "step", "stepManager":
			// Start with an already old proof under a still valid access
			// credential. Do not advance the browser or authenticator clock.
			id := member.User.ID
			if command.Op == "stepManager" {
				id = owner.ID
			}
			rows, err := sessions.ProofRecords(ctx, id)
			must(err)
			for _, row := range rows {
				if row.Assurance == nil {
					continue
				}
				aged := row.Assurance.Clone()
				for i := range aged.Proofs {
					aged.Proofs[i].At = aged.Proofs[i].At.Add(-20 * time.Minute)
				}
				must(sessions.AnnotateProof(ctx, row, aged, row.ProofStamp))
			}
			at := now()
			step.CompareAndSwap(nil, &at)
		case "unknown":
			unknown.Store(true)
		case "known":
			unknown.Store(false)
		case "advance":
			offset.Add(command.Seconds * 1000)
		case "invalid":
			// Exclude the whole default acceptance window for both algorithms.
			accepted := make(map[string]bool)
			for _, delta := range []time.Duration{-30 * time.Second, 0, 30 * time.Second} {
				at := now().Add(delta)
				accepted[mfatest.Code(t, command.URI, at)] = true
				accepted[studioLegacyCode(t, command.URI, at)] = true
			}
			for n := 0; ; n++ {
				value = fmt.Sprintf("%06d", n)
				if !accepted[value] {
					break
				}
			}
		case "legacy":
			value = studioLegacyCode(t, command.URI, now())
		case "code":
			value = mfatest.Code(t, command.URI, now())
		case "link":
			id, err := signer.Verify(member.AccessToken)
			must(err)
			_, err = svc.ConnectExternal(ctx, ext, id.UserID, id.SessionLineage, id.SessionGeneration)
			must(err)
		case "sticky":
			// Historical protection, matching link_answer_test.go. The real mailed
			// reset below must mark the password as mailbox-derived and ask for the link.
			live, err := users.GetUser(ctx, member.User.ID)
			must(err)
			p := live.Provenance.Clone()
			p.Sticky = true
			_, err = users.PatchUser(ctx, live.ID, identity.UserPatch{Provenance: p})
			must(err)
		case "rotate", "erase":
			session, err := svc.Login(ctx, owner.Email, adminPassword, "browser", "127.0.0.1")
			must(err)
			actor, err := signer.Verify(session.AccessToken)
			must(err)
			if command.Op == "erase" {
				_, err = svc.EraseUser(auth.WithIdentity(ctx, actor), member.User.ID, auth.EraseOptions{PersonalOrgGrace: time.Hour})
				must(err)
				break
			}
			live, err := users.GetUser(ctx, member.User.ID)
			must(err)
			reset, err := svc.ResetAccount(ctx, actor, live)
			must(err)
			_, err = svc.ChangePasswordPending(ctx, live.Email, reset.Temporary, password+"a", "browser", "127.0.0.1")
			must(err)
		case "orgSSO":
			row := orgsso.OrgSSOProvider{Kind: orgsso.KindOIDC, ID: "browser-org", TenantID: admin.ActiveTeamID, Enabled: true}
			must(providers.Create(ctx, row))
			states.orgNext.Store(&row)
			value = row.TenantID
		case "emailOTP":
			// Arm the email OTP's allowance through its predecessors, allow
			// it at the platform with no enrolment grace and require aal1 of
			// the member's team.
			at := now()
			enforced.CompareAndSwap(nil, &at)
			step.CompareAndSwap(nil, &at)
			idpTrust.Store(&at)
			session, err := svc.Login(ctx, owner.Email, adminPassword, "browser", "127.0.0.1")
			must(err)
			studioPolicy(t, s.Handler(), session.AccessToken, "/api/admin/mfa/policy",
				`{"grace_seconds":0,"roles":{"super_admin":{"required":false}},"methods":["totp","recovery","email_otp"]}`)
			studioPolicy(t, s.Handler(), session.AccessToken, "/api/teams/"+member.ActiveTeamID+"/mfa/policy",
				`{"roles":{"team:owner":{"required":true,"minimum":"aal1"},"team:member":{"required":true,"minimum":"aal1"}}}`)
		case "otp":
			if code := mailbox.code.Swap(nil); code != nil {
				value = *code
			} else {
				t.Fatal("missing email OTP mail")
			}
		case "expireSSO":
			states.expireNext.Store(true)
		case "invite":
			id, err := signer.Verify(admin.AccessToken)
			must(err)
			_, err = svc.CheckDerivation(ctx, id, auth.MintTeamToken)
			must(err)
			invited := auth.ContextWithMintVerdict(ctx, auth.NewMintVerdict(auth.MintTeamToken, ""))
			invite, _, err := svc.CreateInvitation(invited, auth.InvitationRequest{TeamID: admin.ActiveTeamID, Email: member.User.Email, Role: identity.RoleMember, InvitedBy: id.UserID})
			must(err)
			value = origin + "/invitations/accept?token=" + url.QueryEscape(invite)
		case "revoke":
			must(svc.RevokeUserSessions(ctx, member.User.ID))
		case "gateway":
			// Open to the member's team, with one model, and a month that has begun.
			team := []ledger.HolderID{ledger.Global, ledger.Org(member.ActiveOrgID), ledger.Team(member.ActiveTeamID)}
			for _, h := range team {
				must(gateway.Ledger.Configure(ctx, h, 0, ledger.Settings{Limits: map[ledger.Period]ledger.Micros{ledger.Month: 100e6}}))
			}
			must(stockGateway(ctx, gateway, true))
			call, err := gateway.Books.Admit(ctx, ledger.Call{Holders: team, Held: 20e6})
			must(err)
			must(gateway.Books.Settle(ctx, call, ledger.Outcome{Amount: 12_500_000}))
			value = member.ActiveTeamID
		case "used":
			// The member and a bot used it, today and the days before, and a
			// certification did.
			keys := []gatewayadmin.NewKey{{Member: member.User.ID, Name: "team/member/opencode"}, {Bot: "revi", Name: "services/revi/a-name-as-long-as-a-convention-makes-them/team"}}
			for i, k := range keys {
				k.Request, k.Team = fmt.Sprint("used-", i), member.ActiveTeamID
				issued, _, err := gateway.CreateKey(ctx, k, owner.ID)
				must(err)
				for ago := range 3 {
					must(gateway.Ledger.Insert(ctx, endedCall(gateway.Books, now().AddDate(0, 0, -ago), ledger.Micros(1_250_000*(ago+1)*(2-i)), issued.Holders()...)))
				}
			}
			guess := endedCall(gateway.Books, now(), 500_000, ledger.Org(member.ActiveOrgID), ledger.Team(member.ActiveTeamID))
			guess.Usage, guess.Estimated = nil, true
			must(gateway.Ledger.Insert(ctx, guess))
			must(gateway.Usage.PutTrial(ctx, usage.Trial{ID: "one", Model: "mistral/deep:v4", Provider: "scw", Day: usage.DayOf(now(), time.UTC), Calls: 500, Spent: 1_210_000, Over: true}))
			must(gateway.Count(ctx))
		case "sameTeam":
			must(users.UpsertOrgMembership(ctx, identity.OrgMembership{UserID: owner.ID, OrgID: member.ActiveOrgID, Role: identity.OrgRoleMember, JoinedAt: now()}))
			must(users.UpsertMembership(ctx, identity.Membership{UserID: owner.ID, TeamID: member.ActiveTeamID, Role: identity.RoleMember, JoinedAt: now()}))
			_, err = users.PatchUser(ctx, owner.ID, identity.UserPatch{DefaultTeamID: &member.ActiveTeamID, DefaultOrgID: &member.ActiveOrgID})
			must(err)
		case "teamless":
			must(users.DeleteMembership(ctx, member.User.ID, member.ActiveTeamID))
			must(users.DeleteOrgMembership(ctx, member.User.ID, member.ActiveOrgID))
		case "config_editor", "config_curator":
			om, err := users.GetOrgMembership(ctx, member.User.ID, member.ActiveOrgID)
			must(err)
			om.Role = identity.OrgRoleMember
			must(users.UpsertOrgMembership(ctx, om))
			tm, err := users.GetMembership(ctx, member.User.ID, member.ActiveTeamID)
			must(err)
			tm.Role = identity.Role(command.Op)
			must(users.UpsertMembership(ctx, tm))
		case "mail":
			if link := mailbox.reset.Swap(nil); link != nil {
				value = *link
			} else {
				t.Fatal("missing reset mail")
			}
		default:
			t.Fatal("unknown fixture operation")
		}
		must(replies.Encode(value))
	}
}
