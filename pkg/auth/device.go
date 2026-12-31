package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// DeviceRevoker ends the Agora device tokens of an account, and the approvals
// that wait for their exchange. Both calls answer how many live devices they
// revoked, and join the transaction ctx carries.
type DeviceRevoker interface {
	RevokeAllByUser(ctx context.Context, userID string, at time.Time) (int64, error)
	RevokeByUserInOrg(ctx context.Context, userID, orgID string, at time.Time) (int64, error)
}

// DeviceSnapshot is what a device's row says of its token, read just now.
type DeviceSnapshot struct {
	ID, UserID, OrgID      string
	Membership             string // identity.OrgMembership.ID, at the approval
	ProofKind              string
	Usable                 bool
	Expires                *time.Time // nil for never
	Floor, RevocationFloor int64
	Assurance              *mfa.Assurance
	Stamp                  *identity.ProvenanceStamp
}

// DeviceLister answers the devices of an account, read just now.
type DeviceLister func(ctx context.Context, userID string, now time.Time) ([]DeviceSnapshot, error)

// SetDeviceLister wires the devices a policy deadline is announced for.
func (s *Service) SetDeviceLister(list DeviceLister) { s.listDevices = list }

// deviceEnds is the devices' side of what ends an account's access. The
// service and its grant guard share it, so a revoker set after NewService
// reaches both. Without a revoker no device exists and every call is a no-op.
type deviceEnds struct {
	revoker DeviceRevoker
	logger  *iterlog.Logger
}

// SetDeviceRevoker wires the device store. A process that ends accounts wires
// it whether or not Agora is on: a device approved while it was on must not
// come back with it.
func (s *Service) SetDeviceRevoker(r DeviceRevoker) { s.devices.revoker = r }

// account ends every device of userID.
func (e *deviceEnds) account(ctx context.Context, userID string, at time.Time) (int64, error) {
	if e == nil || e.revoker == nil {
		return 0, nil
	}
	n, err := e.revoker.RevokeAllByUser(ctx, userID, at)
	if err != nil {
		return n, fmt.Errorf("auth: revoke the Agora devices of user %s: %w", userID, err)
	}
	return n, nil
}

// leaving wraps the removal of userID from orgID. The devices go first: a
// store that cannot revoke them keeps the membership, and the caller asks
// again. They go once more after it, for an approval that read the
// membership before it was gone: its token is dead, and its owner would
// still find it among their devices.
func (e *deviceEnds) leaving(ctx context.Context, userID, orgID string, remove func() error) error {
	if e == nil || e.revoker == nil {
		return remove()
	}
	revoke := func(ctx context.Context) error {
		if _, err := e.revoker.RevokeByUserInOrg(ctx, userID, orgID, time.Now().UTC()); err != nil {
			return fmt.Errorf("auth: revoke the Agora devices of user %s in org %s: %w", userID, orgID, err)
		}
		return nil
	}
	if err := revoke(ctx); err != nil {
		return err
	}
	if err := remove(); err != nil {
		return err
	}
	after := func(ctx context.Context) error {
		dctx, cancel := context.WithTimeout(ctx, endMintedTimeout)
		defer cancel()
		return retryAfterWrite(dctx, func() error { return revoke(dctx) })
	}
	if !credentialtx.InTransaction(ctx) {
		return after(context.WithoutCancel(ctx))
	}
	credentialtx.AfterCommit(ctx, func() {
		if err := after(context.Background()); err != nil && e.logger != nil {
			e.logger.Error("auth: the pass after a removal from an organisation failed: %v", err)
		}
	})
	return nil
}

// DeviceStanding asks whether a device's token still stands: its row usable,
// its account present and active, neither of the account's token floors
// raised since the approval, the account still in the device's organisation
// by the membership it was approved under, and the proofs of the approval still meeting that
// organisation's policy. It answers the organisation as the same read sees
// it.
//
// Every refusal is ErrTokenRevoked. Any other error is a read that did not
// complete, and says nothing of the token.
func (s *Service) DeviceStanding(ctx context.Context, row DeviceSnapshot) (identity.Org, error) {
	if !s.MFAAvailable() {
		return identity.Org{}, ErrMFAUnknown
	}
	refuse := func(why string) error { return fmt.Errorf("%w: %s", ErrTokenRevoked, why) }
	if row.ID == "" || row.UserID == "" || row.OrgID == "" || !row.Usable {
		return identity.Org{}, refuse("the device is revoked or its token expired")
	}
	var org identity.Org
	err := s.policyRead(ctx, func(tx context.Context) error {
		u, err := s.store.GetUser(tx, row.UserID)
		if errors.Is(err, identity.ErrNotFound) {
			return refuse("its account no longer exists")
		}
		if err != nil {
			return fmt.Errorf("auth: read the account of a device: %w", err)
		}
		if refusal := sessionRefusal(u); refusal != nil {
			return refuse(refusal.Error())
		}
		held, ended, err := s.deviceHeld(tx, u, row)
		if err != nil {
			return err
		}
		if ended != "" {
			return refuse(ended)
		}
		org = held
		u, account, err := s.facts(tx, u)
		if err != nil {
			return err
		}
		_, err = s.evaluatePresentation(tx, u, mfa.Request{
			AccountID: u.ID, Root: row.ID, Use: mfa.Check, Scope: mfa.ScopeForOrg(row.OrgID), Account: account,
			Carried: s.carriedProof(row.ProofKind, row.Assurance, row.Stamp, u.ID, row.ID),
			Now:     s.now().UTC(), RecordsArmed: s.records.Armed(), PAT: true,
		})
		return err
	})
	if errors.Is(err, ErrPATPolicy) || errors.Is(err, ErrStepUp) || errors.Is(err, ErrRestricted) {
		return identity.Org{}, refuse("its approval does not meet the sign-in policy")
	}
	if err != nil {
		return identity.Org{}, err
	}
	return org, nil
}

// deviceHeld reads what holds a device of the account u: the account's token
// floors, the membership it was approved under, its organisation. ended says
// which one ended, and is empty while they all stand.
func (s *Service) deviceHeld(tx context.Context, u identity.User, row DeviceSnapshot) (org identity.Org, ended string, err error) {
	if u.TokenFloor != row.Floor || u.TokenRevocationFloor != row.RevocationFloor {
		return identity.Org{}, "its account ended the tokens given before", nil
	}
	m, err := s.store.GetOrgMembership(tx, u.ID, row.OrgID)
	if errors.Is(err, identity.ErrNotFound) {
		return identity.Org{}, "its account is not a member of its organisation", nil
	}
	if err != nil {
		return identity.Org{}, "", fmt.Errorf("auth: read the membership of a device's account: %w", err)
	}
	if m.ID != row.Membership {
		return identity.Org{}, "the membership it was approved under ended", nil
	}
	org, err = s.store.GetOrg(tx, row.OrgID)
	if errors.Is(err, identity.ErrNotFound) {
		return identity.Org{}, "its organisation no longer exists", nil
	}
	if err != nil {
		return identity.Org{}, "", fmt.Errorf("auth: read the organisation of a device: %w", err)
	}
	return org, "", nil
}
