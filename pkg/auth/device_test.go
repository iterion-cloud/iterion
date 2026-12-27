package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// recordingDevices is a DeviceRevoker that notes what it was asked to end.
type recordingDevices struct {
	accounts []string
	left     []string
	err      error
}

func (r *recordingDevices) RevokeAllByUser(_ context.Context, userID string, _ time.Time) (int64, error) {
	r.accounts = append(r.accounts, userID)
	return 1, r.err
}

func (r *recordingDevices) RevokeByUserInOrg(_ context.Context, userID, orgID string, _ time.Time) (int64, error) {
	r.left = append(r.left, userID+" from "+orgID)
	return 1, r.err
}

// A declared password that replaces the account's ends its devices, in the
// transaction that installs it.
func TestBootstrapRotationEndsTheDevices(t *testing.T) {
	s, u := passwordFixture(t, true)
	devices := &recordingDevices{}
	s.SetDeviceRevoker(devices)
	s.bootstrapAdminPassword = replacementPassword
	if !boot(t, s).Rotated {
		t.Fatal("declaration was not rotated")
	}
	if len(devices.accounts) == 0 || devices.accounts[0] != u.ID {
		t.Fatalf("ended the devices of %v, want %s", devices.accounts, u.ID)
	}
}

// A store that cannot revoke the devices keeps the membership: the removal
// is asked again, never half done.
func TestLeavingAnOrgKeepsTheMembershipWhenTheDevicesStay(t *testing.T) {
	ctx := t.Context()
	store := identity.NewMemoryStore()
	down := errors.New("the device store is down")
	devices := &recordingDevices{err: down}
	guard := grantGuard{Store: store, devices: &deviceEnds{revoker: devices}}
	row := identity.OrgMembership{UserID: "u", OrgID: "o", Role: identity.OrgRoleMember, JoinedAt: time.Now()}
	if err := store.UpsertOrgMembership(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := guard.DeleteOrgMembership(ctx, "u", "o"); !errors.Is(err, down) {
		t.Fatalf("answered %v", err)
	}
	if _, err := store.GetOrgMembership(ctx, "u", "o"); err != nil {
		t.Fatalf("the membership went although the devices stayed: %v", err)
	}
	devices.err, devices.left = nil, nil
	if err := guard.DeleteOrgMembership(ctx, "u", "o"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetOrgMembership(ctx, "u", "o"); !errors.Is(err, identity.ErrNotFound) {
		t.Fatalf("the membership stands: %v", err)
	}
	if len(devices.left) != 2 || devices.left[0] != "u from o" || devices.left[1] != "u from o" {
		t.Fatalf("revoked %v, want one pass before the removal and one after", devices.left)
	}
}

// Inside a transaction the second pass waits for the commit: an exchange that
// read the membership before it was gone commits its device around it.
func TestLeavingAnOrgEndsTheDevicesAfterTheCommit(t *testing.T) {
	coord := credentialtx.NewMemory()
	store := identity.NewMemoryStoreWithCoordinator(coord)
	devices := &recordingDevices{}
	guard := grantGuard{Store: store, devices: &deviceEnds{revoker: devices}}
	row := identity.OrgMembership{UserID: "u", OrgID: "o", Role: identity.OrgRoleMember, JoinedAt: time.Now()}
	if err := store.UpsertOrgMembership(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	inside := 0
	if err := coord.Run(t.Context(), func(tx context.Context) error {
		err := guard.DeleteOrgMembership(tx, "u", "o")
		inside = len(devices.left)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if inside != 1 || len(devices.left) != 2 {
		t.Fatalf("%d passes in the transaction and %d in all, want 1 and 2", inside, len(devices.left))
	}
}
