package agora

import (
	"context"
	"time"
)

// Devices ends the device tokens of an account (pkg/auth.DeviceRevoker).
type Devices interface {
	RevokeAllByUser(ctx context.Context, userID string, at time.Time) (int64, error)
	RevokeByUserInOrg(ctx context.Context, userID, orgID string, at time.Time) (int64, error)
}

// Departures ends what the relay keeps of an account wherever its devices
// end: its key packages with its tokens, and its places on the access lists
// with its membership.
type Departures struct {
	Devices
	Store Store
}

func (d Departures) RevokeAllByUser(ctx context.Context, userID string, at time.Time) (int64, error) {
	n, err := d.Devices.RevokeAllByUser(ctx, userID, at)
	if err != nil {
		return n, err
	}
	return n, d.Store.RemovePackages(ctx, userID, "")
}

func (d Departures) RevokeByUserInOrg(ctx context.Context, userID, orgID string, at time.Time) (int64, error) {
	n, err := d.Devices.RevokeByUserInOrg(ctx, userID, orgID, at)
	if err != nil {
		return n, err
	}
	return n, d.Store.RemoveMember(ctx, orgID, userID)
}
