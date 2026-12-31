package mongo

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/pat"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// The time an act has, over its admission, its transaction and its retries.
// A test that stalls the set waits for stalledActBudget to run out. Every other
// one judges what the act decides, on steadyActBudget: no loaded machine gets
// there, so running out of time never reads as a verdict.
const (
	stalledActBudget = 2 * time.Second
	steadyActBudget  = time.Minute
)

func psaAccessFixture(t *testing.T, db *mongo.Database, log *bytes.Buffer) (*auth.Service, auth.Identity, *pat.MongoStore, *auth.JWTSigner) {
	t.Helper()
	ring, signer := accessFixtureKeys(t)
	svc, id, pats := accessFixtureOwner(t, db, log, ring, signer, stalledActBudget)
	return svc, id, pats, signer
}

func accessFixtureOwner(t *testing.T, db *mongo.Database, log *bytes.Buffer, ring mfa.KeyRing, signer *auth.JWTSigner, budget time.Duration) (*auth.Service, auth.Identity, *pat.MongoStore) {
	t.Helper()
	ctx := t.Context()
	svc, pats := accessPod(t, db, log, ring, ring, signer, budget)
	login, err := svc.Register(ctx, "ending@example.test", "only-a-synthetic-fixture", "Fixture", "", "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	id, err := signer.Verify(login.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.CheckStanding(ctx, id); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"one", "two"} {
		if err := pats.Create(ctx, pat.Token{ID: name, UserID: id.UserID, TokenHash: name, CreatedAt: time.Now()}); err != nil {
			t.Fatal("create test PAT")
		}
	}
	return svc, id, pats
}

func accessFixtureKeys(t *testing.T) (mfa.KeyRing, *auth.JWTSigner) {
	t.Helper()
	key := func() []byte {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			t.Fatal(err)
		}
		return buf
	}
	ring, err := secrets.NewKeyRingSealer(map[string][]byte{"fixture": key()}, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	signer, err := auth.NewJWTSigner(base64.RawStdEncoding.EncodeToString(key()), 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return ring, signer
}

func accessPod(t *testing.T, db *mongo.Database, log *bytes.Buffer, ring mfa.KeyRing, actsRing auth.ActKeyRing, signer *auth.JWTSigner, budget time.Duration) (*auth.Service, *pat.MongoStore) {
	t.Helper()
	ctx := t.Context()
	users := identity.NewMongoStore(db)
	sessions := auth.NewMongoSessionStore(db)
	acts := auth.NewMongoCredentialActs(db, actsRing, budget, time.Hour)
	factors := mfa.NewMongoStore(db)
	for _, ensure := range []func(context.Context) error{users.EnsureSchema, sessions.EnsureSchema, acts.EnsureSchema, factors.EnsureSchema} {
		if err := ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}
	pats := pat.NewMongoStore(db)
	if err := pat.EnsureSchema(ctx, db); err != nil {
		t.Fatal(err)
	}
	records, err := auth.NewRecords(factors, ring, acts, auth.Backfill{DB: db, Sessions: sessions, Timeout: budget + time.Second}, mfa.Options{})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := auth.NewService(auth.Config{Store: users, Sessions: sessions, Records: records, Signer: signer, SignupMode: auth.SignupOpen, RefreshTTL: time.Hour, Logger: iterlog.New(iterlog.LevelError, log)})
	if err != nil {
		t.Fatal(err)
	}
	return svc, pats
}

func TestW2403AccessRemovalsOnPSA(t *testing.T) {
	db, stall, restore := psaWithoutItsSecondary(t)
	var log bytes.Buffer
	svc, id, pats, _ := psaAccessFixture(t, db, &log)
	count := make(map[string]int)
	svc.SetRemovalCounter(func(kind string) { count[kind]++ })
	ctx := auth.WithIdentity(t.Context(), id)
	act, err := auth.WithActID(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	stall()
	for _, repeat := range []bool{false, true} {
		replayed, err := svc.RemovePAT(ctx, pats, id, id.UserID, "one", false)
		if replayed != repeat || !auth.RemovalApplied(err) {
			t.Fatalf("revoke repeat=%v replay=%v err=%v", repeat, replayed, err)
		}
	}
	if ended, err := pats.AccessEnded(ctx, "one", id.UserID, false, false); err != nil || !ended {
		t.Fatal("the individual removal did not reach the primary")
	}
	for range 2 {
		end, err := svc.EndSessionsAndWhatTheyMinted(act, id.UserID, pats)
		if !end.Raised || !auth.RemovalApplied(err) {
			t.Fatalf("sign out: raised=%v err=%v", end.Raised, err)
		}
	}
	if _, err := svc.CheckStanding(ctx, id); err == nil {
		t.Fatal("session stands on the primary")
	}
	if ended, err := pats.AccessEnded(ctx, "two", id.UserID, false, false); err != nil || !ended {
		t.Fatal("account-wide removal did not reach the primary")
	}
	if count["sign_out_everywhere"] != 1 || count["revoke_pat"] != 1 || strings.Count(log.String(), "access removal not durable") != 2 {
		t.Fatal("missing or duplicate non-durable signal")
	}
	restore()
	// A repeated act sees a durable receipt once the secondary catches up.
	// An unrelated majority write provides a barrier after both removals.
	wait, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := db.Collection("barrier", options.Collection().SetWriteConcern(writeconcern.Majority())).InsertOne(wait, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if end, err := svc.EndSessionsAndWhatTheyMinted(act, id.UserID, pats); err != nil || !end.Raised {
		t.Fatalf("receipt missing after replication: %v", err)
	}
	if count["sign_out_everywhere"] != 1 || count["revoke_pat"] != 1 {
		t.Fatal("retry counted as another removal")
	}
}

// The two endings are independent acts. A repeated request for the
// absent seat or withdrawn invitation must leave both clocks untouched.
func TestW2801RosterRemovalsOnPSA(t *testing.T) {
	db, stall, restore := psaWithoutItsSecondary(t)
	var log bytes.Buffer
	svc, id, _, _ := psaAccessFixture(t, db, &log)
	st := svc.Store()
	ctx := auth.WithIdentity(t.Context(), id)
	actor, err := st.GetUser(ctx, id.UserID)
	if err != nil {
		t.Fatal(err)
	}
	team := actor.DefaultTeamID
	member, err := st.CreateUser(ctx, identity.User{ID: "member", Email: "member@example.test", Status: identity.UserStatusActive})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertMembership(ctx, identity.Membership{UserID: member.ID, TeamID: team, Role: identity.RoleAdmin}); err != nil {
		t.Fatal(err)
	}
	member, err = st.GetUser(ctx, member.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateInvitation(ctx, identity.Invitation{ID: "pending", TeamID: team, InvitedBy: id.UserID, Role: identity.RoleViewer, Email: "pending@example.test", TokenHash: "synthetic-invitation", CreatedAt: time.Now()}); err != nil {
		t.Fatal("could not create fixture invitation")
	}
	ctx = auth.WithTarget(auth.WithAdmission(ctx, actor), member)
	count := map[string]int{}
	svc.SetRemovalCounter(func(kind string) { count[kind]++ })
	if _, err := db.Collection("barrier", options.Collection().SetWriteConcern(writeconcern.Majority())).InsertOne(ctx, struct{}{}); err != nil {
		t.Fatal(err)
	}
	stall()
	for _, change := range []auth.GrantChange{
		{Kind: "remove_team_member", TeamID: team, MemberID: member.ID, Remove: true},
		{Kind: "withdraw_invitation", TeamID: team, InvitationID: "pending", Remove: true},
	} {
		for _, again := range []bool{false, true} {
			replayed, err := svc.GrantMutation(ctx, id, change, func(tx context.Context) error {
				if change.InvitationID != "" {
					return st.DeleteInvitation(tx, change.InvitationID)
				}
				return st.DeleteMembership(tx, member.ID, team)
			})
			if !auth.RemovalApplied(err) || replayed != again {
				t.Fatalf("%s retry=%v replay=%v err=%v", change.Kind, again, replayed, err)
			}
		}
		if count[change.Kind] != 1 {
			t.Fatalf("signal count for %s=%d", change.Kind, count[change.Kind])
		}
		for _, majority := range []bool{true, false} {
			gone, err := st.AccessGone(ctx, member.ID, "", team, change.InvitationID, majority)
			if err != nil || gone == majority {
				t.Fatalf("%s majority=%v gone=%v err=%v", change.Kind, majority, gone, err)
			}
		}
	}
	after, err := st.GetUser(ctx, member.ID)
	if err != nil || after.Grants("", team).Team != member.Grants("", team).Team+1 {
		t.Fatal("repeat changed grant version")
	}
	if strings.Count(log.String(), "access removal not durable") != 2 {
		t.Fatal("missing roster signal")
	}
	restore()
}
