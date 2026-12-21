package mfa

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"testing"
	"time"
)

type testRing struct{ key []byte }

func (r testRing) CurrentKeyID() string                            { return "k1" }
func (r testRing) SealWith(string, []byte, []byte) ([]byte, error) { return nil, ErrKeyUnavailable }
func (r testRing) OpenWith(string, []byte, []byte) ([]byte, error) { return nil, ErrKeyUnavailable }
func (r testRing) DeriveKey(kid, label string) ([]byte, error) {
	mac := hmac.New(sha512.New384, r.key)
	mac.Write([]byte(kid + "/" + label))
	return mac.Sum(nil), nil
}

func TestDeviceDigestAndStore(t *testing.T) {
	ring := testRing{key: bytes.Repeat([]byte{7}, 32)}
	kid, digest, err := DeviceDigest(ring, "token-a")
	if err != nil || kid != "k1" || len(digest) != sha512.Size384 {
		t.Fatalf("digest: %v", err)
	}
	_, other, _ := DeviceDigest(ring, "token-b")
	if bytes.Equal(digest, other) {
		t.Fatal("two tokens share a digest")
	}
	ctx := context.Background()
	m := NewMemoryStore()
	now := time.Unix(1_800_000_000, 0).UTC()
	d := RememberedDevice{ID: "d1", UserID: "u1", KeyID: kid, Digest: digest, CreatedAt: now, LastSeen: now, ExpiresAt: now.Add(time.Hour), Network: "10.0.0.1", UserAgent: "ua"}
	if err := m.PutDevice(ctx, d); err != nil {
		t.Fatal(err)
	}
	got, ok, err := m.DeviceByDigest(ctx, "u1", kid, digest)
	if err != nil || !ok || got.ID != "d1" {
		t.Fatalf("lookup: %v %v", ok, err)
	}
	if _, ok, _ := m.DeviceByDigest(ctx, "u2", kid, digest); ok {
		t.Fatal("device visible to another account")
	}
	if err := m.TouchDevice(ctx, "u1", "d1", now.Add(time.Minute), "10.0.0.2", "ua2"); err != nil {
		t.Fatal(err)
	}
	got, _, _ = m.DeviceByID(ctx, "u1", "d1")
	if got.Network != "10.0.0.2" || got.UserAgent != "ua2" {
		t.Fatal("touch did not update")
	}
	// Risk marks: clone warning and one notice per window.
	if _, ok, _ := m.CloneWarningAt(ctx, "u1"); ok {
		t.Fatal("clone warning before raise")
	}
	if err := m.RaiseCloneWarning(ctx, "u1", now); err != nil {
		t.Fatal(err)
	}
	if at, ok, _ := m.CloneWarningAt(ctx, "u1"); !ok || !at.Equal(now) {
		t.Fatal("clone warning not stored")
	}
	if ok, _ := m.ClaimDeviceNotice(ctx, "u1", now, now.Add(-DeviceNoticeWindow)); !ok {
		t.Fatal("first notice refused")
	}
	if ok, _ := m.ClaimDeviceNotice(ctx, "u1", now.Add(time.Hour), now.Add(time.Hour-DeviceNoticeWindow)); ok {
		t.Fatal("notice throttle ignored")
	}
	if ok, _ := m.ClaimDeviceNotice(ctx, "u1", now.Add(DeviceNoticeWindow+time.Second), now.Add(time.Second)); !ok {
		t.Fatal("notice throttle never expires")
	}
	if err := m.ClearCloneWarning(ctx, "u1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := m.CloneWarningAt(ctx, "u1"); ok {
		t.Fatal("clone warning not cleared")
	}
	if err := m.DeleteDevice(ctx, "u1", "d1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := m.DeviceByID(ctx, "u1", "d1"); ok {
		t.Fatal("device not deleted")
	}
}
