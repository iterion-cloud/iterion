package mongo

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/pat"
)

// Insert another transaction after the administrator has completed
// admission, just before the target write starts its snapshot.
type beforeAdminWrite struct {
	identity.Store
	target string
	before func() error
}

func (b *beforeAdminWrite) WriteCredential(ctx context.Context, id string, w identity.CredentialWrite) (identity.User, error) {
	if id == b.target && w.Advance && b.before != nil {
		fn := b.before
		b.before = nil
		if err := fn(); err != nil {
			return identity.User{}, err
		}
	}
	return b.Store.WriteCredential(ctx, id, w)
}

func psaPATReader(s *auth.Service, rows *pat.MongoStore) {
	s.SetPATReader(func(ctx context.Context, id string, now time.Time) (auth.PATSnapshot, error) {
		t, err := rows.Get(ctx, id)
		if err != nil {
			return auth.PATSnapshot{}, err
		}
		return auth.PATSnapshot{ID: t.ID, TeamID: t.TeamID, UserID: t.UserID, Usable: t.Usable(now, time.Hour), Floor: t.TokenFloor, RevocationFloor: t.TokenRevocationFloor, Assurance: t.Assurance, Stamp: t.ProofStamp}, nil
	}, rows)
}

func TestW2804ScopedRoleWriteDuringAdminAct(t *testing.T) {
	db, _, _ := psaWithoutItsSecondary(t)
	scopedRoleWriteDuringAdminAct(t, db, db)
}

func scopedRoleWriteDuringAdminAct(t *testing.T, db, other *mongo.Database) {
	t.Helper()
	var log bytes.Buffer
	ring, signer := accessFixtureKeys(t)
	svc, owner, rows := accessFixtureOwner(t, db, &log, ring, signer, steadyActBudget)
	st := svc.Store()
	ctx := t.Context()
	psaPATReader(svc, rows)
	u, err := st.GetUser(ctx, owner.UserID)
	if err != nil {
		t.Fatal(err)
	}
	org, team := u.DefaultOrgID, u.DefaultTeamID
	_, err = svc.PATWrite(ctx, owner, team, "new_pat", []string{"owner"}, func(w auth.Write) error {
		a := w.Assurance()
		return rows.Create(w.Context(), pat.Token{ID: "owner", Name: "owner", TokenHash: "synthetic-owner", TeamID: team, UserID: u.ID, CreatedAt: time.Now(), Assurance: &a, ProofStamp: identity.StampProvenance(time.Now(), "pat", u.ID, "owner")})
	})
	if err != nil {
		t.Fatalf("owner pin: %v", err)
	}
	pinned := auth.Identity{Credential: auth.CredentialPAT, CredentialID: "owner", UserID: u.ID, TeamID: team, TeamPin: team, OrgID: org, OrgPin: org, Role: identity.RoleOwner}
	register := func(address string) identity.User {
		login, err := svc.Register(ctx, address, "only-a-synthetic-fixture", "Fixture", "", "ua", "ip")
		if err != nil {
			t.Fatalf("register: %v", err)
		}
		return login.User
	}
	administrator := register("admin@example.test")
	setRole := func(id string, role bool) error {
		row, err := st.GetUser(ctx, id)
		if err != nil {
			return err
		}
		row.Provenance.SetPlatformRole(role, time.Now())
		_, err = st.PatchUser(ctx, id, identity.UserPatch{IsSuperAdmin: &role, Provenance: row.Provenance})
		return err
	}
	if err := setRole(administrator.ID, true); err != nil {
		t.Fatal(err)
	}
	opened, err := svc.Login(ctx, administrator.Email, "only-a-synthetic-fixture", "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	admin, err := signer.Verify(opened.AccessToken)
	if err != nil || !admin.IsSuperAdmin {
		t.Fatal("admin lacks authority")
	}
	member := register("member@example.test")
	if err := st.UpsertMembership(ctx, identity.Membership{UserID: member.ID, Role: identity.RoleMember, TeamID: team}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertOrgMembership(ctx, identity.OrgMembership{UserID: member.ID, Role: identity.OrgRoleMember, OrgID: org}); err != nil {
		t.Fatal(err)
	}
	if err := svc.ArmRecords(ctx, time.Now(), map[string]bool{admin.UserID: true}); err != nil {
		t.Fatal(err)
	}
	granter := svc
	if db != other {
		var rows *pat.MongoStore
		granter, rows = accessPod(t, other, &log, ring, ring, signer, steadyActBudget)
		if err := granter.ArmRecords(ctx, time.Now(), map[string]bool{admin.UserID: true}); err != nil {
			t.Fatal(err)
		}
		psaPATReader(granter, rows)
	}
	store := &beforeAdminWrite{Store: st, target: member.ID}
	svc.SetStoreForTest(store)
	target := func() identity.User {
		v, err := st.GetUser(ctx, member.ID)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	grant := func(role identity.OrgRole) func() error {
		return func() error {
			v := target()
			c := auth.WithTarget(auth.WithAdmission(ctx, u), v)
			change := auth.GrantChange{MemberID: v.ID, OrgID: org, OrgOnly: true, BindingFields: []string{string(role)}, Kind: "write_org_member"}
			_, err := granter.GrantMutation(c, pinned, change, func(tx context.Context) error {
				return granter.Store().UpsertOrgMembership(tx, identity.OrgMembership{UserID: v.ID, OrgID: org, Role: role})
			})
			return err
		}
	}
	v := target()
	store.before = grant(identity.OrgRoleAdmin)
	reset, err := svc.ResetAccount(auth.WithTarget(ctx, v), admin, v)
	if err != nil || reset.User.Status != identity.UserStatusPendingPasswordChange || store.before != nil {
		t.Fatalf("reset interrupted by scoped grant: %v", err)
	}
	v = target()
	email := "moved@example.test"
	store.before = grant(identity.OrgRoleMember)
	_, _, err = svc.ChangeAccount(auth.WithTarget(ctx, v), admin, v, identity.UserPatch{Email: &email})
	if err != nil || target().Email != email || store.before != nil {
		t.Fatalf("address change interrupted by scoped grant: %v", err)
	}
	v = target()
	store.before = func() error { return setRole(v.ID, true) }
	_, err = svc.ResetAccount(auth.WithTarget(ctx, v), admin, v)
	if !errors.Is(err, auth.ErrCredentialConflict) || store.before != nil || !target().IsSuperAdmin {
		t.Fatalf("platform grant was not a conflict: %v", err)
	}
}
