package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/credpool"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/pat"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

type subscriptionPods struct {
	a, b  *Server
	actor auth.Identity
	hook  *interleavedActRing
}

func subscriptionCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("fixture operation failed (%T)", err)
	}
}

func newSubscriptionPods(t *testing.T, backend string) subscriptionPods {
	t.Helper()
	hook := &interleavedActRing{}
	if backend == "memory" {
		a, b, actor, _ := platformTestPods(t, "", nil, platformTestConfig{ring: hook, apiKeys: secrets.NewMemoryApiKeyStore()})
		a.oauthPending = secrets.NewMemoryOAuthPendingStore()
		b.oauthPending = a.oauthPending
		a.credPoolPledges = credpool.NewMemoryPledgeStore()
		b.credPoolPledges = a.credPoolPledges
		a.pats = pat.NewMemoryStore()
		b.pats = a.pats
		a.wirePATState()
		b.wirePATState()
		return subscriptionPods{a, b, actor, hook}
	}
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("requires disposable Mongo replica set")
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	subscriptionCheck(t, err)
	db := client.Database("iterion_subscription_" + bson.NewObjectID().Hex())
	t.Cleanup(func() {
		ctx, cancel := mongotest.TeardownCtx()
		defer cancel()
		_ = db.Drop(ctx)
		_ = client.Disconnect(ctx)
	})
	ring, err := secrets.NewKeyRingSealer(map[string][]byte{"fixture": make([]byte, 32)}, "fixture")
	subscriptionCheck(t, err)
	hook.ActKeyRing = ring
	subscriptionCheck(t, pat.EnsureSchema(ctx, db))
	signer := mustSigner(t)
	pod := func() *Server {
		users, session, factors := identity.NewMongoStore(db), auth.NewMongoSessionStore(db), mfa.NewMongoStore(db)
		acts := auth.NewMongoCredentialActs(db, hook, steadyActBudget, 0)
		oauth, pending := secrets.NewMongoOAuthStore(db), secrets.NewMongoOAuthPendingStore(db)
		for _, ensure := range []func(context.Context) error{users.EnsureSchema, session.EnsureSchema, factors.EnsureSchema, acts.EnsureSchema, oauth.EnsureSchema, pending.EnsureSchema} {
			subscriptionCheck(t, ensure(ctx))
		}
		records, err := auth.NewRecords(factors, ring, acts, auth.Backfill{DB: db, Sessions: session, Timeout: steadyActBudget}, mfa.Options{})
		subscriptionCheck(t, err)
		svc, err := auth.NewService(auth.Config{Store: users, Sessions: session, Signer: signer, SignupMode: auth.SignupOpen, Records: records, RefreshTTL: time.Hour})
		subscriptionCheck(t, err)
		return New(Config{AuthService: svc, AuthSigner: signer, PATs: pat.NewMongoStore(db), CredPoolPledges: credpool.NewMongoPledgeStore(db), ApiKeys: secrets.NewMemoryApiKeyStore(), OAuthForfait: oauth, OAuthPending: pending, Sealer: ring, WorkDir: t.TempDir(), SkipProjectRegistration: true}, iterlog.New(iterlog.LevelError, nil))
	}
	a, b := pod(), pod()
	original, err := a.authSvc.Register(ctx, fixtureEmail, fixturePassword, "Actor", "", "ua", "ip")
	subscriptionCheck(t, err)
	u, err := a.authStore().GetUser(ctx, original.User.ID)
	subscriptionCheck(t, err)
	enabled := true
	u.Provenance.SetPlatformRole(enabled, time.Now())
	_, err = a.authStore().PatchUser(ctx, u.ID, identity.UserPatch{IsSuperAdmin: &enabled, Provenance: u.Provenance})
	subscriptionCheck(t, err)
	actor, _ := subscriptionLogin(t, b)
	return subscriptionPods{a, b, actor, hook}
}

func subscriptionLogin(t *testing.T, s *Server) (auth.Identity, string) {
	t.Helper()
	session, err := s.authSvc.Login(t.Context(), fixtureEmail, fixturePassword, "ua", "ip")
	subscriptionCheck(t, err)
	id, err := s.signer.Verify(session.AccessToken)
	subscriptionCheck(t, err)
	return id, session.RefreshToken
}

func (p subscriptionPods) scopes(t *testing.T) map[string]string {
	t.Helper()
	if !p.actor.IsSuperAdmin || p.actor.TeamID == "" || p.actor.OrgID == "" || p.actor.SessionGeneration != 0 {
		t.Fatal("missing generation-zero actor or grants")
	}
	return map[string]string{"account": p.actor.UserID, "team": secrets.OrgOwnerKey(p.actor.TeamID), "org": secrets.OrgTierOwnerKey(p.actor.OrgID), "platform": secrets.PlatformOwnerKey}
}

func subscriptionRequest(ctx context.Context, rank int, body string) *http.Request {
	path := "/"
	if rank != 0 {
		path += "?rank=" + strconv.Itoa(rank)
	}
	return httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(body))
}

func subscriptionSave(t *testing.T, s *Server, slot oauthSlot, material string) {
	t.Helper()
	subscriptionCheck(t, s.oauthStore.Upsert(t.Context(), secrets.OAuthRecord{UserID: slot.Owner, Rank: slot.Rank, Kind: slot.Kind, SealedPayload: []byte(material)}))
}

func subscriptionRead(t *testing.T, s *Server, slot oauthSlot) secrets.OAuthRecord {
	t.Helper()
	row, err := s.resolveOAuthRecord(t.Context(), slot.Owner, slot.Kind, slot.Rank)
	subscriptionCheck(t, err)
	return row
}

func runRenewal(s *Server, ctx context.Context, slot oauthSlot, exchange oauthExchange) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.refreshOAuthConnection(w, subscriptionRequest(ctx, slot.Rank, ""), slot, exchange)
	return w
}

// Fail after the store obtained a claim, before a durable acknowledgment.
// The external issuer must see no call, even if a local write was attempted.
type failReservation struct{ secrets.OAuthStore }

func (s failReservation) ClaimRefresh(ctx context.Context, id, owner string, now, until time.Time) (bool, error) {
	ok, err := s.OAuthStore.ClaimRefresh(ctx, id, owner, now, until)
	if !ok || err != nil {
		return ok, err
	}
	return true, auth.ErrCredentialNotDurable
}

type noRenewalRead struct {
	secrets.OAuthStore
	t *testing.T
}

func (s noRenewalRead) Get(context.Context, string, secrets.OAuthKind) (secrets.OAuthRecord, error) {
	s.t.Fatal("replay looked up mutable primary")
	return secrets.OAuthRecord{}, nil
}
func (s noRenewalRead) ListByUser(context.Context, string) ([]secrets.OAuthRecord, error) {
	s.t.Fatal("replay looked up mutable chain")
	return nil, nil
}
func (s noRenewalRead) GetByID(context.Context, string) (secrets.OAuthRecord, error) {
	s.t.Fatal("replay looked up mutable target")
	return secrets.OAuthRecord{}, nil
}

// Inject a reconnect immediately after durable authorization, before
// the send. Keep the claim on purpose to isolate the version test.
type changedAfterClaim struct {
	secrets.OAuthStore
	b       *Server
	changed bool
}

func (s *changedAfterClaim) GetByID(ctx context.Context, id string) (secrets.OAuthRecord, error) {
	row, err := s.OAuthStore.GetByID(ctx, id)
	if !s.changed && err == nil && row.RefreshClaimOwner != "" && !credentialtx.InTransaction(ctx) {
		row.SealedPayload = []byte("replacement")
		s.changed = true
		err = s.b.oauthStore.Upsert(ctx, row)
	}
	return row, err
}

func TestOAuthReservationConformance(t *testing.T) {
	for _, backend := range []string{"memory", "mongo"} {
		t.Run(backend, func(t *testing.T) {
			pods := newSubscriptionPods(t, backend)
			for scope, owner := range pods.scopes(t) {
				for _, rank := range []int{0, 2} {
					t.Run(scope+"/"+strconv.Itoa(rank), func(t *testing.T) {
						slot := oauthSlot{owner, secrets.OAuthKindCodex, rank}
						for _, scenario := range []string{"race", "uncertain", "replace", "changed-before", "changed-after", "stale-version", "delete", "unacknowledged", "revoked-before", "revoked-after"} {
							t.Run(scenario, func(t *testing.T) { checkReservation(t, pods, slot, scenario) })
						}
					})
				}
			}
		})
	}
}

func checkReservation(t *testing.T, p subscriptionPods, slot oauthSlot, scenario string) {
	a, b := p.a, p.b
	id := p.actor
	var revoke func()
	if strings.HasPrefix(scenario, "revoked") {
		var refresh string
		id, refresh = subscriptionLogin(t, b)
		revoke = func() { subscriptionCheck(t, b.authSvc.Logout(t.Context(), refresh)) }
		if scenario == "revoked-before" {
			p.hook.before = revoke
		}
	}
	ctx := dispatchContext(t, id)
	var calls int
	never := func(context.Context, *secrets.OAuthRecord) error {
		t.Fatal("second renewal")
		return errors.New("unexpected renewal")
	}
	subscriptionSave(t, a, slot, "original")
	if scenario == "changed-before" {
		p.hook.before = func() { subscriptionSave(t, b, slot, "replacement") }
	}
	if scenario == "changed-after" {
		st := a.oauthStore
		a.oauthStore = &changedAfterClaim{OAuthStore: st, b: b}
		defer func() { a.oauthStore = st }()
	}
	if scenario == "unacknowledged" {
		st := a.oauthStore
		a.oauthStore = failReservation{st}
		defer func() { a.oauthStore = st }()
	}
	w := runRenewal(a, ctx, slot, func(exchange context.Context, row *secrets.OAuthRecord) error {
		calls++
		if credentialtx.InTransaction(exchange) || !slot.matches(*row) || string(row.SealedPayload) != "original" {
			t.Fatal("wrong rotation boundary or connection")
		}
		switch scenario {
		case "race":
			if response := runRenewal(b, dispatchContext(t, id), slot, never); response.Code != 409 {
				t.Fatalf("racing request status %d", response.Code)
			}
			if response := runRenewal(b, ctx, slot, never); response.Code != 202 {
				t.Fatalf("racing duplicate status %d", response.Code)
			}
			subscriptionCheck(t, b.oauthStore.SetAccountLabel(ctx, row.ID, "concurrent rename"))
		case "uncertain":
			return io.ErrUnexpectedEOF
		case "replace":
			subscriptionSave(t, b, slot, "replacement")
		case "stale-version":
			replacement := *row
			replacement.SealedPayload = []byte("replacement")
			subscriptionCheck(t, b.oauthStore.Upsert(ctx, replacement))
		case "delete":
			subscriptionCheck(t, b.oauthStore.Delete(ctx, row.ID))
		case "revoked-after":
			revoke()
		}
		row.SealedPayload = []byte("renewed")
		return nil
	})
	if scenario == "delete" {
		if _, err := b.oauthStore.GetByID(ctx, slot.id()); !errors.Is(err, secrets.ErrOAuthNotFound) || w.Code != 409 || calls != 1 {
			t.Fatalf("deleted slot status=%d calls=%d", w.Code, calls)
		}
	} else {
		got := subscriptionRead(t, b, slot)
		switch scenario {
		case "changed-before", "changed-after":
			if calls != 0 || w.Code != 409 || string(got.SealedPayload) != "replacement" {
				t.Fatalf("stale claim status %d calls %d", w.Code, calls)
			}
			if scenario == "changed-before" {
				if got.RefreshClaimOwner != "" {
					t.Fatal("wrong version reserved")
				}
				return
			}
		case "revoked-before", "unacknowledged":
			if scenario == "unacknowledged" && w.Code != 503 {
				t.Fatalf("missing reservation acknowledgment status=%d", w.Code)
			}
			if calls != 0 || w.Code < 400 || got.RefreshClaimOwner != "" || string(got.SealedPayload) != "original" || p.hook.before != nil {
				t.Fatalf("failed admission status=%d calls=%d", w.Code, calls)
			}
			return
		case "revoked-after":
			if calls != 1 || w.Code < 400 || string(got.SealedPayload) != "renewed" || strings.Contains(w.Body.String(), "account_label") {
				t.Fatalf("private completion status=%d calls=%d", w.Code, calls)
			}
			return
		case "replace", "stale-version":
			if calls != 1 || w.Code != 409 || string(got.SealedPayload) != "replacement" {
				t.Fatalf("replacement status=%d calls=%d", w.Code, calls)
			}
		case "uncertain":
			later := time.Now().Add(2 * secrets.RefreshClaimTTL)
			claimed, err := b.oauthStore.ClaimRefresh(ctx, slot.id(), "worker", later, later.Add(secrets.RefreshClaimTTL))
			if err != nil || claimed || w.Code != 503 || calls != 1 || string(got.SealedPayload) != "original" {
				t.Fatalf("uncertain renewal status=%d calls=%d", w.Code, calls)
			}
			if response := runRenewal(b, dispatchContext(t, id), slot, never); response.Code != 409 {
				t.Fatalf("restart status %d", response.Code)
			}
		default:
			if w.Code != 200 || calls != 1 || string(got.SealedPayload) != "renewed" || got.AccountLabel != "concurrent rename" {
				t.Fatalf("renewal status=%d calls=%d", w.Code, calls)
			}
		}
	}
	original := b.oauthStore
	b.oauthStore = noRenewalRead{original, t}
	defer func() { b.oauthStore = original }()
	if response := runRenewal(b, ctx, slot, never); response.Code != 202 || strings.Contains(response.Body.String(), "fingerprint") {
		t.Fatalf("replayed renewal status %d", response.Code)
	}
	for _, change := range []oauthSlot{{slot.Owner, slot.Kind, slot.Rank + 1}, {slot.Owner, secrets.OAuthKindClaudeCode, slot.Rank}, {secrets.PlatformOwnerKey, slot.Kind, slot.Rank}} {
		if change == slot {
			change.Owner = id.UserID
		}
		if response := runRenewal(b, ctx, change, never); response.Code != 422 {
			t.Fatalf("changed intent status %d", response.Code)
		}
	}
}

// Reverse the race in checkReservation. The second replica fully commits
// between the first one's receipt lookup and its actual claim. The first
// must re-read the receipt or report a stale snapshot, never call again.
func TestOAuthRefreshRaceConformance(t *testing.T) {
	for _, backend := range []string{"memory", "mongo"} {
		t.Run(backend, func(t *testing.T) {
			p := newSubscriptionPods(t, backend)
			for scope, owner := range p.scopes(t) {
				for _, rank := range []int{0, 2} {
					for _, scenario := range []string{"duplicate", "distinct"} {
						t.Run(scope+"/"+strconv.Itoa(rank)+"/"+scenario, func(t *testing.T) {
							slot := oauthSlot{owner, secrets.OAuthKindCodex, rank}
							subscriptionSave(t, p.a, slot, "original")
							first := dispatchContext(t, p.actor)
							second := first
							want := 202
							if scenario == "distinct" {
								second = dispatchContext(t, p.actor)
								want = 409
							}
							calls := 0
							p.hook.before = func() {
								res := runRenewal(p.b, second, slot, func(ctx context.Context, row *secrets.OAuthRecord) error {
									calls++
									if credentialtx.InTransaction(ctx) || !slot.matches(*row) {
										t.Fatal("wrong winner")
									}
									row.SealedPayload = []byte("renewed")
									row.RefreshNotBefore = nil
									return nil
								})
								if res.Code != 200 {
									t.Fatalf("winner status %d", res.Code)
								}
							}
							w := runRenewal(p.a, first, slot, func(context.Context, *secrets.OAuthRecord) error { t.Fatal("stale claim sent again"); return nil })
							got := subscriptionRead(t, p.a, slot)
							if calls != 1 || w.Code != want || string(got.SealedPayload) != "renewed" || got.RefreshClaimOwner != "" {
								t.Fatalf("loser status %d calls %d", w.Code, calls)
							}
						})
					}
				}
			}
		})
	}
}

// Local configuration and framing errors cannot spend a rotation. A
// transport error, even one whose cause resembles a local refusal, can.
func TestOAuthUnsentRenewal(t *testing.T) {
	for _, backend := range []string{"memory", "mongo"} {
		t.Run(backend, func(t *testing.T) {
			p := newSubscriptionPods(t, backend)
			for scope, owner := range p.scopes(t) {
				for _, kind := range []secrets.OAuthKind{secrets.OAuthKindCodex, secrets.OAuthKindClaudeCode} {
					t.Run(scope+"/"+string(kind), func(t *testing.T) {
						checkOAuthUnsent(t, p, oauthSlot{owner, kind, 2})
					})
				}
			}
		})
	}
}

func checkOAuthUnsent(t *testing.T, p subscriptionPods, slot oauthSlot) {
	payload := subscriptionPaste
	if slot.Kind == secrets.OAuthKindClaudeCode {
		payload = `{"claudeAiOauth":{"accessToken":"fixture","refreshToken":"fixture"}}`
	}
	sealed, err := secrets.SealOAuthPayload(p.a.sealer, slot.Owner, slot.Kind, []byte(payload))
	subscriptionCheck(t, err)
	subscriptionCheck(t, p.a.oauthStore.Upsert(t.Context(), secrets.OAuthRecord{UserID: slot.Owner, Rank: slot.Rank, Kind: slot.Kind, SealedPayload: sealed}))
	calls := 0
	subscriptionIssuer(t, p, &calls, nil)
	p.a.cfg.CodexOAuthClientID, p.a.cfg.AnthropicOAuthClientID = "", ""
	p.b.cfg.CodexOAuthClientID = "fixture"
	renew := func(s *Server, ctx context.Context, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		s.refreshOAuthForOwner(w, subscriptionRequest(ctx, slot.Rank, ""), slot.Owner, slot.Kind)
		if w.Code != want {
			t.Errorf("status %d, want %d", w.Code, want)
		}
	}
	original := subscriptionRead(t, p.b, slot)
	request := dispatchContext(t, p.actor)
	renew(p.a, request, 503)
	row := subscriptionRead(t, p.b, slot)
	if calls != 0 || !original.SameCredential(row) || row.RefreshClaimOwner != "" || row.RefreshNotBefore != nil {
		t.Error("pre-send failure changed the subscription or left a reservation")
	}
	renew(p.b, request, 202)
	if calls != 0 {
		t.Fatal("receipt replay sent an exchange")
	}
	renew(p.b, dispatchContext(t, p.actor), 200)
	if calls != 1 || original.SameCredential(subscriptionRead(t, p.a, slot)) {
		t.Fatal("new request could not renew on the configured replica")
	}
	calls = 0
	subscriptionIssuer(t, p, &calls, func() error { return secrets.ErrNotRefreshable })
	renew(p.b, dispatchContext(t, p.actor), 503)
	renew(p.a, dispatchContext(t, p.actor), 409)
	row = subscriptionRead(t, p.b, slot)
	if calls != 1 || !row.ManuallyReservedBy(row.RefreshClaimOwner) || row.NotRefreshable {
		t.Error("transport outcome was mistaken for a local refusal")
	}
}

// Fail the service-side read after majority acknowledgement, optionally
// preserving the owner on a changed revision to isolate the version guard.
type failedReservedRead struct {
	secrets.OAuthStore
	b       *Server
	replace bool
}

func (s failedReservedRead) GetByID(ctx context.Context, id string) (secrets.OAuthRecord, error) {
	row, err := s.OAuthStore.GetByID(ctx, id)
	if err != nil || credentialtx.InTransaction(ctx) || row.RefreshClaimOwner == "" {
		return row, err
	}
	if s.replace {
		row.SealedPayload = []byte("replacement")
		if err := s.b.oauthStore.Upsert(ctx, row); err != nil {
			return secrets.OAuthRecord{}, err
		}
	}
	return secrets.OAuthRecord{}, io.ErrUnexpectedEOF
}

func TestOAuthUnsentRead(t *testing.T) {
	for _, backend := range []string{"memory", "mongo"} {
		t.Run(backend, func(t *testing.T) {
			p := newSubscriptionPods(t, backend)
			store := p.a.oauthStore
			slot := oauthSlot{p.actor.UserID, secrets.OAuthKindCodex, 2}
			for _, replace := range []bool{false, true} {
				subscriptionSave(t, p.b, slot, "original")
				p.a.oauthStore = failedReservedRead{store, p.b, replace}
				w := runRenewal(p.a, dispatchContext(t, p.actor), slot, func(context.Context, *secrets.OAuthRecord) error {
					t.Fatal("sent despite failed read")
					return nil
				})
				row := subscriptionRead(t, p.b, slot)
				if w.Code != 503 {
					t.Fatalf("status %d, want 503", w.Code)
				}
				if replace {
					if !row.ManuallyReservedBy(row.RefreshClaimOwner) || string(row.SealedPayload) != "replacement" {
						t.Fatal("release changed the replacement")
					}
				} else if row.RefreshClaimOwner != "" || row.RefreshNotBefore != nil || string(row.SealedPayload) != "original" {
					t.Fatal("read failure stranded the original reservation")
				}
			}
		})
	}
}
