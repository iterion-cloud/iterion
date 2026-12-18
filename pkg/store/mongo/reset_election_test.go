package mongo

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// The independent authenticator never logs its URI or response.
func psaAuthenticator(t *testing.T, uri string) string {
	t.Helper()
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatal("bad fixture URI")
	}
	seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(u.Query().Get("secret"))
	if err != nil {
		t.Fatal("bad fixture seed")
	}
	defer clear(seed)
	h := hmac.New(sha512.New, seed)
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(time.Now().Unix()/30)))
	d := h.Sum(nil)
	code := binary.BigEndian.Uint32(d[d[len(d)-1]&15:]) & 0x7fffffff
	return fmt.Sprintf("%06d", code%1000000)
}

// W2402, W2604 and W2903 share one reset and its act ID over the very
// same election as the access-removal witnesses. Separate accounts and
// collections keep the lost session revocations independent of this act.
func resetElection(t *testing.T, group *mongo.Database) (stalled, rolledBack, restored func()) {
	t.Helper()
	ctx := t.Context()
	db := group.Client().Database(group.Name() + "_reset")
	svc, id, _, signer := psaAccessFixture(t, db, &bytes.Buffer{})
	admin, err := svc.Store().GetUser(ctx, id.UserID)
	if err != nil {
		t.Fatal("read fixture administrator")
	}
	role := true
	admin.Provenance.SetPlatformRole(true, time.Now())
	if _, err = svc.Store().PatchUser(ctx, id.UserID, identity.UserPatch{IsSuperAdmin: &role, Provenance: admin.Provenance}); err != nil {
		t.Fatal("set administrator role")
	}
	const password = "only-a-synthetic-fixture"
	login, err := svc.Login(ctx, admin.Email, password, "ua", "ip")
	if err != nil {
		t.Fatal("sign in as administrator")
	}
	actor, err := signer.Verify(login.AccessToken)
	if err != nil || !actor.IsSuperAdmin {
		t.Fatal("expected administrative session")
	}
	m, err := svc.Register(ctx, "m@example.test", password, "M", "", "ua", "ip")
	if err != nil {
		t.Fatal("register M")
	}
	n, err := svc.Register(ctx, "n@example.test", password, "N", "", "ua", "ip")
	if err != nil {
		t.Fatal("register N")
	}
	if err = svc.ArmRecords(ctx, time.Now(), map[string]bool{actor.UserID: true}); err != nil {
		t.Fatal("arm records")
	}
	member, err := signer.Verify(m.AccessToken)
	if err != nil {
		t.Fatal("member sign-in")
	}
	enrollment, err := svc.BeginTOTP(ctx, member, mfa.TransportClassical)
	if err != nil {
		t.Fatalf("begin enrollment: %T", err)
	}
	if _, err = svc.FinishTOTP(ctx, member, enrollment.ID, enrollment.Ticket, psaAuthenticator(t, enrollment.URI), mfa.TransportClassical, "ua", "ip"); err != nil {
		t.Fatalf("finish enrollment: %T", err)
	}
	act, err := auth.WithActID(auth.WithIdentity(ctx, actor), "")
	if err != nil {
		t.Fatal("allocate reset act")
	}
	factors := mfa.NewMongoStore(db)
	check := func(applied bool) {
		t.Helper()
		rows, err := factors.Factors(ctx, member.UserID)
		if err != nil || applied && len(rows) != 0 || !applied && (len(rows) != 1 || rows[0].Method != mfa.KindTOTP) {
			t.Fatalf("W2402 TOTP applied=%v, count=%d, err=%T", applied, len(rows), err)
		}
		count, err := db.Collection("credential_acts").CountDocuments(ctx, bson.M{"_id": auth.ActID(act)})
		if err != nil || applied && count != 1 || !applied && count != 0 {
			t.Fatalf("W2402 receipt applied=%v, count=%d, err=%T", applied, count, err)
		}
	}
	mismatch := func() {
		t.Helper()
		if _, err := svc.EraseUser(act, member.UserID, auth.EraseOptions{}); !errors.Is(err, auth.ErrIdempotencyKeyMismatch) {
			t.Fatalf("W2604 erasure: %T", err)
		}
		if r, err := svc.ResetAccount(act, actor, n.User); !errors.Is(err, auth.ErrIdempotencyKeyMismatch) || r.Temporary != "" || r.Replayed {
			t.Fatalf("W2903 other account: %T", err)
		}
	}
	// Mirror the HTTP admission. Each retry resolves the same ID to
	// a fresh snapshot, including an enrollment or a primary-only reset.
	reset := func() (auth.ResetResult, error) {
		t.Helper()
		target, err := svc.Store().GetUser(ctx, member.UserID)
		if err != nil {
			t.Fatal("read current member")
		}
		return svc.ResetAccount(auth.WithTarget(act, target), actor, target)
	}
	uncertain := func(retry bool) {
		t.Helper()
		r, err := reset()
		if !errors.Is(err, auth.ErrCredentialNotDurable) || r.Replayed || r.Temporary != "" || r.User.ID != "" {
			t.Fatalf("W2402 unconfirmed reset retry=%v: %T conflict=%v replay=%v", retry, err, errors.Is(err, auth.ErrCredentialConflict), r.Replayed)
		}
	}
	check(false)
	stalled = func() {
		uncertain(false)
		check(true)
		mismatch()
		uncertain(true)
		check(true)
	}
	rolledBack = func() { check(false) }
	restored = func() {
		check(false)
		r, err := reset()
		if err != nil || r.Replayed || r.Temporary == "" || r.User.ID != member.UserID {
			t.Fatalf("W2402 durable reset: %T", err)
		}
		check(true)
		mismatch()
		again, err := reset()
		if err != nil || !again.Replayed || again.Temporary != "" {
			t.Fatalf("W2402 durable receipt: %T", err)
		}
		check(true)
	}
	return
}
