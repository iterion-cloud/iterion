package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// seedPersonalSpace gives the account id, called name, a personal organization
// stored under the name stored, which is its address when it holds one.
func seedPersonalSpace(t *testing.T, s *Server, id, name, stored string) {
	t.Helper()
	ctx, now := context.Background(), time.Now().UTC()
	email := id + "@example.org"
	if strings.Contains(stored, "@") {
		email = stored
	}
	if _, err := s.authStore().CreateUser(ctx, identity.User{ID: id, Name: name, Email: email, Status: identity.UserStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.authStore().CreateOrg(ctx, identity.Org{ID: "p-" + id, Name: stored, Slug: "p-" + id, CreatedBy: id, Personal: true, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	joinOrg(t, s, id, "p-"+id, identity.OrgRoleOwner)
}

func joinOrg(t *testing.T, s *Server, user, org string, role identity.OrgRole) {
	t.Helper()
	if err := s.authStore().UpsertOrgMembership(context.Background(), identity.OrgMembership{UserID: user, OrgID: org, Role: role, JoinedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
}

func treeOrg(t *testing.T, s *Server, user, org string) OrgTreeView {
	t.Helper()
	tree, err := s.buildOrgTree(context.Background(), user)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range tree {
		if o.OrgID == org {
			return o
		}
	}
	t.Fatalf("%s is not in the tree of %s: %+v", org, user, tree)
	return OrgTreeView{}
}

func TestThePersonalSpaceIsWordedForItsReader(t *testing.T) {
	s := newOrgTestServer(t)
	seedPersonalSpace(t, s, "ada", "Ada", "Ada's team")
	seedOrg(t, s, "shared", "shared")
	joinOrg(t, s, "ada", "shared", identity.OrgRoleMember)

	own := treeOrg(t, s, "ada", "p-ada")
	if own.OrgName != "Personal space" || own.OrgSlug != "p-ada" || !own.OnlyMember {
		t.Fatalf("its owner, alone: %+v", own)
	}
	if o := treeOrg(t, s, "ada", "shared"); o.OrgName == "Personal space" || o.OnlyMember {
		t.Fatalf("an organization that is not personal carries a personal wording: %+v", o)
	}

	joinOrg(t, s, "bob", "p-ada", identity.OrgRoleMember)
	if o := treeOrg(t, s, "ada", "p-ada"); o.OnlyMember {
		t.Fatalf("the owner is told they are alone beside a second member: %+v", o)
	}
	if o := treeOrg(t, s, "bob", "p-ada"); o.OrgName != "Personal space · Ada" || o.OnlyMember {
		t.Fatalf("a guest: %+v", o)
	}
}

// TestAConfigRoleOnAPersonalTeamReadsNoAddressAndIsCounted: a config curator or
// editor holds a grant on the team and no membership of the organization. They
// read neither roster, so no name and no slug they are shown carries the
// owner's address, whatever the older slug looks like, and the owner is not
// told they are alone.
func TestAConfigRoleOnAPersonalTeamReadsNoAddressAndIsCounted(t *testing.T) {
	for _, role := range []identity.Role{identity.RoleConfigCurator, identity.RoleConfigEditor} {
		for _, address := range []string{"ada@example.org", "personal-ada@example.org"} {
			t.Run(string(role)+" "+address, func(t *testing.T) {
				s := newOrgTestServer(t)
				seedPersonalSpace(t, s, "ada", "", address)
				ctx, now := context.Background(), time.Now().UTC()
				slug := identity.SlugifyTeamName(address)
				if _, err := s.authStore().PatchOrg(ctx, "p-ada", identity.OrgPatch{Slug: &slug}); err != nil {
					t.Fatal(err)
				}
				if _, err := s.authStore().CreateTeam(ctx, identity.Team{ID: "t-ada", OrgID: "p-ada", Name: address, Slug: slug, CreatedBy: "ada", Personal: true, CreatedAt: now, UpdatedAt: now}); err != nil {
					t.Fatal(err)
				}
				grant := func(user string, role identity.Role) {
					if err := s.authStore().UpsertMembership(ctx, identity.Membership{UserID: user, TeamID: "t-ada", Role: role, JoinedAt: now}); err != nil {
						t.Fatal(err)
					}
				}
				grant("ada", identity.RoleOwner)
				if o := treeOrg(t, s, "ada", "p-ada"); !o.OnlyMember || o.OrgSlug != slug {
					t.Fatalf("its owner, alone: %+v", o)
				}
				grant("guest", role)
				if o := treeOrg(t, s, "ada", "p-ada"); o.OnlyMember {
					t.Fatalf("the owner is told they are alone beside a %s: %+v", role, o)
				}

				for what, srv := range map[string]*Server{"readable": s, "owner unreadable": orgTestServerOver(t, failingSpaceReads{s.authStore()})} {
					w := httptest.NewRecorder()
					srv.handleListTeams(w, orgReq(auth.WithIdentity(ctx, auth.Identity{UserID: "guest"}), "GET", "/api/teams", "", ""))
					tree, err := srv.buildOrgTree(ctx, "guest")
					if err != nil {
						t.Fatal(err)
					}
					b, _ := json.Marshal(tree)
					if strings.Contains(string(b)+w.Body.String(), "example") {
						t.Fatalf("%s: the owner's address is in %s %s", what, b, w.Body)
					}
					if !strings.Contains(w.Body.String(), `"team_name":"Personal space","team_slug":"t-ada"`) {
						t.Fatalf("%s: GET /api/teams = %s", what, w.Body)
					}
					if role == identity.RoleConfigCurator && !strings.Contains(string(b), `"org_name":"Personal space","org_slug":"p-ada"`) {
						t.Fatalf("%s: the tree = %s", what, b)
					}
				}
			})
		}
	}
}

// failingSpaceReads fails the two reads that only word a personal space.
type failingSpaceReads struct{ identity.Store }

func (failingSpaceReads) GetUsersByIDs(context.Context, []string) (map[string]identity.User, error) {
	return nil, errors.New("store unreachable")
}

func (failingSpaceReads) ListOrgMembershipsByOrg(context.Context, string) ([]identity.OrgMembership, error) {
	return nil, errors.New("store unreachable")
}

func TestAnUnreadableOwnerNeitherFailsTheTreeNorClaimsAnything(t *testing.T) {
	s := newOrgTestServer(t)
	seedPersonalSpace(t, s, "ada", "Ada", "Ada's team")
	broken := orgTestServerOver(t, failingSpaceReads{s.authStore()})

	if o := treeOrg(t, broken, "ada", "p-ada"); o.OrgName != "Ada's team" || o.OnlyMember {
		t.Fatalf("with the wording reads down: %+v", o)
	}
}

func TestOnlyTheConsoleReadsWhoOwnsAPersonalSpace(t *testing.T) {
	s := newOrgTestServer(t)
	seedPersonalSpace(t, s, "p1", "probe", "probe's team")
	seedPersonalSpace(t, s, "p2", "probe", "probe's team")
	seedOrg(t, s, "shared", "shared")

	w := httptest.NewRecorder()
	s.handleAdminListOrgs(w, orgReq(context.Background(), "GET", "/api/admin/orgs", "", ""))
	var out struct {
		Orgs []orgView `json:"orgs"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	owner := map[string]string{}
	for _, o := range out.Orgs {
		if o.Personal != (o.DisplayName == "Personal space · probe") || o.Personal != (o.OwnerEmail != "") {
			t.Fatalf("console row: %+v", o)
		}
		owner[o.ID] = o.OwnerEmail
	}
	if owner["p-p1"] != "p1@example.org" || owner["p-p2"] != "p2@example.org" {
		t.Fatalf("two spaces of the same name are not told apart: %v", owner)
	}

	w = httptest.NewRecorder()
	r := orgReq(auth.WithIdentity(context.Background(), auth.Identity{UserID: "p1", OrgID: "p-p1", OrgRole: identity.OrgRoleOwner}), "GET", "/api/orgs/p-p1", "", "p-p1")
	s.handleGetOrg(w, r)
	if body := w.Body.String(); w.Code != 200 || !strings.Contains(body, `"display_name":"Personal space"`) || strings.Contains(body, "owner_email") {
		t.Fatalf("GET /api/orgs/{id}: %d %s", w.Code, body)
	}
}
