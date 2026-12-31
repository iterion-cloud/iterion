package auth

import (
	"context"
	"errors"
	"regexp"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

// personalSpaceOf creates account id's personal organization and team the way
// a registration does (createPersonalTeam), and answers them.
func personalSpaceOf(t *testing.T, f *emailChangeFixture, id string) (identity.Org, identity.Team) {
	t.Helper()
	space, err := f.svc.createPersonalTeam(context.Background(), f.user(t, id))
	if err != nil {
		t.Fatalf("create the personal space of %s: %v", id, err)
	}
	return f.orgOf(t, space.orgID), space.team
}

// legacySpaceOf gives account id a personal space whose organization and team
// carry the slug and the name a creation derived from the address when slugs
// were derived.
func legacySpaceOf(t *testing.T, f *emailChangeFixture, id, slug, name string) (identity.Org, identity.Team) {
	t.Helper()
	ctx := context.Background()
	org, team := personalSpaceOf(t, f, id)
	if _, err := f.store.PatchOrg(ctx, org.ID, identity.OrgPatch{Slug: &slug, Name: &name}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.PatchTeam(ctx, team.ID, identity.TeamPatch{Slug: &slug, Name: &name}); err != nil {
		t.Fatal(err)
	}
	return f.orgOf(t, org.ID), f.teamOf(t, team.ID)
}

// drawnSlug fails unless slug is one a personal space draws: it carries
// nothing of any address.
func drawnSlug(t *testing.T, what, slug string) {
	t.Helper()
	if !regexp.MustCompile(`^personal-[0-9a-f]{12}$`).MatchString(slug) {
		t.Fatalf("%s slug = %q; want a drawn one", what, slug)
	}
}

func (f *emailChangeFixture) orgOf(t *testing.T, id string) identity.Org {
	t.Helper()
	o, err := f.store.GetOrg(context.Background(), id)
	if err != nil {
		t.Fatalf("read org %s: %v", id, err)
	}
	return o
}

func (f *emailChangeFixture) teamOf(t *testing.T, id string) identity.Team {
	t.Helper()
	tm, err := f.store.GetTeam(context.Background(), id)
	if err != nil {
		t.Fatalf("read team %s: %v", id, err)
	}
	return tm
}

// TestANewPersonalSpaceCarriesNoAddressInItsSlug: a registration names the
// space after the account and draws its slug, on the organization and the team.
func TestANewPersonalSpaceCarriesNoAddressInItsSlug(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	org, team := personalSpaceOf(t, f, "u1")
	if want := "Personal space"; org.Name != want || team.Name != want {
		t.Fatalf("names: org %q, team %q; want %q", org.Name, team.Name, want)
	}
	drawnSlug(t, "org", org.Slug)
	drawnSlug(t, "team", team.Slug)
	if org.Slug == team.Slug {
		t.Fatalf("the org and the team drew the same slug %q", org.Slug)
	}
}

// TestAConfirmedChangeMovesThePersonalSpaceDerivedFromTheAddress: a slug and a
// name derived from the address left stop carrying it, on the personal
// organization and team both: the slug becomes a drawn one, the name the label,
// and the result names them.
func TestAConfirmedChangeMovesThePersonalSpaceDerivedFromTheAddress(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	org, team := legacySpaceOf(t, f, "u1", "oldexampleorg", "old@example.org")

	res, err := f.svc.ConfirmEmailChange(context.Background(), f.request(t, "new@example.org"))
	if err != nil {
		t.Fatalf("ConfirmEmailChange: %v", err)
	}
	if res.PersonalSpaceErr != nil {
		t.Fatalf("PersonalSpaceErr = %v", res.PersonalSpaceErr)
	}
	want := "Personal space"
	o, tm := f.orgOf(t, org.ID), f.teamOf(t, team.ID)
	if o.Name != want || tm.Name != want {
		t.Fatalf("names after the change: org %q, team %q; want %q", o.Name, tm.Name, want)
	}
	drawnSlug(t, "org", o.Slug)
	drawnSlug(t, "team", tm.Slug)
	if len(res.PersonalSpaceRenamed) != 2 {
		t.Fatalf("PersonalSpaceRenamed = %v; want the org and the team", res.PersonalSpaceRenamed)
	}
}

// TestAPersonalSpaceItsOwnerRenamedStays: a slug and a name that are not the
// derived ones were chosen, and the address change leaves them.
func TestAPersonalSpaceItsOwnerRenamedStays(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	ctx := context.Background()
	org, team := personalSpaceOf(t, f, "u1")
	slug, name := "my-space", "My space"
	if _, err := f.store.PatchOrg(ctx, org.ID, identity.OrgPatch{Slug: &slug, Name: &name}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.PatchTeam(ctx, team.ID, identity.TeamPatch{Slug: &slug, Name: &name}); err != nil {
		t.Fatal(err)
	}
	renamed, err := f.svc.FollowAddressInPersonalSpace(ctx, "u1", "old@example.org", "new@example.org")
	if err != nil || len(renamed) != 0 {
		t.Fatalf("FollowAddressInPersonalSpace = %v, %v; want nothing renamed", renamed, err)
	}
	if o := f.orgOf(t, org.ID); o.Slug != slug || o.Name != name {
		t.Fatalf("a chosen org slug/name moved: %q/%q", o.Slug, o.Name)
	}
	if tm := f.teamOf(t, team.ID); tm.Slug != slug || tm.Name != name {
		t.Fatalf("a chosen team slug/name moved: %q/%q", tm.Slug, tm.Name)
	}
}

// TestTheRenameReadsACollisionSlug: a registration that met a taken slug
// derived a -N variant, which is still the address's, and moves off it.
func TestTheRenameReadsACollisionSlug(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	ctx := context.Background()
	org, _ := legacySpaceOf(t, f, "u1", "oldexampleorg-2", "old@example.org")
	if _, err := f.svc.FollowAddressInPersonalSpace(ctx, "u1", "old@example.org", "new@example.org"); err != nil {
		t.Fatal(err)
	}
	drawnSlug(t, "org", f.orgOf(t, org.ID).Slug)
}

// TestANamedAccountKeepsItsSpaceName: an account with a name has its space
// named after it, not after its address, and its drawn slug carries neither:
// nothing moves.
func TestANamedAccountKeepsItsSpaceName(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	ctx := context.Background()
	name := "Ada"
	if _, err := f.store.PatchUser(ctx, "u1", identity.UserPatch{Name: &name}); err != nil {
		t.Fatal(err)
	}
	org, _ := personalSpaceOf(t, f, "u1")
	renamed, err := f.svc.FollowAddressInPersonalSpace(ctx, "u1", "old@example.org", "new@example.org")
	if err != nil || len(renamed) != 0 {
		t.Fatalf("FollowAddressInPersonalSpace = %v, %v; want nothing renamed", renamed, err)
	}
	if o := f.orgOf(t, org.ID); o.Slug != org.Slug || o.Name != "Personal space · Ada" {
		t.Fatalf("org after the change: %q/%q; want %q, Personal space · Ada", o.Slug, o.Name, org.Slug)
	}
}

// TestAnotherAccountsPersonalSpaceIsNotRenamed: the account is a member of a
// personal space another account created, whose slug and name even read as
// derived from the address left: it is that account's, and stays.
func TestAnotherAccountsPersonalSpaceIsNotRenamed(t *testing.T) {
	f := newEmailChangeFixture(t, nil)
	ctx := context.Background()
	now := time.Now().UTC()
	o := identity.Org{ID: "org-of-u2", Name: "old@example.org", Slug: "oldexampleorg", CreatedBy: "u2", Personal: true, CreatedAt: now, UpdatedAt: now}
	if _, err := f.store.CreateOrg(ctx, o); err != nil {
		t.Fatal(err)
	}
	tm := identity.Team{ID: "team-of-u2", OrgID: o.ID, Name: "old@example.org", Slug: "oldexampleorg", CreatedBy: "u2", Personal: true, CreatedAt: now, UpdatedAt: now}
	if _, err := f.store.CreateTeam(ctx, tm); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertOrgMembership(ctx, identity.OrgMembership{UserID: "u1", OrgID: o.ID, Role: identity.OrgRoleMember, JoinedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertMembership(ctx, identity.Membership{UserID: "u1", TeamID: tm.ID, Role: identity.RoleMember, JoinedAt: now}); err != nil {
		t.Fatal(err)
	}
	renamed, err := f.svc.FollowAddressInPersonalSpace(ctx, "u1", "old@example.org", "new@example.org")
	if err != nil || len(renamed) != 0 {
		t.Fatalf("FollowAddressInPersonalSpace = %v, %v; want nothing renamed", renamed, err)
	}
	if got := f.orgOf(t, o.ID); got.Slug != "oldexampleorg" || got.Name != "old@example.org" {
		t.Fatalf("another account's personal org moved: %q/%q", got.Slug, got.Name)
	}
	if got := f.teamOf(t, tm.ID); got.Slug != "oldexampleorg" || got.Name != "old@example.org" {
		t.Fatalf("another account's personal team moved: %q/%q", got.Slug, got.Name)
	}
}

// patchOrgFails is an identity store whose organization writes fail.
type patchOrgFails struct{ identity.Store }

var errOrgWriteFails = errors.New("org write fails")

func (patchOrgFails) PatchOrg(context.Context, string, identity.OrgPatch) (identity.Org, error) {
	return identity.Org{}, errOrgWriteFails
}

// TestARenameThatFailsIsAnsweredNotUndone: the address change is committed
// before the personal space moves, so a write that fails there leaves the
// change in place and is answered beside what did move, for the audit line.
func TestARenameThatFailsIsAnsweredNotUndone(t *testing.T) {
	f := newEmailChangeFixture(t, func(c *Config) { c.Store = patchOrgFails{Store: c.Store} })
	org, team := legacySpaceOf(t, f, "u1", "oldexampleorg", "old@example.org")
	res, err := f.svc.ConfirmEmailChange(context.Background(), f.request(t, "new@example.org"))
	if err != nil {
		t.Fatalf("ConfirmEmailChange: %v", err)
	}
	if u := f.user(t, "u1"); u.Email != "new@example.org" {
		t.Fatalf("the address change was undone: %q", u.Email)
	}
	if !errors.Is(res.PersonalSpaceErr, errOrgWriteFails) {
		t.Fatalf("PersonalSpaceErr = %v; want the org write's failure", res.PersonalSpaceErr)
	}
	if o := f.orgOf(t, org.ID); o.Slug != "oldexampleorg" {
		t.Fatalf("org slug = %q after a failed write", o.Slug)
	}
	drawnSlug(t, "team", f.teamOf(t, team.ID).Slug)
	if len(res.PersonalSpaceRenamed) != 1 {
		t.Fatalf("renamed %v; want the team moved despite the org", res.PersonalSpaceRenamed)
	}
}

// patchOrgFailsWhile is an identity store whose organization writes fail
// while fail is set.
type patchOrgFailsWhile struct {
	identity.Store
	fail *atomic.Bool
}

func (s patchOrgFailsWhile) PatchOrg(ctx context.Context, id string, p identity.OrgPatch) (identity.Org, error) {
	if s.fail.Load() {
		return identity.Org{}, errOrgWriteFails
	}
	return s.Store.PatchOrg(ctx, id, p)
}

// TestARenameThatFailedOnceIsMadeAtTheNextChange: a rename that failed at one
// change leaves a slug derived from an address the account has since left
// twice; the next change still reads it as derived — from the address
// history, not only the address just left — and moves it.
func TestARenameThatFailedOnceIsMadeAtTheNextChange(t *testing.T) {
	fail := &atomic.Bool{}
	f := newEmailChangeFixture(t, func(c *Config) { c.Store = patchOrgFailsWhile{Store: c.Store, fail: fail} })
	ctx := context.Background()
	org, _ := legacySpaceOf(t, f, "u1", "oldexampleorg", "old@example.org")

	fail.Store(true)
	res, err := f.svc.ConfirmEmailChange(ctx, f.request(t, "mid@example.org"))
	if err != nil || !errors.Is(res.PersonalSpaceErr, errOrgWriteFails) {
		t.Fatalf("first change: %v, PersonalSpaceErr %v; want the org write's failure", err, res.PersonalSpaceErr)
	}
	if o := f.orgOf(t, org.ID); o.Slug != "oldexampleorg" {
		t.Fatalf("org slug after the failed rename = %q", o.Slug)
	}

	fail.Store(false)
	if _, err := f.svc.ConfirmEmailChange(ctx, f.request(t, "new@example.org")); err != nil {
		t.Fatalf("second change: %v", err)
	}
	o := f.orgOf(t, org.ID)
	drawnSlug(t, "org", o.Slug)
	if o.Name != "Personal space" {
		t.Fatalf("org name after the second change = %q", o.Name)
	}
}
