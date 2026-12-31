package keyagreement

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// runPinSuite is the pin contract both stores keep: the first value pinned
// to an id stands — a later one, sequential or concurrent, never replaces
// it — a set holding one differing value pins none of its ids, and Pins
// answers the pinned ids asked for, none other.
func runPinSuite(t *testing.T, st Store) {
	ctx := context.Background()
	if _, err := st.PinAbsent(ctx, map[string]string{"k1": "first"}); err != nil {
		t.Fatal(err)
	}
	if got, err := st.PinAbsent(ctx, map[string]string{"k1": "second", "k9": "nine"}); err != nil || got["k1"] != "first" {
		t.Fatalf("pinning a pinned id again = %v (%v), want the first pin, no error", got, err)
	}
	if got, err := st.Pins(ctx, []string{"k9"}); err != nil || len(got) != 0 {
		t.Fatalf("a set holding a differing value pinned %v (%v), want nothing", got, err)
	}
	pins, err := st.Pins(ctx, []string{"k1", "absent"})
	if err != nil || len(pins) != 1 || pins["k1"] != "first" {
		t.Fatalf("Pins = %v (%v), want k1 pinned to its first value only", pins, err)
	}
	var wg sync.WaitGroup
	errs := make([]error, 16)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = st.PinAbsent(ctx, map[string]string{"race": fmt.Sprintf("v%d", i)})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent pin %d: %v", i, err)
		}
	}
	pins, err = st.Pins(ctx, []string{"race"})
	if err != nil || !strings.HasPrefix(pins["race"], "v") {
		t.Fatalf("Pins after a race = %v (%v), want one of the racers' values", pins, err)
	}
	again, err := st.Pins(ctx, []string{"race"})
	if err != nil || again["race"] != pins["race"] {
		t.Fatalf("the raced pin moved: %v then %v (%v)", pins, again, err)
	}
}

func TestMemoryStorePins(t *testing.T) { runPinSuite(t, NewMemoryStore(nil)) }

type fixedRing struct {
	current string
	checks  map[string]string
}

func (r fixedRing) CurrentKeyID() string         { return r.current }
func (r fixedRing) KeyChecks() map[string]string { return r.checks }

// runCrossPinRace boots 8 pods of one ring and 8 of another at once on a
// fresh store, each round, for two pairs: rings holding different keys
// under the same two ids, and rings sharing only their second id (where an
// insert of the loser's first id would survive its refusal outside one
// atomic step). One ring boots whole, the other is refused whole — never
// both refused — and the pins are exactly the winner's: a refused ring pins
// nothing.
func runCrossPinRace(t *testing.T, fresh func(round int) Store, rounds int) {
	for _, pair := range [][2]fixedRing{
		{{"default", map[string]string{"default": "K1", "k2": "K2"}}, {"default", map[string]string{"default": "KS", "k2": "KS2"}}},
		{{"default", map[string]string{"default": "K1", "k2": "K2"}}, {"k3", map[string]string{"k2": "KC2", "k3": "KC3"}}},
	} {
		raceRings(t, fresh, rounds, pair[0], pair[1])
	}
}

func raceRings(t *testing.T, fresh func(round int) Store, rounds int, a, b fixedRing) {
	t.Helper()
	ctx := context.Background()
	ids := []string{}
	for _, r := range []fixedRing{a, b} {
		for id := range r.checks {
			ids = append(ids, id)
		}
	}
	for round := 0; round < rounds; round++ {
		st := fresh(round)
		var wg sync.WaitGroup
		start := make(chan struct{})
		refused := [2]atomic.Int32{}
		failed := make(chan error, 16)
		for i := 0; i < 16; i++ {
			ring, side := a, 0
			if i%2 == 1 {
				ring, side = b, 1
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				switch err := CheckPins(ctx, st, ring, true); {
				case errors.Is(err, ErrPinMismatch):
					refused[side].Add(1)
				case err != nil:
					failed <- err
				}
			}()
		}
		close(start)
		wg.Wait()
		close(failed)
		for err := range failed {
			t.Fatalf("round %d: %v", round, err)
		}
		ra, rb := refused[0].Load(), refused[1].Load()
		if (ra != 0 || rb != 8) && (ra != 8 || rb != 0) {
			t.Fatalf("round %d: %d pods of ring A and %d of ring B refused, want one ring refused whole and the other booted", round, ra, rb)
		}
		winner := a
		if ra == 8 {
			winner = b
		}
		pins, err := st.Pins(ctx, ids)
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(pins) != fmt.Sprint(winner.checks) {
			t.Fatalf("round %d: pins %v, want exactly the winner's %v (the refused ring pins nothing)", round, pins, winner.checks)
		}
	}
}

func TestMemoryStoreCrossPinRace(t *testing.T) {
	runCrossPinRace(t, func(int) Store { return NewMemoryStore(nil) }, 60)
}

func TestMongoStorePins(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo key pins")
	}
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 4)
	_, _ = rand.Read(nonce)
	db := client.Database("iterion_keypins_" + hex.EncodeToString(nonce))
	t.Cleanup(func() {
		_ = db.Drop(context.Background())
		_ = client.Disconnect(context.Background())
	})
	t.Run("TTL index", func(t *testing.T) {
		st := NewMongoStore(db)
		for range 2 { // idempotent
			if err := st.EnsureSchema(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		cur, err := db.Collection(collection).Indexes().List(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var idx []bson.M
		if err := cur.All(context.Background(), &idx); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, ix := range idx {
			if ix["name"] == "seen_at_ttl" && fmt.Sprint(ix["expireAfterSeconds"]) == "86400" {
				found = true
			}
		}
		if !found {
			t.Fatalf("indexes of %s = %v, want seen_at_ttl expiring after 86400 s", collection, idx)
		}
	})
	t.Run("TTL index replaced", func(t *testing.T) {
		for i, existing := range []mongo.IndexModel{
			{Keys: bson.D{{Key: "seen_at", Value: 1}}, Options: options.Index().SetName("seen_at_ttl").SetExpireAfterSeconds(3600)},
			{Keys: bson.D{{Key: "seen_at", Value: 1}}, Options: options.Index().SetName("by_seen_at")},
		} {
			cdb := client.Database(fmt.Sprintf("%s_ttl%d", db.Name(), i))
			t.Cleanup(func() { _ = cdb.Drop(context.Background()) })
			if _, err := cdb.Collection(collection).Indexes().CreateOne(context.Background(), existing); err != nil {
				t.Fatal(err)
			}
			if err := NewMongoStore(cdb).EnsureSchema(context.Background()); err != nil {
				t.Fatalf("EnsureSchema over an existing index on seen_at (case %d): %v, want it replaced", i, err)
			}
			cur, err := cdb.Collection(collection).Indexes().List(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			var idx []bson.M
			if err := cur.All(context.Background(), &idx); err != nil {
				t.Fatal(err)
			}
			ttl := 0
			for _, ix := range idx {
				if ix["name"] == "seen_at_ttl" && fmt.Sprint(ix["expireAfterSeconds"]) == "86400" {
					ttl++
				}
			}
			if ttl != 1 || len(idx) != 2 {
				t.Fatalf("indexes after EnsureSchema (case %d) = %v, want _id and seen_at_ttl at 86400 s alone", i, idx)
			}
		}
	})
	runPinSuite(t, NewMongoStore(db))
	t.Run("CheckPins", func(t *testing.T) { runCheckPins(t, NewMongoStore(db)) })
	t.Run("cross-pin race", func(t *testing.T) {
		// One fresh database per round, the previous round's dropped first.
		n := 0
		var prev *mongo.Database
		t.Cleanup(func() {
			if prev != nil {
				_ = prev.Drop(context.Background())
			}
		})
		runCrossPinRace(t, func(int) Store {
			if prev != nil {
				_ = prev.Drop(context.Background())
			}
			n++
			prev = client.Database(fmt.Sprintf("%s_race%d", db.Name(), n))
			return NewMongoStore(prev)
		}, 20)
	})
}

func TestCheckPins(t *testing.T) { runCheckPins(t, NewMemoryStore(nil)) }

// runCheckPins: a key id names one key forever. A ring that pins its ids
// at boot fixes them; a ring holding another key under one of them is
// refused naming it, whether it pins or only compares, and pins nothing;
// a comparing ring pins no new id; a new id is pinned by the first ring
// that pins it.
func runCheckPins(t *testing.T, st Store) {
	ctx := context.Background()
	k1, k2, typo, k3 := material(t), material(t), material(t), material(t)
	good := ring(t, map[string][]byte{"default": k1, "k2": k2}, "k2")
	if err := CheckPins(ctx, st, good, true); err != nil {
		t.Fatalf("the first ring to pin: %v", err)
	}
	mistyped := ring(t, map[string][]byte{"default": k1, "k2": typo}, "k2")
	for _, pin := range []bool{true, false} {
		err := CheckPins(ctx, st, mistyped, pin)
		if !errors.Is(err, ErrPinMismatch) || !strings.Contains(err.Error(), `"k2"`) || strings.Contains(err.Error(), `"default"`) {
			t.Fatalf("a mistyped k2 (pin %v): %v, want ErrPinMismatch naming k2 alone", pin, err)
		}
	}
	pins, err := st.Pins(ctx, []string{"k2"})
	if err != nil || pins["k2"] != good.KeyChecks()["k2"] {
		t.Fatalf("the k2 pin after a mistyped ring = %v (%v), want the first key's", pins, err)
	}
	grown := ring(t, map[string][]byte{"default": k1, "k2": k2, "k3": k3}, "k2")
	if err := CheckPins(ctx, st, grown, false); err != nil {
		t.Fatalf("a ring with a new id, comparing: %v", err)
	}
	if pins, _ := st.Pins(ctx, []string{"k3"}); len(pins) != 0 {
		t.Fatalf("a comparing ring pinned %v", pins)
	}
	if err := CheckPins(ctx, st, grown, true); err != nil {
		t.Fatal(err)
	}
	otherK3 := ring(t, map[string][]byte{"k3": material(t)}, "k3")
	if err := CheckPins(ctx, st, otherK3, true); !errors.Is(err, ErrPinMismatch) {
		t.Fatalf("another key under the now pinned k3: %v, want ErrPinMismatch", err)
	}
	// A staging ring booted against prod — another key under the pinned
	// default, and a next id prod has not used yet — is refused and pins
	// nothing: prod's later rotation to next boots.
	staging := ring(t, map[string][]byte{"default": material(t), "next": material(t)}, "default")
	if err := CheckPins(ctx, st, staging, true); !errors.Is(err, ErrPinMismatch) || !strings.Contains(err.Error(), `"default"`) {
		t.Fatalf("a staging ring against prod's pins: %v, want ErrPinMismatch naming default", err)
	}
	if pins, err := st.Pins(ctx, []string{"next"}); err != nil || len(pins) != 0 {
		t.Fatalf("a refused ring pinned %v (%v), want nothing", pins, err)
	}
	k4 := material(t)
	rotation := ring(t, map[string][]byte{"default": k1, "next": k4}, "next")
	if err := CheckPins(ctx, st, rotation, true); err != nil {
		t.Fatalf("prod's rotation to next after the refused staging ring: %v", err)
	}
	if pins, err := st.Pins(ctx, []string{"next"}); err != nil || pins["next"] != rotation.KeyChecks()["next"] {
		t.Fatalf("next pinned to %v (%v), want prod's new key", pins, err)
	}
}

// A mistyped key is refused even when no other server is live to compare
// with — the gap the liveness agreement alone leaves once its peers are
// gone — and its recorder never reports the ring sealable.
func TestAMistypedKeyIsRefusedWithNoPeerLive(t *testing.T) {
	ctx := context.Background()
	k1, k2, typo := material(t), material(t), material(t)
	st := NewMemoryStore(nil)
	good := ring(t, map[string][]byte{"default": k1, "k2": k2}, "k2")
	mistyped := ring(t, map[string][]byte{"default": k1, "k2": typo}, "k2")
	if err := CheckPins(ctx, st, good, true); err != nil {
		t.Fatal(err)
	}
	peer, err := NewRecorder(st, "pod-b", good, iterlog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	stopPeer := peer.Start(ctx, 0x7fffffff)
	stopPeer(ctx) // pod b's graceful shutdown removes its record
	self, err := NewRecorder(st, "pod-a", mistyped, iterlog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	if err := self.Record(ctx); err != nil {
		t.Fatal(err)
	}
	if err := HoldsCurrent(ctx, st, mistyped, self.ID(), LiveWindow); err != nil {
		t.Fatalf("alone in the window, HoldsCurrent = %v (the gap the pins close)", err)
	}
	if self.Pinned() || self.Agreed() {
		t.Fatalf("a mistyped ring alone in the window: pinned %v, agreed %v; want neither", self.Pinned(), self.Agreed())
	}
	if err := CheckPins(ctx, st, mistyped, false); !errors.Is(err, ErrPinMismatch) {
		t.Fatalf("the tools' comparison of the mistyped ring: %v, want ErrPinMismatch", err)
	}
}

// The pins' transaction sets its own read preference, read concern and
// write concern: a connection string asking for a secondary, an
// "available" read concern or unacknowledged writes still pins and
// compares — the boot it decides does not fail on the deployment's URI.
func TestMongoPinsUnderAnyConnectionOptions(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo key pins")
	}
	sep := "?"
	if strings.Contains(uri, "?") {
		sep = "&"
	}
	for i, opt := range []string{"readPreference=secondaryPreferred", "readPreference=nearest", "readPreference=primaryPreferred", "readConcernLevel=available", "readConcernLevel=linearizable", "w=0"} {
		t.Run(opt, func(t *testing.T) {
			ctx := context.Background()
			client, err := mongo.Connect(options.Client().ApplyURI(uri + sep + opt))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
			nonce := make([]byte, 4)
			_, _ = rand.Read(nonce)
			db := client.Database(fmt.Sprintf("iterion_keypins_opts_%d_%s", i, hex.EncodeToString(nonce)))
			t.Cleanup(func() { _ = db.Drop(context.Background()) })
			st := NewMongoStore(db)
			good := ring(t, map[string][]byte{"default": material(t)}, "default")
			if err := CheckPins(ctx, st, good, true); err != nil {
				t.Fatalf("pinning under %s: %v, want the boot's pins written", opt, err)
			}
			other := ring(t, map[string][]byte{"default": material(t)}, "default")
			if err := CheckPins(ctx, st, other, true); !errors.Is(err, ErrPinMismatch) {
				t.Fatalf("another key under the pinned default, under %s: %v, want ErrPinMismatch", opt, err)
			}
		})
	}
}

// commitCounter counts the transactions a client commits.
type commitCounter struct{ commits atomic.Int64 }

func (c *commitCounter) monitor() *event.CommandMonitor {
	return &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		if e.CommandName == "commitTransaction" {
			c.commits.Add(1)
		}
	}}
}

// A restart whose ring is pinned already — every restart of an unchanged
// fleet — compares the pins from a plain read and opens no transaction:
// nothing to write, no majority to wait for. Only an id not pinned yet
// commits one.
func TestAnAllPinnedRestartOpensNoTransaction(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo key pins")
	}
	ctx := context.Background()
	var counter commitCounter
	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetMonitor(counter.monitor()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	nonce := make([]byte, 4)
	_, _ = rand.Read(nonce)
	db := client.Database("iterion_keypins_restart_" + hex.EncodeToString(nonce))
	t.Cleanup(func() { _ = db.Drop(context.Background()) })
	st := NewMongoStore(db)
	r := ring(t, map[string][]byte{"default": material(t), "k2": material(t)}, "k2")
	if err := CheckPins(ctx, st, r, true); err != nil {
		t.Fatal(err)
	}
	if n := counter.commits.Load(); n == 0 {
		t.Fatal("the first boot pinned without a transaction")
	}
	counter.commits.Store(0)
	for range 3 {
		if err := CheckPins(ctx, st, r, true); err != nil {
			t.Fatal(err)
		}
	}
	if n := counter.commits.Load(); n != 0 {
		t.Fatalf("restarts of a pinned ring committed %d transactions, want none", n)
	}
}

// On a primary-secondary-arbiter set whose secondary no longer
// replicates (the stopReplProducer failpoint on the secondary: its oplog
// fetcher stops), a majority write never comes: a restart of a pinned ring
// still boots at once, and a ring with a new id fails within twice
// pinWriteTimeout (the write, then the abort of a commit that timed out),
// naming the missing majority — every time it is asked, since where the
// deadline lands (the insert or the commit) varies from one try to the
// next. Gated on
// ITERION_TEST_MONGO_PSA_URI (the set) and ITERION_TEST_MONGO_PSA_SECONDARY_URI
// (a direct connection to its secondary), the members started with
// enableTestCommands=1.
func TestPinsOnAPSASetWithoutItsSecondary(t *testing.T) {
	uri, secondaryURI := os.Getenv("ITERION_TEST_MONGO_PSA_URI"), os.Getenv("ITERION_TEST_MONGO_PSA_SECONDARY_URI")
	if uri == "" || secondaryURI == "" {
		t.Skip("ITERION_TEST_MONGO_PSA_URI / ITERION_TEST_MONGO_PSA_SECONDARY_URI not set; skipping the PSA replica set case")
	}
	ctx := context.Background()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	nonce := make([]byte, 4)
	_, _ = rand.Read(nonce)
	db := client.Database("iterion_keypins_psa_" + hex.EncodeToString(nonce))
	t.Cleanup(func() { _ = db.Drop(context.Background()) })
	st := NewMongoStore(db)
	d := material(t)
	r := ring(t, map[string][]byte{"default": d}, "default")
	withNew := ring(t, map[string][]byte{"default": d, "k9": material(t)}, "k9")
	if err := CheckPins(ctx, st, r, true); err != nil {
		t.Fatalf("pinning on the healthy set: %v", err)
	}
	secondary, err := mongo.Connect(options.Client().ApplyURI(secondaryURI))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = secondary.Disconnect(context.Background()) })
	admin := secondary.Database("admin")
	failpoint := func(mode string) error {
		return admin.RunCommand(ctx, bson.D{{Key: "configureFailPoint", Value: "stopReplProducer"}, {Key: "mode", Value: mode}}).Err()
	}
	if err := failpoint("alwaysOn"); err != nil {
		t.Fatalf("stopReplProducer on the secondary: %v", err)
	}
	t.Cleanup(func() { _ = failpoint("off") })
	saved := pinWriteTimeout
	pinWriteTimeout = 3 * time.Second
	t.Cleanup(func() { pinWriteTimeout = saved })
	start := time.Now()
	if err := CheckPins(ctx, st, r, true); err != nil || time.Since(start) > 2*time.Second {
		t.Fatalf("a restart of the pinned ring without its secondary: %v after %s, want a boot at once", err, time.Since(start))
	}
	bound := 2*pinWriteTimeout + 2*time.Second
	for try := 1; try <= 3; try++ {
		start = time.Now()
		done := make(chan error, 1)
		go func() { done <- CheckPins(ctx, st, withNew, true) }()
		select {
		case err = <-done:
		case <-time.After(bound):
			t.Fatalf("a new id without the secondary, try %d: no answer after %s, want a refusal within %s", try, time.Since(start), bound)
		}
		if err == nil || !strings.Contains(err.Error(), "majority") || !strings.Contains(err.Error(), "ITERION_SECRETS_KEY_PIN_WRITE_TIMEOUT") {
			t.Fatalf("a new id without the secondary, try %d: %v after %s, want a refusal naming the missing majority and the bound's override", try, err, time.Since(start))
		}
	}
}

// blackHole accepts connections and never answers: a database that hangs.
func blackHole(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return l.Addr().String()
}

// Every operation of the key agreement on the database carries a deadline
// and names its failure: against a database that never answers, each
// returns, within its bound, an error saying it did not answer — never a
// boot hanging on it.
func TestEveryKeyAgreementOperationIsBounded(t *testing.T) {
	saved := opTimeout
	opTimeout = 500 * time.Millisecond
	t.Cleanup(func() { opTimeout = saved })
	savedPin := pinWriteTimeout
	pinWriteTimeout = 500 * time.Millisecond
	t.Cleanup(func() { pinWriteTimeout = savedPin })
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://" + blackHole(t) + "/?directConnection=true&serverSelectionTimeoutMS=60000&connectTimeoutMS=60000"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = client.Disconnect(ctx)
	})
	st := NewMongoStore(client.Database("hanging"))
	r := ring(t, map[string][]byte{"default": material(t)}, "default")
	ctx := context.Background()
	for _, op := range []struct {
		name string
		run  func() error
	}{
		{"EnsureSchema", func() error { return st.EnsureSchema(ctx) }},
		{"Pins", func() error { _, err := st.Pins(ctx, []string{"default"}); return err }},
		{"PinAbsent", func() error { _, err := st.PinAbsent(ctx, r.KeyChecks()); return err }},
		{"CheckPins", func() error { return CheckPins(ctx, st, r, false) }},
		{"Put", func() error {
			return st.Put(ctx, Record{ID: "pod/1", Host: "pod", Current: "default", Checks: r.KeyChecks()})
		}},
		{"Live", func() error { _, err := st.Live(ctx, LiveWindow); return err }},
		{"Delete", func() error { return st.Delete(ctx, "pod/1") }},
	} {
		t.Run(op.name, func(t *testing.T) {
			done := make(chan error, 1)
			start := time.Now()
			go func() { done <- op.run() }()
			select {
			case err := <-done:
				if err == nil || !strings.Contains(err.Error(), "did not answer in time") || !strings.Contains(err.Error(), "ITERION_SECRETS_KEY_AGREEMENT_TIMEOUT") {
					t.Fatalf("%s against a database that never answers: %v, want it named as unanswered, with the bound's override", op.name, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s against a database that never answers: no answer after %s, want one within its bound", op.name, time.Since(start))
			}
		})
	}
}

// On a degraded primary-secondary-arbiter set — the secondary down, the
// primary restarted into a new term, so nothing commits at majority — a
// boot whose ring is pinned already answers within seconds: the pins are
// read local on the primary, the records written at w:1. Gated on
// ITERION_TEST_MONGO_PSA_DEGRADED_URI (the harness stops the secondary and
// restarts the primary before running it).
func TestAPinnedBootOnADegradedPSASetAnswers(t *testing.T) {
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
	db := client.Database("iterion_keypins_degraded_" + hex.EncodeToString(nonce))
	r := ring(t, map[string][]byte{"default": material(t)}, "default")
	// The pins a healthy boot wrote earlier, written here at w:1.
	w1 := db.Collection(pinsCollection, options.Collection().SetWriteConcern(writeconcern.W1()))
	if _, err := w1.InsertOne(ctx, bson.D{{Key: "_id", Value: "default"}, {Key: "check", Value: r.KeyChecks()["default"]}}); err != nil {
		t.Fatal(err)
	}
	st := NewMongoStore(db)
	var mu sync.Mutex
	var warned []string
	SetFallbackWarn(func(format string, args ...any) {
		mu.Lock()
		warned = append(warned, fmt.Sprintf(format, args...))
		mu.Unlock()
	})
	t.Cleanup(func() { SetFallbackWarn(nil) })
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		if err := CheckPins(ctx, st, r, true); err != nil {
			done <- err
			return
		}
		rec, err := NewRecorder(st, "pod-a", r, nil)
		if err != nil {
			done <- err
			return
		}
		if err := rec.Record(ctx); err != nil {
			done <- err
			return
		}
		_, err = st.Live(ctx, LiveWindow)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a pinned boot on the degraded set: %v", err)
		}
		if took := time.Since(start); took > 10*time.Second {
			t.Fatalf("a pinned boot on the degraded set took %s, want seconds (each pin read waits pinMajorityRead before its local fallback)", took)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(warned) == 0 || !strings.Contains(warned[0], "majority read did not answer") {
			t.Fatalf("warnings %q, want the pins' fallback to the primary said, with its cause", warned)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("a pinned boot on the degraded set: no answer after %s", time.Since(start))
	}
}

// Two pods booting the same ring at once: pod A's pin commit is held 6 s
// (a failCommand failpoint blocking A's commitTransaction), pod B's
// transaction meets A's uncommitted insert as a write conflict — and waits,
// backing off, for as long as its bound lasts, until A's pin is committed
// and B reads it: B boots. Needs a replica set started with
// enableTestCommands=1 (the CI's is); skipped, saying so, without it.
func TestABootWaitsForAnotherBootsPinCommit(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo key pins")
	}
	ctx := context.Background()
	connect := func(app string) *mongo.Client {
		c, err := mongo.Connect(options.Client().ApplyURI(uri).SetAppName(app))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Disconnect(context.Background()) })
		return c
	}
	podA, podB := connect("pin-pod-a"), connect("pin-pod-b")
	err := podA.Database("admin").RunCommand(ctx, bson.D{
		{Key: "configureFailPoint", Value: "failCommand"},
		{Key: "mode", Value: bson.D{{Key: "times", Value: 1}}},
		{Key: "data", Value: bson.D{{Key: "failCommands", Value: bson.A{"commitTransaction"}}, {Key: "blockConnection", Value: true}, {Key: "blockTimeMS", Value: 6000}, {Key: "appName", Value: "pin-pod-a"}}},
	}).Err()
	if err != nil {
		t.Skipf("the failCommand failpoint is not available (enableTestCommands=1 needed): %v", err)
	}
	t.Cleanup(func() {
		_ = podA.Database("admin").RunCommand(context.Background(), bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: "off"}}).Err()
	})
	nonce := make([]byte, 4)
	_, _ = rand.Read(nonce)
	name := "iterion_keypins_wait_" + hex.EncodeToString(nonce)
	t.Cleanup(func() { _ = podA.Database(name).Drop(context.Background()) })
	r := ring(t, map[string][]byte{"default": material(t), "k2": material(t)}, "k2")
	aDone := make(chan error, 1)
	go func() { aDone <- CheckPins(ctx, NewMongoStore(podA.Database(name)), r, true) }()
	time.Sleep(500 * time.Millisecond) // A's inserts are in, its commit held
	start := time.Now()
	if err := CheckPins(ctx, NewMongoStore(podB.Database(name)), r, true); err != nil {
		t.Fatalf("pod B while pod A's pin commit is held: %v after %s, want it to wait and boot", err, time.Since(start))
	}
	if err := <-aDone; err != nil {
		t.Fatalf("pod A: %v", err)
	}
}

// A conflict with another boot's pin in flight is waited out, backing off,
// for as long as the bound lasts: a boot whose attempts conflict for longer
// than a handful of immediate retries — here 1.5 s — still pins; another
// failure, or the bound's end, returns.
func TestRetryPinWaitsOutAConflictWithinItsBound(t *testing.T) {
	conflict := mongo.CommandError{Code: 112, Name: "WriteConflict", Labels: []string{"TransientTransactionError"}}
	start := time.Now()
	calls := 0
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pins, err := retryPin(ctx, func() (map[string]string, error) {
		calls++
		if time.Since(start) < 1500*time.Millisecond {
			return nil, conflict
		}
		return map[string]string{"k9": "v"}, nil
	})
	if err != nil || pins["k9"] != "v" {
		t.Fatalf("a conflict for 1.5 s within a 10 s bound: %v after %d attempts, want the pin", err, calls)
	}
	if calls > 20 {
		t.Fatalf("%d attempts in 1.5 s, want them backed off", calls)
	}
	short, cancelShort := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancelShort()
	if _, err := retryPin(short, func() (map[string]string, error) { return nil, conflict }); !errors.As(err, new(mongo.CommandError)) {
		t.Fatalf("a conflict past the bound: %v, want the last conflict returned", err)
	}
	other := errors.New("not a conflict")
	if _, err := retryPin(ctx, func() (map[string]string, error) { return nil, other }); !errors.Is(err, other) {
		t.Fatalf("another failure: %v, want it returned at once", err)
	}
}

// commandLog records the commands a client sends, with their bodies.
type commandLog struct {
	mu   sync.Mutex
	cmds []*event.CommandStartedEvent
}

func (l *commandLog) monitor() *event.CommandMonitor {
	return &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		l.mu.Lock()
		l.cmds = append(l.cmds, e)
		l.mu.Unlock()
	}}
}

func (l *commandLog) named(name string) []*event.CommandStartedEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []*event.CommandStartedEvent
	for _, c := range l.cmds {
		if c.CommandName == name {
			out = append(out, c)
		}
	}
	return out
}

func monitoredDB(t *testing.T, prefix string) (*mongo.Database, *commandLog) {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo key pins")
	}
	var log commandLog
	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetMonitor(log.monitor()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	nonce := make([]byte, 4)
	_, _ = rand.Read(nonce)
	db := client.Database(prefix + hex.EncodeToString(nonce))
	t.Cleanup(func() { _ = db.Drop(context.Background()) })
	return db, &log
}

// On a healthy set the pins are read at a majority read concern — a pin a
// failover could roll back is not read as pinned.
func TestAHealthySetReadsThePinsAtMajority(t *testing.T) {
	db, log := monitoredDB(t, "iterion_keypins_majority_")
	r := ring(t, map[string][]byte{"default": material(t)}, "default")
	if err := CheckPins(context.Background(), NewMongoStore(db), r, false); err != nil {
		t.Fatal(err)
	}
	finds := log.named("find")
	if len(finds) == 0 {
		t.Fatal("no find of the pins seen")
	}
	for _, f := range finds {
		level, _ := f.Command.Lookup("readConcern", "level").StringValueOK()
		if level != "majority" {
			t.Fatalf("the pins were read at read concern %q, want majority", level)
		}
	}
}

// A TTL change keeps the index and changes it in place (collMod): no index
// is dropped, none rebuilt.
func TestTheTTLIsChangedInPlace(t *testing.T) {
	db, log := monitoredDB(t, "iterion_keypins_collmod_")
	ctx := context.Background()
	if _, err := db.Collection(collection).Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "seen_at", Value: 1}}, Options: options.Index().SetName("seen_at_ttl").SetExpireAfterSeconds(3600)}); err != nil {
		t.Fatal(err)
	}
	if err := NewMongoStore(db).EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(log.named("dropIndexes")); n != 0 {
		t.Fatalf("%d indexes dropped for a TTL change, want none", n)
	}
	if n := len(log.named("collMod")); n != 1 {
		t.Fatalf("%d collMod for a TTL change, want one", n)
	}
	cur, err := db.Collection(collection).Indexes().List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var idx []bson.M
	if err := cur.All(ctx, &idx); err != nil {
		t.Fatal(err)
	}
	for _, ix := range idx {
		if ix["name"] == "seen_at_ttl" && fmt.Sprint(ix["expireAfterSeconds"]) != "86400" {
			t.Fatalf("seen_at_ttl expires after %v s, want 86400", ix["expireAfterSeconds"])
		}
	}
}

// The operator's bounds reach the key agreement; a bound that is not
// positive is refused and changes nothing.
func TestSetTimeoutsOverridesTheBounds(t *testing.T) {
	op, pin := opTimeout, pinWriteTimeout
	t.Cleanup(func() { opTimeout, pinWriteTimeout = op, pin })
	if err := SetTimeouts(time.Minute, 2*time.Minute); err != nil || opTimeout != time.Minute || pinWriteTimeout != 2*time.Minute {
		t.Fatalf("SetTimeouts(1m, 2m): %v, bounds %s / %s", err, opTimeout, pinWriteTimeout)
	}
	if err := SetTimeouts(0, time.Minute); err == nil || opTimeout != time.Minute {
		t.Fatalf("SetTimeouts(0, 1m): %v, op bound %s; want it refused, unchanged", err, opTimeout)
	}
}
