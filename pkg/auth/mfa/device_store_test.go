package mfa

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha512"
	"os"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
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

// TestMongoDeviceStore pins the Mongo store of remembered devices and risk
// marks: identifiers travel under _id, two instances share the rows, and
// every operation the memory store serves answers the same way.
func TestMongoDeviceStore(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("requires disposable Mongo replica set")
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal("could not connect to test database")
	}
	db := client.Database("iterion_devices_" + rand.Text())
	t.Cleanup(func() {
		teardown, done := mongotest.TeardownCtx()
		defer done()
		if err := db.Drop(teardown); err != nil {
			t.Error("could not drop device fixture")
		}
		if err := client.Disconnect(teardown); err != nil {
			t.Error("could not close test client")
		}
	})
	a, b := NewMongoStore(db), NewMongoStore(db)
	for _, store := range []*MongoStore{a, b} {
		if err := store.EnsureSchema(ctx); err != nil {
			t.Fatal("device schema setup failed")
		}
	}
	ring := testRing{key: bytes.Repeat([]byte{9}, 32)}
	kid, digest, err := DeviceDigest(ring, "token-a")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0).UTC()
	d := RememberedDevice{ID: "d1", UserID: "u1", KeyID: kid, Digest: digest, CreatedAt: now, LastSeen: now, ExpiresAt: now.Add(time.Hour), Network: "10.0.0.1", UserAgent: "ua"}
	if err := a.PutDevice(ctx, d); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := b.DeviceByID(ctx, "u1", "d1"); err != nil || !ok || got.ID != "d1" || got.Network != "10.0.0.1" {
		t.Fatalf("device by id across instances: ok=%v err=%v got=%+v", ok, err, got)
	}
	if _, ok, err := b.DeviceByDigest(ctx, "u1", kid, digest); err != nil || !ok {
		t.Fatalf("device by digest: ok=%v err=%v", ok, err)
	}
	if _, ok, _ := b.DeviceByDigest(ctx, "u2", kid, digest); ok {
		t.Fatal("device visible to another account")
	}
	// Upsert keeps one row for the identifier.
	if err := a.PutDevice(ctx, d); err != nil {
		t.Fatal(err)
	}
	if rows, err := b.DevicesByUser(ctx, "u1"); err != nil || len(rows) != 1 {
		t.Fatalf("devices after repeated put: %d %v", len(rows), err)
	}
	if err := a.TouchDevice(ctx, "u1", "d1", now.Add(time.Minute), "10.0.0.2", "ua2"); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := b.DeviceByID(ctx, "u1", "d1"); got.Network != "10.0.0.2" || got.UserAgent != "ua2" || !got.LastSeen.Equal(now.Add(time.Minute)) {
		t.Fatalf("touch did not update: %+v", got)
	}
	if err := a.RaiseCloneWarning(ctx, "u1", now); err != nil {
		t.Fatal(err)
	}
	if at, ok, err := b.CloneWarningAt(ctx, "u1"); err != nil || !ok || !at.Equal(now) {
		t.Fatalf("clone warning not shared: ok=%v at=%v err=%v", ok, at, err)
	}
	if ok, err := a.ClaimDeviceNotice(ctx, "u1", now, now.Add(-DeviceNoticeWindow)); err != nil || !ok {
		t.Fatalf("first notice claim refused: %v %v", ok, err)
	}
	if ok, _ := b.ClaimDeviceNotice(ctx, "u1", now.Add(time.Hour), now.Add(time.Hour-DeviceNoticeWindow)); ok {
		t.Fatal("notice throttle ignored across instances")
	}
	if ok, _ := b.ClaimDeviceNotice(ctx, "u1", now.Add(DeviceNoticeWindow+time.Second), now.Add(time.Second)); !ok {
		t.Fatal("notice throttle never expires")
	}
	if err := a.ClearCloneWarning(ctx, "u1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := b.CloneWarningAt(ctx, "u1"); ok {
		t.Fatal("clone warning not cleared")
	}
	if err := a.DeleteDevice(ctx, "u1", "d1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := b.DeviceByID(ctx, "u1", "d1"); err != nil || ok {
		t.Fatalf("device not deleted: ok=%v err=%v", ok, err)
	}
	if err := a.EnsureSchema(ctx); err != nil {
		t.Fatal("schema not idempotent")
	}
}
