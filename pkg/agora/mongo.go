package agora

import (
	"context"
	"errors"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"
)

const (
	colLogs     = "agora_logs"
	colEntries  = "agora_entries"
	colPackages = "agora_key_packages"
	colHandouts = "agora_key_handouts"
	colVolumes  = "agora_volumes"
)

// Collections names every collection of the relay. Each of their rows holds
// its organisation in org_id.
func Collections() []string {
	return []string{colLogs, colEntries, colPackages, colHandouts, colVolumes}
}

// MongoStore is the production store.
//
// It builds only on what a majority of the replica set holds: a read never
// shows an entry that a failover takes back, and a write answers once a
// majority has it in its journal. Reads go to the primary.
type MongoStore struct {
	client                                     *mongo.Client
	logs, entries, packages, handouts, volumes *mongo.Collection
}

func NewMongoStore(db *mongo.Database) *MongoStore {
	journaled := true
	safe := options.Collection().
		SetReadPreference(readpref.Primary()).
		SetReadConcern(readconcern.Majority()).
		SetWriteConcern(&writeconcern.WriteConcern{W: writeconcern.WCMajority, Journal: &journaled})
	return &MongoStore{
		client:   db.Client(),
		logs:     db.Collection(colLogs, safe),
		entries:  db.Collection(colEntries, safe),
		packages: db.Collection(colPackages, safe),
		handouts: db.Collection(colHandouts, safe),
		volumes:  db.Collection(colVolumes, safe),
	}
}

// EnsureSchema creates the indexes. Two of them are the relay's guards: one
// entry per number, and one per request, in a log. A server that lacks them
// must not serve, so a conflict is an error.
func (s *MongoStore) EnsureSchema(ctx context.Context) error {
	unique := func(name string, keys bson.D) mongo.IndexModel {
		return mongo.IndexModel{Keys: keys, Options: options.Index().SetUnique(true).SetName(name)}
	}
	plain := func(name string, keys bson.D) mongo.IndexModel {
		return mongo.IndexModel{Keys: keys, Options: options.Index().SetName(name)}
	}
	present := func(m mongo.IndexModel, field string) mongo.IndexModel {
		m.Options.SetPartialFilterExpression(bson.M{field: bson.M{"$exists": true}})
		return m
	}
	up := func(fields ...string) bson.D {
		var d bson.D
		for _, f := range fields {
			d = append(d, bson.E{Key: f, Value: 1})
		}
		return d
	}
	directory := unique("one_directory", up("org_id"))
	directory.Options.SetPartialFilterExpression(bson.M{"audience": AudienceDirectory})
	for _, c := range []struct {
		coll    *mongo.Collection
		indexes []mongo.IndexModel
	}{
		{s.logs, []mongo.IndexModel{
			directory,
			present(unique("one_per_request", up("org_id", "request")), "request"),
			plain("places", up("places.account")),
		}},
		{s.entries, []mongo.IndexModel{
			unique("one_per_number", bson.D{{Key: "log", Value: 1}, {Key: "number", Value: -1}}),
			present(unique("one_per_request", up("log", "request")), "request"),
			present(plain("ages", up("body.ages")), "body.ages"),
			plain("volume", up("org_id", "body.size")),
		}},
		{s.packages, []mongo.IndexModel{
			plain("stock", up("device", "last_resort", "order")),
			present(unique("one_per_take", up("taken_by")), "taken_by"),
			present(unique("last_resort", bson.D{{Key: "device", Value: 1}, {Key: "current", Value: -1}}), "current"),
			plain("account", up("account")),
			plain("expires", up("expires")),
			plain("volume", up("org_id", "size")),
		}},
		{s.handouts, []mongo.IndexModel{plain("expires", up("expires")), plain("org", up("org_id"))}},
		{s.volumes, []mongo.IndexModel{plain("org", up("org_id")), present(plain("account", up("account")), "account")}},
	} {
		if _, err := c.coll.Indexes().CreateMany(ctx, c.indexes); err != nil {
			return fmt.Errorf("agora: ensure the indexes of %s: %w", c.coll.Name(), err)
		}
	}
	return nil
}

// failed names the step of an error, and keeps ErrTaken and ErrNotFound bare
// of the store's own errors.
func failed(step string, err error) error {
	switch {
	case err == nil:
		return nil
	case mongo.IsDuplicateKeyError(err):
		return ErrTaken
	case errors.Is(err, mongo.ErrNoDocuments):
		return ErrNotFound
	}
	return fmt.Errorf("agora: %s: %w", step, err)
}

// inOrder runs reads that must not go back in time: each sees at least what
// the one before it saw.
func (s *MongoStore) inOrder(ctx context.Context, read func(context.Context) error) error {
	if mongo.SessionFromContext(ctx) != nil {
		return read(ctx)
	}
	session, err := s.client.StartSession(options.Session().SetCausalConsistency(true))
	if err != nil {
		return failed("start a session", err)
	}
	defer session.EndSession(context.WithoutCancel(ctx))
	return read(mongo.NewSessionContext(ctx, session))
}

// find answers the first row that matches, nil for none.
func find[T any](ctx context.Context, c *mongo.Collection, step string, filter any, opts ...options.Lister[options.FindOneOptions]) (*T, error) {
	var row T
	err := failed(step, c.FindOne(ctx, filter, opts...).Decode(&row))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func all[T any](ctx context.Context, step string, cur *mongo.Cursor, err error) ([]T, error) {
	var out []T
	if err == nil {
		err = cur.All(ctx, &out)
	}
	return out, failed(step, err)
}

func (s *MongoStore) LogMadeBy(ctx context.Context, org, request string) (Log, error) {
	l, err := find[Log](ctx, s.logs, "find the log of a request", bson.M{"org_id": org, "request": request})
	if err == nil && l == nil {
		err = ErrNotFound
	}
	if err != nil {
		return Log{}, err
	}
	return *l, nil
}

func (s *MongoStore) CreateLog(ctx context.Context, l Log) error {
	_, err := s.logs.InsertOne(ctx, l)
	return failed("create a log", err)
}

func (s *MongoStore) Directory(ctx context.Context, l Log) (Log, error) {
	var out Log
	err := turns(ctx, func() error {
		found, err := find[Log](ctx, s.logs, "find a directory", bson.M{"org_id": l.Org, "audience": AudienceDirectory})
		if err != nil {
			return err
		}
		if found != nil {
			out = *found
			return nil
		}
		out = l
		return s.CreateLog(ctx, l)
	})
	return out, err
}

// placeOf leaves account's place alone in a log.
func placeOf(account string) bson.M {
	return bson.M{"org_id": 1, "audience": 1, "created": 1, "places": bson.M{"$elemMatch": bson.M{"account": account}}}
}

func (s *MongoStore) Logs(ctx context.Context, org, account string, ids []string) (map[string]Log, error) {
	cur, err := s.logs.Find(ctx, bson.M{"_id": bson.M{"$in": ids}, "org_id": org}, options.Find().SetProjection(placeOf(account)))
	rows, err := all[Log](ctx, "read logs", cur, err)
	out := make(map[string]Log, len(rows))
	for _, l := range rows {
		out[l.ID] = l
	}
	return out, err
}

func (s *MongoStore) ListLogs(ctx context.Context, org, account string) ([]Log, error) {
	cur, err := s.logs.Find(ctx, bson.M{"org_id": org, "audience": bson.M{"$ne": AudienceDirectory}},
		options.Find().SetProjection(placeOf(account)).SetSort(bson.M{"_id": 1}))
	return all[Log](ctx, "list the logs", cur, err)
}

func (s *MongoStore) Places(ctx context.Context, log string) ([]Place, error) {
	l, err := find[Log](ctx, s.logs, "read an access list", bson.M{"_id": log})
	if err != nil || l == nil {
		return nil, err
	}
	return l.Places, nil
}

func (s *MongoStore) SwapPlace(ctx context.Context, log string, before, after *Place, by *Holder) error {
	says := func(account string, place *Place) bson.M {
		if place == nil {
			return bson.M{"places.account": bson.M{"$ne": account}}
		}
		return bson.M{"places": place}
	}
	opts := options.UpdateOne()
	var update bson.M
	var subject string
	switch {
	case before == nil:
		subject, update = after.Account, bson.M{"$push": bson.M{"places": after}}
	case after == nil:
		subject, update = before.Account, bson.M{"$pull": bson.M{"places": before}}
	default:
		subject, update = before.Account, bson.M{"$set": bson.M{"places.$[subject]": after}}
		opts.SetArrayFilters([]any{bson.M{"subject.account": before.Account}})
	}
	list := bson.A{says(subject, before)}
	if by != nil {
		list = append(list, says(by.Account, by.Place))
	}
	res, err := s.logs.UpdateOne(ctx, bson.M{"_id": log, "$and": list}, update, opts)
	if err == nil && res.MatchedCount == 0 {
		return ErrTaken
	}
	return failed("change an access list", err)
}

func (s *MongoStore) Heads(ctx context.Context, logs []string) (map[string]Head, error) {
	out := make(map[string]Head, len(logs))
	if len(logs) == 0 {
		return out, nil
	}
	first := func(field string) bson.M { return bson.M{"$first": "$" + field} }
	cur, err := s.entries.Aggregate(ctx, mongo.Pipeline{
		{{Key: "$match", Value: bson.M{"log": bson.M{"$in": logs}}}},
		{{Key: "$sort", Value: bson.D{{Key: "log", Value: 1}, {Key: "number", Value: -1}}}},
		{{Key: "$group", Value: bson.M{"_id": "$log", "number": first("number"), "change": first("change"), "closing": first("closing")}}},
	})
	rows, err := all[struct {
		Log     string `bson:"_id"`
		Number  int64  `bson:"number"`
		Change  int64  `bson:"change"`
		Closing bool   `bson:"closing"`
	}](ctx, "read where logs end", cur, err)
	for _, e := range rows {
		out[e.Log] = headOf(Entry{Number: e.Number, Change: e.Change, Closing: e.Closing})
	}
	return out, err
}

func (s *MongoStore) head(ctx context.Context, log string) (Head, error) {
	last, err := find[Entry](ctx, s.entries, "read the last entry", bson.M{"log": log},
		options.FindOne().SetSort(bson.M{"number": -1}).SetProjection(bson.M{"number": 1, "change": 1, "closing": 1}))
	if err != nil || last == nil {
		return Head{}, err
	}
	return headOf(*last), nil
}

func (s *MongoStore) Tail(ctx context.Context, log, request string) (Head, *Entry, error) {
	var head Head
	var known *Entry
	err := s.inOrder(ctx, func(ctx context.Context) error {
		var err error
		if head, err = s.head(ctx, log); err != nil || request == "" {
			return err
		}
		known, err = find[Entry](ctx, s.entries, "look for a request", bson.M{"log": log, "request": request},
			options.FindOne().SetProjection(bson.M{"body.payload": 0}))
		return err
	})
	return head, known, err
}

func (s *MongoStore) Insert(ctx context.Context, e Entry) error {
	_, err := s.entries.InsertOne(ctx, e)
	return failed("append an entry", err)
}

func (s *MongoStore) Page(ctx context.Context, log string, after int64, count int, bytes int64) ([]Entry, Head, error) {
	var head Head
	p := pager{count: count, bytes: bytes}
	err := s.inOrder(ctx, func(ctx context.Context) error {
		// The end first: every number up to it is there for the read below,
		// and what is appended meanwhile is left for the next page.
		var err error
		if head, err = s.head(ctx, log); err != nil {
			return err
		}
		cur, err := s.entries.Find(ctx, bson.M{"log": log, "number": bson.M{"$gt": after, "$lte": head.Last}},
			options.Find().SetSort(bson.M{"number": 1}).SetLimit(int64(count)))
		if err != nil {
			return failed("read a page", err)
		}
		defer cur.Close(context.WithoutCancel(ctx))
		for cur.Next(ctx) {
			var e Entry
			if err := cur.Decode(&e); err != nil {
				return failed("read a page", err)
			}
			if !p.add(e) {
				return nil
			}
		}
		return failed("read a page", cur.Err())
	})
	return p.entries, head, err
}

func (s *MongoStore) KnownPackages(ctx context.Context, ids []string, now int64) (map[string]bool, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	cur, err := s.packages.Find(ctx, bson.M{"_id": bson.M{"$in": ids}, "expires": bson.M{"$gt": now}},
		options.Find().SetProjection(bson.M{"_id": 1}))
	rows, err := all[Package](ctx, "look for key packages", cur, err)
	out := make(map[string]bool, len(rows))
	for _, p := range rows {
		out[p.ID] = true
	}
	return out, err
}

func (s *MongoStore) AddPackage(ctx context.Context, p Package, now int64) error {
	// The same bytes come back once the row that held them expired.
	if _, err := s.packages.DeleteOne(ctx, bson.M{"_id": p.ID, "expires": bson.M{"$lte": now}}); err != nil {
		return failed("forget a key package", err)
	}
	insert := func() error {
		_, err := s.packages.InsertOne(ctx, p)
		return failed("add a key package", err)
	}
	if !p.LastResort {
		return insert()
	}
	// The new one ranks above the others from its insert on, so the device
	// always has one. The others lose their rank after it, also when p was
	// known: a crash may have come in between.
	known := false
	err := turns(ctx, func() error {
		highest, err := s.highest(ctx, p.Device)
		if err != nil {
			return err
		}
		if p.Current = 1; highest != nil {
			p.Current = highest.Current + 1
		}
		if err = insert(); !errors.Is(err, ErrTaken) {
			return err
		}
		row, err := find[Package](ctx, s.packages, "read a key package", bson.M{"_id": p.ID})
		if err != nil {
			return err
		}
		if row == nil {
			return ErrTaken // another one took this rank first
		}
		known, p.Current = true, row.Current
		return nil
	})
	if err != nil {
		return err
	}
	_, err = s.packages.UpdateMany(ctx, bson.M{"device": p.Device, "current": bson.M{"$lt": p.Current}},
		bson.M{"$unset": bson.M{"current": ""}})
	if err == nil && known {
		return ErrTaken
	}
	return failed("replace a last-resort key package", err)
}

// highest answers the last-resort package of a device that ranks first.
func (s *MongoStore) highest(ctx context.Context, device string) (*Package, error) {
	return find[Package](ctx, s.packages, "read the last-resort key package", bson.M{"device": device, "current": bson.M{"$exists": true}},
		options.FindOne().SetSort(bson.M{"current": -1}))
}

// left matches the ordinary packages of a device.
func left(device, membership string, now int64) bson.M {
	return bson.M{
		"device": device, "last_resort": false, "membership": membership, "expires": bson.M{"$gt": now},
		"taken_by": bson.M{"$exists": false},
	}
}

func (s *MongoStore) PackageStock(ctx context.Context, device, membership string, now int64) (int64, bool, error) {
	n, err := s.packages.CountDocuments(ctx, left(device, membership, now))
	if err != nil {
		return 0, false, failed("count key packages", err)
	}
	last, err := s.LastResort(ctx, device, membership, now)
	return n, last != nil, err
}

func (s *MongoStore) HandedOut(ctx context.Context, request string, now int64) (*Handout, *Package, error) {
	h, err := find[Handout](ctx, s.handouts, "look for a handout", bson.M{"_id": request})
	if err != nil || h == nil {
		return nil, nil, err
	}
	if h.Expires > now {
		p, err := find[Package](ctx, s.packages, "read a key package", bson.M{"_id": h.Package})
		if err != nil || p != nil {
			return h, p, err
		}
	}
	_, err = s.handouts.DeleteOne(ctx, bson.M{"_id": request, "expires": h.Expires})
	return nil, nil, failed("forget a handout", err)
}

func (s *MongoStore) TakePackage(ctx context.Context, device, membership, mark string, now int64) (*Package, error) {
	taken, err := find[Package](ctx, s.packages, "look for a taken key package", bson.M{"taken_by": mark})
	if err != nil {
		return nil, err
	}
	if taken != nil && taken.Expires > now {
		return taken, nil
	}
	if taken != nil {
		// One mark is on one package: the expired one gives it up.
		if _, err := s.packages.DeleteOne(ctx, bson.M{"_id": taken.ID, "taken_by": mark}); err != nil {
			return nil, failed("forget a key package", err)
		}
	}
	var p Package
	err = failed("take a key package", s.packages.FindOneAndUpdate(ctx, left(device, membership, now),
		bson.M{"$set": bson.M{"taken_by": mark}},
		options.FindOneAndUpdate().SetSort(bson.M{"order": 1}).SetReturnDocument(options.After)).Decode(&p))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (s *MongoStore) LastResort(ctx context.Context, device, membership string, now int64) (*Package, error) {
	p, err := s.highest(ctx, device)
	if err != nil || p == nil || p.Membership != membership || p.Expires <= now {
		return nil, err
	}
	return p, nil
}

func (s *MongoStore) RecordHandout(ctx context.Context, h Handout) error {
	_, err := s.handouts.InsertOne(ctx, h)
	return failed("record a handout", err)
}

func (s *MongoStore) Reserve(ctx context.Context, org, account string, bytes, limit int64) (bool, error) {
	if bytes > limit {
		return false, nil
	}
	id := countKey(org, account)
	insert := bson.M{"org_id": org}
	if account != "" {
		insert["account"] = account
	}
	fits := false
	err := turns(ctx, func() error {
		_, err := s.volumes.UpdateOne(ctx, bson.M{"_id": id, "bytes": bson.M{"$lte": limit - bytes}},
			bson.M{"$inc": bson.M{"bytes": bytes}, "$setOnInsert": insert}, options.UpdateOne().SetUpsert(true))
		if err = failed("reserve a volume", err); !errors.Is(err, ErrTaken) {
			fits = err == nil
			return err
		}
		// The row is there, so the upsert found it over the limit, or lost to
		// the insert of another one.
		row, err := find[counted](ctx, s.volumes, "read a volume", bson.M{"_id": id})
		if err != nil || row != nil && row.Bytes > limit-bytes {
			return err
		}
		return ErrTaken
	})
	return fits, err
}

func (s *MongoStore) Release(ctx context.Context, org, account string, bytes int64) error {
	_, err := s.volumes.UpdateOne(ctx, bson.M{"_id": countKey(org, account)}, bson.M{"$inc": bson.M{"bytes": -bytes}})
	return failed("give a volume back", err)
}

func (s *MongoStore) RemoveMember(ctx context.Context, org, account string) error {
	return s.remove(ctx, bson.M{"org_id": org}, account)
}

func (s *MongoStore) RemoveAccount(ctx context.Context, account string) error {
	if err := s.remove(ctx, bson.M{}, account); err != nil {
		return err
	}
	_, err := s.volumes.DeleteMany(ctx, bson.M{"account": account})
	return failed("forget the volumes of an account", err)
}

// remove forgets the places and packages of an account in the logs of within.
func (s *MongoStore) remove(ctx context.Context, within bson.M, account string) error {
	places, packages := bson.M{"places.account": account}, bson.M{"account": account}
	for k, v := range within {
		places[k], packages[k] = v, v
	}
	if _, err := s.logs.UpdateMany(ctx, places, bson.M{"$pull": bson.M{"places": bson.M{"account": account}}}); err != nil {
		return failed("remove an account from the access lists", err)
	}
	_, err := s.packages.DeleteMany(ctx, packages)
	return failed("forget the key packages of an account", err)
}

func (s *MongoStore) RemovePackages(ctx context.Context, account, device string) error {
	filter := bson.M{"account": account}
	if device != "" {
		filter["device"] = device
	}
	_, err := s.packages.DeleteMany(ctx, filter)
	return failed("forget the key packages of a device", err)
}

func (s *MongoStore) Sweep(ctx context.Context, cutoff, now int64) (int64, error) {
	res, err := s.entries.UpdateMany(ctx, bson.M{"body.ages": bson.M{"$lt": cutoff}}, bson.M{"$unset": bson.M{"body": ""}})
	if err != nil {
		return 0, failed("empty old entries", err)
	}
	expired := bson.M{"expires": bson.M{"$lte": now}}
	if _, err := s.handouts.DeleteMany(ctx, expired); err != nil {
		return res.ModifiedCount, failed("forget old handouts", err)
	}
	if _, err := s.packages.DeleteMany(ctx, expired); err != nil {
		return res.ModifiedCount, failed("forget old key packages", err)
	}
	return res.ModifiedCount, s.recount(ctx)
}

// recount sets each organisation's volume to what its rows weigh. It adds the
// difference it finds, so what is reserved after it began stays counted. What
// was reserved before and is written after it counted the rows is left out
// until the next pass: the volume is a ceiling, not an account.
func (s *MongoStore) recount(ctx context.Context) error {
	cur, err := s.volumes.Find(ctx, bson.M{"account": bson.M{"$exists": false}})
	before, err := all[counted](ctx, "read the volumes", cur, err)
	if err != nil {
		return err
	}
	weights := map[string]int64{}
	for _, c := range []struct {
		coll *mongo.Collection
		size any
		skip bson.M
	}{
		{s.logs, 0, bson.M{"audience": bson.M{"$ne": AudienceDirectory}}},
		{s.entries, bson.M{"$ifNull": bson.A{"$body.size", 0}}, bson.M{}},
		{s.packages, "$size", bson.M{}},
		{s.handouts, 0, bson.M{}},
	} {
		cur, err := c.coll.Aggregate(ctx, mongo.Pipeline{
			{{Key: "$match", Value: c.skip}},
			{{Key: "$group", Value: bson.M{"_id": "$org_id", "bytes": bson.M{"$sum": bson.M{"$add": bson.A{rowBytes, c.size}}}}}},
		})
		sums, err := all[struct {
			Org   string `bson:"_id"`
			Bytes int64  `bson:"bytes"`
		}](ctx, "count "+c.coll.Name(), cur, err)
		if err != nil {
			return err
		}
		for _, n := range sums {
			weights[n.Org] += n.Bytes
		}
	}
	for _, v := range before {
		if off := weights[v.Org] - v.Bytes; off != 0 {
			if err := s.Release(ctx, v.Org, "", -off); err != nil {
				return err
			}
		}
	}
	return nil
}
