package agora

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
)

// mongoServers answers what connects a new server to one database, that the
// test drops at its end.
func mongoServers(t *testing.T) func(*testing.T) *mongo.Database {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping Mongo agora suite")
	}
	nonce := make([]byte, 4)
	_, _ = rand.Read(nonce)
	name := "iterion_agora_relay_" + hex.EncodeToString(nonce)
	connect := func(t *testing.T) *mongo.Database {
		t.Helper()
		client, err := mongo.Connect(options.Client().ApplyURI(uri))
		if err != nil {
			t.Fatalf("mongo connect: %v", err)
		}
		t.Cleanup(func() {
			c, cancel := mongotest.TeardownCtx()
			defer cancel()
			_ = client.Disconnect(c)
		})
		return client.Database(name)
	}
	db := connect(t)
	t.Cleanup(func() {
		c, cancel := mongotest.TeardownCtx()
		defer cancel()
		_ = db.Drop(c)
	})
	c, cancel := mongotest.Ctx(t)
	defer cancel()
	for range 2 {
		if err := NewMongoStore(db).EnsureSchema(c); err != nil {
			t.Fatalf("EnsureSchema: %v", err)
		}
	}
	return connect
}

func TestMongoStore(t *testing.T) {
	connect := mongoServers(t)
	runSuite(t, NewMongoStore(connect(t)), func(t *testing.T) Store { return NewMongoStore(connect(t)) })
	talk(t, NewMongoStore(connect(t)))

	// A purge finds the rows of an organisation by org_id, in the
	// collections this package names.
	db := connect(t)
	names, err := db.ListCollectionNames(ctx(t), bson.M{})
	done(t, err)
	slices.Sort(names)
	want := Collections()
	slices.Sort(want)
	same(t, "the collections", names, want)
	for _, name := range names {
		all, err := db.Collection(name).CountDocuments(ctx(t), bson.M{})
		done(t, err)
		owned, err := db.Collection(name).CountDocuments(ctx(t), bson.M{"org_id": bson.M{"$gt": ""}})
		done(t, err)
		if all == 0 || all != owned {
			t.Errorf("%s has %d rows, %d of which carry their organisation", name, all, owned)
		}
	}
}

// The restore procedure empties the collections it names in one command. What
// a client that is ahead of the backup then finds is a relay it never met.
func TestRestoreKeepsNothing(t *testing.T) {
	doc, err := os.ReadFile("../../docs/cloud-backup.md")
	done(t, err)
	command := regexp.MustCompile(`'(\["agora_[^]]*\])\.forEach\(c => db\[c\]\.deleteMany\(\{\}\)\)'`).FindSubmatch(doc)
	if command == nil {
		t.Fatal("the restore procedure has no command that empties the relay")
	}
	var names []string
	done(t, json.Unmarshal(command[1], &names))
	same(t, "the collections it empties", slices.Sorted(slices.Values(names)), slices.Sorted(slices.Values(Collections())))

	db := mongoServers(t)(t)
	b, _, answers := talk(t, NewMongoStore(db))
	log, directory := answers["create"].(string), answers["hello"].(Hello).Directory
	for _, name := range names {
		_, err := db.Collection(name).DeleteMany(ctx(t), bson.M{})
		done(t, err)
	}
	b.unreadable(b.first, log)
	b.unreadable(b.first, directory)
	_, err = b.take(b.first, id(), b.second)
	refused(t, err, CodeNoKeyPackage)
	same(t, "the volume", b.volume(""), 0)
	hello, err := b.relay.Hello(ctx(t), b.first)
	if must(t, hello, err).Directory == directory {
		t.Fatal("the former directory is back")
	}
	next := b.log(b.first, AudienceMembers)
	same(t, "the first number of the channel opened again", b.added(b.first, next, an(KindChange, 0)).Number, 1)
}

// A server died between adding a last-resort package and taking the rank of
// the one before it. The new one is handed out, and publishing it again ends
// what was left undone.
func TestMongoLastResortAfterACrash(t *testing.T) {
	db := mongoServers(t)(t)
	b := newBench(t, NewMongoStore(db))
	b.publish(b.first, time.Hour, true)
	packages := db.Collection(colPackages)
	var former Package
	done(t, packages.FindOne(ctx(t), bson.M{}).Decode(&former))
	next := b.publish(b.first, time.Hour, true)[0]
	_, err := packages.UpdateOne(ctx(t), bson.M{"_id": former.ID}, bson.M{"$set": bson.M{"current": former.Current}})
	done(t, err)

	got, err := b.take(b.second, id(), b.first)
	same(t, "the last resort", must(t, got, err).Package, next)
	_, err = b.relay.Publish(ctx(t), b.first, Publish{[]NewPackage{{next, uint64(b.relay.clock() + 3600), true}}})
	done(t, err)
	ranked, err := packages.CountDocuments(ctx(t), bson.M{"current": bson.M{"$exists": true}})
	same(t, "the packages with a rank", must(t, ranked, err), 1)
}

// Every read of a wait, an append and a pass goes through an index: a scan
// would grow with the log.
func TestMongoIndexes(t *testing.T) {
	db := mongoServers(t)(t)
	b := newBench(t, NewMongoStore(db))
	log := b.log(b.first, AudienceMembers)
	for range 40 {
		b.added(b.first, log, an(KindCheckpoint, 0))
	}
	b.publish(b.first, time.Hour, false, true)
	_, err := b.take(b.second, id(), b.first)
	done(t, err)

	newest := bson.D{{Key: "log", Value: 1}, {Key: "number", Value: -1}}
	for what, q := range map[string]struct {
		command bson.D
		most    int64
	}{
		"the end of a log": {bson.D{{Key: "find", Value: colEntries}, {Key: "filter", Value: bson.M{"log": log}}, {Key: "sort", Value: bson.M{"number": -1}}, {Key: "limit", Value: 1}}, 1},
		"the ends of logs": {bson.D{{Key: "aggregate", Value: colEntries}, {Key: "cursor", Value: bson.M{}}, {Key: "pipeline", Value: bson.A{
			bson.M{"$match": bson.M{"log": bson.M{"$in": bson.A{log}}}}, bson.M{"$sort": newest},
			bson.M{"$group": bson.M{"_id": "$log", "number": bson.M{"$first": "$number"}, "change": bson.M{"$first": "$change"}, "closing": bson.M{"$first": "$closing"}}},
		}}}, 1},
		"a request":       {bson.D{{Key: "find", Value: colEntries}, {Key: "filter", Value: bson.M{"log": log, "request": "none"}}}, 0},
		"a page":          {bson.D{{Key: "find", Value: colEntries}, {Key: "filter", Value: bson.M{"log": log, "number": bson.M{"$gt": 37, "$lte": 40}}}, {Key: "sort", Value: bson.M{"number": 1}}}, 3},
		"old entries":     {bson.D{{Key: "find", Value: colEntries}, {Key: "filter", Value: bson.M{"body.ages": bson.M{"$lt": 1}}}}, 0},
		"a mark":          {bson.D{{Key: "find", Value: colPackages}, {Key: "filter", Value: bson.M{"taken_by": "none"}}}, 0},
		"a directory":     {bson.D{{Key: "find", Value: colLogs}, {Key: "filter", Value: bson.M{"org_id": b.org, "audience": AudienceDirectory}}}, 0},
		"the last resort": {bson.D{{Key: "find", Value: colPackages}, {Key: "filter", Value: bson.M{"device": b.first.Device, "current": bson.M{"$exists": true}}}, {Key: "sort", Value: bson.M{"current": -1}}, {Key: "limit", Value: 1}}, 1},
		"the stock":       {bson.D{{Key: "count", Value: colPackages}, {Key: "query", Value: left(b.first.Device, b.first.Membership, 0)}}, 1},
	} {
		var plan bson.M
		done(t, db.RunCommand(ctx(t), bson.D{{Key: "explain", Value: q.command}, {Key: "verbosity", Value: "executionStats"}}).Decode(&plan))
		stages, examined := walk(plan)
		if slices.Contains(stages, "COLLSCAN") || examined > q.most {
			t.Errorf("%s: %d documents examined for at most %d, by %v", what, examined, q.most, stages)
		}
	}
}

// walk answers the stages an explanation names, and how many documents they
// examined.
func walk(v any) (stages []string, examined int64) {
	switch v := v.(type) {
	case bson.M:
		for key, value := range v {
			if s, ok := value.(string); ok && key == "stage" {
				stages = append(stages, s)
			}
			if key == "totalDocsExamined" {
				switch n := value.(type) {
				case int32:
					examined = max(examined, int64(n))
				case int64:
					examined = max(examined, n)
				}
			}
			s, n := walk(value)
			stages, examined = append(stages, s...), max(examined, n)
		}
	case bson.D:
		m := bson.M{}
		for _, e := range v {
			m[e.Key] = e.Value
		}
		return walk(m)
	case bson.A:
		for _, value := range v {
			s, n := walk(value)
			stages, examined = append(stages, s...), max(examined, n)
		}
	}
	return stages, examined
}
