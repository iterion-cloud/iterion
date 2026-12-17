package passwordseal

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/migratetest"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/secrets/keyagreement"
)

var cheapHash = auth.PasswordHashConfig{MemoryKiB: 256, Time: 1, Threads: 1}

func testRing(t *testing.T) secrets.KeyedSealer {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	ring, err := secrets.NewKeyRingSealer(map[string][]byte{"k1": key}, "k1")
	if err != nil {
		t.Fatal(err)
	}
	return ring
}

func newRunner(t *testing.T, env migratetest.Env, step *Step) *migrate.Runner {
	t.Helper()
	reg, err := migrate.NewRegistry(step)
	if err != nil {
		t.Fatal(err)
	}
	return &migrate.Runner{Registry: reg, Ledger: env.Ledger, Handles: env.Handles, Capabilities: migrate.NewCapabilities(Capability), Actor: "passwordseal-test"}
}

// A filesystem store holds no accounts: the step counts nothing, applies
// nothing, needs no key ring, and the runner records it applied.
func TestStepOnAFilesystemStoreHasNothingToSeal(t *testing.T) {
	ctx := context.Background()
	env := migratetest.FSBackend{}.New(t)
	r := newRunner(t, env, New())
	for op, run := range map[string]func() ([]migrate.Report, error){
		"census": func() ([]migrate.Report, error) { return r.Census(ctx, nil) },
		"apply":  func() ([]migrate.Report, error) { return r.Apply(ctx, nil, migrate.ApplyOptions{}) },
	} {
		reps, err := run()
		if err != nil || len(reps) != 1 || reps[0].Outcome != migrate.OutcomeNotApplicable {
			t.Fatalf("%s = %+v (%v), want the step not applicable to a filesystem store", op, reps, err)
		}
	}
	if n, err := New().Verify(ctx, env.Handles.Source()); err != nil || n != 0 {
		t.Fatalf("verify = %d (%v), want 0", n, err)
	}
	var mismatch *migrate.CountMismatchError
	if _, err := New().Apply(ctx, env.Handles.Target(), 1); !errors.As(err, &mismatch) || mismatch.Live != 0 {
		t.Fatalf("apply authorised for 1 record on a filesystem store = %v, want a CountMismatchError live 0", err)
	}
}

// Without the key ring the step refuses to apply on Mongo, before it reads
// or writes anything. The database handle points at no server: a step that
// went on to read would fail on server selection, never on the key ring.
func TestStepRefusesToApplyWithoutASealer(t *testing.T) {
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:1/?connect=direct").SetServerSelectionTimeout(200 * time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	_, err = New().Apply(context.Background(), migrate.Target{Backend: migrate.BackendMongo, Mongo: client.Database("nowhere")}, 3)
	if err == nil || !strings.Contains(err.Error(), "key ring") {
		t.Fatalf("apply without a sealer = %v, want it refused naming the key ring", err)
	}
}

// mongoDB opens a throwaway database on ITERION_TEST_MONGO_URI, dropped at
// the end of the test.
func mongoDB(t *testing.T) *mongo.Database {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo password-hash-sealing step")
	}
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	nonce := make([]byte, 6)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	db := client.Database("iterion_pwseal_" + hex.EncodeToString(nonce))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := db.Drop(ctx); err != nil {
			t.Errorf("drop %s: %v", db.Name(), err)
		}
		_ = client.Disconnect(ctx)
	})
	return db
}

type seededUser struct {
	id, password, stored string
}

// seed writes users holding: two unsealed hashes, one already sealed hash,
// and one account with no password.
func seed(t *testing.T, db *mongo.Database, ring secrets.KeyedSealer) []seededUser {
	t.Helper()
	ctx := context.Background()
	plain, err := auth.NewPasswordHasher(auth.PasswordHasherOptions{Config: cheapHash})
	if err != nil {
		t.Fatal(err)
	}
	sealing, err := auth.NewPasswordHasher(auth.PasswordHasherOptions{Config: cheapHash, Sealer: ring})
	if err != nil {
		t.Fatal(err)
	}
	if err := sealing.ArmSealing(); err != nil {
		t.Fatal(err)
	}
	var users []seededUser
	for _, u := range []struct {
		id, pw string
		h      *auth.PasswordHasher
	}{{"a", "password-of-a", plain}, {"b", "password-of-b", plain}, {"c", "password-of-c", sealing}} {
		stored, err := u.h.Hash(ctx, u.id, u.pw)
		if err != nil {
			t.Fatal(err)
		}
		users = append(users, seededUser{u.id, u.pw, stored})
		if _, err := db.Collection(usersCollection).InsertOne(ctx, bson.D{{Key: "_id", Value: u.id}, {Key: "email", Value: u.id + "@example.org"}, {Key: "password_hash", Value: stored}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Collection(usersCollection).InsertOne(ctx, bson.D{{Key: "_id", Value: "sso"}, {Key: "email", Value: "sso@example.org"}}); err != nil {
		t.Fatal(err)
	}
	return users
}

func storedHash(t *testing.T, db *mongo.Database, id string) string {
	t.Helper()
	var doc struct {
		PasswordHash string `bson:"password_hash"`
	}
	if err := db.Collection(usersCollection).FindOne(context.Background(), bson.D{{Key: "_id", Value: id}}).Decode(&doc); err != nil {
		t.Fatalf("read user %s: %v", id, err)
	}
	return doc.PasswordHash
}

func mongoEnv(t *testing.T, db *mongo.Database, ring secrets.KeyedSealer) migratetest.Env {
	t.Helper()
	serversHold(t, db, "server-a", ring)
	h, err := migrate.ForMongo(db)
	if err != nil {
		t.Fatal(err)
	}
	return migratetest.Env{Ledger: migrate.NewFSLedger(t.TempDir()), Handles: h.WithSealer(ring)}
}

// The census counts the unsealed hashes and never records one; the apply
// seals each for its own account under the current key, leaves the sealed
// one and the password-less account alone; verify then counts zero, and
// every account still signs in with its password.
func TestStepSealsEveryUnsealedHashOnMongo(t *testing.T) {
	ctx := context.Background()
	db := mongoDB(t)
	ring := testRing(t)
	users := seed(t, db, ring)
	env := mongoEnv(t, db, ring)
	r := newRunner(t, env, New())

	reps, err := r.Census(ctx, nil)
	if err != nil || len(reps) != 1 || reps[0].Count != 2 {
		t.Fatalf("census = %+v (%v), want 2 unsealed hashes", reps, err)
	}
	entry, _, err := env.Ledger.Entry(ctx, StepID)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range users {
		if strings.Contains(entry.Census.Fingerprint, u.stored) {
			t.Fatal("the census recorded a hash value")
		}
	}
	reps, err = r.Apply(ctx, nil, migrate.ApplyOptions{})
	if err != nil || reps[0].Outcome != migrate.OutcomeApplied || reps[0].Count != 2 {
		t.Fatalf("apply = %+v (%v), want 2 sealed", reps, err)
	}
	if n, err := New().Verify(ctx, env.Handles.Source()); err != nil || n != 0 {
		t.Fatalf("verify = %d (%v), want 0", n, err)
	}
	reader, err := auth.NewPasswordHasher(auth.PasswordHasherOptions{Config: cheapHash, Sealer: ring})
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range users {
		got := storedHash(t, db, u.id)
		if !strings.HasPrefix(got, "$iterion-sealed$v=1$k1$") {
			t.Fatalf("user %s holds %q, want it sealed under k1", u.id, got)
		}
		if u.id == "c" && got != u.stored {
			t.Fatal("the already sealed hash was rewritten")
		}
		if ok, _, err := reader.Verify(ctx, u.id, u.password, got); err != nil || !ok {
			t.Fatalf("user %s after the step: ok %v err %v, want its password to verify", u.id, ok, err)
		}
	}
	if got := storedHash(t, db, "sso"); got != "" {
		t.Fatalf("the password-less account now holds %q", got)
	}
}

// A hash that moves between the apply's read and its write is not
// overwritten: the compare-and-set misses, the moved value stays, and
// verify counts it while it is still unsealed.
func TestStepLeavesAHashThatMovedDuringTheApply(t *testing.T) {
	ctx := context.Background()
	db := mongoDB(t)
	ring := testRing(t)
	seed(t, db, ring)
	env := mongoEnv(t, db, ring)
	census, err := New().Census(ctx, env.Handles.Source())
	if err != nil || census.Count != 2 {
		t.Fatalf("census = %+v (%v)", census, err)
	}
	plain, err := auth.NewPasswordHasher(auth.PasswordHasherOptions{Config: cheapHash})
	if err != nil {
		t.Fatal(err)
	}
	moved, err := plain.Hash(ctx, "b", "a-password-b-chose-meanwhile")
	if err != nil {
		t.Fatal(err)
	}
	step := &Step{beforeSeal: func(ctx context.Context, userID string) {
		if userID != "b" {
			return
		}
		if _, err := db.Collection(usersCollection).UpdateOne(ctx, bson.D{{Key: "_id", Value: "b"}}, bson.D{{Key: "$set", Value: bson.D{{Key: "password_hash", Value: moved}}}}); err != nil {
			t.Errorf("move b's hash: %v", err)
		}
	}}
	changed, err := step.Apply(ctx, env.Handles.Target(), census.Count)
	if err != nil || changed != 1 {
		t.Fatalf("apply = %d (%v), want 1 sealed and the moved hash skipped", changed, err)
	}
	if got := storedHash(t, db, "b"); got != moved {
		t.Fatalf("b holds %q, want the value written meanwhile", got)
	}
	if n, err := step.Verify(ctx, env.Handles.Source()); err != nil || n != 1 {
		t.Fatalf("verify = %d (%v), want the moved unsealed hash counted", n, err)
	}
}

// An apply whose live count is not the census's refuses before any write.
func TestStepRefusesACountTheCensusDidNotAuthorise(t *testing.T) {
	ctx := context.Background()
	db := mongoDB(t)
	ring := testRing(t)
	users := seed(t, db, ring)
	env := mongoEnv(t, db, ring)
	_, err := New().Apply(ctx, env.Handles.Target(), 1)
	var mismatch *migrate.CountMismatchError
	if !errors.As(err, &mismatch) || mismatch.Live != 2 || mismatch.Expected != 1 {
		t.Fatalf("apply with a stale count = %v, want a CountMismatchError live 2 expected 1", err)
	}
	for _, u := range users {
		if got := storedHash(t, db, u.id); got != u.stored {
			t.Fatalf("user %s was written by a refused apply", u.id)
		}
	}
}

// A sign-in that rewrites an unsealed hash between the census and the apply
// (a cost rehash) does not move the census fingerprint: it is taken over
// the account ids alone.
func TestCensusFingerprintIgnoresTheHashValues(t *testing.T) {
	ctx := context.Background()
	db := mongoDB(t)
	ring := testRing(t)
	seed(t, db, ring)
	env := mongoEnv(t, db, ring)
	before, err := New().Census(ctx, env.Handles.Source())
	if err != nil {
		t.Fatal(err)
	}
	rehashed, err := hashUnsealed(t, "password-of-b")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Collection(usersCollection).UpdateOne(ctx, bson.D{{Key: "_id", Value: "b"}}, bson.D{{Key: "$set", Value: bson.D{{Key: "password_hash", Value: rehashed}}}}); err != nil {
		t.Fatal(err)
	}
	after, err := New().Census(ctx, env.Handles.Source())
	if err != nil {
		t.Fatal(err)
	}
	if after.Fingerprint != before.Fingerprint || after.Count != before.Count {
		t.Fatalf("census after a rehash = %+v, before %+v: want the same fingerprint and count", after, before)
	}
}

func hashUnsealed(t *testing.T, pw string) (string, error) {
	t.Helper()
	h, err := auth.NewPasswordHasher(auth.PasswordHasherOptions{Config: cheapHash})
	if err != nil {
		return "", err
	}
	return h.Hash(context.Background(), "", pw)
}

// sealedUsers writes accounts whose passwords are sealed by an armed
// hasher over ring, and returns their stored values by id.
func sealedUsers(t *testing.T, db *mongo.Database, ring secrets.KeyedSealer, ids ...string) map[string]string {
	t.Helper()
	ctx := context.Background()
	h, err := auth.NewPasswordHasher(auth.PasswordHasherOptions{Config: cheapHash, Sealer: ring})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.ArmSealing(); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, id := range ids {
		stored, err := h.Hash(ctx, id, "password-of-"+id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Collection(usersCollection).InsertOne(ctx, bson.D{{Key: "_id", Value: id}, {Key: "email", Value: id + "@example.org"}, {Key: "password_hash", Value: stored}}); err != nil {
			t.Fatal(err)
		}
		out[id] = stored
	}
	return out
}

// twoKeyRing returns the same two keys as a ring whose current key is k1,
// and as one whose current key is k2: the rotation's two restarts.
func twoKeyRing(t *testing.T) (underK1, underK2 secrets.KeyedSealer) {
	t.Helper()
	material := map[string][]byte{}
	for _, id := range []string{"k1", "k2"} {
		k := make([]byte, 32)
		if _, err := rand.Read(k); err != nil {
			t.Fatal(err)
		}
		material[id] = k
	}
	a, err := secrets.NewKeyRingSealer(material, "k1")
	if err != nil {
		t.Fatal(err)
	}
	b, err := secrets.NewKeyRingSealer(material, "k2")
	if err != nil {
		t.Fatal(err)
	}
	return a, b
}

// The report counts the hashes by key and writes nothing; the apply
// re-seals every hash under the current key, each still verifying its
// password; a second pass finds nothing left under the old key.
func TestResealMovesEveryHashToTheCurrentKey(t *testing.T) {
	ctx := context.Background()
	db := mongoDB(t)
	underK1, underK2 := twoKeyRing(t)
	stored := sealedUsers(t, db, underK1, "a", "b")
	if _, err := db.Collection(usersCollection).InsertOne(ctx, bson.D{{Key: "_id", Value: "plain"}, {Key: "password_hash", Value: mustUnsealed(t, "password-of-plain")}}); err != nil {
		t.Fatal(err)
	}

	serversHold(t, db, "server-a", underK2)
	rep, err := Reseal(ctx, db, underK2, ResealOptions{})
	if err != nil || !rep.Measured || rep.ByKey["k1"] != 2 || rep.ToReseal != 2 || rep.Unsealed != 1 || rep.Resealed != 0 {
		t.Fatalf("report = %+v (%v), want 2 hashes under k1 to re-seal and 1 unsealed, measured", rep, err)
	}
	for id, v := range stored {
		if storedHash(t, db, id) != v {
			t.Fatalf("the report wrote user %s", id)
		}
	}
	rep, err = Reseal(ctx, db, underK2, ResealOptions{Apply: true})
	if err != nil || rep.Resealed != 2 || rep.Moved != 0 {
		t.Fatalf("apply = %+v (%v), want 2 re-sealed", rep, err)
	}
	reader, err := auth.NewPasswordHasher(auth.PasswordHasherOptions{Config: cheapHash, Sealer: underK2})
	if err != nil {
		t.Fatal(err)
	}
	for id := range stored {
		got := storedHash(t, db, id)
		if kid, _ := auth.SealedPasswordHashKeyID(got); kid != "k2" {
			t.Fatalf("user %s holds a hash under %q, want k2", id, kid)
		}
		if ok, _, err := reader.Verify(ctx, id, "password-of-"+id, got); err != nil || !ok {
			t.Fatalf("user %s after the re-seal: ok %v err %v", id, ok, err)
		}
	}
	if rep, err := Reseal(ctx, db, underK2, ResealOptions{}); err != nil || rep.ByKey["k1"] != 0 || rep.ToReseal != 0 || rep.ByKey["k2"] != 2 {
		t.Fatalf("report after the re-seal = %+v (%v), want every hash under k2", rep, err)
	}
}

func mustUnsealed(t *testing.T, pw string) string {
	t.Helper()
	h, err := hashUnsealed(t, pw)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// A hash rewritten between the re-seal's read and its write is left as it
// is; a hash no ring key opens is reported, never written, and fails the
// run.
func TestResealLeavesMovedAndUnopenableHashes(t *testing.T) {
	ctx := context.Background()
	db := mongoDB(t)
	underK1, underK2 := twoKeyRing(t)
	sealedUsers(t, db, underK1, "a", "b")
	lost := sealedUsers(t, db, testRing(t), "lost")["lost"]
	movedTo := mustUnsealed(t, "a-password-b-chose-meanwhile")
	resealBeforeWrite = func(ctx context.Context, id string) {
		if id != "b" {
			return
		}
		if _, err := db.Collection(usersCollection).UpdateOne(ctx, bson.D{{Key: "_id", Value: "b"}}, bson.D{{Key: "$set", Value: bson.D{{Key: "password_hash", Value: movedTo}}}}); err != nil {
			t.Errorf("move b: %v", err)
		}
	}
	t.Cleanup(func() { resealBeforeWrite = nil })
	serversHold(t, db, "server-a", underK2)
	rep, err := Reseal(ctx, db, underK2, ResealOptions{Apply: true})
	if err == nil || !strings.Contains(err.Error(), "lost") {
		t.Fatalf("apply with a hash no ring key opens: %v, want it refused naming the account", err)
	}
	if rep.Resealed != 1 || rep.Moved != 1 || len(rep.Unopenable) != 1 || rep.Unopenable[0] != "lost" {
		t.Fatalf("apply = %+v, want a re-sealed, b moved, lost unopenable", rep)
	}
	if storedHash(t, db, "b") != movedTo {
		t.Fatal("the hash written meanwhile was overwritten")
	}
	if storedHash(t, db, "lost") != lost {
		t.Fatal("a hash no ring key opens was written")
	}
}

// serversHold records ring as the ring of server id, seen now.
func serversHold(t *testing.T, db *mongo.Database, id string, ring secrets.KeyedSealer) {
	t.Helper()
	r, ok := ring.(keyagreement.Ring)
	if !ok {
		t.Fatalf("%T gives no key checks", ring)
	}
	if err := keyagreement.NewMongoStore(db).Put(context.Background(), keyagreement.Record{ID: id, Host: id, Current: r.CurrentKeyID(), Checks: r.KeyChecks()}); err != nil {
		t.Fatal(err)
	}
}

// A hash that names the current key but only another ring key opens (a
// ring rebuilt with the ids swapped) is counted under the key that opens
// it and sealed again under the current key: the label alone is not
// trusted.
func TestResealOpensEveryHashWhateverItNames(t *testing.T) {
	ctx := context.Background()
	db := mongoDB(t)
	underK1, underK2 := twoKeyRing(t)
	// Seal under k1's material while naming it k2.
	mislabelled := relabel(t, underK1, "k1", "k2")
	stored := sealedUsers(t, db, mislabelled, "m")["m"]
	if kid, _ := auth.SealedPasswordHashKeyID(stored); kid != "k2" {
		t.Fatalf("the fixture hash names %q, want k2", kid)
	}
	serversHold(t, db, "server-a", underK2)
	rep, err := Reseal(ctx, db, underK2, ResealOptions{})
	if err != nil || rep.ByKey["k1"] != 1 || rep.ByKey["k2"] != 0 || rep.ToReseal != 1 {
		t.Fatalf("report = %+v (%v), want the hash counted under k1, the key that opens it, and to re-seal", rep, err)
	}
	rep, err = Reseal(ctx, db, underK2, ResealOptions{Apply: true})
	if err != nil || rep.Resealed != 1 || rep.After == nil || rep.After.ByKey["k2"] != 1 || rep.After.ToReseal != 0 {
		t.Fatalf("apply = %+v (%v), want it re-sealed under k2", rep, err)
	}
	o, err := auth.OpenSealedPasswordHash(underK2, "m", storedHash(t, db, "m"))
	if err != nil || o.Named != "k2" || o.OpenedBy != "k2" {
		t.Fatalf("after the re-seal: %+v (%v), want named and opened by k2", o, err)
	}
}

// relabel returns a ring whose key id to holds the material from's key
// holds in ring — the key a hash names becomes another than the one that
// sealed it.
func relabel(t *testing.T, ring secrets.KeyedSealer, from, to string) secrets.KeyedSealer {
	t.Helper()
	return relabelled{KeyedSealer: ring, from: from, to: to}
}

type relabelled struct {
	secrets.KeyedSealer
	from, to string
}

func (r relabelled) CurrentKeyID() string { return r.to }
func (r relabelled) SealWith(kid string, pt, aad []byte) ([]byte, error) {
	if kid == r.to {
		kid = r.from
	}
	return r.KeyedSealer.SealWith(kid, pt, aad)
}

// Once the step has an apply recorded, the bare hashes left from before
// every server was armed are sealed too; before, they are only counted.
func TestResealSealsTheBareHashesOnceTheStepStarted(t *testing.T) {
	ctx := context.Background()
	db := mongoDB(t)
	_, underK2 := twoKeyRing(t)
	plain := mustUnsealed(t, "password-of-p")
	if _, err := db.Collection(usersCollection).InsertOne(ctx, bson.D{{Key: "_id", Value: "p"}, {Key: "password_hash", Value: plain}}); err != nil {
		t.Fatal(err)
	}
	serversHold(t, db, "server-a", underK2)
	if rep, err := Reseal(ctx, db, underK2, ResealOptions{Apply: true}); err != nil || rep.Unsealed != 1 || rep.Sealed != 0 || storedHash(t, db, "p") != plain {
		t.Fatalf("apply before the step started = %+v (%v), want the bare hash counted and left", rep, err)
	}
	rep, err := Reseal(ctx, db, underK2, ResealOptions{Apply: true, SealUnsealed: true})
	if err != nil || rep.ToSeal != 1 || rep.Sealed != 1 || rep.After == nil || rep.After.Unsealed != 0 {
		t.Fatalf("apply once the step started = %+v (%v), want the bare hash sealed", rep, err)
	}
	reader, err := auth.NewPasswordHasher(auth.PasswordHasherOptions{Config: cheapHash, Sealer: underK2})
	if err != nil {
		t.Fatal(err)
	}
	if ok, _, err := reader.Verify(ctx, "p", "password-of-p", storedHash(t, db, "p")); err != nil || !ok {
		t.Fatalf("the sealed hash: ok %v err %v", ok, err)
	}
}

// The re-seal and the sealing step write nothing under a ring the live
// servers do not hold: the refusal names the key and the servers.
func TestSealingRefusesARingTheServersDoNotHold(t *testing.T) {
	ctx := context.Background()
	db := mongoDB(t)
	_, underK2 := twoKeyRing(t)
	stored := sealedUsers(t, db, testRing(t), "a")["a"]
	plain := mustUnsealed(t, "password-of-p")
	if _, err := db.Collection(usersCollection).InsertOne(ctx, bson.D{{Key: "_id", Value: "p"}, {Key: "password_hash", Value: plain}}); err != nil {
		t.Fatal(err)
	}
	_, theirs := twoKeyRing(t) // the same ids over other material
	serversHold(t, db, "server-a", underK2)
	serversHold(t, db, "server-b", theirs)
	refusedRep, err := Reseal(ctx, db, underK2, ResealOptions{Apply: true, SealUnsealed: true})
	if refusedRep.Measured || refusedRep.Unsealed != 0 {
		t.Fatalf("a refused re-seal reported %+v, want no counts measured", refusedRep)
	}
	if !errors.Is(err, keyagreement.ErrDisagree) || !strings.Contains(err.Error(), "server-b") || !strings.Contains(err.Error(), `"k2"`) || strings.Contains(err.Error(), "server-a") {
		t.Fatalf("re-seal under a ring server-b does not hold: %v, want ErrDisagree naming k2 and server-b only", err)
	}
	h, err := migrate.ForMongo(db)
	if err != nil {
		t.Fatal(err)
	}
	_, err = New().Apply(ctx, h.WithSealer(underK2).Target(), 1)
	if !errors.Is(err, keyagreement.ErrDisagree) || !strings.Contains(err.Error(), "server-b") {
		t.Fatalf("the sealing step under a ring server-b does not hold: %v, want ErrDisagree naming server-b", err)
	}
	if storedHash(t, db, "a") != stored || storedHash(t, db, "p") != plain {
		t.Fatal("a refused run wrote a hash")
	}
	if _, err := Reseal(ctx, db, underK2, ResealOptions{}); err == nil || errors.Is(err, keyagreement.ErrDisagree) {
		t.Fatalf("a report: %v, want it to run without the agreement (it only fails on the hash no ring key opens)", err)
	}
}

// Through the runner, a ring the servers do not hold is refused before the
// ledger records anything of the apply: the entry stays censused with no
// Apply record, so the boot floor does not contract and no server arms.
func TestARefusedAgreementRecordsNothingOfTheApply(t *testing.T) {
	ctx := context.Background()
	db := mongoDB(t)
	ring := testRing(t)
	seed(t, db, ring)
	env := mongoEnv(t, db, ring) // server-a holds ring
	serversHold(t, db, "server-b", testRing(t))
	r := newRunner(t, env, New())
	if _, err := r.Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	reps, err := r.Apply(ctx, nil, migrate.ApplyOptions{})
	if !errors.Is(err, migrate.ErrPreApplyRefused) || !errors.Is(err, keyagreement.ErrDisagree) {
		t.Fatalf("apply under a ring server-b does not hold = %v, want ErrPreApplyRefused wrapping ErrDisagree", err)
	}
	if len(reps) != 1 || reps[0].State != migrate.StateCensused {
		t.Fatalf("report = %+v, want the ledger's state, censused", reps)
	}
	e, _, err := env.Ledger.Entry(ctx, StepID)
	if err != nil {
		t.Fatal(err)
	}
	if e.State != migrate.StateCensused || e.Apply != nil {
		t.Fatalf("ledger after the refusal = state %s, apply %+v: want censused with no apply (no server arms)", e.State, e.Apply)
	}
	if n, err := New().Verify(ctx, env.Handles.Source()); err != nil || n != 2 {
		t.Fatalf("unsealed hashes after the refusal = %d (%v), want the 2 seeded", n, err)
	}
}

// A key id names one key forever: once k2 is pinned by a server holding the
// right key, a tool run on a ring holding another key under k2 is refused
// by the pins — even when the one live server is the mistyped pod, which
// the liveness agreement alone accepts — the report as well as the
// re-seal and the sealing step, and nothing is written under the mistyped
// key.
func TestAToolOnAMistypedKeyIsRefusedByThePins(t *testing.T) {
	ctx := context.Background()
	db := mongoDB(t)
	k1, k2, typo := make([]byte, 32), make([]byte, 32), make([]byte, 32)
	for _, b := range [][]byte{k1, k2, typo} {
		if _, err := rand.Read(b); err != nil {
			t.Fatal(err)
		}
	}
	good, err := secrets.NewKeyRingSealer(map[string][]byte{"k1": k1, "k2": k2}, "k2")
	if err != nil {
		t.Fatal(err)
	}
	mistyped, err := secrets.NewKeyRingSealer(map[string][]byte{"k1": k1, "k2": typo}, "k2")
	if err != nil {
		t.Fatal(err)
	}
	if err := keyagreement.CheckPins(ctx, keyagreement.NewMongoStore(db), good, true); err != nil {
		t.Fatal(err)
	}
	underK1, err := secrets.NewKeyRingSealer(map[string][]byte{"k1": k1}, "k1")
	if err != nil {
		t.Fatal(err)
	}
	stored := sealedUsers(t, db, underK1, "a")["a"]
	plain := mustUnsealed(t, "password-of-p")
	if _, err := db.Collection(usersCollection).InsertOne(ctx, bson.D{{Key: "_id", Value: "p"}, {Key: "password_hash", Value: plain}}); err != nil {
		t.Fatal(err)
	}
	serversHold(t, db, "pod-a", mistyped) // the only live server is the mistyped pod
	if err := keyagreement.Agree(ctx, keyagreement.NewMongoStore(db), mistyped, keyagreement.LiveWindow); err != nil {
		t.Fatalf("the liveness agreement alone: %v (the gap the pins close)", err)
	}
	for _, opts := range []ResealOptions{{}, {Apply: true, SealUnsealed: true}} {
		rep, err := Reseal(ctx, db, mistyped, opts)
		if !errors.Is(err, keyagreement.ErrPinMismatch) || !strings.Contains(err.Error(), `"k2"`) || rep.Measured {
			t.Fatalf("re-seal %+v under a mistyped k2: %+v (%v), want ErrPinMismatch naming k2 and nothing counted", opts, rep, err)
		}
	}
	h, err := migrate.ForMongo(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New().Apply(ctx, h.WithSealer(mistyped).Target(), 1); !errors.Is(err, keyagreement.ErrPinMismatch) {
		t.Fatalf("the sealing step under a mistyped k2: %v, want ErrPinMismatch", err)
	}
	if storedHash(t, db, "a") != stored || storedHash(t, db, "p") != plain {
		t.Fatal("a refused run wrote a hash")
	}
}

// The report names the ring's key ids no pin holds: for them nothing was
// compared, so a candidate key under a never-pinned id is not a match.
func TestTheReportNamesTheUnpinnedIDs(t *testing.T) {
	ctx := context.Background()
	db := mongoDB(t)
	ring := testRing(t)
	rep, err := Reseal(ctx, db, ring, ResealOptions{})
	if err != nil || len(rep.Unpinned) != 1 || rep.Unpinned[0] != "k1" {
		t.Fatalf("report on a ring no server pinned = %+v (%v), want k1 named unpinned", rep, err)
	}
	if err := keyagreement.CheckPins(ctx, keyagreement.NewMongoStore(db), ring.(keyagreement.Ring), true); err != nil {
		t.Fatal(err)
	}
	if rep, err := Reseal(ctx, db, ring, ResealOptions{}); err != nil || len(rep.Unpinned) != 0 {
		t.Fatalf("report once k1 is pinned = %+v (%v), want nothing unpinned", rep, err)
	}
}

// The report answers on a degraded primary-secondary-arbiter set (the
// secondary down, the primary in a new term): its reads of the servers'
// records and of the pins are local on the primary, bounded. Gated on
// ITERION_TEST_MONGO_PSA_DEGRADED_URI.
func TestTheReportAnswersOnADegradedPSASet(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_PSA_DEGRADED_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_PSA_DEGRADED_URI not set; skipping the degraded PSA case")
	}
	ctx := context.Background()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	nonce := make([]byte, 4)
	_, _ = rand.Read(nonce)
	db := client.Database("iterion_reseal_degraded_" + hex.EncodeToString(nonce))
	ring := testRing(t)
	w1 := options.Collection().SetWriteConcern(writeconcern.W1())
	if _, err := db.Collection("secrets_key_pins", w1).InsertOne(ctx, bson.D{{Key: "_id", Value: "k1"}, {Key: "check", Value: ring.(keyagreement.Ring).KeyChecks()["k1"]}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Collection(usersCollection, w1).InsertOne(ctx, bson.D{{Key: "_id", Value: "p"}, {Key: "password_hash", Value: mustUnsealed(t, "password-of-p")}}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	start := time.Now()
	var rep ResealReport
	go func() {
		var err error
		rep, err = Reseal(ctx, db, ring, ResealOptions{})
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil || !rep.Measured || rep.Unsealed != 1 || time.Since(start) > 10*time.Second {
			t.Fatalf("the report on the degraded set = %+v (%v) after %s, want the counts within seconds", rep, err, time.Since(start))
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("the report on the degraded set: no answer after %s", time.Since(start))
	}
}

// signUp inserts an account created now (the store's clock), holding an
// unsealed hash: a sign-up landing between a census and its apply.
func signUp(t *testing.T, db *mongo.Database, id string) {
	t.Helper()
	stored, err := hashUnsealed(t, "password-of-"+id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Collection(usersCollection).InsertOne(context.Background(), bson.D{{Key: "_id", Value: id}, {Key: "email", Value: id + "@example.org"}, {Key: "password_hash", Value: stored}, {Key: "created_at", Value: time.Now().UTC()}}); err != nil {
		t.Fatal(err)
	}
}

// A sign-up between --census and --apply, and another between a failed
// apply and --resume, refuse neither: the census counts and fingerprints
// the accounts created before its cutoff (recorded with it, on the store's
// clock), the apply and the resume read the store as of that recorded
// cutoff — the fingerprint check and the count check both pass — and seal
// every unsealed hash whatever its age; verify counts them all.
func TestSignUpsBetweenTheCensusAndTheApplyRefuseNothing(t *testing.T) {
	// No skew: an account created a moment after the census is after its
	// cutoff, and one a recomputed cutoff would count.
	defer func(saved time.Duration) { censusSkew = saved }(censusSkew)
	censusSkew = 0
	ctx := context.Background()
	db := mongoDB(t)
	ring := testRing(t)
	seed(t, db, ring)
	env := mongoEnv(t, db, ring)
	step := New()
	r := newRunner(t, env, step)
	reps, err := r.Census(ctx, nil)
	if err != nil || reps[0].Count != 2 {
		t.Fatalf("census = %+v (%v), want the 2 unsealed hashes", reps, err)
	}
	entry, _, err := env.Ledger.Entry(ctx, StepID)
	if err != nil || entry.Census.Cutoff.IsZero() {
		t.Fatalf("the recorded census %+v (%v), want its cutoff recorded", entry.Census, err)
	}
	time.Sleep(20 * time.Millisecond)
	signUp(t, db, "after-census")
	step.failApply = func() error { return errors.New("the apply was interrupted") }
	var mismatch *migrate.CountMismatchError
	if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); err == nil || errors.Is(err, migrate.ErrSnapshotMoved) || errors.As(err, &mismatch) {
		t.Fatalf("an apply after a sign-up: %v, want it past the fingerprint and count checks, then interrupted", err)
	}
	if e, _, _ := env.Ledger.Entry(ctx, StepID); e.State != migrate.StateApplying {
		t.Fatalf("after the interrupted apply the entry is %s, want applying", e.State)
	}
	step.failApply = nil
	time.Sleep(20 * time.Millisecond)
	signUp(t, db, "after-failed-apply")
	reps, err = r.Apply(ctx, nil, migrate.ApplyOptions{Resume: true})
	if err != nil || reps[0].Outcome != migrate.OutcomeApplied {
		t.Fatalf("a --resume after another sign-up = %+v (%v), want applied", reps, err)
	}
	for _, id := range []string{"a", "b", "after-census", "after-failed-apply"} {
		if got := storedHash(t, db, id); !strings.HasPrefix(got, "$iterion-sealed$") {
			t.Fatalf("user %s holds %.24q after the resume, want it sealed whatever its age", id, got)
		}
	}
	if n, err := step.Verify(ctx, env.Handles.Source()); err != nil || n != 0 {
		t.Fatalf("verify = %d (%v), want 0", n, err)
	}
}

// The plain apply path too: a sign-up between --census and --apply, and
// the apply goes through on its first try.
func TestASignUpBetweenTheCensusAndTheApplyIsSealed(t *testing.T) {
	// No skew: an account created a moment after the census is after its
	// cutoff, and one a recomputed cutoff would count.
	defer func(saved time.Duration) { censusSkew = saved }(censusSkew)
	censusSkew = 0
	ctx := context.Background()
	db := mongoDB(t)
	ring := testRing(t)
	seed(t, db, ring)
	env := mongoEnv(t, db, ring)
	r := newRunner(t, env, New())
	if _, err := r.Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	signUp(t, db, "after-census")
	reps, err := r.Apply(ctx, nil, migrate.ApplyOptions{})
	if err != nil || reps[0].Outcome != migrate.OutcomeApplied {
		t.Fatalf("an apply after a sign-up = %+v (%v), want applied", reps, err)
	}
	if got := storedHash(t, db, "after-census"); !strings.HasPrefix(got, "$iterion-sealed$") {
		t.Fatalf("the account that signed up after the census holds %.24q, want it sealed", got)
	}
}

// A store a newer binary migrated is refused by every entry point that
// rewrites or counts password hashes — the sealing step (its PreApply),
// `migrate password-hashes --apply` and its report (Reseal) — naming the
// cause: a ledger entry of a step this binary does not know, or a live
// server recording a capability it lacks. A live record written before
// records carried capabilities names none and refuses nothing.
func TestAStoreMovedPastThisBinaryIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, db *mongo.Database, ring secrets.KeyedSealer)
		cause string
	}{
		{"an unknown step in the ledger", func(t *testing.T, db *mongo.Database, _ secrets.KeyedSealer) {
			if _, err := db.Collection(ledgerCollection).InsertOne(context.Background(), bson.D{{Key: "_id", Value: "a-step-of-a-newer-binary"}, {Key: "state", Value: "censused"}}); err != nil {
				t.Fatal(err)
			}
		}, "a-step-of-a-newer-binary"},
		{"a live server's unknown capability", func(t *testing.T, db *mongo.Database, ring secrets.KeyedSealer) {
			r := ring.(keyagreement.Ring)
			if err := keyagreement.NewMongoStore(db).Put(context.Background(), keyagreement.Record{ID: "newer-server", Host: "newer-server", Current: r.CurrentKeyID(), Checks: r.KeyChecks(), Capabilities: []string{Capability, "a-capability-of-a-newer-binary"}}); err != nil {
				t.Fatal(err)
			}
		}, "a-capability-of-a-newer-binary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := mongoDB(t)
			ring := testRing(t)
			seed(t, db, ring)
			env := mongoEnv(t, db, ring)
			if err := keyagreement.CheckPins(ctx, keyagreement.NewMongoStore(db), ring.(keyagreement.Ring), true); err != nil {
				t.Fatal(err)
			}
			r := newRunner(t, env, New())
			if _, err := r.Census(ctx, nil); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, db, ring)
			refused := func(where string, err error) {
				t.Helper()
				if !errors.Is(err, ErrStoreMovedPast) || !strings.Contains(err.Error(), tc.cause) {
					t.Fatalf("%s on a store moved past this binary: %v, want ErrStoreMovedPast naming %s", where, err, tc.cause)
				}
			}
			_, err := r.Apply(ctx, nil, migrate.ApplyOptions{})
			refused("the sealing step's apply", err)
			_, err = Reseal(ctx, db, ring, ResealOptions{})
			refused("the password-hashes report", err)
			_, err = Reseal(ctx, db, ring, ResealOptions{Apply: true})
			refused("password-hashes --apply", err)
			if got := storedHash(t, db, "a"); !auth.IsUnsealedPasswordHash(got) {
				t.Fatal("a refused entry point rewrote a hash")
			}
		})
	}
	t.Run("a record without capabilities", func(t *testing.T) {
		ctx := context.Background()
		db := mongoDB(t)
		ring := testRing(t)
		seed(t, db, ring)
		serversHold(t, db, "older-server", ring)
		if err := keyagreement.CheckPins(ctx, keyagreement.NewMongoStore(db), ring.(keyagreement.Ring), true); err != nil {
			t.Fatal(err)
		}
		if _, err := Reseal(ctx, db, ring, ResealOptions{}); err != nil {
			t.Fatalf("the report beside a record written before records carried capabilities: %v", err)
		}
	})
}
