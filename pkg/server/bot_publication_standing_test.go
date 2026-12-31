package server

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Every participant on one pod uses its own Mongo client. Only the
// disposable database, signing fixture and clock are shared across pods.
func botEditorPods(t *testing.T, backend string, hook *interleavedActRing) (*Server, *Server) {
	t.Helper()
	if backend == "memory" {
		a, b, _, _ := platformTestPods(t, "", nil, platformTestConfig{authOnly: true, ring: hook})
		a.botSources = botsource.NewMemoryStore()
		b.botSources = a.botSources
		return a, b
	}
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("requires disposable Mongo replica set")
	}
	name := "iterion_bot_publication_" + uuid.NewString()
	ctx, cancel := mongotest.Ctx(t)
	t.Cleanup(cancel)
	ring, err := secrets.NewKeyRingSealer(map[string][]byte{"fixture": make([]byte, 32)}, "fixture")
	if err != nil {
		t.Fatal("unavailable test ring")
	}
	hook.ActKeyRing = ring
	signer := mustSigner(t)
	pod := func(bindings auth.ActKeyRing) *Server {
		client, err := mongo.Connect(options.Client().ApplyURI(uri))
		if err != nil {
			t.Fatal("Mongo client unavailable")
		}
		db := client.Database(name)
		t.Cleanup(func() {
			ctx, cancel := mongotest.TeardownCtx()
			defer cancel()
			if bindings == hook {
				_ = db.Drop(ctx)
			}
			_ = client.Disconnect(ctx)
		})
		users, sessions := identity.NewMongoStore(db), auth.NewMongoSessionStore(db)
		factors, acts := mfa.NewMongoStore(db), auth.NewMongoCredentialActs(db, bindings, steadyActBudget, 0)
		bots := botsource.NewMongoStore(db)
		for _, ensure := range []func(context.Context) error{users.EnsureSchema, sessions.EnsureSchema, factors.EnsureSchema, acts.EnsureSchema, bots.EnsureSchema} {
			if err := ensure(ctx); err != nil {
				t.Fatalf("cannot prepare schema (%T)", err)
			}
		}
		records, err := auth.NewRecords(factors, ring, acts, auth.Backfill{DB: db, Sessions: sessions, Timeout: steadyActBudget}, mfa.Options{})
		if err != nil {
			t.Fatal("cannot create records")
		}
		svc, err := auth.NewService(auth.Config{Store: users, Sessions: sessions, Signer: signer, SignupMode: auth.SignupOpen, Records: records, RefreshTTL: time.Hour})
		if err != nil {
			t.Fatal("cannot start auth")
		}
		s := &Server{mux: newRecordingMux(), authSvc: svc, signer: signer, sealer: ring, logger: iterlog.Nop(), botSources: bots}
		s.registerAuthRoutes()
		return s
	}
	return pod(hook), pod(ring)
}

// Abort after staging the row and its history, or withdraw the editor's
// grant after commit and before the result can be disclosed.
type observedBotUpdate struct {
	botsource.Store
	staged bool
	after  func()
}

func (s *observedBotUpdate) Update(ctx context.Context, row botsource.BotSource) (botsource.BotSource, error) {
	row, err := s.Store.Update(ctx, row)
	if err != nil {
		return row, err
	}
	s.staged = credentialtx.InTransaction(ctx)
	if s.after != nil {
		credentialtx.AfterCommit(ctx, s.after)
		return row, nil
	}
	return row, botsource.ErrVersionConflict
}

func TestBotPublicationStanding(t *testing.T) {
	for _, backend := range []string{"memory", "mongo"} {
		t.Run(backend, func(t *testing.T) {
			hook := &interleavedActRing{}
			a, b := botEditorPods(t, backend, hook)
			f := &policyFixture{T: t, a: a, b: b}
			ctx := store.WithTenant(t.Context(), "tx")
			login, err := b.authSvc.Register(ctx, policyMemberEmail, fixturePassword, "Editor", "", "ua", "ip")
			if err != nil {
				t.Fatal("cannot register editor")
			}
			seedOrg(t, b, "ox", "org-x")
			seedTeamInOrg(t, b, "tx", "ox")
			seedTeamGrant(t, b, login.User.ID, "tx", identity.RoleAdmin)
			seedOrgRow(t, b, login.User.ID, "ox", identity.OrgRoleAdmin)
			at := time.Now().UTC().Truncate(time.Millisecond)
			for _, s := range []*Server{a, b} {
				s.registerBotSourceRoutes()
				if err := s.authSvc.ArmRecords(ctx, at, map[string]bool{}); err != nil {
					t.Fatal("records unavailable")
				}
				observe := func() (time.Time, time.Time, bool) { return at, at, true }
				s.authSvc.SetEnforcementObserver(observe)
				s.authSvc.SetStepUpObserver(observe)
			}
			read := func(row botsource.BotSource, version int) {
				t.Helper()
				current, err := b.botSources.Get(ctx, row.ID)
				if err != nil || current.Version != version {
					t.Fatalf("bot changed, expected version %d", version)
				}
				if _, err = b.botSources.GetByVersion(ctx, "tx", row.ID, version+1); !errors.Is(err, botsource.ErrNotFound) {
					t.Fatal("aborted history committed")
				}
			}
			base := credBundle(credBotMain, credBotManifest)
			routed := credBundle(credBotMain, credBotManifest+"routing:\n  strict: true\n")
			target := botFixtureRow(t, b, "tx", "existing", base)
			body := putBundleBody(t, target, routed)
			access := login.AccessToken
			abort := &observedBotUpdate{Store: a.botSources}
			a.botSources = abort
			f.do(a, access, "PUT", botPath+"existing", body, 409)
			if !abort.staged {
				t.Fatal("write did not stage inside the standing transaction")
			}
			a.botSources = abort.Store
			read(target, 1)
			// A concurrent edit changes the row the removal would publish.
			hook.before = func() { botFixtureRow(t, b, botsource.PlatformTenantID, "existing", routed) }
			f.do(a, access, "DELETE", botPath+"existing", "", 409)
			if hook.before != nil {
				t.Fatal("fallback movement did not run")
			}
			read(target, 1)
			platformCtx := store.WithTenant(ctx, botsource.PlatformTenantID)
			fallback, err := b.botSources.GetBySlug(platformCtx, botsource.PlatformTenantID, target.Slug)
			if err != nil {
				t.Fatal("missing fallback")
			}
			hook.before = func() {
				fallback.Files = base
				if _, err := b.botSources.Update(platformCtx, fallback); err != nil {
					t.Fatal("cannot republish fallback")
				}
			}
			f.do(a, access, "DELETE", botPath+"existing", "", 409)
			if hook.before != nil {
				t.Fatal("fallback version movement did not run")
			}
			read(target, 1)
			// Even an unpinned request cannot delete a revision the
			// authorization decision did not read.
			moved := botFixtureRow(t, b, "tx", "moved", base)
			hook.before = func() {
				moved.Files = routed
				if _, err := b.botSources.Update(ctx, moved); err != nil {
					t.Fatal("cannot advance target")
				}
			}
			f.do(a, access, "DELETE", botPath+"moved", "", 409)
			if hook.before != nil {
				t.Fatal("target movement did not run")
			}
			read(moved, 2)
			// A successful publication before demotion is durable. In the
			// opposite order do not retry under the independent org grant.
			before, err := a.authStore().GetUser(ctx, login.User.ID)
			if err != nil {
				t.Fatal("missing actor")
			}
			w := f.do(a, access, "PUT", botPath+"existing", body, 200)
			after, err := b.authStore().GetUser(ctx, login.User.ID)
			if err != nil || after.Touch <= before.Touch || before.CredentialVersion != after.CredentialVersion {
				t.Fatal("publication did not touch only the actor counter")
			}
			read(target, 2)
			act := w.Header().Get("Idempotency-Key")
			again := policyResult[map[string]any](t, f.do(b, access, "PUT", botPath+"existing", body, 200, "Idempotency-Key", act))
			if act == "" || len(again) != 2 || again["done"] != true || again["act_id"] != act {
				t.Fatal("stored publication repeated")
			}
			live, err := b.botSources.Get(ctx, target.ID)
			if err != nil {
				t.Fatal("missing live version")
			}
			hook.before = func() { seedTeamGrant(t, b, login.User.ID, "tx", identity.RoleMember) }
			f.do(a, access, "PUT", botPath+"existing", putBundleBody(t, live, base), 403)
			if hook.before != nil {
				t.Fatal("grant movement did not run")
			}
			read(target, 2)
			// A newly admitted action may use the remaining organization grant.
			f.do(b, access, "PUT", botPath+"existing", putBundleBody(t, live, base), 200)
			read(target, 3)

			// A later loss of the remaining grant cannot roll back a
			// committed edit. It must still withhold the response body.
			live, err = b.botSources.Get(ctx, target.ID)
			if err != nil {
				t.Fatal("missing third version")
			}
			withdrawn := false
			a.botSources = &observedBotUpdate{Store: a.botSources, after: func() {
				seedOrgRow(t, b, login.User.ID, "ox", identity.OrgRoleMember)
				withdrawn = true
			}}
			out := f.do(a, access, "PUT", botPath+"existing", putBundleBody(t, live, routed), 403)
			if !withdrawn || policyResult[botSourceView](t, out).Files != nil {
				t.Fatal("disclosed files after role loss")
			}
			read(target, 4)
		})
	}
}
