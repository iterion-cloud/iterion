package mongo

import (
	"bytes"
	"context"
	"errors"
	"os"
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

// W2402 also applies to an edit and an exemption. Neither a primary-only
// receipt nor an uncertain deadline commit may publish success. Exercise
// both outcomes of the same uncertainty, replication and rollback.
func TestW2402PolicyOnPSA(t *testing.T) {
	db, stall, restore := psaWithoutItsSecondary(t)
	f := newPSAPolicy(t, db)
	barrier := func() {
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()
		if _, err := db.Collection("barrier", options.Collection().SetWriteConcern(writeconcern.Majority())).InsertOne(ctx, bson.D{}); err != nil {
			t.Fatal("majority barrier failed")
		}
	}
	barrier()
	stall()
	f.stalled()
	restore()
	barrier()
	f.recover(true)
}

type psaPolicy struct {
	*testing.T
	db          *mongo.Database
	svc         *auth.Service
	restart     func() *auth.Service
	actor       auth.Identity
	target      string
	edit, grant context.Context
	policy      mfa.PolicyChange
	exemption   mfa.ExemptionChange
	epoch       time.Time
	deadline    time.Time
}

func newPSAPolicy(t *testing.T, db *mongo.Database) *psaPolicy {
	t.Helper()
	ctx := t.Context()
	ring, signer := accessFixtureKeys(t)
	svc, member, _ := accessFixtureOwner(t, db, &bytes.Buffer{}, ring, signer, stalledActBudget)
	const password = "only-a-synthetic-fixture"
	login, err := svc.Register(ctx, "admin@example.test", password, "Fixture", "", "ua", "ip")
	if err != nil {
		t.Fatal("administrator registration failed")
	}
	u, err := svc.Store().GetUser(ctx, login.User.ID)
	if err != nil {
		t.Fatal("administrator lookup failed")
	}
	yes := true
	u.Provenance.SetPlatformRole(true, time.Now())
	if _, err = svc.Store().PatchUser(ctx, u.ID, identity.UserPatch{IsSuperAdmin: &yes, Provenance: u.Provenance}); err != nil {
		t.Fatal("administrator grant failed")
	}
	login, err = svc.Login(ctx, u.Email, password, "ua", "ip")
	if err != nil {
		t.Fatal("administrator sign-in failed")
	}
	actor, err := signer.Verify(login.AccessToken)
	if err != nil || !actor.IsSuperAdmin {
		t.Fatal("missing administrator identity")
	}
	epoch := time.Now().UTC().Truncate(time.Millisecond)
	arm := func(s *auth.Service) {
		if err := s.ArmRecords(ctx, epoch, map[string]bool{actor.UserID: true}); err != nil {
			t.Fatal("records unavailable")
		}
	}
	arm(svc)
	u, err = svc.AdmissionStanding(ctx, actor)
	if err != nil {
		t.Fatal("administrator admission failed")
	}
	// Complete any lazy annotation before measuring read-only availability.
	if v, err := svc.GetMFAPolicy(ctx, actor, mfa.PlatformScope()); err != nil || v.Revision != 0 {
		t.Fatal("initial policy unavailable")
	}
	restart := func() *auth.Service {
		client, err := mongo.Connect(options.Client().ApplyURI(os.Getenv("ITERION_TEST_MONGO_PSA_URI")))
		if err != nil {
			t.Fatal("new client unavailable")
		}
		t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
		replica, _ := accessPod(t, client.Database(db.Name()), &bytes.Buffer{}, ring, ring, signer, steadyActBudget)
		arm(replica)
		return replica
	}
	act := func() context.Context {
		c, err := auth.WithActID(auth.WithAdmission(auth.WithIdentity(ctx, actor), u), "")
		if err != nil {
			t.Fatal("request binding failed")
		}
		return c
	}
	grace := int64(3600)
	return &psaPolicy{T: t, db: db, svc: svc, restart: restart, actor: actor, target: member.UserID, edit: act(), grant: act(), epoch: epoch,
		policy:    mfa.PolicyChange{Policy: &mfa.PolicySpec{GraceSeconds: &grace}},
		exemption: mfa.ExemptionChange{ExpiresAt: epoch.Add(time.Hour), Reason: "replacement"}}
}

func (f *psaPolicy) enforce() {
	f.svc.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return f.epoch, f.epoch, true })
}

func (f *psaPolicy) stalled() {
	if v, err := f.svc.GetMFAPolicy(f.Context(), f.actor, mfa.PlatformScope()); err != nil || v.Revision != 0 {
		f.Fatal("clean policy read required a majority write")
	}
	for range 2 {
		grant, err := f.svc.PutMFAExemption(f.grant, f.actor, f.target, f.exemption)
		if !errors.Is(err, auth.ErrCredentialNotDurable) || grant.Active || grant.Revision != 0 || grant.Replayed || grant.CommittedRevision != 0 {
			f.Fatalf("uncertain exemption reported a result (%T)", err)
		}
	}
	edit, err := f.svc.PutMFAPolicy(f.edit, f.actor, mfa.PlatformScope(), f.policy)
	if !errors.Is(err, auth.ErrCredentialNotDurable) || edit.Scope != "" || edit.Revision != 0 || edit.Replayed || edit.CommittedRevision != 0 {
		f.Fatalf("uncertain edit reported a result (%T)", err)
	}
	f.enforce()
	if u, _, err := f.svc.StandingAt(f.Context(), f.actor, mfa.PlatformScope(), ""); !errors.Is(err, auth.ErrCredentialNotDurable) || u.ID != "" {
		f.Fatalf("uncertain deadline reported a result (%T)", err)
	}
	f.deadline = f.checkDeadline()
	// Reads enforce the primary's policy. A retry of the actual edit still
	// needs a majority receipt, even when the policy can already be read.
	if v, err := f.svc.GetMFAPolicy(f.Context(), f.actor, mfa.PlatformScope()); err != nil || v.Revision != 1 {
		f.Fatal("primary-only policy missing from a clean read")
	}
	edit, err = f.svc.PutMFAPolicy(f.edit, f.actor, mfa.PlatformScope(), f.policy)
	if !errors.Is(err, auth.ErrCredentialNotDurable) || edit.Scope != "" || edit.Replayed || edit.CommittedRevision != 0 {
		f.Fatalf("primary-only receipt acknowledged (%T)", err)
	}
	f.checkRows(readconcern.Local(), 1)
	f.checkRows(readconcern.Majority(), 0)
}

func (f *psaPolicy) checkDeadline() time.Time {
	row, err := mfa.NewMongoStore(f.db).ReadTimeline(f.Context(), f.actor.UserID)
	if err != nil || len(row.Levels) != 1 || row.Levels[0].Key != "platform" || row.Levels[0].Failed != mfa.AAL2 || row.Levels[0].Due.Sub(row.Levels[0].Since) != time.Hour {
		f.Fatal("missing platform deadline at the edited grace")
	}
	return row.Levels[0].Due
}

func (f *psaPolicy) checkRows(rc *readconcern.ReadConcern, want int64) {
	ctx, cancel := context.WithTimeout(f.Context(), 10*time.Second)
	defer cancel()
	count := func(name string, filter bson.M) {
		n, err := f.db.Collection(name, options.Collection().SetReadConcern(rc)).CountDocuments(ctx, filter)
		if err != nil || n != want {
			f.Fatalf("%s read concern %s expected %d rows, found %d (%T)", name, rc.Level, want, n, err)
		}
	}
	for _, req := range []context.Context{f.edit, f.grant} {
		count("credential_acts", bson.M{"_id": auth.ActID(req)})
	}
	count(mfa.RevisionsCollection, bson.M{"change._id": "platform"})
	count(mfa.PoliciesCollection, bson.M{"_id": "platform", "act": auth.ActID(f.edit), "revision": 1})
	count(mfa.TimelinesCollection, bson.M{"_id": f.target, "exemption_act": auth.ActID(f.grant), "exemption.revision": 1})
	count(mfa.TimelinesCollection, bson.M{"_id": f.actor.UserID, "levels.key": "platform"})
}

// A fresh client must repeat only the lost acts, then find the receipts
// on every subsequent attempt. The very same request IDs cross the outage.
func (f *psaPolicy) recover(replicated bool) {
	f.svc = f.restart()
	for _, again := range []bool{replicated, true} {
		// Only a new majority commit can publish an audit revision.
		audit := int64(1)
		if again {
			audit = 0
		}
		grant, err := f.svc.PutMFAExemption(f.grant, f.actor, f.target, f.exemption)
		if err != nil || grant.Replayed != again || grant.CommittedRevision != audit || grant.Revision != 1 || !grant.Active {
			f.Fatalf("exemption after recovery replay=%v: %+v, %v", again, grant, err)
		}
		view, err := f.svc.PutMFAPolicy(f.edit, f.actor, mfa.PlatformScope(), f.policy)
		if err != nil || view.Replayed != again || view.CommittedRevision != audit || view.Revision != 1 || view.Scope != "platform" {
			f.Fatalf("edit after recovery replay=%v: replayed %v, revision %d, audited %d, scope %q, %v", again, view.Replayed, view.Revision, view.CommittedRevision, view.Scope, err)
		}
	}
	f.enforce()
	if _, _, err := f.svc.StandingAt(f.Context(), f.actor, mfa.PlatformScope(), ""); err != nil {
		f.Fatalf("platform grace missing on recovery: %v", err)
	}
	if f.checkDeadline().Equal(f.deadline) != replicated {
		f.Fatal("deadline did not follow the election outcome")
	}
	f.checkRows(readconcern.Majority(), 1)
}
