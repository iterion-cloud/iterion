package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

func platformReplicas(t *testing.T) (a, b *Server, admin auth.Identity, demote func()) {
	t.Helper()
	return platformReplicasWithDeclaration(t, "", nil)
}

func platformReplicasWithDeclaration(t *testing.T, declaredEmail string, pats auth.ProofStore) (a, b *Server, admin auth.Identity, demote func()) {
	t.Helper()
	return platformTestPods(t, declaredEmail, pats, platformTestConfig{})
}

type platformTestConfig struct {
	users     *identity.MemoryStore
	apiKeys   secrets.ApiKeyStore
	authOnly  bool
	providers orgsso.Store
	evidence  auth.ProvenanceEvidence
	ring      *interleavedActRing
	now       func() time.Time
	sessions  *exchangeSessionStore
	configure []func(*auth.Config)
	// factors wraps the shared memory factor store, to inject store
	// failures under the real auth service.
	factors func(*mfa.MemoryStore) mfa.Store
}

func platformTestPods(t *testing.T, declaredEmail string, pats auth.ProofStore, options platformTestConfig) (a, b *Server, admin auth.Identity, demote func()) {
	t.Helper()
	ring, err := secrets.NewKeyRingSealer(map[string][]byte{"fixture": make([]byte, 32)}, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	users, oauth := options.users, secrets.NewMemoryOAuthStore()
	if users == nil {
		users = identity.NewMemoryStore()
	}
	sessions := options.sessions
	if sessions == nil {
		sessions = &exchangeSessionStore{MemorySessionStore: auth.NewMemorySessionStore()}
	}
	var bindings auth.ActKeyRing = ring
	if hook := options.ring; hook != nil {
		hook.ActKeyRing = ring
		bindings = hook
	}
	memory, acts := mfa.NewMemoryStore(), auth.NewMemoryCredentialActs(nil, bindings, 0, 0)
	var factors mfa.Store = memory
	if options.factors != nil {
		factors = options.factors(memory)
	}
	signer := mustSigner(t)
	pod := func(bootstrapEmail string) *Server {
		rec, err := auth.NewRecords(factors, ring, acts, auth.Backfill{Sessions: sessions, PATs: pats, Evidence: options.evidence}, mfa.Options{Now: options.now})
		if err != nil {
			t.Fatal(err)
		}
		cfg := auth.Config{OrgSSO: options.providers, BootstrapAdminEmail: bootstrapEmail, Store: users, Sessions: sessions, Signer: signer, SignupMode: auth.SignupOpen, Records: rec, RefreshTTL: time.Hour,
			Risk: auth.RiskFunc(func(context.Context, auth.RiskInputs) (mfa.RiskSignals, error) { return 0, nil })}
		if options.authOnly && options.users != nil {
			cfg.Mailer = &recordingMailer{}
			cfg.PublicURL = "https://iterion.example"
		}
		for _, apply := range options.configure {
			apply(&cfg)
		}
		svc, err := auth.NewService(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if options.authOnly {
			// A synchronized clock cannot advance while an unrelated
			// filesystem watcher has a pending kernel read.
			s := &Server{mux: newRecordingMux(), authSvc: svc, signer: signer, oauthStore: oauth, sealer: ring, logger: iterlog.New(iterlog.LevelError, nil)}
			s.registerAuthRoutes()
			s.mux.HandleFunc("GET /api/runs", s.handleListRuns)
			return s
		}
		return New(Config{AuthService: svc, AuthSigner: signer, ApiKeys: options.apiKeys, OAuthForfait: oauth, Sealer: ring, WorkDir: t.TempDir(), SkipProjectRegistration: true}, iterlog.New(iterlog.LevelError, nil))
	}
	a, b = pod(""), pod(declaredEmail)
	ctx := t.Context()
	login, err := a.authSvc.Register(ctx, fixtureEmail, fixturePassword, "Actor", "", "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	set := func(value bool) {
		u, err := users.GetUser(ctx, login.User.ID)
		if err != nil {
			t.Fatal(err)
		}
		u.Provenance.SetPlatformRole(value, time.Now())
		if _, err = users.PatchUser(ctx, u.ID, identity.UserPatch{IsSuperAdmin: &value, Provenance: u.Provenance}); err != nil {
			t.Fatal(err)
		}
	}
	set(true)
	again, err := b.authSvc.Login(ctx, fixtureEmail, fixturePassword, "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	admin, err = signer.Verify(again.AccessToken)
	if err != nil || !admin.IsSuperAdmin {
		t.Fatal("missing administrative session")
	}
	return a, b, admin, func() { set(false) }
}

func TestPlatformRefreshBoundary(t *testing.T) {
	for _, scenario := range []string{"before", "after", "replay", "lost", "replace", "delete", "race"} {
		t.Run(scenario, func(t *testing.T) {
			a, b, admin, demote := platformReplicas(t)
			ctx, err := auth.WithActID(auth.WithIdentity(t.Context(), admin), "")
			if err != nil {
				t.Fatal(err)
			}
			const kind = secrets.OAuthKindCodex
			const user = secrets.PlatformOwnerKey
			slot := oauthSlot{user, kind, 0}
			rec := secrets.OAuthRecord{ID: secrets.OAuthRecordID(user, kind, 0), Kind: kind, UserID: user, SealedPayload: []byte("synthetic")}
			if err = a.oauthStore.Upsert(ctx, rec); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/admin/llm/oauth/codex/refresh", nil)
			calls := 0
			once := func(context.Context, *secrets.OAuthRecord) error {
				calls++
				t.Fatal("duplicate external exchange")
				return nil
			}

			if scenario == "before" {
				demote()
			}
			exchange := func(_ context.Context, row *secrets.OAuthRecord) error {
				calls++
				switch scenario {
				case "after":
					demote()
				case "replace":
					replacement := rec
					replacement.SealedPayload = []byte("replacement")
					if err := b.oauthStore.Upsert(ctx, replacement); err != nil {
						t.Fatal(err)
					}
				case "delete":
					if err := b.oauthStore.Delete(ctx, rec.ID); err != nil {
						t.Fatal(err)
					}
				case "lost":
					return errors.New("issuer disconnected")
				case "race":
					other, err := auth.WithActID(ctx, "")
					if err != nil {
						t.Fatal(err)
					}
					w := httptest.NewRecorder()
					b.refreshOAuthConnection(w, req.WithContext(other), slot, once)
					if w.Code != http.StatusConflict {
						t.Fatalf("concurrent renewal status %d", w.Code)
					}
				}
				row.SealedPayload = []byte("successor")
				return nil
			}
			response := httptest.NewRecorder()
			a.refreshOAuthConnection(response, req, slot, exchange)
			got, err := b.oauthStore.GetByID(ctx, rec.ID)
			if scenario == "delete" {
				if !errors.Is(err, secrets.ErrOAuthNotFound) || response.Code < 400 {
					t.Fatal("deleted grant resurrected")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "before":
				if calls != 0 || response.Code != 403 || got.RefreshClaimOwner != "" {
					t.Fatalf("authority refused too late status=%d calls=%d", response.Code, calls)
				}
			case "after":
				if calls != 1 || response.Code != 403 || string(got.SealedPayload) != "successor" {
					t.Fatalf("failed to finish privately status=%d calls=%d", response.Code, calls)
				}
			case "replace":
				if response.Code != 409 || string(got.SealedPayload) != "replacement" {
					t.Fatal("replacement was overwritten")
				}
			case "lost":
				now := time.Now().Add(2 * secrets.RefreshClaimTTL)
				if ok, err := b.oauthStore.ClaimRefresh(ctx, rec.ID, "sweep", now, now.Add(secrets.RefreshClaimTTL)); err != nil || ok || response.Code != 503 {
					t.Fatal("sweep can repeat uncertain exchange")
				}
			default:
				if calls != 1 || response.Code != 200 || string(got.SealedPayload) != "successor" {
					t.Fatalf("rotation status %d", response.Code)
				}
			}
			if scenario == "replay" || scenario == "lost" {
				w := httptest.NewRecorder()
				b.refreshOAuthConnection(w, req, slot, once)
				if w.Code != http.StatusAccepted {
					t.Fatalf("replayed intent status %d", w.Code)
				}
			}
		})
	}
}
