package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/pat"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// Auth cannot import the concrete PAT stores. Exercise the real credential,
// HTTP invitation, mail delivery and acceptance on two serving instances.
type standingPods struct {
	*policyFixture
	hook *interleavedActRing
	mail *recordingMailer
	db   *mongo.Database
}

func newStandingPods(t *testing.T, mongoBackend bool) *standingPods {
	t.Helper()
	ctx := t.Context()
	ring, err := secrets.NewKeyRingSealer(map[string][]byte{"fixture": make([]byte, 32)}, "fixture")
	subscriptionCheck(t, err)
	signer := mustSigner(t)
	f := &standingPods{policyFixture: &policyFixture{T: t}, hook: &interleavedActRing{ActKeyRing: ring}, mail: &recordingMailer{}}
	memorySessions, memoryRows := auth.NewMemorySessionStore(), pat.NewMemoryStore()
	var users identity.Store = identity.NewMemoryStore()
	var sessions auth.SessionStore = memorySessions
	var factors mfa.Store = mfa.NewMemoryStore()
	var rows pat.Store = memoryRows
	acts := auth.NewMemoryCredentialActs(nil, f.hook, 0, 0)
	backfill := auth.Backfill{Sessions: memorySessions, PATs: memoryRows}
	if mongoBackend {
		uri := os.Getenv("ITERION_TEST_MONGO_URI")
		if uri == "" {
			t.Skip("requires disposable Mongo replica set")
		}
		client, err := mongo.Connect(options.Client().ApplyURI(uri))
		subscriptionCheck(t, err)
		db := client.Database("iterion_standing_" + bson.NewObjectID().Hex())
		f.db = db
		t.Cleanup(func() {
			done, cancel := mongotest.TeardownCtx()
			defer cancel()
			_ = db.Drop(done)
			_ = client.Disconnect(done)
		})
		ids, sess, store := identity.NewMongoStore(db), auth.NewMongoSessionStore(db), mfa.NewMongoStore(db)
		acts = auth.NewMongoCredentialActs(db, f.hook, steadyActBudget, 0)
		for _, ensure := range []func(context.Context) error{ids.EnsureSchema, sess.EnsureSchema, store.EnsureSchema, acts.EnsureSchema} {
			subscriptionCheck(t, ensure(ctx))
		}
		subscriptionCheck(t, pat.EnsureSchema(ctx, db))
		users, sessions, factors, rows = ids, sess, store, pat.NewMongoStore(db)
		backfill = auth.Backfill{DB: db, Timeout: steadyActBudget}
	}
	pod := func(mode auth.SignupMode) *Server {
		records, err := auth.NewRecords(factors, ring, acts, backfill, mfa.Options{})
		subscriptionCheck(t, err)
		svc, err := auth.NewService(auth.Config{Store: users, Sessions: sessions, Signer: signer, SignupMode: mode, Records: records, RefreshTTL: time.Hour, Mailer: f.mail, PublicURL: "https://iterion.example"})
		subscriptionCheck(t, err)
		s := &Server{mux: newRecordingMux(), authSvc: svc, signer: signer, pats: rows, sealer: ring, logger: iterlog.New(iterlog.LevelError, nil)}
		s.registerAuthRoutes()
		s.registerPATRoutes()
		s.wirePATState()
		return s
	}
	f.a, f.b = pod(auth.SignupOpen), pod(auth.SignupInviteOnly)
	f.member, err = f.a.authSvc.Register(ctx, policyMemberEmail, fixturePassword, "Owner", "", "ua", "ip")
	subscriptionCheck(t, err)
	now := time.Now().UTC().Truncate(time.Millisecond)
	for _, s := range []*Server{f.a, f.b} {
		subscriptionCheck(t, s.authSvc.ArmRecords(ctx, now, map[string]bool{}))
		s.authSvc.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return now, now, true })
		s.authSvc.SetStepUpObserver(func() (time.Time, time.Time, bool) { return now, now, true })
	}
	return f
}

// A memory transaction holds a single coordinator lock. Stage the row,
// force rollback, then complete the competing write before re-admission.
// On Mongo the other pod can commit directly over the open snapshot.
type standingInsert struct {
	identity.Store
	mongo  bool
	after  func()
	staged bool
}

func (s *standingInsert) CreateInvitation(ctx context.Context, row identity.Invitation) error {
	if err := s.Store.CreateInvitation(ctx, row); err != nil {
		return err
	}
	if !credentialtx.InTransaction(ctx) || s.after == nil {
		return nil
	}
	s.staged = true
	if !s.mongo {
		return credentialtx.ErrConflict
	}
	after := s.after
	s.after = nil
	after()
	return nil
}

func (s *standingInsert) GetTeam(ctx context.Context, id string) (identity.Team, error) {
	if s.staged && s.after != nil && !credentialtx.InTransaction(ctx) {
		after := s.after
		s.after = nil
		after()
	}
	return s.Store.GetTeam(ctx, id)
}

func TestStepUpStanding(t *testing.T)      { stepUpStandingHTTP(t, false) }
func TestMongoStepUpStanding(t *testing.T) { stepUpStandingHTTP(t, true) }

func standingMaillink(t *testing.T, body string) string {
	t.Helper()
	link := strings.Split(body, "https://iterion.example/invitations/accept?token=")
	if len(link) != 2 || len(strings.Fields(link[1])) == 0 {
		t.Fatal("missing delivery link")
	}
	value, e := url.QueryUnescape(strings.Fields(link[1])[0])
	subscriptionCheck(t, e)
	return value
}

func standingRegistration(t *testing.T, mongoBackend bool) {
	f := newStandingPods(t, mongoBackend)
	ctx := t.Context()
	const address = "seat@example.test"
	owner := f.enrollThrough(f.b, f.member, false)
	pat := f.mint(owner.AccessToken, owner.ActiveTeamID)
	// The invited seat inherits the sponsoring grant as it stands at
	// invitation time. The new password derives only from registration.
	grant, err := f.a.authStore().GetOrgMembership(ctx, owner.User.ID, owner.ActiveOrgID)
	subscriptionCheck(t, err)
	want := mfa.Anchors{mfa.ProviderAnchor(grant.OrgID, "github")}
	subscriptionCheck(t, f.a.authStore().AnnotateOrgMembership(ctx, grant, identity.NewGrantProvenance(string(grant.Role), time.Now(), want)))
	before := len(f.mail.messages())
	f.do(f.a, pat.Token, "POST", "/api/teams/"+owner.ActiveTeamID+"/invitations", `{"email":"seat@example.test","role":"member"}`, 200)
	messages := f.mail.messages()[before:]
	if len(messages) != 1 {
		t.Fatal("expected a single emailed invitation")
	}
	value := standingMaillink(t, messages[0].TextBody)
	invitation, err := f.b.authSvc.Register(ctx, address, fixturePassword, "Invitee", value, "ua", "ip")
	subscriptionCheck(t, err)
	u, err := f.a.authStore().GetUser(ctx, invitation.User.ID)
	subscriptionCheck(t, err)
	seat, err := f.b.authStore().GetMembership(ctx, u.ID, owner.ActiveTeamID)
	subscriptionCheck(t, err)
	if seat.Role != identity.RoleMember || seat.Provenance == nil || !seat.Provenance.Anchors.Equal(want) {
		t.Fatal("invitation lost the seat or the authority that covered its parent role")
	}
	if u.Provenance == nil {
		t.Fatal("registration provenance missing")
	}
	if len(u.Provenance.Password.Anchors) != 0 {
		t.Fatal("invitation tainted registration")
	}
	// W13 begins with the registered invitee holding the platform role.
	yes := true
	u.Provenance.SetPlatformRole(yes, time.Now())
	_, err = f.a.authStore().PatchUser(ctx, u.ID, identity.UserPatch{IsSuperAdmin: &yes, Provenance: u.Provenance})
	subscriptionCheck(t, err)
	login, err := f.b.authSvc.Login(ctx, address, fixturePassword, "ua", "ip")
	subscriptionCheck(t, err)
	enrolled := f.enrollThrough(f.a, login, false)
	actor, err := f.b.signer.Verify(enrolled.AccessToken)
	subscriptionCheck(t, err)
	_, verdict, err := f.b.authSvc.StandingAt(ctx, actor, mfa.PlatformScope(), "")
	if err != nil || !actor.IsSuperAdmin || verdict.Restricted() || len(verdict.Assurance().Proofs) < 2 {
		t.Fatal("confirmed enrollment did not grant platform use")
	}
}

func standingMint(t *testing.T, mongoBackend bool, kind string) {
	f := newStandingPods(t, mongoBackend)
	ctx := t.Context()
	session := f.member
	if kind != "enroll" {
		session = f.enrollThrough(f.b, session, false)
	}
	id, err := f.b.signer.Verify(session.AccessToken)
	subscriptionCheck(t, err)
	route := "/api/me/tokens"
	body := `{"name":"fixture","team_id":"` + id.TeamID + `"}`
	expectedRows := 0
	if kind == "regenerate" {
		old := f.mint(session.AccessToken, id.TeamID)
		route += "/" + old.PAT.ID + "/regenerate"
		body = "{}"
		expectedRows = 1
	}
	if kind == "enroll" {
		another, e := f.b.authSvc.Login(ctx, policyMemberEmail, fixturePassword, "ua", "ip")
		subscriptionCheck(t, e)
		f.hook.before = func() { f.enrollThrough(f.b, another, false) }
	} else {
		f.hook.before = func() {
			result, e := f.b.authSvc.EndSessionsAndWhatTheyMinted(auth.WithIdentity(ctx, id), id.UserID, f.b.pats)
			if e != nil || !result.Raised {
				t.Fatal("global logout failed")
			}
		}
	}
	w := f.do(f.a, session.AccessToken, "POST", route, body, 401)
	rows, err := f.b.pats.ListByUser(ctx, id.UserID)
	subscriptionCheck(t, err)
	if f.hook.before != nil || len(rows) != expectedRows || len(rows) > 0 && rows[0].RevokedAt == nil || policyResult[patCreatedView](t, w).Token != "" {
		t.Fatal("issuance crossed a standing change")
	}
}

func stepUpStandingHTTP(t *testing.T, mongoBackend bool) {
	t.Run("W13/EmailedInvitation", func(t *testing.T) { standingRegistration(t, mongoBackend) })
	for _, kind := range []string{"mint", "enroll", "regenerate"} {
		t.Run("W2202/MintConflict/"+kind, func(t *testing.T) { standingMint(t, mongoBackend, kind) })
	}
	for _, test := range []string{"Revoked", "Everywhere", "RevokeInside", "EverywhereInside", "BrowserLogout", "PasswordChange", "InviteFirst", "RevokedBeforeAccept"} {
		t.Run("W2600/InvitationSeat/"+test, func(t *testing.T) {
			f := newStandingPods(t, mongoBackend)
			ctx := t.Context()
			const address = "seat@example.test"
			other, err := f.a.authSvc.Register(ctx, address, fixturePassword, "Invitee", "", "ua", "ip")
			subscriptionCheck(t, err)
			owner, codes := f.firstEnrollment(f.b, f.member, false)
			id, err := f.b.signer.Verify(owner.AccessToken)
			subscriptionCheck(t, err)
			team := id.TeamID
			credential := f.mint(owner.AccessToken, team)
			before, err := f.b.pats.Get(ctx, credential.PAT.ID)
			subscriptionCheck(t, err)
			if before.Assurance == nil || len(before.Assurance.Proofs) < 2 || before.TeamID != team {
				t.Fatal("PAT did not freeze the owner's proofs and pin")
			}
			actor, err := f.a.identityFromPAT(ctx, credential.Token)
			subscriptionCheck(t, err)
			if _, _, err = f.a.authSvc.StandingAt(ctx, actor, mfa.ScopeForTeam(id.OrgID, team), ""); err != nil {
				t.Fatal("PAT refused at admission")
			}
			revoke := func() {
				// The issuer's own revocation touches the PAT row only. A transaction
				// touching just the actor cannot detect it.
				changed, e := f.b.pats.RevokeIfLive(ctx, before.ID, time.Now())
				if e != nil || !changed {
					t.Fatal("PAT revocation did not commit")
				}
			}
			end := func() {
				result, e := f.b.authSvc.EndSessionsAndWhatTheyMinted(auth.WithIdentity(ctx, id), id.UserID, f.b.pats)
				if e != nil || !result.Raised {
					t.Fatal("global logout did not commit")
				}
			}
			var staged *standingInsert
			denied := false
			switch test {
			case "Revoked":
				f.hook.before = revoke
				denied = true
			case "Everywhere":
				f.hook.before = end
				denied = true
			case "RevokeInside", "EverywhereInside":
				staged = &standingInsert{Store: f.a.authStore(), mongo: mongoBackend, after: revoke}
				if test == "EverywhereInside" {
					staged.after = end
				}
				f.a.authSvc.SetStoreForTest(staged)
				denied = true
			case "BrowserLogout":
				subscriptionCheck(t, f.b.authSvc.Logout(ctx, owner.RefreshToken))
			case "PasswordChange":
				login, e := f.a.authSvc.Login(ctx, policyMemberEmail, fixturePassword, "ua", "ip")
				second := f.answer(login, e, mfa.KindRecovery, codes.recovery)
				next, e := f.b.signer.Verify(second.AccessToken)
				subscriptionCheck(t, e)
				if next.SessionLineage == id.SessionLineage {
					t.Fatal("missing independent session")
				}
				_, e = f.b.authSvc.ChangePassword(auth.WithIdentity(ctx, next), id.UserID, fixturePassword, "replacement-for-standing-fixture", "ua", "ip")
				subscriptionCheck(t, e)
			}
			if test == "BrowserLogout" || test == "PasswordChange" {
				if _, e := f.a.authSvc.CheckStanding(ctx, id); !errors.Is(e, auth.ErrSessionRevoked) {
					t.Fatal("minter's lineage survived")
				}
				if _, e := f.a.identityFromPAT(ctx, credential.Token); e != nil {
					t.Fatal("PAT incorrectly followed the browser")
				}
			}
			beforeOwner, err := f.b.authStore().GetUser(ctx, id.UserID)
			subscriptionCheck(t, err)
			alreadyMailed := len(f.mail.messages())
			route := "/api/teams/" + team + "/invitations"
			request := httptest.NewRequestWithContext(ctx, http.MethodPost, route, strings.NewReader(`{"email":"seat@example.test","role":"member"}`))
			request.Header.Set("Authorization", "Bearer "+credential.Token)
			result := httptest.NewRecorder()
			f.a.authMiddleware(f.a.mux).ServeHTTP(result, request)
			if f.hook.before != nil || staged != nil && (!staged.staged || staged.after != nil) {
				t.Fatal("competitor missed the invitation boundary")
			}
			invitations, err := f.b.authStore().ListInvitationsByTeam(ctx, team)
			subscriptionCheck(t, err)
			after, err := f.b.pats.Get(ctx, before.ID)
			subscriptionCheck(t, err)
			messages := f.mail.messages()[alreadyMailed:]
			checkSeat := func(want bool) {
				t.Helper()
				member, e := f.b.authStore().GetMembership(ctx, other.User.ID, team)
				org, e2 := f.b.authStore().GetOrgMembership(ctx, other.User.ID, id.OrgID)
				if want {
					if e != nil || e2 != nil || member.Role != identity.RoleMember || org.Role != identity.OrgRoleMember {
						t.Fatal("missing accepted team or organization seat")
					}
				} else if !errors.Is(e, identity.ErrNotFound) || !errors.Is(e2, identity.ErrNotFound) {
					t.Fatal("unexpected invitation seat")
				}
			}
			checkSeat(false)
			// A post-commit withdrawal can also leave no row and send no mail.
			// An unauthorized attempt must never have published its receipt or
			// touched the account, even if a later check would compensate it.
			if f.db != nil {
				receipts, e := f.db.Collection("credential_acts").CountDocuments(ctx, bson.M{"kind": "mint_invitation", "actor": id.UserID})
				subscriptionCheck(t, e)
				if denied && receipts != 0 || !denied && receipts != 1 {
					t.Fatal("invitation receipt disagrees with the committed authority")
				}
			}
			if test == "Revoked" || test == "RevokeInside" {
				row, e := f.b.authStore().GetUser(ctx, id.UserID)
				subscriptionCheck(t, e)
				if row.Touch != beforeOwner.Touch {
					t.Fatal("withdrawal masked a committed actor touch")
				}
			}
			if denied {
				if result.Code != 401 || len(invitations) != 0 || len(messages) != 0 || after.Touch != before.Touch {
					t.Fatalf("refused invitation left effects (status %d, rows %d mail %d touches %d)", result.Code, len(invitations), len(messages), after.Touch-before.Touch)
				}
				return
			}
			if result.Code != 200 || len(invitations) != 1 || len(messages) != 1 || invitations[0].MintedWith != before.ID || after.Touch != before.Touch+1 {
				t.Fatalf("expected one mailed invitation and PAT touch (status %d, rows %d mail %d touches %d)", result.Code, len(invitations), len(messages), after.Touch-before.Touch)
			}
			var response struct{ Token, Delivery string }
			if json.Unmarshal(result.Body.Bytes(), &response) != nil || response.Token != "" || response.Delivery != "email" {
				t.Fatal("PAT received a link or no delivery confirmation")
			}
			value := standingMaillink(t, messages[0].TextBody)
			status := 200
			if test == "RevokedBeforeAccept" {
				revoke()
				status = 410
			}
			f.do(f.b, other.AccessToken, "POST", "/api/auth/invitations/accept", `{"token":"`+value+`"}`, status)
			if test == "InviteFirst" {
				revoke()
			}
			checkSeat(status == 200)
		})
	}
}

// Deleting the team also revokes every team membership. A parent admin
// relies on platform authority only for ranks beyond their own.
func TestStepUpDeleteTeamRank(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rank  identity.OrgRole
		stale bool
		want  int
	}{
		{"lower", identity.OrgRoleMember, true, 204},
		{"equal", identity.OrgRoleAdmin, true, 204},
		{"higher", identity.OrgRoleOwner, true, 403},
		{"fresh", identity.OrgRoleOwner, false, 204},
	} {
		policyWitness(t, tc.name, func(f *policyFixture) {
			f.admin = f.enrollAccount(f.admin, false)
			seedOrgRow(f.T, f.a, f.member.User.ID, "ox", tc.rank)
			armStoredRoutes(f)
			if tc.stale {
				time.Sleep(11 * time.Minute)
			}
			w := f.do(f.b, f.admin.AccessToken, "DELETE", "/api/teams/tx", "", tc.want)
			_, err := f.users.GetTeam(f.Context(), "tx")
			if tc.want == 403 {
				step := policyResult[stepUpResponse](f.T, w)
				if err != nil || step.Category != mfa.Platform || step.Scope != mfa.PlatformScope() || step.Challenge == nil {
					f.Fatal("missing platform challenge or team")
				}
				if _, err := f.users.GetMembership(f.Context(), f.member.User.ID, "tx"); err != nil {
					f.Fatal("refusal moved team membership")
				}
			} else if !errors.Is(err, identity.ErrNotFound) {
				f.Fatal("authorized deletion left the team")
			}
		})
	}
}
