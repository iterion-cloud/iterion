package admin

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

// ailing is an identity store whose reads fail as they do on a database.
type ailing struct {
	identity.Store
	err     error
	corrupt string // an account whose row does not decode
}

func (s ailing) GetOrg(ctx context.Context, id string) (identity.Org, error) {
	if s.err != nil {
		return identity.Org{}, s.err
	}
	return s.Store.GetOrg(ctx, id)
}

func (s ailing) GetTeam(ctx context.Context, id string) (identity.Team, error) {
	if s.err != nil {
		return identity.Team{}, s.err
	}
	return s.Store.GetTeam(ctx, id)
}

func (s ailing) GetUsersByIDs(ctx context.Context, ids []string) (map[string]identity.User, error) {
	if s.err != nil {
		return nil, s.err
	}
	users, err := s.Store.GetUsersByIDs(ctx, ids)
	if s.corrupt != "" {
		delete(users, s.corrupt)
		err = &identity.BulkDecodeError{Operation: "read", Failures: map[string]error{s.corrupt: errors.New("not a user")}}
	}
	return users, err
}

func TestTheDirectoryReadsTheIdentities(t *testing.T) {
	ctx, store, now := t.Context(), identity.NewMemoryStore(), time.Now().UTC()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, st := range []identity.TeamStatus{"", identity.TeamStatusActive, identity.TeamStatusSuspended, identity.TeamStatusReadOnly, identity.TeamStatusPendingDeletion} {
		_, err := store.CreateOrg(ctx, identity.Org{ID: "o-" + string(st), Name: "O", Slug: "o-" + string(st), CreatedAt: now})
		must(err)
		o, err := store.GetOrg(ctx, "o-"+string(st))
		must(err)
		o.Status = st
		must(store.UpdateOrg(ctx, o))
		_, err = store.CreateTeam(ctx, identity.Team{ID: "t-" + string(st), OrgID: "o1", Name: "T", Slug: "t-" + string(st), CreatedAt: now})
		must(err)
		if st != "" {
			_, err = store.PatchTeam(ctx, "t-"+string(st), identity.TeamPatch{Status: &st})
			must(err)
		}
		d, want := Identities{store}, Inactive
		if st == "" || st == identity.TeamStatusActive {
			want = Active
		}
		if got, err := d.Org(ctx, "o-"+string(st)); err != nil || got != want {
			t.Errorf("an organization %q: %v, %v", st, got, err)
		}
		if org, got, err := d.Team(ctx, "t-"+string(st)); err != nil || got != want || org != "o1" {
			t.Errorf("a team %q of %q: %v, %v", st, org, got, err)
		}
	}
	for _, u := range []struct {
		id string
		st identity.UserStatus
	}{{"active", identity.UserStatusActive}, {"pending", identity.UserStatusPendingPasswordChange}, {"disabled", identity.UserStatusDisabled}, {"elsewhere", identity.UserStatusActive}} {
		_, err := store.CreateUser(ctx, identity.User{ID: u.id, Email: u.id + "@example.org", Status: u.st, CreatedAt: now})
		must(err)
		team := "t-"
		if u.id == "elsewhere" {
			team = "t-active"
		}
		must(store.UpsertMembership(ctx, identity.Membership{UserID: u.id, TeamID: team, Role: identity.RoleMember, JoinedAt: now}))
	}
	// A membership whose account is gone.
	must(store.UpsertMembership(ctx, identity.Membership{UserID: "ghost", TeamID: "t-", Role: identity.RoleMember, JoinedAt: now}))
	d, asked := Identities{store}, []string{"active", "pending", "disabled", "elsewhere", "ghost", "nobody"}
	want := map[string]bool{"active": true, "pending": true, "disabled": false, "ghost": false}
	if got, err := d.Members(ctx, "t-", asked); err != nil || !maps.Equal(got, want) {
		t.Errorf("the members %v, %v; want %v", got, err, want)
	}

	// An absence is an answer.
	if got, err := d.Org(ctx, "nowhere"); err != nil || got != Gone {
		t.Errorf("no organization: %v, %v", got, err)
	}
	if org, got, err := d.Team(ctx, "nowhere"); err != nil || got != Gone || org != "" {
		t.Errorf("no team: %q, %v, %v", org, got, err)
	}
	// A failure is none, and one row that does not read says nothing of the others.
	down := errors.New("no primary")
	d = Identities{ailing{Store: store, err: down}}
	_, orgErr := d.Org(ctx, "o-active")
	_, _, teamErr := d.Team(ctx, "t-active")
	_, membersErr := d.Members(ctx, "t-", asked)
	for what, err := range map[string]error{"organization": orgErr, "team": teamErr, "members": membersErr} {
		if !errors.Is(err, down) {
			t.Errorf("%s: %v", what, err)
		}
	}
	want["active"] = false
	if got, err := (Identities{ailing{Store: store, corrupt: "active"}}).Members(ctx, "t-", asked); err != nil || !maps.Equal(got, want) {
		t.Errorf("with a corrupt account: %v, %v; want %v", got, err, want)
	}
}
