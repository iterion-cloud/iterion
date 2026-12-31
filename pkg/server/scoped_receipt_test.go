package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/credpool"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// Two services, one receipt history. The caller deliberately has a different
// active organization from the one that owns the donor pool.
func receiptPods(t *testing.T, backend string) (*policyFixture, auth.Identity) {
	t.Helper()
	f := &policyFixture{T: t}
	if backend == "memory" {
		f.a, f.b, _, _ = platformTestPods(t, "", nil, platformTestConfig{authOnly: true})
		f.a.apiKeys = secrets.NewMemoryApiKeyStore()
		f.a.genericSecrets = secrets.NewMemoryGenericSecretStore()
		f.a.credPoolPools = credpool.NewMemoryPoolStore()
		f.a.credPoolPledges = credpool.NewMemoryPledgeStore()
		f.a.credPoolAttachments = credpool.NewMemoryAttachmentStore()
		f.b.apiKeys, f.b.genericSecrets = f.a.apiKeys, f.a.genericSecrets
		f.b.credPoolPools, f.b.credPoolPledges, f.b.credPoolAttachments = f.a.credPoolPools, f.a.credPoolPledges, f.a.credPoolAttachments
	} else {
		uri := os.Getenv("ITERION_TEST_MONGO_URI")
		if uri == "" {
			t.Skip("requires disposable Mongo replica set")
		}
		ctx, cancel := mongotest.Ctx(t)
		defer cancel()
		ring, err := secrets.NewKeyRingSealer(map[string][]byte{"fixture": make([]byte, 32)}, "fixture")
		subscriptionCheck(t, err)
		signer := mustSigner(t)
		name := "receipt_" + uuid.NewString()
		pod := func(drop bool) *Server {
			client, err := mongo.Connect(options.Client().ApplyURI(uri))
			subscriptionCheck(t, err)
			db := client.Database(name)
			t.Cleanup(func() {
				ctx, cancel := mongotest.TeardownCtx()
				defer cancel()
				if drop {
					_ = db.Drop(ctx)
				}
				_ = client.Disconnect(ctx)
			})
			users, sessions := identity.NewMongoStore(db), auth.NewMongoSessionStore(db)
			factors, acts := mfa.NewMongoStore(db), auth.NewMongoCredentialActs(db, ring, steadyActBudget, 0)
			keys, generic := secrets.NewMongoApiKeyStore(db), secrets.NewMongoGenericSecretStore(db)
			oauth := secrets.NewMongoOAuthStore(db)
			subscriptionCheck(t, credpool.EnsureSchema(ctx, db))
			for _, ensure := range []func(context.Context) error{users.EnsureSchema, sessions.EnsureSchema, factors.EnsureSchema, acts.EnsureSchema, keys.EnsureSchema, generic.EnsureSchema, oauth.EnsureSchema} {
				subscriptionCheck(t, ensure(ctx))
			}
			records, err := auth.NewRecords(factors, ring, acts, auth.Backfill{DB: db, Sessions: sessions, Timeout: steadyActBudget}, mfa.Options{})
			subscriptionCheck(t, err)
			svc, err := auth.NewService(auth.Config{Store: users, Sessions: sessions, Signer: signer, SignupMode: auth.SignupOpen, Records: records, RefreshTTL: time.Hour})
			subscriptionCheck(t, err)
			s := &Server{mux: newRecordingMux(), authSvc: svc, signer: signer, sealer: ring, logger: iterlog.Nop(), apiKeys: keys, genericSecrets: generic, oauthStore: oauth, credPoolPools: credpool.NewMongoPoolStore(db), credPoolPledges: credpool.NewMongoPledgeStore(db), credPoolAttachments: credpool.NewMongoAttachmentStore(db)}
			s.registerAuthRoutes()
			return s
		}
		f.a, f.b = pod(true), pod(false)
	}
	ctx := t.Context()
	login, err := f.a.authSvc.Register(ctx, policyMemberEmail, fixturePassword, "Member", "", "ua", "ip")
	subscriptionCheck(t, err)
	seedOrg(t, f.a, "ox", "org-x")
	seedTeamInOrg(t, f.a, "tx", "ox")
	seedTeamGrant(t, f.a, login.User.ID, "tx", identity.RoleAdmin)
	seedOrgRow(t, f.a, login.User.ID, "ox", identity.OrgRoleAdmin)
	for _, s := range []*Server{f.a, f.b} {
		s.registerBYOKRoutes()
		s.registerGenericSecretRoutes()
		s.registerOrgCredentialRoutes()
		at := time.Now().UTC().Truncate(time.Millisecond)
		observe := func() (time.Time, time.Time, bool) { return at, at, true }
		subscriptionCheck(t, s.authSvc.ArmRecords(ctx, at, map[string]bool{}))
		s.authSvc.SetEnforcementObserver(observe)
		s.authSvc.SetStepUpObserver(observe)
	}
	f.member = login
	actor, err := f.b.signer.Verify(login.AccessToken)
	subscriptionCheck(t, err)
	if actor.OrgID == "ox" || actor.IsSuperAdmin {
		t.Fatal("expected actor outside the active organization without platform authority")
	}
	return f, actor
}

func checkRemovalDone(t *testing.T, w *httptest.ResponseRecorder, act string) {
	t.Helper()
	var reply map[string]any
	if w.Code != 200 || act == "" || json.Unmarshal(w.Body.Bytes(), &reply) != nil || len(reply) != 2 || reply["done"] != true || reply["act_id"] != act || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected a safe receipt, status %d, want 200", w.Code)
	}
}

func TestScopedRemovalConformance(t *testing.T) {
	for _, backend := range []string{"memory", "mongo"} {
		t.Run(backend, func(t *testing.T) {
			f, actor := receiptPods(t, backend)
			for _, base := range []string{"/api/me/", "/api/teams/tx/", "/api/orgs/ox/"} {
				for typ, body := range map[string]string{"api-keys": storedKeyBody, "secrets": storedGenericBody} {
					if base == "/api/orgs/ox/" && typ == "secrets" {
						continue
					}
					t.Run(base+typ, func(t *testing.T) {
						sub := &policyFixture{T: t}
						access := f.member.AccessToken
						path := base + typ
						created := sub.do(f.a, access, "POST", path, body, 200, tenantScopeHeader, "tx")
						key := policyResult[struct{ ID string }](t, created).ID
						if key == "" {
							t.Fatal("missing row identity")
						}
						target := path + "/" + key
						if base == "/api/me/" {
							// The same outsider-tenant lookup must be
							// indistinguishable from a genuine miss.
							hidden := sub.do(f.b, access, "DELETE", target, "", 404, tenantScopeHeader, actor.TeamID)
							missing := sub.do(f.a, access, "DELETE", target+"-absent", "", 404, tenantScopeHeader, actor.TeamID)
							if hidden.Body.String() != missing.Body.String() {
								t.Fatal("tenant filter leaked resource existence")
							}
							sub.do(f.a, access, "DELETE", target, "", 404, tenantScopeHeader, actor.TeamID, "Idempotency-Key", hidden.Header().Get("Idempotency-Key"))
						}
						gone := sub.do(f.a, access, "DELETE", target, "", 204, tenantScopeHeader, "tx")
						act := gone.Header().Get("Idempotency-Key")
						retry := []string{tenantScopeHeader, "tx", "Idempotency-Key", act}
						checkRemovalDone(t, sub.do(f.b, access, "DELETE", target, "", 200, retry...), act)
						sub.do(f.b, access, "DELETE", target+"-other", "", 422, retry...)
						sub.do(f.b, access, "DELETE", target, "", 422, tenantScopeHeader, "tx", "Idempotency-Key", created.Header().Get("Idempotency-Key"))
						if base == "/api/teams/tx/" {
							sub.do(f.b, access, "DELETE", "/api/me/"+typ+"/"+key, "", 422, tenantScopeHeader, actor.TeamID, "Idempotency-Key", act)
						}
						absent := sub.do(f.a, access, "DELETE", target, "", 404, tenantScopeHeader, "tx")
						sub.do(f.b, access, "DELETE", target, "", 404, tenantScopeHeader, "tx", "Idempotency-Key", absent.Header().Get("Idempotency-Key"))
					})
				}
			}
			t.Run("pool", func(t *testing.T) { checkPoolReceipts(t, f, actor) })
		})
	}
}

func checkPoolReceipts(t *testing.T, f *policyFixture, actor auth.Identity) {
	ctx := t.Context()
	user := credpool.Pool{ID: "pool", OwnerType: credpool.PoolOwnerUser, OwnerID: actor.UserID, Enabled: true}
	org := credpool.Pool{ID: "org", OwnerType: credpool.PoolOwnerOrg, OrgID: "ox", OwnerID: "ox", Enabled: true}
	for _, pool := range []credpool.Pool{user, org} {
		subscriptionCheck(t, f.a.credPoolPools.Upsert(ctx, pool))
	}
	request := func(ctx context.Context, h http.HandlerFunc, pool, pledge, source, query string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, "DELETE", "/"+query, nil)
		req.SetPathValue("id", pool)
		req.SetPathValue("pledge", pledge)
		req.SetPathValue("source", source)
		ref := "anthropic"
		if source == "oauth" {
			ref = "codex"
		}
		req.SetPathValue("ref", ref)
		w := httptest.NewRecorder()
		h(w, req)
		return w
	}
	t.Run("insert-during-selection", func(t *testing.T) {
		original := f.a.credPoolPledges
		defer func() { f.a.credPoolPledges = original }()
		id := credpool.APIKeyPledgeID(actor.UserID, "anthropic", "other")
		f.a.credPoolPledges = &insertDuringSelection{PledgeStore: original, after: func() {
			subscriptionCheck(t, f.b.credPoolPledges.Upsert(ctx, credpool.Pledge{ID: id, PoolID: org.ID, UserID: actor.UserID, Credential: credpool.Credential{Source: credpool.SourceAPIKey, Ref: "anthropic", KeyID: "other"}, Enabled: true}))
		}}
		act := dispatchContext(t, actor)
		w := request(act, f.a.handleDeleteMyPledge, "", "", "api_key", "")
		if w.Code != 409 {
			t.Fatalf("status %d, want 409", w.Code)
		}
		_, err := f.b.credPoolPledges.Get(ctx, id)
		subscriptionCheck(t, err)
		if request(act, f.b.handleDeleteMyPledge, "", "", "api_key", "").Code != 204 {
			t.Fatal("failed selection recorded a successful withdrawal")
		}
	})
	t.Run("withdraw", func(t *testing.T) {
		for _, source := range []credpool.CredentialSource{credpool.SourceOAuth, credpool.SourceAPIKey} {
			ref, key := "codex", ""
			if source == credpool.SourceAPIKey {
				ref, key = "anthropic", "k1"
			}
			p := credpool.Pledge{ID: credpool.PledgeID(actor.UserID, source, ref, key), PoolID: org.ID, UserID: actor.UserID, Credential: credpool.Credential{Source: source, Ref: ref, KeyID: key}, Enabled: true}
			act := dispatchContext(t, actor)
			withdraw := func(ctx context.Context, s *Server, query string) *httptest.ResponseRecorder {
				return request(ctx, s.handleDeleteMyPledge, "", "", string(source), query)
			}
			if withdraw(act, f.a, "").Code != 204 {
				t.Fatal("missing pledge did not acknowledge withdrawal")
			}
			subscriptionCheck(t, f.b.credPoolPledges.Upsert(ctx, p))
			checkRemovalDone(t, withdraw(act, f.b, ""), auth.ActID(act))
			_, err := f.a.credPoolPledges.Get(ctx, p.ID)
			subscriptionCheck(t, err)
			remove := dispatchContext(t, actor)
			if withdraw(remove, f.a, "").Code != 204 {
				t.Fatal("existing pledge did not acknowledge withdrawal")
			}
			if _, err := f.a.credPoolPledges.Get(ctx, p.ID); !errors.Is(err, credpool.ErrNotFound) {
				t.Fatal("pledge survived withdrawal")
			}
			subscriptionCheck(t, f.b.credPoolPledges.Upsert(ctx, p))
			if source == credpool.SourceAPIKey {
				other := p
				other.KeyID = "k2"
				other.ID = credpool.PledgeID(actor.UserID, source, ref, other.KeyID)
				subscriptionCheck(t, f.b.credPoolPledges.Upsert(ctx, other))
				if withdraw(dispatchContext(t, actor), f.a, "").Code != 400 {
					t.Fatal("ambiguous selector admitted")
				}
				if withdraw(remove, f.b, "?key_id=k1").Code != 422 {
					t.Fatal("changed selector recovered the old receipt")
				}
				checkRemovalDone(t, withdraw(remove, f.b, ""), auth.ActID(remove))
				explicit := dispatchContext(t, actor)
				if withdraw(explicit, f.a, "?key_id=k2").Code != 204 {
					t.Fatal("explicit selector rejected")
				}
				checkRemovalDone(t, withdraw(explicit, f.b, "?key_id=k2"), auth.ActID(explicit))
			}
			checkRemovalDone(t, withdraw(remove, f.b, ""), auth.ActID(remove))
			_, err = f.a.credPoolPledges.Get(ctx, p.ID)
			subscriptionCheck(t, err)
			byID := dispatchContext(t, actor)
			if request(byID, f.a.handleDeleteMyPledgeByID, "", p.ID, "", "").Code != 204 {
				t.Fatal("withdrawal by ID rejected")
			}
			checkRemovalDone(t, request(byID, f.b.handleDeleteMyPledgeByID, "", p.ID, "", ""), auth.ActID(byID))
			if request(dispatchContext(t, actor), f.b.handleDeleteMyPledgeByID, "", p.ID, "", "").Code != 404 {
				t.Fatal("absent ID accepted without receipt")
			}
			// Losing the donor grant closes both address forms, even
			// while the same actor still belongs to the active org.
			subscriptionCheck(t, f.b.authStore().DeleteOrgMembership(ctx, actor.UserID, org.OrgID))
			byIDStatus := request(byID, f.a.handleDeleteMyPledgeByID, "", p.ID, "", "").Code
			pairStatus := withdraw(remove, f.a, "").Code
			seedOrgRow(t, f.a, actor.UserID, org.OrgID, identity.OrgRoleAdmin)
			if byIDStatus != 403 || pairStatus != 403 {
				t.Fatal("withdrawal replay ignored the donor organization")
			}
		}
	})
	t.Run("import", func(t *testing.T) {
		act := dispatchContext(t, actor)
		ingest := func(s *Server, value, model string) *httptest.ResponseRecorder {
			wire, err := json.Marshal(poolImportRequest{Source: "codex", CredentialsJSON: value, Model: model})
			subscriptionCheck(t, err)
			req := httptest.NewRequestWithContext(act, "POST", "/", strings.NewReader(string(wire)))
			req.SetPathValue("id", user.ID)
			w := httptest.NewRecorder()
			s.handleImportPoolEntry(w, req)
			return w
		}
		if ingest(f.a, subscriptionPaste, "").Code != 200 {
			t.Fatal("import rejected")
		}
		slot := oauthSlot{actor.UserID, secrets.OAuthKindCodex, 0}
		first := subscriptionRead(t, f.b, slot)
		t.Cleanup(func() { _ = f.a.credPoolPledges.Delete(ctx, credpool.OAuthPledgeID(actor.UserID, "codex")) })
		if ingest(f.b, subscriptionPaste, "another-model").Code != 422 {
			t.Fatal("changed public input accepted")
		}
		checkRemovalDone(t, ingest(f.b, strings.Replace(subscriptionPaste, "synthetic", "other-synthetic", 1), ""), auth.ActID(act))
		// A later move must not mask a successful import or move
		// the new pledge back to the original pool.
		id := credpool.OAuthPledgeID(actor.UserID, "codex")
		row, err := f.b.credPoolPledges.Get(ctx, id)
		subscriptionCheck(t, err)
		row.PoolID = org.ID
		subscriptionCheck(t, f.b.credPoolPledges.Upsert(ctx, row))
		checkRemovalDone(t, ingest(f.b, subscriptionPaste, ""), auth.ActID(act))
		row, err = f.a.credPoolPledges.Get(ctx, id)
		if err != nil || row.PoolID != org.ID {
			t.Fatal("receipt moved a new pledge")
		}
		if !first.SameCredential(subscriptionRead(t, f.a, slot)) {
			t.Fatal("receipt changed stored material")
		}
	})
	t.Run("entry", func(t *testing.T) {
		act := dispatchContext(t, actor)
		id := credpool.OAuthPledgeID(actor.UserID, "codex")
		subscriptionCheck(t, f.a.credPoolPledges.Upsert(ctx, credpool.Pledge{ID: id, PoolID: user.ID, UserID: actor.UserID, Credential: credpool.Credential{Source: credpool.SourceOAuth, Ref: "codex"}, Enabled: true}))
		if request(act, f.a.handleDeletePoolEntry, user.ID, id, "", "").Code != 200 {
			t.Fatal("entry deletion failed")
		}
		checkRemovalDone(t, request(act, f.b.handleDeletePoolEntry, user.ID, id, "", ""), auth.ActID(act))
		if request(act, f.b.handleDeletePoolEntry, org.ID, id, "", "").Code != 422 {
			t.Fatal("receipt changed pools")
		}
	})
	for _, p := range []credpool.Pool{user, org} {
		t.Run("delete-"+p.ID, func(t *testing.T) {
			act := dispatchContext(t, actor)
			if request(act, f.a.handleDeletePool, p.ID, "", "", "").Code != 200 {
				t.Fatal("pool deletion failed")
			}
			checkRemovalDone(t, request(act, f.b.handleDeletePool, p.ID, "", "", ""), auth.ActID(act))
			if p.ID == org.ID {
				seedOrgRow(t, f.b, actor.UserID, "ox", identity.OrgRoleMember)
				if request(act, f.a.handleDeletePool, p.ID, "", "", "").Code != 403 {
					t.Fatal("former manager recovered a protected receipt")
				}
			}
		})
	}
}

// Simulate a second writer publishing after the original empty selection.
type insertDuringSelection struct {
	credpool.PledgeStore
	after func()
}

func (s *insertDuringSelection) ListByUser(ctx context.Context, user string) ([]credpool.Pledge, error) {
	rows, err := s.PledgeStore.ListByUser(ctx, user)
	if s.after != nil {
		s.after()
		s.after = nil
	}
	return rows, err
}
