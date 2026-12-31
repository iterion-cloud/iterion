package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

type stepUpPSA struct {
	*policyFixture
	db      *mongo.Database
	answers policyAnswers
	stall   func() func()
}

// The election phase in pkg/store/mongo covers rollback. Here both HTTP
// servers stay up while only the primary can see the new acts. Catch-up
// must make the very same IDs safe to retry through the other client.
func TestStepUpOnPSA(t *testing.T) {
	uri, direct := os.Getenv("ITERION_TEST_MONGO_PSA_URI"), os.Getenv("ITERION_TEST_MONGO_PSA_SECONDARY_URI")
	if uri == "" || direct == "" {
		t.Skip("requires ITERION_TEST_MONGO_PSA_URI and ITERION_TEST_MONGO_PSA_SECONDARY_URI")
	}
	secondary, err := mongo.Connect(options.Client().ApplyURI(direct))
	if err != nil {
		t.Fatal("secondary unavailable")
	}
	t.Cleanup(func() { _ = secondary.Disconnect(context.Background()) })
	for _, test := range []struct {
		name string
		run  func(*stepUpPSA)
	}{
		{"W2402/UnknownCommit", uncertainStepUp},
		{"Replacement", uncertainReplacement},
		{"W2403/RemovalReplay", uncertainSignOut},
		{"W2801/Seats", uncertainRoster},
		{"W2804/CrossScope", crossScopeStepUp},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, db := stepUpMongoPods(t, uri, auth.DefaultActTimeout)
			answers := f.enroll(false)
			f.arm()
			barrier := func() {
				ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
				defer cancel()
				if _, err := db.Collection("barrier", options.Collection().SetWriteConcern(writeconcern.Majority())).InsertOne(ctx, bson.D{}); err != nil {
					t.Fatal("majority barrier")
				}
			}
			set := func(mode string) {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if secondary.Database("admin").RunCommand(ctx, bson.D{{Key: "configureFailPoint", Value: "stopReplProducer"}, {Key: "mode", Value: mode}}).Err() != nil {
					t.Fatal("could not control replication")
				}
			}
			stall := func() func() {
				barrier()
				t.Cleanup(func() { set("off") })
				set("alwaysOn")
				return func() { set("off"); barrier() }
			}
			test.run(&stepUpPSA{f, db, answers, stall})
		})
	}
}

func psaReceipt(t *testing.T, w *httptest.ResponseRecorder, done bool) string {
	t.Helper()
	var reply struct {
		ActID   string `json:"act_id"`
		Done    bool   `json:"done"`
		Applied bool   `json:"applied"`
		Durable *bool  `json:"durable"`
	}
	got := policyResult[map[string]any](t, w)
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || reply.ActID == "" || reply.ActID != w.Header().Get("Idempotency-Key") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("missing act ID or cache protection")
	}
	if done {
		if !reply.Done || len(got) != 2 {
			t.Fatal("replay disclosed more than a receipt")
		}
	} else if !reply.Applied || reply.Durable == nil || *reply.Durable || len(got) != 3 {
		t.Fatal("missing primary-only removal response")
	}
	return reply.ActID
}

func checkPSARows(t *testing.T, db *mongo.Database, collection string, filter bson.M, durable bool) {
	t.Helper()
	for _, rc := range []*readconcern.ReadConcern{readconcern.Local(), readconcern.Majority()} {
		want := int64(1)
		if rc.Level == "majority" && !durable {
			want = 0
		}
		n, err := db.Collection(collection, options.Collection().SetReadConcern(rc)).CountDocuments(t.Context(), filter)
		if err != nil || n != want {
			t.Fatalf("%s read of %s expected %d rows, found %d", rc.Level, collection, want, n)
		}
	}
}

func uncertainStepUp(f *stepUpPSA) {
	const path = "/api/teams/tx/webhooks"
	const body = `{"name":"inbound","provider":"gitlab","bot_ids":["review"]}`
	const key = "00000000000000000000000000002402"
	create := func(s *Server, body string, want int) *httptest.ResponseRecorder {
		return f.do(s, f.member.AccessToken, "POST", path, body, want, "Idempotency-Key", key)
	}
	restore := f.stall()
	for _, s := range []*Server{f.a, f.b} {
		w := create(s, body, 503)
		f.code(w, "credential_not_durable")
		if w.Header().Get("Idempotency-Key") != key || policyResult[webhookWithToken](f.T, w).Token != "" {
			f.Fatal("unknown commit disclosed a one-time result")
		}
		checkPSARows(f.T, f.db, "credential_acts", bson.M{"_id": key}, false)
		checkPSARows(f.T, f.db, "webhook_configs", bson.M{"tenant_id": "tx"}, false)
	}
	restore()
	f.code(create(f.a, strings.Replace(body, "inbound", "different", 1), 422), "idempotency_key_mismatch")
	if psaReceipt(f.T, create(f.b, body, 200), true) != key {
		f.Fatal("wrong replay")
	}
	checkPSARows(f.T, f.db, "credential_acts", bson.M{"_id": key}, true)
	checkPSARows(f.T, f.db, "webhook_configs", bson.M{"tenant_id": "tx"}, true)
	if policyResult[webhookWithToken](f.T, f.do(f.a, f.member.AccessToken, "POST", path, body, 201)).Token == "" {
		f.Fatal("new act missing its one-time result")
	}
}

func uncertainSignOut(f *stepUpPSA) {
	access := f.member.AccessToken
	pin := f.mint(access, "tx")
	count := map[string]int{}
	f.a.authSvc.SetRemovalCounter(func(kind string) { count[kind]++ })
	restore := f.stall()
	w := f.do(f.a, access, "POST", "/api/me/sessions/revoke-all", "", 200)
	id := psaReceipt(f.T, w, false)
	if len(count) != 1 || count["sign_out_everywhere"] != 1 {
		f.Fatal("missing global logout signal")
	}
	checkPSARows(f.T, f.db, "credential_acts", bson.M{"_id": id}, false)
	for _, credential := range []string{access, pin.Token} {
		f.do(f.b, credential, "GET", "/api/auth/me", "", 401)
	}
	restore()
	checkPSARows(f.T, f.db, "credential_acts", bson.M{"_id": id}, true)
	actor, err := f.b.signer.Verify(access)
	if err != nil {
		f.Fatal("invalid fixture identity")
	}
	req, err := auth.WithActID(auth.WithIdentity(f.Context(), actor), id)
	if err != nil {
		f.Fatal("request binding")
	}
	end, err := f.b.authSvc.EndSessionsAndWhatTheyMinted(req, actor.UserID, f.b.pats)
	if err != nil || !end.Raised || end.PATs != 0 || end.SSOLinks != 0 {
		f.Fatal("replicated removal did not replay")
	}
}

func uncertainRoster(f *stepUpPSA) {
	ctx := f.Context()
	st := f.b.authStore()
	access := f.member.AccessToken
	seedOrgRow(f.T, f.a, f.member.User.ID, "ox", identity.OrgRoleOwner)
	seedTeamGrant(f.T, f.a, f.member.User.ID, "tx", identity.RoleOwner)
	for _, id := range []string{"removed", "demoted"} {
		_, err := st.CreateUser(ctx, identity.User{ID: id, Email: id + "@example.test", Status: identity.UserStatusActive})
		if err != nil {
			f.Fatal("account fixture")
		}
		seedOrgRow(f.T, f.b, id, "ox", identity.OrgRoleAdmin)
		seedTeamGrant(f.T, f.b, id, "tx", identity.RoleAdmin)
	}
	f.do(f.a, access, "POST", "/api/teams/tx/invitations", `{"email":"new@example.test","role":"member"}`, 200)
	inv, err := st.ListInvitationsByTeam(ctx, "tx")
	if err != nil || len(inv) != 1 {
		f.Fatal("invitation fixture")
	}
	before, err := st.GetUser(ctx, "demoted")
	if err != nil {
		f.Fatal("member fixture")
	}
	count := map[string]int{}
	for _, s := range []*Server{f.a, f.b} {
		s.authSvc.SetRemovalCounter(func(kind string) { count[kind]++ })
	}
	restore := f.stall()
	for _, test := range []struct{ kind, method, path, body string }{
		{"remove_team_member", "DELETE", "/api/teams/tx/members/removed", ""},
		{"withdraw_invitation", "DELETE", "/api/teams/tx/invitations/" + inv[0].ID, ""},
		{"write_team_member", "PATCH", "/api/teams/tx/members/demoted", `{"role":"member"}`},
		{"write_org_member", "PATCH", "/api/orgs/ox/members/demoted", `{"role":"member"}`},
	} {
		w := f.do(f.a, access, test.method, test.path, test.body, 200)
		key := psaReceipt(f.T, w, false)
		checkPSARows(f.T, f.db, "credential_acts", bson.M{"_id": key}, false)
		if test.body != "" {
			// A new HTTP request against the already lowered role is also
			// primary-only, even when it carries no idempotency key.
			psaReceipt(f.T, f.do(f.b, access, test.method, test.path, test.body, 200), false)
		}
		if count[test.kind] != 1 {
			f.Fatal("missing or duplicate removal signal")
		}
	}
	for _, majority := range []bool{false, true} {
		if ok, err := st.AccessGone(ctx, "removed", "", "tx", "", majority); err != nil || ok == majority {
			f.Fatal("wrong seat visibility")
		}
		if ok, err := st.AccessGone(ctx, "", "", "tx", inv[0].ID, majority); err != nil || ok == majority {
			f.Fatal("wrong invitation visibility")
		}
		for _, team := range []string{"", "tx"} {
			if ok, err := st.GrantHasRole(ctx, "demoted", "ox", team, "member", majority); err != nil || ok == majority {
				f.Fatal("wrong demotion visibility")
			}
		}
	}
	restore()
	after, err := st.GetUser(ctx, "demoted")
	a, b := before.Grants("ox", "tx"), after.Grants("ox", "tx")
	if err != nil || b.Team != a.Team+1 || b.Org != a.Org+1 || before.StandingStamp != after.StandingStamp || before.CredentialVersion != after.CredentialVersion {
		f.Fatal("demotion retry changed an unrelated clock")
	}
	for _, team := range []string{"", "tx"} {
		if ok, err := st.GrantHasRole(ctx, "demoted", "ox", team, "member", true); err != nil || !ok {
			f.Fatal("demotion failed to replicate")
		}
	}
}

// Trigger the other client at the chosen credential write inside a transaction.
type beforeStepUpTouch struct {
	identity.Store
	target  string
	advance bool
	run     func()
}

func (s *beforeStepUpTouch) WriteCredential(ctx context.Context, id string, w identity.CredentialWrite) (identity.User, error) {
	if id == s.target && w.Advance == s.advance && (s.advance || w.IfVersion != nil) && s.run != nil {
		run := s.run
		s.run = nil
		run()
	}
	return s.Store.WriteCredential(ctx, id, w)
}

// The role writer uses the other HTTP service while the administrator
// holds an admitted target. Its commit must precede the target write.
func crossScopeStepUp(f *stepUpPSA) {
	ctx := f.Context()
	owner := f.newOwner("ox", "tx")
	pin := f.mint(owner.AccessToken, "tx")
	grant := func(role string) func() {
		return func() {
			f.do(f.b, pin.Token, "PATCH", "/api/orgs/ox/members/"+f.member.User.ID, `{"role":"`+role+`"}`, 200)
			if got, ok := orgRowRole(f.T, f.b, f.member.User.ID, "ox"); !ok || string(got) != role {
				f.Fatal("org role was not committed")
			}
		}
	}
	admin, err := f.a.signer.Verify(f.admin.AccessToken)
	if err != nil {
		f.Fatal("invalid administrator")
	}
	svc := f.a.authSvc
	observe := &beforeStepUpTouch{Store: f.a.authStore(), target: f.member.User.ID, advance: true}
	svc.SetStoreForTest(observe)
	target := func() identity.User {
		u, err := f.b.authStore().GetUser(ctx, f.member.User.ID)
		if err != nil {
			f.Fatal("missing member")
		}
		return u
	}
	u := target()
	observe.run = grant("admin")
	result, err := svc.ResetAccount(auth.WithTarget(ctx, u), admin, u)
	if err != nil || result.Temporary == "" || observe.run != nil || target().Status != identity.UserStatusPendingPasswordChange {
		f.Fatal("scoped promotion blocked the reset")
	}
	u = target()
	observe.run = grant("member")
	address := "replacement@example.test"
	_, _, err = svc.ChangeAccount(auth.WithTarget(ctx, u), admin, u, identity.UserPatch{Email: &address})
	if err != nil || observe.run != nil || target().Email != address {
		f.Fatal("scoped demotion blocked the address change")
	}
	u = target()
	observe.run = func() {
		// A concurrent platform grant changes authority without advancing
		// the target's credential version.
		role := true
		current := target()
		current.Provenance.SetPlatformRole(true, time.Now())
		if _, err := f.b.authStore().PatchUser(ctx, u.ID, identity.UserPatch{IsSuperAdmin: &role, Provenance: current.Provenance}); err != nil {
			f.Fatal("platform grant failed")
		}
	}
	result, err = svc.ResetAccount(auth.WithTarget(ctx, u), admin, u)
	after := target()
	if !errors.Is(err, auth.ErrCredentialConflict) || observe.run != nil || !after.IsSuperAdmin || after.CredentialVersion != u.CredentialVersion || result.Temporary != "" {
		f.Fatal("platform grant did not fence the reset")
	}
}

// Reserve the attempt while the replica set is healthy. Stop replication
// only after the new root and the old one's revocation have been staged.
func uncertainReplacement(f *stepUpPSA) {
	access := f.member.AccessToken
	actor := ageStepUpSession(f.policyFixture, f.db)
	prompt := stepDenied(f.policyFixture, access, mfa.KindRecovery)
	body := stepBody(f.T, prompt, mfa.KindRecovery, f.answers.recovery)
	var restore func()
	hook := &beforeStepUpTouch{Store: f.b.authStore(), target: actor.UserID, run: func() { restore = f.stall() }}
	f.b.authSvc.SetStoreForTest(hook)
	w := f.do(f.b, access, "POST", stepUpVerify, body, 503)
	f.code(w, "credential_not_durable")
	reply := policyResult[AuthSessionResponse](f.T, w)
	if restore == nil || reply.AccessToken != "" || reply.SessionLineage != "" || len(w.Result().Cookies()) != 0 {
		f.Fatal("unconfirmed replacement published a credential")
	}
	prior := bson.M{"user_id": actor.UserID, "lineage": actor.SessionLineage, "revoked_at": bson.M{"$ne": nil}}
	next := bson.M{"user_id": actor.UserID, "generation": actor.SessionGeneration, "lineage": bson.M{"$ne": actor.SessionLineage}, "revoked_at": nil}
	for _, durable := range []bool{false, true} {
		if durable {
			restore()
		}
		for _, filter := range []bson.M{prior, next} {
			checkPSARows(f.T, f.db, auth.SessionsCollectionName, filter, durable)
		}
		w = f.do(f.a, access, "POST", stepUpVerify, body, 401)
		if len(w.Result().Cookies()) != 0 || policyResult[AuthSessionResponse](f.T, w).AccessToken != "" {
			f.Fatal("retry published the unconfirmed session")
		}
	}
}
