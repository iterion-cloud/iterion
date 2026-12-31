package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/agora"
	"github.com/iterion-cloud/iterion/pkg/agora/devicetoken"
	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/pat"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// agoraBackend is where an Agora scenario keeps its rows, and whether the
// accounts carry MFA records (ADR-191).
type agoraBackend struct {
	name     string
	records  bool
	users    identity.Store
	sessions auth.SessionStore
	pats     pat.Store
	devices  devicetoken.Store
	relay    agora.Store
	factors  mfa.Store
	acts     func(auth.ActKeyRing) *auth.CredentialActs
	backfill auth.Backfill
	// db is nil over memory.
	db *mongo.Database
}

func agoraMemory(records bool) agoraBackend {
	sessions, pats := auth.NewMemorySessionStore(), pat.NewMemoryStore()
	return agoraBackend{
		name: "memory", records: records, users: identity.NewMemoryStore(), sessions: sessions, pats: pats,
		devices: devicetoken.NewMemoryStore(), relay: agora.NewMemoryStore(), factors: mfa.NewMemoryStore(),
		acts:     func(ring auth.ActKeyRing) *auth.CredentialActs { return auth.NewMemoryCredentialActs(nil, ring, 0, 0) },
		backfill: auth.Backfill{Sessions: sessions, PATs: pats},
	}
}

// agoraMongo is a fresh database on the replica set the environment names.
func agoraMongo(t *testing.T) agoraBackend {
	t.Helper()
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(os.Getenv("ITERION_TEST_MONGO_URI")))
	agoraCheck(t, err)
	db := client.Database("iterion_agora_" + bson.NewObjectID().Hex())
	t.Cleanup(func() {
		drop, cancel := mongotest.TeardownCtx()
		defer cancel()
		_ = db.Drop(drop)
		_ = client.Disconnect(drop)
	})
	users, sessions, factors := identity.NewMongoStore(db), auth.NewMongoSessionStore(db), mfa.NewMongoStore(db)
	for _, ensure := range []func(context.Context) error{
		users.EnsureSchema, sessions.EnsureSchema, factors.EnsureSchema, auth.NewMongoCredentialActs(db, agoraRing(t), 0, 0).EnsureSchema,
		func(ctx context.Context) error { return pat.EnsureSchema(ctx, db) },
		func(ctx context.Context) error { return devicetoken.EnsureSchema(ctx, db) },
		agora.NewMongoStore(db).EnsureSchema,
	} {
		agoraCheck(t, ensure(ctx))
	}
	return agoraBackend{
		name: "mongo", users: users, sessions: sessions, pats: pat.NewMongoStore(db), devices: devicetoken.NewMongoStore(db), factors: factors,
		relay: agora.NewMongoStore(db), db: db,
		acts: func(ring auth.ActKeyRing) *auth.CredentialActs {
			return auth.NewMongoCredentialActs(db, ring, steadyActBudget, 0)
		},
		backfill: auth.Backfill{DB: db, Timeout: steadyActBudget},
	}
}

func agoraRing(t *testing.T) *secrets.KeyRingSealer {
	t.Helper()
	ring, err := secrets.NewKeyRingSealer(map[string][]byte{"fixture": make([]byte, 32)}, "fixture")
	agoraCheck(t, err)
	return ring
}

func agoraCheck(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// agoraBackends runs a scenario over memory and, with ITERION_TEST_MONGO_URI
// set, over Mongo, with MFA records and without. The scenarios of one test
// share its databases, each with accounts and an organisation of its own.
type agoraBackends struct{ mongo map[bool]agoraBackend }

func newAgoraBackends(t *testing.T) agoraBackends {
	t.Helper()
	b := agoraBackends{mongo: map[bool]agoraBackend{}}
	if os.Getenv("ITERION_TEST_MONGO_URI") != "" {
		b.mongo[false], b.mongo[true] = agoraMongo(t), agoraMongo(t)
	}
	return b
}

func (b agoraBackends) each(t *testing.T, run func(*testing.T, *agoraFixture)) {
	t.Helper()
	for _, records := range []bool{false, true} {
		backends := []agoraBackend{agoraMemory(records)}
		if m, ok := b.mongo[records]; ok {
			m.records = records
			backends = append(backends, m)
		}
		for _, backend := range backends {
			t.Run(fmt.Sprintf("%s, records %v", backend.name, records), func(t *testing.T) { run(t, newAgoraFixture(t, backend)) })
		}
	}
}

// agoraDevicesHook puts a scenario inside a store call, fails the calls, or
// loses the answer to one write that was made.
type agoraDevicesHook struct {
	devicetoken.Store
	before, after atomic.Pointer[func()]
	fail, lost    atomic.Pointer[error]
}

func (h *agoraDevicesHook) call(ctx context.Context, write func() error) error {
	if f := h.before.Swap(nil); f != nil {
		(*f)()
	}
	if e := h.fail.Load(); e != nil {
		return *e
	}
	err := write()
	if f := h.after.Swap(nil); f != nil {
		(*f)()
	}
	if e := h.lost.Swap(nil); e != nil {
		return *e
	}
	return err
}

func (h *agoraDevicesHook) Create(ctx context.Context, d devicetoken.Device) error {
	return h.call(ctx, func() error { return h.Store.Create(ctx, d) })
}

func (h *agoraDevicesHook) Renew(ctx context.Context, r devicetoken.Renewal) error {
	return h.call(ctx, func() error { return h.Store.Renew(ctx, r) })
}

func (h *agoraDevicesHook) TakeGrant(ctx context.Context, hash string, now time.Time) (devicetoken.Grant, error) {
	if e := h.fail.Load(); e != nil {
		return devicetoken.Grant{}, *e
	}
	return h.Store.TakeGrant(ctx, hash, now)
}

func (h *agoraDevicesHook) GetByTokenHash(ctx context.Context, hash string) (devicetoken.Device, error) {
	if e := h.fail.Load(); e != nil {
		return devicetoken.Device{}, *e
	}
	return h.Store.GetByTokenHash(ctx, hash)
}

// agoraUsersHook runs a scenario between the two passes of a removal from an
// organisation, or fails the reads of an account.
type agoraUsersHook struct {
	identity.Store
	beforeRemoval atomic.Pointer[func()]
	fail          atomic.Pointer[error]
}

func (h *agoraUsersHook) DeleteOrgMembership(ctx context.Context, userID, orgID string) error {
	if f := h.beforeRemoval.Swap(nil); f != nil {
		(*f)()
	}
	return h.Store.DeleteOrgMembership(ctx, userID, orgID)
}

func (h *agoraUsersHook) GetUser(ctx context.Context, id string) (identity.User, error) {
	if e := h.fail.Load(); e != nil {
		return identity.User{}, *e
	}
	return h.Store.GetUser(ctx, id)
}

// agoraSessionsHook runs a scenario right before an account's generation is
// raised.
type agoraSessionsHook struct {
	auth.SessionStore
	beforeRaise atomic.Pointer[func()]
}

func (h *agoraSessionsHook) RecordAccountRevocation(ctx context.Context, userID string, at time.Time, floorLinks bool) (int64, error) {
	if f := h.beforeRaise.Swap(nil); f != nil {
		(*f)()
	}
	return h.SessionStore.RecordAccountRevocation(ctx, userID, at, floorLinks)
}

type agoraLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *agoraLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *agoraLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// agoraFixture is a whole server — the routes, the middleware, the real auth
// service — with a member and an administrator of one organisation where
// Agora is on.
type agoraFixture struct {
	*testing.T
	agoraBackend
	s             *Server
	cfg           Config
	users         *agoraUsersHook
	sessions      *agoraSessionsHook
	devices       *agoraDevicesHook
	audit         *audit.MemoryStore
	log           *agoraLog
	member, admin auth.LoginResult
	// org and the two addresses are the fixture's own: scenarios share a
	// database.
	org, memberEmail, adminEmail string
	address                      atomic.Int64
}

var agoraTestLimits = agora.Limits{
	EntryBytes: 1 << 20, Wait: 30 * time.Second, RetentionDays: 45, RequestsPerMinute: 10000, TakesPerMinute: 1000,
	WaitsPerDevice: 8, OrganisationBytes: 1 << 30, DirectoryBytes: 1 << 20,
}

const (
	agoraVersions    = "/api/agora/versions"
	agoraDevicesPath = "/api/me/agora/devices"
	agoraExchange    = "/api/auth/agora/exchange"
)

func newAgoraFixture(t *testing.T, b agoraBackend, configure ...func(*Config)) *agoraFixture {
	t.Helper()
	ctx := t.Context()
	f := &agoraFixture{
		T: t, agoraBackend: b, users: &agoraUsersHook{Store: b.users}, sessions: &agoraSessionsHook{SessionStore: b.sessions},
		devices: &agoraDevicesHook{Store: b.devices}, audit: audit.NewMemoryStore(), log: &agoraLog{},
	}
	own := bson.NewObjectID().Hex()
	f.org, f.memberEmail, f.adminEmail = "agora-"+own, "owner-"+own+"@example.test", "admin-"+own+"@example.test"
	ring := agoraRing(t)
	logger := iterlog.New(iterlog.LevelTrace, f.log)
	acfg := auth.Config{Store: f.users, Sessions: f.sessions, Signer: mustSigner(t), SignupMode: auth.SignupOpen, RefreshTTL: time.Hour, Logger: logger,
		Risk: auth.RiskFunc(func(context.Context, auth.RiskInputs) (mfa.RiskSignals, error) { return 0, nil })}
	if b.records {
		var err error
		acfg.Records, err = auth.NewRecords(b.factors, ring, b.acts(ring), b.backfill, mfa.Options{})
		agoraCheck(t, err)
	}
	svc, err := auth.NewService(acfg)
	agoraCheck(t, err)
	cfg := cloudWalkConfig(t)
	cfg.DisableAuth, cfg.AuthService, cfg.AuthSigner = false, svc, acfg.Signer
	cfg.PATs, cfg.AgoraDevices, cfg.Audit, cfg.Sealer = b.pats, f.devices, f.audit, ring
	cfg.AgoraStore, cfg.AgoraLimits = b.relay, agoraTestLimits
	for _, apply := range configure {
		apply(&cfg)
	}
	f.cfg = cfg
	f.s = New(cfg, logger)
	t.Cleanup(func() {
		done, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = f.s.Shutdown(done)
	})

	register := func(email string) auth.LoginResult {
		res, err := svc.Register(ctx, email, fixturePassword, "Fixture", "", "ua", "ip")
		agoraCheck(t, err)
		return res
	}
	f.member, f.admin = register(f.memberEmail), register(f.adminEmail)
	yes := true
	u, err := f.users.GetUser(ctx, f.admin.User.ID)
	agoraCheck(t, err)
	patch := identity.UserPatch{IsSuperAdmin: &yes}
	if u.Provenance != nil {
		u.Provenance.SetPlatformRole(true, time.Now())
		patch.Provenance = u.Provenance
	}
	_, err = f.users.PatchUser(ctx, u.ID, patch)
	agoraCheck(t, err)
	seedOrg(t, f.s, f.org, f.org)
	f.openOrg(true)
	seedOrgRow(t, f.s, f.member.User.ID, f.org, identity.OrgRoleMember)
	seedOrgRow(t, f.s, f.admin.User.ID, f.org, identity.OrgRoleOwner)
	if b.records {
		now := time.Now().UTC().Truncate(time.Millisecond)
		agoraCheck(t, svc.ArmRecords(ctx, now, map[string]bool{f.admin.User.ID: true}))
		svc.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return now, now, true })
		svc.SetStepUpObserver(func() (time.Time, time.Time, bool) { return now, now, true })
	}
	f.member, f.admin = f.login(f.memberEmail), f.login(f.adminEmail)
	return f
}

func (f *agoraFixture) login(email string) auth.LoginResult {
	f.Helper()
	res, err := f.s.authSvc.Login(f.Context(), email, fixturePassword, "ua", "ip")
	agoraCheck(f.T, err)
	return res
}

// openOrg turns Agora on or off for the fixture's organisation.
func (f *agoraFixture) openOrg(on bool) {
	f.Helper()
	_, err := f.s.authStore().PatchOrg(f.Context(), f.org, identity.OrgPatch{AgoraEnabled: &on})
	agoraCheck(f.T, err)
}

// call sends one request through the whole handler, each from an address of
// its own so that no limiter answers for the route.
func (f *agoraFixture) call(bearer, method, path, body string, edit ...func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	n := f.address.Add(1)
	r.RemoteAddr = fmt.Sprintf("198.51.%d.%d:4000", n/250, n%250+1)
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	for _, e := range edit {
		e(r)
	}
	w := httptest.NewRecorder()
	f.s.Handler().ServeHTTP(w, r)
	return w
}

func agoraErrorCode(w *httptest.ResponseRecorder) string {
	var body struct {
		Code string `json:"error_code"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return body.Code
}

func (f *agoraFixture) want(w *httptest.ResponseRecorder, status int, code string) {
	f.Helper()
	if w.Code != status || agoraErrorCode(w) != code {
		f.Fatalf("answered %d %q, want %d %q", w.Code, agoraErrorCode(w), status, code)
	}
}

func agoraDecode[T any](t *testing.T, w *httptest.ResponseRecorder, status int) T {
	t.Helper()
	var v T
	if w.Code != status {
		t.Fatalf("answered %d, want %d for %T", w.Code, status, v)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

type agoraPending struct{ code, verifier string }

// agoraPair draws a PKCE verifier and its challenge.
func agoraPair() (verifier, challenge string) {
	raw, _, err := auth.GenerateRandomToken(32)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256([]byte(raw))
	return raw, base64.RawURLEncoding.EncodeToString(sum[:])
}

func (f *agoraFixture) approval(challenge, deviceID string) string {
	return fmt.Sprintf(`{"org_id":%q,"label":"laptop","code_challenge":%q,"device_id":%q}`, f.org, challenge, deviceID)
}

// approve is the browser's half: the member approves a device, or a new token
// for deviceID.
func (f *agoraFixture) approve(deviceID string) agoraPending {
	f.Helper()
	return f.approveAs(f.member, deviceID)
}

func (f *agoraFixture) approveAs(who auth.LoginResult, deviceID string) agoraPending {
	f.Helper()
	verifier, challenge := agoraPair()
	w := f.call(who.AccessToken, "POST", agoraDevicesPath, f.approval(challenge, deviceID))
	return agoraPending{code: agoraDecode[agoraApprovalView](f.T, w, http.StatusCreated).Code, verifier: verifier}
}

// redeem is the client's half.
func (f *agoraFixture) redeem(p agoraPending) *httptest.ResponseRecorder {
	return f.call("", "POST", agoraExchange, fmt.Sprintf(`{"code":%q,"code_verifier":%q}`, p.code, p.verifier))
}

func (f *agoraFixture) grant() agoraExchangeView {
	f.Helper()
	return f.grantTo(f.member)
}

func (f *agoraFixture) grantTo(who auth.LoginResult) agoraExchangeView {
	f.Helper()
	v := agoraDecode[agoraExchangeView](f.T, f.redeem(f.approveAs(who, "")), http.StatusCreated)
	f.alive(v.Token)
	return v
}

func (f *agoraFixture) alive(token string) {
	f.Helper()
	if w := f.call(token, "GET", agoraVersions, ""); w.Code != http.StatusOK {
		f.Fatalf("a live device token answers %d, want 200", w.Code)
	}
}

func (f *agoraFixture) dead(token string) {
	f.Helper()
	f.want(f.call(token, "GET", agoraVersions, ""), http.StatusUnauthorized, agoraTokenRefused)
}

// row is a device's row, revoked or not; ok is false when it is gone.
func (f *agoraFixture) row(id string) (d devicetoken.Device, ok bool) {
	f.Helper()
	d, err := f.devices.Get(f.Context(), id)
	if errors.Is(err, devicetoken.ErrNotFound) {
		return d, false
	}
	agoraCheck(f.T, err)
	return d, true
}
