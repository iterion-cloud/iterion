package identity

import (
	"context"
	"errors"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
)

func (m *MemoryStore) AccessGone(ctx context.Context, userID, orgID, teamID, invitationID string, _ bool) (bool, error) {
	var err error
	switch {
	case invitationID != "":
		var inv Invitation
		inv, err = m.GetInvitation(ctx, invitationID)
		if err == nil && inv.AcceptedAt != nil {
			return true, nil
		}
	case teamID != "":
		_, err = m.GetMembership(ctx, userID, teamID)
	default:
		_, err = m.GetOrgMembership(ctx, userID, orgID)
	}
	if errors.Is(err, ErrNotFound) {
		return true, nil
	}
	return false, err
}

func (s *MongoStore) AccessGone(ctx context.Context, userID, orgID, teamID, invitationID string, majority bool) (bool, error) {
	c, filter := s.orgMemberships, bson.M{"user_id": userID, "org_id": orgID}
	switch {
	case invitationID != "":
		c, filter = s.invitations, bson.M{"_id": invitationID, "accepted_at": nil}
	case teamID != "":
		c, filter = s.memberships, bson.M{"user_id": userID, "team_id": teamID}
	}
	if majority {
		c = c.Clone(options.Collection().SetReadConcern(readconcern.Majority()))
	}
	err := c.FindOne(ctx, filter, options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return true, nil
	}
	return false, err
}

// A same-role placement may be a repeated demotion that only reached the
// primary. Test the value at the requested concern without writing it.
func (m *MemoryStore) GrantHasRole(ctx context.Context, userID, orgID, teamID, role string, _ bool) (bool, error) {
	if teamID != "" {
		row, err := m.GetMembership(ctx, userID, teamID)
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return err == nil && string(row.Role) == role, err
	}
	row, err := m.GetOrgMembership(ctx, userID, orgID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil && string(row.Role) == role, err
}

func (s *MongoStore) GrantHasRole(ctx context.Context, userID, orgID, teamID, role string, majority bool) (bool, error) {
	c, filter := s.orgMemberships, bson.M{"user_id": userID, "org_id": orgID, "role": role}
	if teamID != "" {
		c, filter = s.memberships, bson.M{"user_id": userID, "team_id": teamID, "role": role}
	}
	if majority {
		c = c.Clone(options.Collection().SetReadConcern(readconcern.Majority()))
	}
	err := c.FindOne(ctx, filter, options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return false, nil
	}
	return err == nil, err
}
