package ledger

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	mrand "math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	_ "time/tzdata"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
)

func mongoDatabase(t *testing.T, uri string) *mongo.Database {
	t.Helper()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	var nonce [4]byte
	_, _ = rand.Read(nonce[:])
	db := client.Database("iterion_llmgateway_" + hex.EncodeToString(nonce[:]))
	t.Cleanup(func() {
		ctx, cancel := mongotest.TeardownCtx()
		defer cancel()
		_ = db.Drop(ctx)
		_ = client.Disconnect(ctx)
	})
	return db
}

// openMongo opens a store in db and keeps it watching the replica set.
func openMongo(t *testing.T, db *mongo.Database, opt MongoOptions) *Mongo {
	t.Helper()
	m, err := NewMongo(t.Context(), db, opt)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return m
}

// unhurried is for the tests that are not about time: a disk that stalls for
// three seconds under a busy machine must not fail them.
var unhurried = MongoOptions{AckWithin: 30 * time.Second}

func mongoURI(t *testing.T) string {
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo ledger suite")
	}
	return uri
}

func TestMongo(t *testing.T) {
	uri := mongoURI(t)
	runSuite(t, func(t *testing.T) rig { return mongoRig{openMongo(t, mongoDatabase(t, uri), unhurried)} })
}

type mongoRig struct{ *Mongo }

func (m mongoRig) all(t *testing.T) []Attempt {
	t.Helper()
	out, err := find[Attempt](context.Background(), m.Mongo, m.attempts, bson.M{})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (m mongoRig) put(t *testing.T, a Attempt) {
	t.Helper()
	if _, err := m.attempts.primary.ReplaceOne(t.Context(), bson.M{"_id": a.ID}, a, options.Replace().SetUpsert(true)); err != nil {
		t.Fatal(err)
	}
}

func (m mongoRig) place(ctx context.Context, h HolderID, a Attempt) (bool, error) {
	inc := bson.M{}
	for _, w := range a.Windows {
		inc["w."+w.Key+".h"] = a.Held
	}
	_, err := m.holders.primary.UpdateOne(ctx, bson.M{"_id": h}, bson.M{"$set": bson.M{"holds." + a.ID: a.hold()}, "$inc": inc})
	return true, err
}

func (m mongoRig) replace(ctx context.Context, h HolderID, id string, hold Hold, amount Micros) (bool, error) {
	inc := bson.M{}
	for _, k := range hold.Windows {
		inc["w."+k+".h"], inc["w."+k+".s"] = -hold.Amount, amount
	}
	_, err := m.holders.primary.UpdateOne(ctx, bson.M{"_id": h}, bson.M{"$inc": inc, "$unset": bson.M{"holds." + id: ""}})
	return true, err
}

func (m mongoRig) force(ctx context.Context, id string, mv Move) (bool, error) {
	_, err := m.attempts.primary.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{"state": mv.To, "due": mv.Due}})
	return true, err
}

func (m mongoRig) drop(ctx context.Context, h HolderID, keys []string, cutoff time.Time) error {
	unset := bson.M{"holds.none": ""}
	for _, k := range keys {
		unset["w."+k] = ""
	}
	_, err := m.holders.primary.UpdateOne(ctx, bson.M{"_id": h}, bson.M{"$unset": unset, "$set": bson.M{"cutoff": cutoff}})
	return err
}

// The write that holds and the reading that explains a refusal are one rule
// written twice: they agree on holders of every shape.
func TestMongoHoldsExactlyWhatTheExplanationAdmits(t *testing.T) {
	m := openMongo(t, mongoDatabase(t, mongoURI(t)), unhurried)
	now := time.Now().UTC().Truncate(time.Millisecond)
	const n = 1600
	calls := make([]Attempt, n)
	ids := make([]HolderID, n)
	docs := make([]any, n)
	fresh := make([]bool, n)
	for i := range n {
		calls[i] = callAt(now, []Kind{"", KindSearch}[mrand.IntN(2)])
		calls[i].Held = Micros(mrand.IntN(4))
		ids[i] = Key(calls[i].ID)
		h := anyHolder(ids[i], calls[i])
		docs[i] = h
		calls[i].counts[ids[i]] = h.counted(calls[i])
		if fresh[i] = mrand.IntN(3) > 0; !fresh[i] { // its quotas were not these when it was read
			calls[i].counts[ids[i]] = calls[i].tallies[mrand.IntN(len(calls[i].tallies)+1):]
		}
	}
	if _, err := m.holders.primary.InsertMany(t.Context(), docs); err != nil {
		t.Fatal(err)
	}
	found, err := m.Holders(t.Context(), ids)
	if err != nil {
		t.Fatal(err)
	}
	held := make([]bool, n)
	var wg sync.WaitGroup
	for w := range 16 {
		wg.Go(func() {
			for i := w; i < n; i += 16 {
				ok, err := m.Hold(t.Context(), ids[i], calls[i])
				if err != nil {
					t.Error(err)
				}
				held[i] = ok
			}
		})
	}
	wg.Wait()
	seen := map[Reason]int{}
	for i, id := range ids {
		blocks := found[id].blocks(calls[i])
		paced := found[id].paced(calls[i])
		if held[i] != (len(blocks) == 0 && paced) {
			t.Errorf("holder %+v: held=%v, but the explanation says %+v, and its quotas admit the call: %v", docs[i], held[i], blocks, paced)
		}
		if fresh[i] && paced != (len(found[id].outpaced(calls[i])) == 0) {
			t.Errorf("holder %+v: its quotas admit the call: %v, but the explanation says %+v", docs[i], paced, found[id].outpaced(calls[i]))
		}
		switch {
		case len(blocks) > 0:
			seen[blocks[0].Reason]++
		case !paced:
			seen[ReasonQuota]++
		default:
			seen["held"]++
		}
	}
	for _, r := range []Reason{"held", ReasonLimit, ReasonPaused, ReasonClosed, ReasonMissing, ReasonModel, ReasonWindowGone, ReasonQuota} {
		if seen[r] < 20 {
			t.Errorf("only %d holders were %s: %v", seen[r], r, seen)
		}
	}
}

// anyHolder is a holder of a random shape, its amounts near a's bound.
func anyHolder(id HolderID, a Attempt) Holder {
	h := Holder{ID: id, Holds: map[string]Hold{}, Windows: map[string]Amounts{}}
	h.Limits = map[Period]Micros{}
	switch mrand.IntN(8) {
	case 0:
		h.Stops = map[Stop]Mark{StopPaused: {}}
	case 1:
		h.Stops = map[Stop]Mark{"from a later version": {}}
	case 2:
		h.Stops = map[Stop]Mark{StopUnset: {}, StopPaused: {}}
	case 3:
		h.Stops = map[Stop]Mark{} // what the last Lift leaves
	}
	if mrand.IntN(4) == 0 {
		h.Models = [][]string{{"m"}, {"x", "m"}, {"x"}}[mrand.IntN(3)]
	}
	if mrand.IntN(4) == 0 {
		h.Cutoff = a.firstEnd().Add(time.Duration(mrand.IntN(3)-1) * time.Millisecond)
	}
	for _, w := range a.Windows {
		if mrand.IntN(2) == 0 {
			h.Limits[w.Period] = Micros(mrand.IntN(8))
		}
		if mrand.IntN(2) == 0 {
			h.Windows[w.Key] = Amounts{End: w.End, Spent: Micros(mrand.IntN(4)), Held: Micros(mrand.IntN(3)), TopUp: Micros(mrand.IntN(3))}
		}
	}
	h.Quotas, h.Counts = map[Quota]int64{}, map[string]Count{}
	for _, at := range tallies(KindSearch, a.At, time.UTC) {
		if mrand.IntN(4) == 0 {
			h.Quotas[at.quota] = mrand.Int64N(4)
		}
		if mrand.IntN(2) == 0 {
			h.Counts[at.key] = Count{End: at.end, N: mrand.Int64N(4)}
		}
	}
	return h
}

// A pause or a lower limit an isolated primary took would vanish with it, after
// the administrator read that it was done.
func TestMongoRefusesASettingNoMajorityKeeps(t *testing.T) {
	m, err := NewMongo(t.Context(), mongoDatabase(t, mongoURI(t)), unhurried)
	if err != nil {
		t.Fatal(err)
	}
	configure(t, m, map[HolderID]Settings{Global: {}})
	l := newLedger(t, m, Options{})
	running := admit(t, l, Call{Holders: []HolderID{Global}, Held: 5})
	m.mode.failed(time.Now())
	day := running.Windows[0]
	for name, decide := range map[string]func() error{
		"a pause":     func() error { return m.Stop(t.Context(), Global, StopPaused, Mark{}) },
		"a departure": func() error { return m.Stop(t.Context(), Global, StopRemoved, Mark{}) },
		"a limit":     func() error { return m.Configure(t.Context(), Global, 1, Settings{Models: []string{"x"}}) },
		"a creation":  func() error { return m.Configure(t.Context(), Team("new"), 0, Settings{}) },
		"a top-up":    func() error { return l.TopUp(t.Context(), Global, 1, day.Period, day.Key, 5) },
		"a removal":   func() error { _, err := m.Drop(t.Context(), Global); return err },
	} {
		if err := decide(); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s without a majority = %v, want ErrUnavailable", name, err)
		}
	}
	if h := holder(t, m, Global); h.Rev != 1 || len(h.Stops) > 0 || len(h.Models) > 0 || h.Windows[day.Key].TopUp != 0 {
		t.Errorf("a refused setting was written: %+v", h)
	}
	// A settlement goes on: losing it only brings the hold back.
	if err := l.Settle(t.Context(), running, Outcome{Amount: 3}); err != nil {
		t.Error(err)
	}
}

// A probe that matches nothing writes nothing, and proves nothing.
func TestMongoProbesWithARealWrite(t *testing.T) {
	m, err := NewMongo(t.Context(), mongoDatabase(t, mongoURI(t)), unhurried)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.probe.majority.DeleteMany(t.Context(), bson.M{}); err != nil {
		t.Fatal(err)
	}
	m.look(t.Context())
	if n, err := m.probe.majority.CountDocuments(t.Context(), bson.M{}); err != nil || n != 1 {
		t.Errorf("%d probe documents after a probe, %v; want the one it wrote", n, err)
	}
}

// Trusting a primary alone before an isolated one steps down loses amounts, so
// a wait the set's own election timeout does not allow is refused.
func TestMongoRefusesToTrustBeforeAnElection(t *testing.T) {
	db := mongoDatabase(t, mongoURI(t))
	unreadable := func(context.Context) (time.Duration, error) { return 0, errors.New("not authorized") }
	for _, c := range []struct {
		opt MongoOptions
		ok  bool
	}{
		{MongoOptions{electionTimeout: unreadable}, false},
		{MongoOptions{electionTimeout: unreadable, Strict: true}, true},
		{MongoOptions{electionTimeout: unreadable, ElectionTimeout: 10 * time.Second}, true},
		{MongoOptions{electionTimeout: unreadable, ElectionTimeout: 15 * time.Second}, false},
		{MongoOptions{ElectionTimeout: time.Millisecond, DegradedAfter: time.Second}, false}, // the set says more
		{MongoOptions{DegradedAfter: 10 * time.Second}, false},                               // MongoDB's default timeout
		{MongoOptions{DegradedAfter: 11 * time.Second}, true},
		{MongoOptions{DegradedAfter: time.Second, Strict: true}, true}, // never trusts it
	} {
		if _, err := NewMongo(t.Context(), db, c.opt); (err == nil) != c.ok {
			t.Errorf("trusted after %s, timeout given %s, strict %v: %v", c.opt.DegradedAfter, c.opt.ElectionTimeout, c.opt.Strict, err)
		}
	}
}

// A holder keeps its running calls in its document. Once that is full, its
// calls are refused, and only its own.
func TestMongoFullHolderRefusesOnlyItsCalls(t *testing.T) {
	db := mongoDatabase(t, mongoURI(t))
	m := openMongo(t, db, unhurried)
	full := Key("full")
	configure(t, m, map[HolderID]Settings{Global: {}, full: {}, Key("k"): {}})
	l := newLedger(t, m, Options{})
	running := admit(t, l, Call{Holders: []HolderID{Global, full}, Held: 3})
	const limit = 16 << 20
	if _, err := m.holders.primary.UpdateOne(t.Context(), bson.M{"_id": full}, bson.M{"$set": bson.M{"pad": strings.Repeat("x", limit-700)}}); err != nil {
		t.Fatal(err)
	}
	var err error
	for range 10 {
		if _, err = l.Admit(t.Context(), Call{Holders: []HolderID{Global, full}, Held: 1}); err != nil {
			break
		}
	}
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("a call on a full holder = %v, want ErrUnavailable", err)
	}
	t.Logf("a full holder: %v", err)
	if s := m.Status(); s.Mode != ModeMajority {
		t.Errorf("a full holder changed the store's mode to %s", s.Mode)
	}
	admit(t, l, Call{Holders: []HolderID{Global, Key("k")}, Held: 1})
	if err := l.Settle(t.Context(), running, Outcome{Amount: 2}); err != nil {
		t.Errorf("a call on a full holder does not settle: %v", err)
	}
	if spent, _ := amounts(t, m, full); spent != 2 {
		t.Errorf("a full holder counts %d after a settlement of 2", spent)
	}
}

func TestMongoRefusesWithoutTheDatabasesClock(t *testing.T) {
	db := mongoDatabase(t, mongoURI(t))
	m, err := NewMongo(t.Context(), db, unhurried)
	if err != nil {
		t.Fatal(err)
	}
	configure(t, m, map[HolderID]Settings{Global: {}})
	l := newLedger(t, m, Options{})
	call := Call{Holders: []HolderID{Global}, Held: 1}
	a := admit(t, l, call)
	if off := time.Since(a.At).Abs(); off > 5*time.Second {
		t.Fatalf("the call's instant is %s away", off)
	}
	m.clock.read(time.Now().Add(8*24*time.Hour), time.Now(), time.Now())
	if _, err := l.Admit(t.Context(), call); err == nil || !strings.Contains(err.Error(), "differ by") {
		t.Errorf("Admit with a clock eight days ahead = %v", err)
	}
	// A settlement needs no clock, and the sweep then only settles.
	if err := l.Settle(t.Context(), a, Outcome{Amount: 1}); err != nil {
		t.Error(err)
	}
	if s, err := l.Sweep(t.Context()); err == nil || s != (Swept{}) {
		t.Errorf("sweep without a clock = %+v, %v", s, err)
	}
	if h := holder(t, m, Global); !h.Cutoff.IsZero() {
		t.Error("the sweep removed windows by a clock eight days ahead")
	}
}

// A primary trusted alone can pause a budget, since somebody watches it. It
// cannot close an access: an election would open it again, and nobody would know.
func TestMongoClosesAnAccessWithAMajorityOnly(t *testing.T) {
	m := openMongo(t, mongoDatabase(t, mongoURI(t)), unhurried)
	key := Key("k")
	configure(t, m, map[HolderID]Settings{key: {}})
	m.mode.set(ModeDegraded, time.Now())
	for _, why := range append(slices.Clone(Stops), Ending("e1")) {
		err := m.Stop(t.Context(), key, why, Mark{At: time.Now()})
		_, put := holder(t, m, key).Stops[why]
		if alone := why == StopPaused; alone != (err == nil) || alone != put || err != nil && !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s by the primary alone: %v, put: %v", why, err, put)
		}
	}
	if gone, err := m.Drop(t.Context(), key); gone || !errors.Is(err, ErrUnavailable) {
		t.Errorf("a removal by the primary alone = %v, %v", gone, err)
	}
	m.mode.majority(time.Now())
	stop(t, m, key, StopRemoved)
	if gone, err := m.Drop(t.Context(), key); !gone || err != nil {
		t.Errorf("a removal by a majority = %v, %v", gone, err)
	}
}

// Two processes in two zones would each keep a day of their own.
func TestMongoKeepsOneTimeZone(t *testing.T) {
	db := mongoDatabase(t, mongoURI(t))
	paris, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		t.Fatal(err)
	}
	m := openMongo(t, db, unhurried)
	var first sync.WaitGroup
	results := make([]error, 8)
	for i := range results {
		first.Go(func() {
			results[i] = m.KeepZone(t.Context(), []*time.Location{paris, time.UTC}[i%2])
		})
	}
	first.Wait()
	kept := 0
	if results[0] != nil {
		kept = 1
	}
	for i, err := range results {
		if i%2 == kept && err != nil || i%2 != kept && !errors.Is(err, ErrZone) {
			t.Errorf("process %d was answered %v; the zone kept is %d's", i, err, kept)
		}
	}
	// Once a majority has it, a start writes nothing: it needs no majority.
	count := func() (doc struct {
		N       int64 `bson:"n"`
		Lasting bool  `bson:"lasting"`
	}) {
		if err := db.Collection(colSettings).FindOne(t.Context(), bson.M{"_id": "ledger"}).Decode(&doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	before := count()
	if err := m.KeepZone(t.Context(), []*time.Location{paris, time.UTC}[kept]); err != nil {
		t.Error(err)
	}
	if after := count(); !before.Lasting || after != before {
		t.Errorf("a later start wrote: %+v, then %+v", before, after)
	}
	// A zone that somebody put, and that an election may still take back, is not
	// trusted before a majority acknowledged a write of ours.
	if _, err := db.Collection(colSettings).UpdateOne(t.Context(), bson.M{"_id": "ledger"}, bson.M{"$set": bson.M{"lasting": false}}); err != nil {
		t.Fatal(err)
	}
	if err := m.KeepZone(t.Context(), []*time.Location{paris, time.UTC}[kept]); err != nil {
		t.Error(err)
	}
	if again := count(); again.N != before.N+1 || !again.Lasting {
		t.Errorf("a zone that may be lost was trusted: %+v, then %+v", before, again)
	}
}
