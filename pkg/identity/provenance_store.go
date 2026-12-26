package identity

import (
	"context"
	"reflect"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// ProvenanceStore annotates exactly the observed base record. These
// operations do not write a grant or link, so they cannot create a missing
// record, revive one, or move its owner's standing or grant version.
type ProvenanceStore interface {
	MembershipsGrantedBy(context.Context, string) ([]Membership, error)
	AnnotateMembership(context.Context, Membership, *GrantProvenance) error
	AnnotateOrgMembership(context.Context, OrgMembership, *GrantProvenance) error
	AnnotateInvitation(context.Context, Invitation, *GrantProvenance) error
	AnnotateOIDCLink(context.Context, OIDCLink, *LinkProvenance) error
	PendingByInviter(context.Context, string) ([]Invitation, error)
}

func (m *MemoryStore) MembershipsGrantedBy(ctx context.Context, id string) ([]Membership, error) {
	v, unlock, err := m.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var out []Membership
	for _, grant := range v.memberships {
		if grant.InvitedBy == id && grant.Provenance == nil {
			out = append(out, grant.snapshot())
		}
	}
	return out, nil
}

func (s *MongoStore) MembershipsGrantedBy(ctx context.Context, id string) ([]Membership, error) {
	cur, err := s.memberships.Find(ctx, bson.M{"invited_by": id, "provenance": nil})
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var out []Membership
	if err = cur.All(ctx, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (m *MemoryStore) PendingByInviter(ctx context.Context, id string) ([]Invitation, error) {
	v, unlock, err := m.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var out []Invitation
	for _, inv := range v.invitations {
		if inv.InvitedBy == id && inv.AcceptedAt == nil {
			out = append(out, inv.snapshot())
		}
	}
	return out, nil
}

func (m *MemoryStore) AnnotateMembership(ctx context.Context, before Membership, next *GrantProvenance) error {
	v, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	key := memberKey(before.UserID, before.TeamID)
	if row, ok := v.memberships[key]; !ok || !reflect.DeepEqual(row, before) || next == nil {
		return ErrProvenanceChanged
	}
	before.Provenance = next.Clone()
	v.memberships[key] = before
	return nil
}

func (m *MemoryStore) AnnotateOrgMembership(ctx context.Context, before OrgMembership, next *GrantProvenance) error {
	v, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	key := orgMemberKey(before.UserID, before.OrgID)
	if row, ok := v.orgMem[key]; !ok || !reflect.DeepEqual(row, before) || next == nil {
		return ErrProvenanceChanged
	}
	before.Provenance = next.Clone()
	v.orgMem[key] = before
	return nil
}

func (m *MemoryStore) AnnotateInvitation(ctx context.Context, before Invitation, next *GrantProvenance) error {
	v, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if row, ok := v.invitations[before.ID]; !ok || row.AcceptedAt != nil || !reflect.DeepEqual(row, before) || next == nil {
		return ErrProvenanceChanged
	}
	before.Provenance = next.Clone()
	v.invitations[before.ID] = before
	return nil
}

func (m *MemoryStore) AnnotateOIDCLink(ctx context.Context, before OIDCLink, next *LinkProvenance) error {
	v, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	key := oidcKey(before.Provider, before.ProviderUserID)
	if row, ok := v.oidc[key]; !ok || !reflect.DeepEqual(row, before) || next == nil {
		return ErrProvenanceChanged
	}
	before.Provenance = next.Clone()
	v.oidc[key] = before
	return nil
}

func (s *MongoStore) PendingByInviter(ctx context.Context, id string) ([]Invitation, error) {
	cur, err := s.invitations.Find(ctx, bson.M{"invited_by": id, "accepted_at": nil})
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var out []Invitation
	if err = cur.All(ctx, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func annotate(ctx context.Context, coll *mongo.Collection, filter bson.M, next any) error {
	if reflect.ValueOf(next).IsNil() {
		return ErrProvenanceChanged
	}
	res, err := coll.UpdateOne(ctx, filter, bson.M{"$set": bson.M{"provenance": next}})
	if err != nil {
		return err
	}
	if res.MatchedCount != 1 {
		return ErrProvenanceChanged
	}
	return nil
}

func optionalField[T comparable](v T) any {
	var zero T
	if v == zero {
		return bson.M{"$in": bson.A{nil, zero}}
	}
	return v
}

func (s *MongoStore) AnnotateMembership(ctx context.Context, before Membership, next *GrantProvenance) error {
	return annotate(ctx, s.memberships, bson.M{
		"user_id": before.UserID, "team_id": before.TeamID, "role": before.Role, "joined_at": before.JoinedAt,
		"source": optionalField(before.Source), "invited_by": optionalField(before.InvitedBy), "provenance": before.Provenance,
	}, next)
}

func (s *MongoStore) AnnotateOrgMembership(ctx context.Context, before OrgMembership, next *GrantProvenance) error {
	return annotate(ctx, s.orgMemberships, bson.M{
		"user_id": before.UserID, "org_id": before.OrgID, "role": before.Role, "joined_at": before.JoinedAt,
		"source": optionalField(before.Source), "provenance": before.Provenance,
	}, next)
}

func (s *MongoStore) AnnotateInvitation(ctx context.Context, before Invitation, next *GrantProvenance) error {
	return annotate(ctx, s.invitations, bson.M{
		"_id": before.ID, "invited_by": before.InvitedBy, "team_id": before.TeamID, "role": before.Role,
		"org_role": optionalField(before.OrgRole), "minted_with": optionalField(before.MintedWith),
		"accepted_at": nil, "created_at": before.CreatedAt, "provenance": before.Provenance,
	}, next)
}

func (s *MongoStore) AnnotateOIDCLink(ctx context.Context, before OIDCLink, next *LinkProvenance) error {
	return annotate(ctx, s.oidcLinks, bson.M{
		"provider": before.Provider, "provider_user_id": before.ProviderUserID, "user_id": before.UserID,
		"created_at": before.CreatedAt, "session_lineage": optionalField(before.SessionLineage),
		"writer_generation": optionalField(before.WriterGeneration), "provenance": before.Provenance,
	}, next)
}
