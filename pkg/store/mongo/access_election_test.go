package mongo

import (
	"bytes"
	"context"
	"errors"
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
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// The harness owns every member. A test may only signal readiness and
// read which primary the driver actually selected.
func awaitElection(t *testing.T, db *mongo.Database, ready, next, prior string) string {
	t.Helper()
	if err := os.WriteFile("/tmp/"+ready, nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			t.Fatal("election timed out at " + next)
		case <-time.After(100 * time.Millisecond):
		}
		if _, err := os.Stat("/tmp/" + next); err != nil {
			continue
		}
		var hello struct {
			Primary  string `bson:"primary"`
			Me       string `bson:"me"`
			Writable bool   `bson:"isWritablePrimary"`
		}
		if db.RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&hello) == nil && hello.Writable && hello.Me == hello.Primary && hello.Me != "" && hello.Me != prior {
			return hello.Me
		}
	}
}

// A lost primary may take a locally confirmed ending with it. A replay
// removes only what the original ending named. Seats granted or accepted
// in the gap survive it, and sessions established before replay do not.
func TestW2403W2603W2801RemovalElection(t *testing.T) {
	if os.Getenv("ITERION_TEST_MONGO_PSA_ELECTION") != "1" {
		t.Skip("requires the isolated election phase of mongo-psa.sh")
	}
	db, stall, _ := psaWithoutItsSecondary(t)
	var log bytes.Buffer
	svc, id, pats, signer := psaAccessFixture(t, db, &log)
	st := svc.Store()
	ctx := auth.WithIdentity(t.Context(), id)
	claims, err := st.GetUser(ctx, id.UserID)
	if err != nil {
		t.Fatal(err)
	}
	team := claims.DefaultTeamID
	ctx = auth.WithAdmission(ctx, claims)
	member, err := st.CreateUser(ctx, identity.User{ID: "first", Email: "first@example.test", Status: identity.UserStatusActive})
	if err != nil {
		t.Fatal(err)
	}
	if err = st.UpsertMembership(ctx, identity.Membership{UserID: member.ID, TeamID: team, Role: identity.RoleAdmin}); err != nil {
		t.Fatal(err)
	}
	member, err = st.GetUser(ctx, member.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctx = auth.WithTarget(ctx, member)
	invite := func(email string) (string, identity.Invitation) {
		c := auth.ContextWithMintVerdict(ctx, auth.NewMintVerdict(auth.MintTeamToken, id.UserID))
		var code string
		var invite identity.Invitation
		_, err := svc.GrantMutation(c, id, auth.GrantChange{Kind: "mint_invitation", TeamID: team, BindingFields: []string{email}}, func(tx context.Context) error {
			var err error
			code, invite, err = svc.CreateInvitation(tx, auth.InvitationRequest{TeamID: team, InvitedBy: id.UserID, Role: identity.RoleAdmin, Email: email})
			return err
		})
		if err != nil {
			t.Fatalf("mint invitation: %v", err)
		}
		return code, invite
	}
	code, pending := invite("second@example.test")
	join := func(email, code string) string {
		opened, err := svc.Register(t.Context(), email, "only-a-synthetic-fixture", "Fixture", code, "ua", "ip")
		if err != nil {
			t.Fatalf("accept invitation: %v", err)
		}
		actor, err := signer.Verify(opened.AccessToken)
		if err != nil {
			t.Fatal("cannot read member identity")
		}
		active := auth.WithIdentity(auth.WithAdmission(t.Context(), opened.User), actor)
		if _, err = svc.AcceptInvitationForExistingUser(active, actor.UserID, code); err != nil {
			t.Fatalf("join team via invitation: %T", err)
		}
		return actor.UserID
	}
	login := func() auth.Identity {
		opened, err := svc.Login(t.Context(), "ending@example.test", "only-a-synthetic-fixture", "ua", "ip")
		if err != nil {
			t.Fatalf("sign in after election: %v", err)
		}
		who, err := signer.Verify(opened.AccessToken)
		if err != nil {
			t.Fatal(err)
		}
		return who
	}
	barrier := func() {
		wait, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		if _, err := db.Collection("barrier", options.Collection().SetWriteConcern(writeconcern.Majority())).InsertOne(wait, struct{}{}); err != nil {
			t.Fatal(err)
		}
	}
	count := map[string]int{}
	svc.SetRemovalCounter(func(kind string) { count[kind]++ })
	var hello struct {
		Me string `bson:"me"`
	}
	if err := db.RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&hello); err != nil || hello.Me == "" {
		t.Fatal("primary unavailable before election")
	}
	seat := auth.GrantChange{Kind: "remove_team_member", MemberID: member.ID, TeamID: team, Remove: true}
	withdraw := auth.GrantChange{Kind: "withdraw_invitation", InvitationID: pending.ID, TeamID: team, Remove: true}
	record := func() context.Context {
		act, err := auth.WithActID(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		return act
	}
	seatCtx, inviteCtx, patCtx, signCtx := record(), record(), record(), record()
	remove := func(retry bool) {
		check := func(kind string, err error) {
			if retry && err != nil || !retry && !auth.RemovalApplied(err) {
				t.Fatalf("%s retry=%v err=%v", kind, retry, err)
			}
			if count[kind] != 1 {
				t.Fatalf("%s signals=%d", kind, count[kind])
			}
		}
		_, err := svc.GrantMutation(seatCtx, id, seat, func(tx context.Context) error { return st.DeleteMembership(tx, member.ID, team) })
		check(seat.Kind, err)
		_, err = svc.GrantMutation(inviteCtx, id, withdraw, func(tx context.Context) error { return st.DeleteInvitation(tx, pending.ID) })
		check(withdraw.Kind, err)
		_, err = svc.RemovePAT(patCtx, pats, id, id.UserID, "one", false)
		check("revoke_pat", err)
		ended, err := svc.EndSessionsAndWhatTheyMinted(signCtx, id.UserID, pats)
		check("sign_out_everywhere", err)
		if !ended.Raised {
			t.Fatal("generation was not raised")
		}
	}
	checkState := func(ended bool) {
		// Check the committed row separately from full admission. After
		// election the first read can have to rediscover the new primary.
		sessions := auth.NewMongoSessionStore(db)
		revoked, err := sessions.SessionRevoked(ctx, auth.Session{UserID: id.UserID, LineageID: id.SessionLineage, Generation: id.SessionGeneration})
		if err != nil || revoked != ended {
			t.Fatalf("generation ended=%v want=%v err=%T", revoked, ended, err)
		}
		if _, err := svc.CheckStanding(ctx, id); errors.Is(err, auth.ErrSessionRevoked) != ended || !ended && err != nil {
			t.Fatalf("admission ended=%v error=%T timeout=%v durability=%v revoked=%v", ended, err, mongo.IsTimeout(err), errors.Is(err, auth.ErrCredentialNotDurable), errors.Is(err, auth.ErrSessionRevoked))
		}
		for _, row := range []string{"one", "two"} {
			gone, err := pats.AccessEnded(ctx, row, id.UserID, false, false)
			if err != nil || gone != ended {
				t.Fatal("unexpected PAT state")
			}
		}
		gone, err := st.AccessGone(ctx, member.ID, "", team, "", false)
		if err != nil || gone != ended {
			t.Fatal("unexpected seat state")
		}
	}
	if _, err := svc.CheckStanding(ctx, id); err != nil {
		t.Fatalf("standing before loss: %T", err)
	}
	policy := newPSAPolicy(t, db.Client().Database(db.Name()+"_policy"))
	resetStalled, resetRolledBack, resetRestored := resetElection(t, db)
	trustStalled, trustRolledBack, trustRestored := trustElection(t, db)
	barrier()
	stall()
	policy.stalled()
	resetStalled()
	trustStalled()
	remove(false)
	checkState(true)
	if strings.Count(log.String(), "access removal not durable") != 4 {
		t.Fatal("missing or duplicate primary-only signal")
	}
	elected := awaitElection(t, db, "primary-applied", "secondary-elected", hello.Me)
	policy.checkRows(readconcern.Local(), 0)
	resetRolledBack()
	trustRolledBack()
	checkState(false)
	if _, err := st.GetInvitation(ctx, pending.ID); err != nil {
		t.Fatal("invitation did not return after election")
	}
	if primary := awaitElection(t, db, "rollback-confirmed", "replication-restored", elected); primary != hello.Me {
		t.Fatal("unexpected final primary")
	}
	barrier()
	policy.recover(false)
	resetRestored()
	trustRestored()
	checkState(false)
	inGap := login()
	second := join("second@example.test", code)
	other, _ := invite("third@example.test")
	third := join("third@example.test", other)
	remove(true)
	checkState(true)
	if accepted, err := st.GetInvitation(ctx, pending.ID); err != nil || accepted.AcceptedAt == nil {
		t.Fatal("replay deleted an already accepted invitation")
	}
	for _, joined := range []string{second, third} {
		if m, err := st.GetMembership(ctx, joined, team); err != nil || m.Role != identity.RoleAdmin {
			t.Fatal("replay widened to a newly granted seat")
		}
	}
	if _, err := svc.CheckStanding(ctx, inGap); err == nil {
		t.Fatal("session opened before replay still stands")
	}
	if _, err := svc.CheckStanding(ctx, login()); err != nil {
		t.Fatalf("fresh sign-in after replay: %v", err)
	}
}
