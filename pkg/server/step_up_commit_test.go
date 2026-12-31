package server

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/pat"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// steadyActBudget is the time the MongoDB fixtures give an act, its retries
// included. Their tests judge what an act decides: no loaded machine gets
// there, so running out of time never reads as a verdict. A test that stalls
// the set keeps the budget it waits for.
const steadyActBudget = time.Minute

// Independent clients, including the stores a callback uses in its
// transaction. Only the issuer, key ring and pending flow backend are shared.
func stepUpMongoPods(t *testing.T, uri string, budget time.Duration, configure ...func(*auth.Config)) (*policyFixture, *mongo.Database) {
	t.Helper()
	ctx := t.Context()
	name := "iterion_step_up_" + bson.NewObjectID().Hex()
	ring, err := secrets.NewKeyRingSealer(map[string][]byte{"fixture": make([]byte, 32)}, "fixture")
	if err != nil {
		t.Fatal("fixture setup")
	}
	signer := mustSigner(t)
	f := &policyFixture{T: t, known: true}
	pod := func(drop bool) (*Server, *mongo.Database) {
		client, e := mongo.Connect(options.Client().ApplyURI(uri))
		if e != nil {
			t.Fatal("MongoDB client unavailable")
		}
		db := client.Database(name)
		t.Cleanup(func() {
			teardown, cancel := mongotest.TeardownCtx()
			defer cancel()
			if drop && db.Drop(teardown) != nil {
				t.Error("could not drop fixture")
			}
			if client.Disconnect(teardown) != nil {
				t.Error("could not disconnect fixture")
			}
		})
		users, sessions := identity.NewMongoStore(db), auth.NewMongoSessionStore(db)
		factors, acts := mfa.NewMongoStore(db), auth.NewMongoCredentialActs(db, ring, budget, 0)
		connections, apps := connection.NewMongoForgeStore(db), forge.NewMongoOAuthAppStore(db)
		if drop {
			for _, ensure := range []func(context.Context) error{users.EnsureSchema, sessions.EnsureSchema, factors.EnsureSchema, acts.EnsureSchema, connections.EnsureSchema, apps.EnsureSchema} {
				if ensure(ctx) != nil {
					t.Fatal("schema setup")
				}
			}
			if pat.EnsureSchema(ctx, db) != nil || webhooks.EnsureSchema(ctx, db) != nil {
				t.Fatal("participant schema setup")
			}
		}
		records, e := auth.NewRecords(factors, ring, acts, auth.Backfill{DB: db, Sessions: sessions, Timeout: budget}, mfa.Options{})
		if e != nil {
			t.Fatal("records setup")
		}
		cfg := auth.Config{Store: users, Sessions: sessions, Signer: signer, SignupMode: auth.SignupOpen, Records: records, RefreshTTL: time.Hour, Mailer: &recordingMailer{}, PublicURL: "https://iterion.example.test"}
		for _, apply := range configure {
			apply(&cfg)
		}
		svc, e := auth.NewService(cfg)
		if e != nil {
			t.Fatal("service setup")
		}
		s := &Server{mux: newRecordingMux(), authSvc: svc, signer: signer, sealer: ring, logger: iterlog.Nop(), pats: pat.NewMongoStore(db), forgeConnections: connections, forgeOAuthApps: apps, webhookConfigs: webhooks.NewMongoStores(db).Configs}
		s.registerAuthRoutes()
		s.registerPATRoutes()
		s.wirePATState()
		s.registerWebhookRoutes()
		return s, db
	}
	var db *mongo.Database
	f.a, db = pod(true)
	f.b, _ = pod(false)
	f.member, err = f.a.authSvc.Register(ctx, policyMemberEmail, fixturePassword, "Member", "", "ua", "ip")
	if err != nil {
		t.Fatal("member registration")
	}
	admin, err := f.b.authSvc.Register(ctx, fixtureEmail, fixturePassword, "Administrator", "", "ua", "ip")
	if err != nil {
		t.Fatal("administrator registration")
	}
	row, err := f.a.authStore().GetUser(ctx, admin.User.ID)
	if err != nil {
		t.Fatal("account lookup")
	}
	yes := true
	row.Provenance.SetPlatformRole(true, time.Now())
	if _, err = f.a.authStore().PatchUser(ctx, row.ID, identity.UserPatch{IsSuperAdmin: &yes, Provenance: row.Provenance}); err != nil {
		t.Fatal("grant platform role")
	}
	f.admin, err = f.b.authSvc.Login(ctx, fixtureEmail, fixturePassword, "ua", "ip")
	if err != nil {
		t.Fatal("administrator login")
	}
	seedOrg(t, f.a, "ox", "org-x")
	seedTeamInOrg(t, f.a, "tx", "ox")
	seedOrgRow(t, f.a, f.member.User.ID, "ox", identity.OrgRoleMember)
	seedTeamGrant(t, f.a, f.member.User.ID, "tx", identity.RoleAdmin)
	now := time.Now().UTC().Truncate(time.Millisecond)
	observe := func() (time.Time, time.Time, bool) { return f.claim, f.armed, f.known }
	for _, s := range []*Server{f.a, f.b} {
		if err := s.authSvc.ArmRecords(ctx, now, map[string]bool{row.ID: true}); err != nil {
			t.Fatal("records unavailable")
		}
		s.authSvc.SetEnforcementObserver(observe)
		s.authSvc.SetStepUpObserver(observe)
	}
	return f, db
}

func stepUpMongoForge(t *testing.T, teamRole identity.Role, personal bool, configure ...func(*auth.Config)) (*flowFixture, *mongo.Database) {
	t.Helper()
	f, db := stepUpMongoPods(t, matrixMongoURI(t), steadyActBudget, configure...)
	if teamRole == identity.RoleMember {
		seedOrgRow(t, f.a, f.member.User.ID, "ox", identity.OrgRoleAdmin)
	}
	seedTeamGrant(t, f.a, f.member.User.ID, "tx", teamRole)
	if personal {
		f.put(policyPlatform, `{"categories":{"credentials":{"max_age_seconds":0}}}`)
	}
	q := &flowFixture{policyFixture: f, answers: f.enroll(false)}
	f.arm()
	states := newForgeStateStore(10 * time.Minute)
	for _, s := range []*Server{f.a, f.b} {
		s.forgeStates = states
		s.cfg.PublicURL = "https://iterion.example.test"
		s.registerForgeRoutes()
		s.registerForgeOAuthAppRoutes()
		s.forgeHTTPClient().Transport = roundTripFunc(q.roundTrip)
	}
	sealed, err := forge.SealOAuthAppSecret(f.a.sealer, "app", "fixture")
	if err != nil {
		t.Fatal("application setup")
	}
	app := forge.ForgeOAuthApp{ID: "app", TenantID: "tx", Provider: forge.ProviderGitLab, ForgeBaseURL: forgeStarterBase, ClientID: "fixture", SealedSecret: sealed, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if f.a.forgeOAuthApps.Create(t.Context(), app) != nil {
		t.Fatal("application setup")
	}
	return q, db
}

// Stage the actual connection before the other client commits. A snapshot
// read alone would allow the stale write, so also check the stored rows.
type heldForgeInsert struct {
	connection.ForgeStore
	after func()
}

func (s *heldForgeInsert) Create(ctx context.Context, c connection.ForgeConnection) error {
	if err := s.ForgeStore.Create(ctx, c); err != nil {
		return err
	}
	if s.after != nil && credentialtx.InTransaction(ctx) {
		after := s.after
		s.after = nil
		after()
	}
	return nil
}

func TestStepUpCommit(t *testing.T) {
	for _, test := range []struct{ id, name string }{
		{"W2404", "EndedStarter/Logout"}, {"W2404", "EndedStarter/Password"},
		{"W2406", "DemotedStarter"}, {"W2501", "SignOut"}, {"W2602", "HarmlessTouches"},
		{"W2605", "OwnerStatus"}, {"W2606", "ReplacedLineage"}, {"W3000", "ScopedVersion"}, {"W3004", "PersonalStarter"},
	} {
		t.Run(test.id+"/"+test.name, func(t *testing.T) {
			role := identity.RoleOwner
			switch test.id {
			case "W2404", "W2606":
				role = identity.RoleMember
			case "W2406":
				role = identity.RoleAdmin
			}
			q, db := stepUpMongoForge(t, role, test.id == "W3004")
			ctx := t.Context()
			access := q.member.AccessToken
			user := q.member.User.ID
			if test.id == "W3004" {
				access = q.mint(access, "tx").Token
			}
			q.complete(q.start(access), 302)
			flow := q.start(access)
			switch test.id {
			case "W2404", "W2501":
				if test.name == "EndedStarter/Password" {
					before, err := q.a.authStore().GetUser(ctx, user)
					if err != nil {
						t.Fatal("missing account")
					}
					q.do(q.b, access, "POST", "/api/me/password", fmt.Sprintf(`{"current_password":%q,"new_password":%q}`, fixturePassword, fixturePassword+"changed"), 200)
					after, err := q.a.authStore().GetUser(ctx, user)
					if err != nil || after.StandingStamp != before.StandingStamp || after.CredentialVersion <= before.CredentialVersion {
						t.Fatal("expected a password change without a stamp change")
					}
				} else {
					q.do(q.b, access, "POST", "/api/me/sessions/revoke-all", "", 204)
				}
			case "W2406":
				owner := q.newOwner("ox", "tx")
				q.do(q.b, owner.AccessToken, "PATCH", "/api/teams/tx/members/"+user, `{"role":"member"}`, 200)
				q.do(q.a, access, "GET", "/api/auth/me", "", 200)
			case "W2602":
				q.do(q.b, access, "POST", "/api/teams/tx/invitations", `{"email":"new@example.test","role":"member"}`, 200)
				q.complete(flow, 302)
				return
			case "W2605":
				q.do(q.a, q.admin.AccessToken, "PATCH", "/api/admin/users/"+user, `{"status":"pending_password_change"}`, 200)
			case "W2606":
				own := q.start(access)
				id := ageStepUpSession(q.policyFixture, db)
				prompt := stepDenied(q.policyFixture, access, mfa.KindRecovery)
				w := q.do(q.b, access, "POST", stepUpVerify, stepBody(t, prompt, mfa.KindRecovery, q.answers.recovery), 200)
				next := policyResult[AuthSessionResponse](t, w)
				if next.SessionLineage == "" || next.SessionLineage == id.SessionLineage {
					t.Fatal("no replacement")
				}
				q.complete(own, 403)
				q.complete(q.start(next.AccessToken), 302)
			case "W3000":
				seedOrg(t, q.a, "oy", "org-y")
				seedTeamInOrg(t, q.a, "ty", "oy")
				seedOrgRow(t, q.a, user, "oy", identity.OrgRoleMember)
				seedTeamGrant(t, q.a, user, "ty", identity.RoleMember)
				other := q.newOwner("oy", "ty")
				pin := q.mint(other.AccessToken, "ty").Token
				for _, role := range []string{"admin", "member", "admin"} {
					q.do(q.b, pin, "PATCH", "/api/orgs/oy/members/"+user, `{"role":"`+role+`"}`, 200)
					if got, ok := orgRowRole(t, q.a, user, "oy"); !ok || string(got) != role {
						t.Fatal("unrelated role did not change")
					}
					q.complete(flow, 302)
					flow = q.start(access)
				}
				owner := q.newOwner("ox", "tx")
				q.do(q.b, owner.AccessToken, "PATCH", "/api/orgs/ox/members/"+user, `{"role":"admin"}`, 200)
			case "W3004":
				if q.b.authSvc.Logout(ctx, q.member.RefreshToken) != nil {
					t.Fatal("logout failed")
				}
				q.complete(flow, 302)
				q.do(q.b, access, "POST", "/api/teams/tx/invitations", `{"email":"new@example.test","role":"member"}`, 200)
				invites, err := q.a.authStore().ListInvitationsByTeam(ctx, "tx")
				if err != nil || len(invites) != 1 || invites[0].MintedWith == "" {
					t.Fatal("PAT invitation was not persisted")
				}
				flow = q.start(access)
				q.do(q.a, q.admin.AccessToken, "PATCH", "/api/admin/users/"+user, `{"status":"pending_password_change"}`, 200)
			}
			q.complete(flow, 403)
		})
	}
	// The PAT can still act after the status is restored. Only the
	// callback it started before the two changes has lost standing.
	t.Run("W2605/OwnerStatus/Restored", func(t *testing.T) {
		q, _ := stepUpMongoForge(t, identity.RoleOwner, true)
		pin := q.mint(q.member.AccessToken, "tx").Token
		flow := q.start(pin)
		q.setStatus(identity.UserStatusPendingPasswordChange)
		q.setStatus(identity.UserStatusActive)
		q.complete(flow, 403)
		q.complete(q.start(pin), 302)
	})
	t.Run("W2501/SignOut/InsideCommit", func(t *testing.T) {
		q, _ := stepUpMongoForge(t, identity.RoleOwner, false)
		access := q.member.AccessToken
		flow := q.start(access)
		hook := &heldForgeInsert{ForgeStore: q.b.forgeConnections, after: func() { q.do(q.a, access, "POST", "/api/me/sessions/revoke-all", "", 204) }}
		q.b.forgeConnections = hook
		w := q.callback(flow)
		if hook.after != nil || w.Code < 400 || w.Header().Get("Location") != "" || len(q.rows()) != 0 || q.exchanges.Load() != 1 || q.callback(flow).Code != 400 {
			t.Fatal("old root committed across logout")
		}
	})
}

func (q *policyFixture) newOwner(org, team string) auth.LoginResult {
	q.Helper()
	owner, err := q.b.authSvc.Register(q.Context(), team+"@example.test", fixturePassword, "Owner", "", "ua", "ip")
	if err != nil {
		q.Fatal("owner registration")
	}
	seedOrgRow(q.T, q.b, owner.User.ID, org, identity.OrgRoleOwner)
	seedTeamGrant(q.T, q.b, owner.User.ID, team, identity.RoleOwner)
	return owner
}

func ageStepUpSession(f *policyFixture, db *mongo.Database) auth.Identity {
	f.Helper()
	// Simulate an existing 16-minute-old proof on a recently refreshed
	// lineage. This exceeds the account age but still qualifies for forge.
	id, err := f.a.signer.Verify(f.member.AccessToken)
	if err != nil {
		f.Fatal("invalid fixture identity")
	}
	r, err := db.Collection(auth.SessionsCollectionName).UpdateOne(f.Context(), bson.M{"lineage": id.SessionLineage, "user_id": id.UserID, "revoked_at": nil}, bson.M{"$set": bson.M{"assurance.proofs.$[].at": time.Now().Add(-16 * time.Minute)}})
	if err != nil || r.ModifiedCount != 1 {
		f.Fatal("cannot age the fixture")
	}
	return id
}
