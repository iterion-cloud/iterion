package mfa

import (
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"errors"
	"slices"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	DevicesCollection   = "mfa_devices"
	RiskMarksCollection = "mfa_risk_marks"
	// RememberDeviceDomain labels the key ring derivation of a device
	// cookie digest.
	RememberDeviceDomain = "iterion/remember-device/v1"
	// CloneWarningWindow bounds how long a refresh-reuse mark keeps the
	// clone_warning signal raised.
	CloneWarningWindow = 24 * time.Hour
	// DeviceNoticeWindow throttles the new-device mail per account.
	DeviceNoticeWindow = 24 * time.Hour
)

// RememberedDevice is a recognised device of one account. Only the keyed
// digest of its cookie is stored; the raw token exists only in the cookie.
type RememberedDevice struct {
	ID        string    `bson:"_id" json:"id"`
	UserID    string    `bson:"user_id" json:"-"`
	KeyID     string    `bson:"key_id" json:"-"`
	Digest    []byte    `bson:"digest" json:"-"`
	CreatedAt time.Time `bson:"created_at" json:"created_at"`
	LastSeen  time.Time `bson:"last_seen" json:"last_seen"`
	ExpiresAt time.Time `bson:"expires_at" json:"expires_at"`
	Network   string    `bson:"network,omitempty" json:"-"`
	UserAgent string    `bson:"user_agent,omitempty" json:"-"`
	// The account's credential version and standing stamp at issuance: a
	// later change retires the device.
	CredentialVersion int64 `bson:"credential_version,omitempty" json:"-"`
	StandingStamp     int64 `bson:"standing_stamp,omitempty" json:"-"`
}

func (d RememberedDevice) Clone() RememberedDevice {
	d.Digest = slices.Clone(d.Digest)
	return d
}

type riskMark struct {
	UserID         string     `bson:"_id"`
	CloneWarningAt *time.Time `bson:"clone_warning_at,omitempty"`
	DeviceNoticeAt *time.Time `bson:"device_notice_at,omitempty"`
	// MailedCodes are the account's email OTP sends of the rolling window.
	MailedCodes []time.Time `bson:"mailed_codes,omitempty"`
}

// DeviceStore keeps the account's remembered devices (memory and Mongo).
type DeviceStore interface {
	PutDevice(ctx context.Context, d RememberedDevice) error
	DeviceByDigest(ctx context.Context, userID, keyID string, digest []byte) (RememberedDevice, bool, error)
	DevicesByUser(ctx context.Context, userID string) ([]RememberedDevice, error)
	DeviceByID(ctx context.Context, userID, id string) (RememberedDevice, bool, error)
	TouchDevice(ctx context.Context, userID, id string, at time.Time, network, userAgent string) error
	DeleteDevice(ctx context.Context, userID, id string) error
	DeleteDevices(ctx context.Context, userID string) error
}

// RiskStore keeps the per-account risk marks: a recent refresh-reuse clone
// warning and the new-device notice throttle.
type RiskStore interface {
	RaiseCloneWarning(ctx context.Context, userID string, at time.Time) error
	CloneWarningAt(ctx context.Context, userID string) (time.Time, bool, error)
	ClaimDeviceNotice(ctx context.Context, userID string, at, since time.Time) (bool, error)
	ClearCloneWarning(ctx context.Context, userID string) error
}

// DeviceDigest returns the key id and keyed digest of a device cookie token.
func DeviceDigest(ring KeyRing, token string) (string, []byte, error) {
	if ring == nil || ring.CurrentKeyID() == "" || token == "" {
		return "", nil, errors.New("mfa: device key unavailable")
	}
	kid := ring.CurrentKeyID()
	key, err := ring.DeriveKey(kid, RememberDeviceDomain)
	if err != nil || len(key) != sha512.Size384 {
		return "", nil, errors.New("mfa: device key unavailable")
	}
	defer clear(key)
	mac := hmac.New(sha512.New384, key)
	mac.Write([]byte(token))
	return kid, mac.Sum(nil), nil
}

// DeviceDigest exposes the service's key ring to the auth layer.
func (s *Service) DeviceDigest(token string) (string, []byte, error) {
	return DeviceDigest(s.ring, token)
}

func (m *MemoryStore) PutDevice(ctx context.Context, d RememberedDevice) error {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	view.devices[d.ID] = d.Clone()
	return nil
}

func (m *MemoryStore) DeviceByDigest(ctx context.Context, userID, keyID string, digest []byte) (RememberedDevice, bool, error) {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return RememberedDevice{}, false, err
	}
	defer unlock()
	for _, d := range view.devices {
		if d.UserID == userID && d.KeyID == keyID && hmac.Equal(d.Digest, digest) {
			return d.Clone(), true, nil
		}
	}
	return RememberedDevice{}, false, nil
}

func (m *MemoryStore) DevicesByUser(ctx context.Context, userID string) ([]RememberedDevice, error) {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var out []RememberedDevice
	for _, d := range view.devices {
		if d.UserID == userID {
			out = append(out, d.Clone())
		}
	}
	slices.SortFunc(out, func(a, b RememberedDevice) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

func (m *MemoryStore) DeviceByID(ctx context.Context, userID, id string) (RememberedDevice, bool, error) {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return RememberedDevice{}, false, err
	}
	defer unlock()
	d, ok := view.devices[id]
	if !ok || d.UserID != userID {
		return RememberedDevice{}, false, nil
	}
	return d.Clone(), true, nil
}

func (m *MemoryStore) TouchDevice(ctx context.Context, userID, id string, at time.Time, network, userAgent string) error {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	d, ok := view.devices[id]
	if !ok || d.UserID != userID {
		return nil
	}
	d.LastSeen, d.Network, d.UserAgent = at, network, userAgent
	view.devices[id] = d
	return nil
}

func (m *MemoryStore) DeleteDevice(ctx context.Context, userID, id string) error {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if d, ok := view.devices[id]; ok && d.UserID == userID {
		delete(view.devices, id)
	}
	return nil
}

func (m *MemoryStore) DeleteDevices(ctx context.Context, userID string) error {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	for id, d := range view.devices {
		if d.UserID == userID {
			delete(view.devices, id)
		}
	}
	return nil
}

func (m *MemoryStore) RaiseCloneWarning(ctx context.Context, userID string, at time.Time) error {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	r := view.risk[userID]
	r.UserID, r.CloneWarningAt = userID, &at
	view.risk[userID] = r
	return nil
}

func (m *MemoryStore) CloneWarningAt(ctx context.Context, userID string) (time.Time, bool, error) {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return time.Time{}, false, err
	}
	defer unlock()
	r := view.risk[userID]
	if r.CloneWarningAt == nil {
		return time.Time{}, false, nil
	}
	return *r.CloneWarningAt, true, nil
}

func (m *MemoryStore) ClaimDeviceNotice(ctx context.Context, userID string, at, since time.Time) (bool, error) {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	r := view.risk[userID]
	if r.DeviceNoticeAt != nil && r.DeviceNoticeAt.After(since) {
		return false, nil
	}
	r.UserID, r.DeviceNoticeAt = userID, &at
	view.risk[userID] = r
	return true, nil
}

func (m *MemoryStore) ClearCloneWarning(ctx context.Context, userID string) error {
	view, unlock, err := m.view(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if r, ok := view.risk[userID]; ok {
		r.CloneWarningAt = nil
		view.risk[userID] = r
	}
	return nil
}

func (m *MongoStore) PutDevice(ctx context.Context, d RememberedDevice) error {
	_, err := m.devices.ReplaceOne(ctx, bson.M{"_id": d.ID}, d.Clone(), options.Replace().SetUpsert(true))
	return err
}

func (m *MongoStore) DeviceByDigest(ctx context.Context, userID, keyID string, digest []byte) (RememberedDevice, bool, error) {
	var d RememberedDevice
	err := m.devices.FindOne(ctx, bson.M{"user_id": userID, "key_id": keyID, "digest": digest}).Decode(&d)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return RememberedDevice{}, false, nil
	}
	if err != nil {
		return RememberedDevice{}, false, err
	}
	return d, true, nil
}

func (m *MongoStore) DevicesByUser(ctx context.Context, userID string) ([]RememberedDevice, error) {
	cur, err := m.devices.Find(ctx, bson.M{"user_id": userID})
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var out []RememberedDevice
	if err := cur.All(ctx, &out); err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b RememberedDevice) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

func (m *MongoStore) DeviceByID(ctx context.Context, userID, id string) (RememberedDevice, bool, error) {
	var d RememberedDevice
	err := m.devices.FindOne(ctx, bson.M{"_id": id, "user_id": userID}).Decode(&d)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return RememberedDevice{}, false, nil
	}
	if err != nil {
		return RememberedDevice{}, false, err
	}
	return d, true, nil
}

func (m *MongoStore) TouchDevice(ctx context.Context, userID, id string, at time.Time, network, userAgent string) error {
	_, err := m.devices.UpdateOne(ctx, bson.M{"_id": id, "user_id": userID}, bson.M{"$set": bson.M{"last_seen": at, "network": network, "user_agent": userAgent}})
	return err
}

func (m *MongoStore) DeleteDevice(ctx context.Context, userID, id string) error {
	_, err := m.devices.DeleteOne(ctx, bson.M{"_id": id, "user_id": userID})
	return err
}

func (m *MongoStore) DeleteDevices(ctx context.Context, userID string) error {
	_, err := m.devices.DeleteMany(ctx, bson.M{"user_id": userID})
	return err
}

func (m *MongoStore) RaiseCloneWarning(ctx context.Context, userID string, at time.Time) error {
	_, err := m.risk.UpdateOne(ctx, bson.M{"_id": userID}, bson.M{"$set": bson.M{"clone_warning_at": at}}, options.UpdateOne().SetUpsert(true))
	return err
}

func (m *MongoStore) CloneWarningAt(ctx context.Context, userID string) (time.Time, bool, error) {
	var r riskMark
	err := m.risk.FindOne(ctx, bson.M{"_id": userID}).Decode(&r)
	if errors.Is(err, mongo.ErrNoDocuments) || err == nil && r.CloneWarningAt == nil {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return *r.CloneWarningAt, true, nil
}

func (m *MongoStore) ClaimDeviceNotice(ctx context.Context, userID string, at, since time.Time) (bool, error) {
	res, err := m.risk.UpdateOne(ctx, bson.M{
		"_id": userID, "$or": bson.A{bson.M{"device_notice_at": bson.M{"$exists": false}}, bson.M{"device_notice_at": bson.M{"$lte": since}}},
	}, bson.M{"$set": bson.M{"device_notice_at": at}}, options.UpdateOne().SetUpsert(true))
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return false, nil
		}
		return false, err
	}
	return res.ModifiedCount > 0 || res.UpsertedCount > 0, nil
}

func (m *MongoStore) ClearCloneWarning(ctx context.Context, userID string) error {
	_, err := m.risk.UpdateOne(ctx, bson.M{"_id": userID}, bson.M{"$unset": bson.M{"clone_warning_at": ""}})
	return err
}
