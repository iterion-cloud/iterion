package server

import (
	"context"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

// personalSpaceOwners reads, in one read, the accounts that own the personal
// organizations among orgs, keyed by account id. They only word a label: a
// read that fails is logged and answers what it could read, and the views then
// show the stored name.
func (s *Server) personalSpaceOwners(ctx context.Context, orgs []identity.Org) map[string]identity.User {
	var ids []string
	for _, o := range orgs {
		if o.Personal && o.CreatedBy != "" {
			ids = append(ids, o.CreatedBy)
		}
	}
	return s.spaceOwners(ctx, ids)
}

// personalTeamOwners is personalSpaceOwners for the personal teams of teams.
func (s *Server) personalTeamOwners(ctx context.Context, teams map[string]identity.Team) map[string]identity.User {
	var ids []string
	for _, t := range teams {
		if t.Personal && t.CreatedBy != "" {
			ids = append(ids, t.CreatedBy)
		}
	}
	return s.spaceOwners(ctx, ids)
}

func (s *Server) spaceOwners(ctx context.Context, ids []string) map[string]identity.User {
	if len(ids) == 0 {
		return nil
	}
	owners, err := s.authStore().GetUsersByIDs(ctx, uniqueStrings(ids))
	if err != nil {
		s.logSpaceRead("read the owners of personal organizations", err)
	}
	return owners
}

// personalSpaceTitle is what viewerID reads for o, empty when o is not a
// personal organization or its owner is unknown.
func personalSpaceTitle(o identity.Org, owners map[string]identity.User, viewerID string) string {
	owner, ok := owners[o.CreatedBy]
	if !o.Personal || !ok {
		return ""
	}
	return identity.PersonalSpaceTitle(o.Name, owner, viewerID)
}

// spaceAsRead answers the name and the slug viewerID reads for an organization
// or a team. One that is not personal reads as stored. A personal one reads
// under its title, or its stored name when the owner could not be read; and a
// viewer who may not read its roster gets neither a stored name nor a slug,
// which can both be the owner's address and do not say so: the title or the
// label, and the id, which every route takes where it takes a slug.
func spaceAsRead(personal bool, createdBy, name, slug, id string, owners map[string]identity.User, viewerID string, readsRoster bool) (string, string) {
	if !personal {
		return name, slug
	}
	title := ""
	if owner, ok := owners[createdBy]; ok {
		title = identity.PersonalSpaceTitle(name, owner, viewerID)
	}
	if readsRoster {
		if title == "" {
			title = name
		}
		return title, slug
	}
	if title == "" {
		title = identity.PersonalSpaceLabel
	}
	return title, id
}

// membershipView is team t as viewerID, who holds role on it, reads it. A role
// that only edits configuration reads no roster.
func membershipView(t identity.Team, role identity.Role, owners map[string]identity.User, viewerID string) MembershipView {
	name, slug := spaceAsRead(t.Personal, t.CreatedBy, t.Name, t.Slug, t.ID, owners, viewerID, !role.IsConfigOnly())
	return MembershipView{TeamID: t.ID, TeamName: name, TeamSlug: slug, Role: string(role), Personal: t.Personal}
}

// aloneInSpace reports whether userID is known to be the one account with
// access to org, a personal organization of theirs whose teams are teams: its
// only member, and the only holder of a grant on its teams (a config curator
// holds one with no membership of the organization). It reads the rosters of
// userID's own space alone; a guest is not alone, whatever they say. A read
// that fails is logged and answers false: the view then says nothing about who
// else is there.
func (s *Server) aloneInSpace(ctx context.Context, org identity.Org, teams []identity.Team, userID string) bool {
	if !org.Personal || org.CreatedBy != userID {
		return false
	}
	st := s.authStore()
	members, err := st.ListOrgMembershipsByOrg(ctx, org.ID)
	if err != nil {
		s.logSpaceRead("list the members of organization "+org.ID, err)
		return false
	}
	for _, m := range members {
		if m.UserID != userID {
			return false
		}
	}
	for _, t := range teams {
		grants, err := st.ListMembershipsByTeam(ctx, t.ID)
		if err != nil {
			s.logSpaceRead("list the grants of team "+t.ID, err)
			return false
		}
		for _, g := range grants {
			if g.UserID != userID {
				return false
			}
		}
	}
	return len(members) > 0
}

func (s *Server) logSpaceRead(what string, err error) {
	if s.logger != nil {
		s.logger.Error("personal spaces: %s: %v", what, err)
	}
}

// adminOrgViews renders orgs for the platform's administrators: a personal
// organization also says whose it is.
func (s *Server) adminOrgViews(ctx context.Context, orgs ...identity.Org) []orgView {
	owners := s.personalSpaceOwners(ctx, orgs)
	views := make([]orgView, 0, len(orgs))
	for _, o := range orgs {
		v := toOrgView(o)
		if v.DisplayName = personalSpaceTitle(o, owners, ""); v.DisplayName != "" {
			v.OwnerEmail = owners[o.CreatedBy].Email
		}
		views = append(views, v)
	}
	return views
}
