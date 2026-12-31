package mongo

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/steps/mfarecords"
)

type pauseRoles struct {
	auth.Backfill
	interrupt bool
}

func (p *pauseRoles) MigrateAccount(ctx context.Context, dst migrate.Target, id string, claim time.Time, held bool) (bool, error) {
	if p.interrupt {
		p.interrupt = false
		return false, errors.New("stop immediately after claiming")
	}
	return p.Backfill.MigrateAccount(ctx, dst, id, claim, held)
}

// Keep the real snapshot, lazy reader, eager backfill, login and admin
// operations in one test. Only the fleet and interrupt are synthetic.
func TestW237W404W502W803W901W1201RolesDuringInterruptedRollout(t *testing.T) {
	db, _, _ := psaWithoutItsSecondary(t)
	ctx := t.Context()
	var log bytes.Buffer
	ring, signer := accessFixtureKeys(t)
	svc, owner, _ := accessFixtureOwner(t, db, &log, ring, signer, steadyActBudget)
	st := svc.Store()
	account := func(id string) identity.User {
		t.Helper()
		u, err := st.GetUser(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	raw := func(id string, role bool) {
		t.Helper()
		if _, err := db.Collection("users").UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{"is_super_admin": role}}); err != nil {
			t.Fatal(err)
		}
	}
	add := func(name string, role bool) identity.User {
		t.Helper()
		opened, err := svc.Register(ctx, name+"@example.test", "only-a-synthetic-fixture", "Fixture", "", "ua", "ip")
		if err != nil {
			t.Fatalf("register: %v", err)
		}
		id := opened.User.ID
		_, err = db.Collection("users").UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{"is_super_admin": role}, "$unset": bson.M{"provenance.platform_role": 1}})
		if err != nil {
			t.Fatal(err)
		}
		return account(id)
	}
	login := func(u identity.User, role bool) auth.Identity {
		t.Helper()
		opened, err := svc.Login(ctx, u.Email, "only-a-synthetic-fixture", "ua", "ip")
		if err != nil {
			t.Fatalf("login %s: %v", u.ID, err)
		}
		actor, err := signer.Verify(opened.AccessToken)
		if err != nil {
			t.Fatal(err)
		}
		live, err := svc.CheckStanding(ctx, actor)
		if err != nil || actor.IsSuperAdmin != role || live.IsSuperAdmin != role {
			t.Fatalf("role actor %t live %t, want %t: %v", actor.IsSuperAdmin, live.IsSuperAdmin, role, err)
		}
		return actor
	}
	revoke := func(actor auth.Identity, target identity.User) {
		t.Helper()
		u := account(target.ID)
		remove := false
		updated, _, err := svc.ChangeAccount(auth.WithTarget(ctx, u), actor, u, identity.UserPatch{IsSuperAdmin: &remove})
		if err != nil || updated.IsSuperAdmin {
			t.Fatalf("role revocation: %v", err)
		}
		raw(u.ID, true)
		login(u, false)
	}
	y, z := add("before", true), add("after", false)
	early, late, untouched := add("revoked-before", true), add("revoked-after", true), add("legacy", true)
	admin := login(y, true)
	revoke(admin, early)

	r := recordsRunner(t, db, &recordFixture{})
	backfill := &pauseRoles{interrupt: true}
	var err error
	r.Registry, err = migrate.NewRegistry(mfarecords.New(backfill))
	if err != nil {
		t.Fatal(err)
	}
	steps := []string{mfarecords.StepID}
	if _, err := r.Census(ctx, steps); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Apply(ctx, steps, migrate.ApplyOptions{}); err == nil || backfill.interrupt {
		t.Fatalf("interrupted apply: %v", err)
	}
	entry, _, err := r.Ledger.Entry(ctx, steps[0])
	if err != nil {
		t.Fatal(err)
	}
	roles, err := migrate.LoadRoles(ctx, db, entry.ClaimSnapshot)
	if err != nil || !roles[y.ID] || roles[z.ID] || !roles[early.ID] || !roles[late.ID] || !roles[untouched.ID] {
		t.Fatalf("wrong first snapshot: %v", err)
	}
	raw(z.ID, true)
	if err := svc.ArmRecords(ctx, entry.FirstApplyAt(), roles); err != nil {
		t.Fatal(err)
	}
	admin = login(y, true)
	target := account(owner.UserID)
	if result, err := svc.ResetAccount(auth.WithTarget(ctx, target), admin, target); err != nil || result.User.Status != identity.UserStatusPendingPasswordChange {
		t.Fatalf("legacy administrator after claim: %v", err)
	}
	login(early, false)
	revoke(admin, late)
	raw(untouched.ID, false)
	raw(untouched.ID, true)
	login(untouched, true)
	post := login(z, false)
	grant := true
	target = account(owner.UserID)
	if _, _, err := svc.ChangeAccount(auth.WithTarget(ctx, target), post, target, identity.UserPatch{IsSuperAdmin: &grant}); !errors.Is(err, auth.ErrNotDerivable) || account(target.ID).IsSuperAdmin {
		t.Fatalf("late actor granted platform authority: %v", err)
	}
	if _, err := r.Apply(ctx, steps, migrate.ApplyOptions{Resume: true}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if _, err := r.Verify(ctx, steps); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Census(ctx, steps); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Apply(ctx, steps, migrate.ApplyOptions{}); err != nil {
		t.Fatalf("re-apply: %v", err)
	}
	final, _, err := r.Ledger.Entry(ctx, steps[0])
	if err != nil || entry.ClaimSnapshot != final.ClaimSnapshot || !entry.FirstApplyAt().Equal(final.FirstApplyAt()) {
		t.Fatal("re-apply moved the role snapshot")
	}
	login(y, true)
	login(early, false)
	login(late, false)
	login(untouched, true)
	login(z, false)
}
