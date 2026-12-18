package auth

import (
	"context"
	"errors"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// Legacy grants form a graph, not a tree. A role change can introduce
// cycles. Each edge only adds anchors from a finite set, so a fixed point
// exists even when the last invitee is the first record visited.
type grantKey struct{ user, org string }

type grantNode struct {
	owner    grantKey
	actors   []string
	anchors  mfa.Anchors
	role     string
	existing *identity.GrantProvenance
	write    func(context.Context, *identity.GrantProvenance) error
	orgGrant bool
}

type grantGraph struct {
	writers   writerEpoch
	evidence  *evidence
	nodes     []*grantNode
	granted   map[grantKey]mfa.Anchors
	primaries map[string]mfa.Anchors
	queue     []string
}

func (p *accountPlan) planGrants(ctx context.Context, store identity.Store, facts *evidence, standIn mfa.Anchors, now, claim time.Time) error {
	g := grantGraph{writers: p.writers, evidence: facts, granted: map[grantKey]mfa.Anchors{}, primaries: map[string]mfa.Anchors{}, queue: []string{p.user.ID}}
	downstream, err := store.MembershipsGrantedBy(ctx, p.user.ID)
	if err != nil {
		return err
	}
	for _, grant := range downstream {
		g.queue = append(g.queue, grant.UserID)
	}
	for _, r := range facts.trails[p.user.ID] {
		if roleAudit(r.Action) && r.Actor == p.user.ID {
			g.queue = append(g.queue, r.Target)
		}
	}
	for len(g.queue) > 0 {
		id := g.queue[0]
		g.queue = g.queue[1:]
		if _, seen := g.primaries[id]; seen || id == "" {
			continue
		}
		if err := g.load(ctx, store, id, now, claim); err != nil {
			return err
		}
	}
	if err := g.resolve(ctx); err != nil {
		return err
	}
	for _, node := range g.nodes {
		if node.write == nil {
			continue
		}
		next := identity.NewGrantProvenance(node.role, now, node.anchors)
		p.stage(func(tx context.Context) error { return node.write(tx, next) })
	}
	invitations, err := store.PendingByInviter(ctx, p.user.ID)
	if err != nil {
		return err
	}
	for _, inv := range invitations {
		role := string(inv.Role) + "/" + string(inv.OrgRole)
		prior := g.writers.grant(inv.Provenance)
		if grantBound(prior, role) {
			continue
		}
		org, err := facts.org(ctx, store, inv.TeamID)
		if err != nil {
			return err
		}
		anchors := mfa.Union(standIn, g.granted[grantKey{p.user.ID, org}])
		next := identity.NewGrantProvenance(role, now, prior.Resolve(role, anchors))
		p.stage(func(tx context.Context) error { return store.AnnotateInvitation(tx, inv, next) })
	}
	return nil
}

func (e *evidence) org(ctx context.Context, store identity.Store, team string) (string, error) {
	if org, ok := e.teams[team]; ok {
		return org, nil
	}
	row, err := store.GetTeam(ctx, team)
	if err != nil && !errors.Is(err, identity.ErrNotFound) {
		return "", err
	}
	e.teams[team] = row.OrgID
	return row.OrgID, nil
}

func grantBound(p *identity.GrantProvenance, role string) bool {
	return p != nil && p.Anchors != nil && p.Stamp.Matches("grant", role)
}

func roleAudit(action string) bool {
	return action == "member.role_changed" || action == "org_member.role_changed" || action == "org_member.added"
}

func (g *grantGraph) load(ctx context.Context, store identity.Store, id string, now, claim time.Time) error {
	facts := g.evidence
	if err := facts.load(ctx, id); err != nil {
		return err
	}
	g.primaries[id] = facts.signins(id)
	user, err := store.GetUser(ctx, id)
	if errors.Is(err, identity.ErrNotFound) || (err == nil && user.Status == identity.UserStatusErased) {
		return nil
	}
	if err != nil {
		return err
	}
	links, err := store.ListOIDCLinksByUser(ctx, id)
	if err != nil {
		return err
	}
	linked := map[string]bool{}
	for _, row := range links {
		linked[row.Provider] = true
		c := historicLink(g.writers.link(row), user.CreatedAt, facts.anchor(row.Provider))
		g.primaries[id] = mfa.Union(g.primaries[id], c.Anchors)
	}
	if user.PasswordHash != "" {
		p := user.Provenance.Clone()
		if p == nil {
			p = &identity.AccountProvenance{}
		}
		g.writers.password(p)
		resolvedPassword(user, p, claim, now, false)
		g.primaries[id] = mfa.Union(g.primaries[id], p.Password.Anchors)
	}
	teams, err := store.ListMembershipsByUser(ctx, id)
	if err != nil {
		return err
	}
	for _, grant := range teams {
		org, err := facts.org(ctx, store, grant.TeamID)
		if err != nil {
			return err
		}
		n := &grantNode{owner: grantKey{id, org}, role: string(grant.Role), existing: grant.Provenance,
			write: func(tx context.Context, next *identity.GrantProvenance) error {
				return store.AnnotateMembership(tx, grant, next)
			}}
		if grant.InvitedBy != "" {
			n.actors = append(n.actors, grant.InvitedBy)
		}
		n.anchors = facts.grantAnchors(org, grant.TeamID, grant.Source, grant.Role, linked)
		g.add(n, grant.TeamID)
	}
	orgs, err := store.ListOrgMembershipsByUser(ctx, id)
	if err != nil {
		return err
	}
	for _, grant := range orgs {
		n := &grantNode{owner: grantKey{id, grant.OrgID}, role: string(grant.Role), existing: grant.Provenance, orgGrant: true,
			write: func(tx context.Context, next *identity.GrantProvenance) error {
				return store.AnnotateOrgMembership(tx, grant, next)
			}}
		n.anchors = facts.grantAnchors(grant.OrgID, "", grant.Source, "", linked)
		g.add(n, "")
	}
	return nil
}

func (e *evidence) grantAnchors(org, team, source string, role identity.Role, linked map[string]bool) mfa.Anchors {
	var out mfa.Anchors
	if source == identity.MembershipSourceGitHubSSO || (team == "" && e.github[org] && linked["github"]) {
		out = append(out, mfa.ProviderAnchor(org, "github"))
	}
	for _, provider := range e.providers {
		if provider.Kind != orgsso.KindOIDC || e.teams[provider.TeamID] != org || (team != "" && provider.TeamID != team) {
			continue
		}
		slug := (orgsso.OrgSSOProvider{ID: provider.ID}).OIDCSlug()
		defaultRole := provider.DefaultRole
		if defaultRole == "" {
			defaultRole = identity.RoleMember
		}
		if source == identity.MembershipSourceOIDCSSO || linked[slug] && (team == "" || defaultRole.AtLeast(role)) {
			out = append(out, e.anchor(slug))
		}
	}
	return mfa.Union(out)
}

func (g *grantGraph) add(n *grantNode, team string) {
	n.existing = g.writers.grant(n.existing)
	if grantBound(n.existing, n.role) {
		g.granted[n.owner] = mfa.Union(g.granted[n.owner], n.existing.Anchors)
		return
	}
	n.anchors = n.existing.Resolve(n.role, n.anchors)
	for _, r := range g.evidence.trails[n.owner.user] {
		if r.Target != n.owner.user || !roleAudit(r.Action) || r.Actor == "" {
			continue
		}
		if (team != "" && r.Tenant == team) || (team == "" && r.Tenant == n.owner.org) {
			n.actors = append(n.actors, r.Actor)
		}
	}
	g.queue = append(g.queue, n.actors...)
	g.nodes = append(g.nodes, n)
}

func (g *grantGraph) resolve(ctx context.Context) error {
	for changed := true; changed; {
		if err := ctx.Err(); err != nil {
			return err
		}
		changed = false
		for _, n := range g.nodes {
			if n.orgGrant {
				n.anchors = mfa.Union(n.anchors, g.granted[n.owner])
			}
			for _, actor := range n.actors {
				n.anchors = mfa.Union(n.anchors, g.granted[grantKey{actor, n.owner.org}], g.evidence.signins(actor))
				if n.existing != nil {
					n.anchors = mfa.Union(n.anchors, g.primaries[actor])
				}
			}
			if !n.anchors.SubsetOf(g.granted[n.owner]) {
				g.granted[n.owner] = mfa.Union(g.granted[n.owner], n.anchors)
				changed = true
			}
		}
	}
	return nil
}
