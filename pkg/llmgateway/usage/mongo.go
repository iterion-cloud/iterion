package usage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

const (
	colDays   = "gateway_usage"
	colCounts = "gateway_usage_counts"
	colTrials = "gateway_usage_trials"

	countID = "last"

	closeWithin = 3 * time.Second
)

// MongoOptions tune the store. A zero duration takes the default beside it.
type MongoOptions struct {
	// Kept is how long the ledger keeps the record of a call, and Zone the time
	// zone of its days.
	Kept time.Duration
	Zone *time.Location
	// CountWithin bounds one count, and ReadWithin one read: 4 min and 20 s. The
	// first count of a gateway that was never counted reads every record.
	CountWithin, ReadWithin time.Duration
}

// Mongo is the Store of a deployment, in the database of the ledger. The database
// itself adds the calls up: they do not cross the network.
type Mongo struct {
	records, days, counts, trials *mongo.Collection
	opt                           MongoOptions
}

var _ Store = (*Mongo)(nil)

// NewMongo opens the store in db, and creates the indexes that the reports read by.
func NewMongo(ctx context.Context, db *mongo.Database, opt MongoOptions) (*Mongo, error) {
	if opt.Kept <= 0 || opt.Zone == nil {
		return nil, errors.New("usage: Kept and Zone are the ledger's, and required")
	}
	if opt.CountWithin == 0 {
		opt.CountWithin = 4 * time.Minute
	}
	if opt.ReadWithin == 0 {
		opt.ReadWithin = 20 * time.Second
	}
	with := options.Collection().
		SetWriteConcern(writeconcern.Majority()).SetReadConcern(readconcern.Local()).SetReadPreference(readpref.Primary())
	m := &Mongo{
		records: db.Collection(ledger.ColRecords, with),
		days:    db.Collection(colDays, with),
		counts:  db.Collection(colCounts, with),
		trials:  db.Collection(colTrials, with),
		opt:     opt,
	}
	ctx, cancel := context.WithTimeout(ctx, opt.ReadWithin)
	defer cancel()
	if _, err := m.days.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "_id.day", Value: 1}}, Options: options.Index().SetName("day")},
		{Keys: bson.D{{Key: "_id.org", Value: 1}, {Key: "_id.day", Value: 1}}, Options: options.Index().SetName("org_day")},
		{Keys: bson.D{{Key: "_id.team", Value: 1}, {Key: "_id.day", Value: 1}}, Options: options.Index().SetName("team_day")},
	}); err != nil {
		return nil, fmt.Errorf("usage: ensure index: %w", err)
	}
	return m, nil
}

type count struct {
	ID string    `bson:"_id"`
	At time.Time `bson:"at"`
}

func (m *Mongo) counted(ctx context.Context) (time.Time, error) {
	var last count
	err := m.counts.FindOne(ctx, bson.M{"_id": countID}).Decode(&last)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return time.Time{}, fmt.Errorf("usage: read the last count: %w", err)
	}
	return last.At, nil
}

func (m *Mongo) Count(ctx context.Context, now time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, m.opt.CountWithin)
	defer cancel()
	last, err := m.counted(ctx)
	if err != nil {
		return err
	}
	if ahead := last; since(ahead, now) != ahead {
		if _, err := m.counts.UpdateOne(ctx, bson.M{"_id": countID, "at": ahead}, bson.M{"$set": bson.M{"at": time.Time{}}}); err != nil {
			return fmt.Errorf("usage: forget the count of %s, which is not come: %w", ahead, err)
		}
		last = time.Time{}
	}
	open, err := m.open(ctx)
	if err != nil {
		return err
	}
	end := until(open, now)
	// A day is written whole over what it was: what a count that stopped half-way
	// left, or another that ran at the same time, the next one writes again. A count of
	// many days that is cut goes on from the last one it ended.
	today := DayOf(now, m.opt.Zone)
	for day := first(last, now, m.opt.Kept, m.opt.Zone); day <= today; day = next(day) {
		c, err := m.records.Aggregate(ctx, m.counting(day), options.Aggregate().SetAllowDiskUse(true))
		if err == nil {
			err = c.Close(ctx)
		}
		if err != nil {
			return fmt.Errorf("usage: count the calls of %s: %w", day, err)
		}
		if ended := m.begins(next(day)); ended.After(last) && ended.Before(end) {
			if err := m.countedAt(ctx, ended); err != nil {
				return err
			}
		}
	}
	gone := oldest(now, m.opt.Zone)
	if _, err := m.days.DeleteMany(ctx, bson.M{"_id.day": bson.M{"$lt": gone}}); err != nil {
		return fmt.Errorf("usage: remove the days before %s: %w", gone, err)
	}
	if _, err := m.trials.DeleteMany(ctx, bson.M{"day": bson.M{"$lt": gone}}); err != nil {
		return fmt.Errorf("usage: remove the certifications before %s: %w", gone, err)
	}
	return m.countedAt(ctx, end)
}

// open is when the oldest call under way was admitted, zero if there is none.
func (m *Mongo) open(ctx context.Context) (time.Time, error) {
	var a struct {
		At time.Time `bson:"at"`
	}
	err := m.records.FindOne(ctx, bson.M{"state": ledger.Sent}, options.FindOne().SetSort(bson.D{{Key: "at", Value: 1}})).Decode(&a)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return time.Time{}, fmt.Errorf("usage: look for the calls under way: %w", err)
	}
	return a.At, nil
}

// countedAt remembers that every call that ended by at was counted.
func (m *Mongo) countedAt(ctx context.Context, at time.Time) error {
	if _, err := m.counts.UpdateOne(ctx, bson.M{"_id": countID}, bson.M{"$max": bson.M{"at": at.UTC()}}, options.UpdateOne().SetUpsert(true)); err != nil {
		return fmt.Errorf("usage: remember the count: %w", err)
	}
	return nil
}

// begins is when day begins, or an hour off where the clocks change at midnight.
func (m *Mongo) begins(day string) time.Time {
	t, _ := time.ParseInLocation(dayLayout, day, m.opt.Zone)
	return t
}

// sums are the fields of Sums.
var sums = []string{"calls", "failed", "input", "cached", "output", "amount", "estimated", "estimated_amount", "corrected"}

// again adds up sums that were added up by something finer.
func again(by any) bson.M {
	group := bson.M{"_id": by}
	for _, s := range sums {
		group[s] = bson.M{"$sum": "$" + s}
	}
	return group
}

// counting is cellOf in the words of the database, for the calls of day.
func (m *Mongo) counting(day string) mongo.Pipeline {
	const margin = 3 * time.Hour // more than begins is off
	due := bson.M{"$gte": m.begins(day).Add(m.opt.Kept - margin), "$lt": m.begins(next(day)).Add(m.opt.Kept + margin)}
	op := func(name string, args ...any) bson.M { return bson.M{name: bson.A(args)} }
	or := func(v any, none any) bson.M { return op("$ifNull", v, none) }
	oneOf := func(list string, cond bson.M) bson.M {
		return bson.M{"$first": bson.M{"$filter": bson.M{"input": or(list, bson.A{}), "cond": cond}}}
	}
	rest := func(s any, start any) bson.M { return op("$substrCP", s, start, bson.M{"$strLenCP": s}) }
	holder := func(kind string) bson.M {
		prefix := kind + ":"
		return bson.M{"$let": bson.M{
			"vars": bson.M{"h": or(oneOf("$_id.holders", op("$eq", op("$substrCP", "$$this", 0, len(prefix)), prefix)), prefix)},
			"in":   rest("$$h", len(prefix)),
		}}
	}
	sum := func(v any) bson.M { return bson.M{"$sum": v} }
	when := func(cond, v any) bson.M { return op("$cond", cond, v, int64(0)) }
	known := op("$gt", "$usage", nil)
	guessed := op("$and", op("$not", known), op("$eq", "$estimated", true))

	return mongo.Pipeline{
		// A closed record is due Kept after its call was admitted: the index of the
		// sweep finds those of a day.
		{{Key: "$match", Value: bson.M{
			"state": ledger.Closed, "due": due,
			"$or": bson.A{bson.M{"usage": bson.M{"$ne": nil}}, bson.M{"estimated": true}, bson.M{"status": bson.M{"$ne": nil}}, bson.M{"amount": bson.M{"$ne": 0}}},
		}}},
		// The calls of a key in a day have the same budgets and the same windows, which
		// take longer to read than all the rest: they are read once.
		{{Key: "$group", Value: bson.M{
			"_id":              bson.D{{Key: "holders", Value: "$holders"}, {Key: "windows", Value: "$windows"}, {Key: "model", Value: "$model"}, {Key: "provider", Value: "$terms.provider"}},
			"calls":            sum(int64(1)),
			"failed":           sum(when(op("$not", op("$or", known, op("$eq", "$estimated", true), op("$ne", "$amount", 0))), int64(1))),
			"input":            sum(bson.M{"$toLong": or("$usage.input", 0)}),
			"cached":           sum(bson.M{"$toLong": or("$usage.cached", 0)}),
			"output":           sum(bson.M{"$toLong": or("$usage.output", 0)}),
			"amount":           sum("$amount"),
			"estimated":        sum(when(guessed, int64(1))),
			"estimated_amount": sum(when(guessed, "$amount")),
			"corrected":        sum(op("$subtract", or("$reported", "$amount"), "$amount")),
		}}},
		{{Key: "$set", Value: bson.M{"day": bson.M{"$let": bson.M{
			"vars": bson.M{"k": or(bson.M{"$getField": bson.M{"field": "k", "input": oneOf("$_id.windows", op("$eq", "$$this.p", ledger.Day))}}, "")},
			"in":   op("$concat", op("$substrCP", "$$k", 1, 4), "-", op("$substrCP", "$$k", 5, 2), "-", op("$substrCP", "$$k", 7, 2)),
		}}}}},
		{{Key: "$match", Value: bson.M{"day": day}}},
		{{Key: "$group", Value: again(bson.D{
			{Key: "day", Value: "$day"},
			{Key: "org", Value: holder("org")},
			{Key: "team", Value: holder("team")},
			{Key: "member", Value: bson.M{"$let": bson.M{
				"vars": bson.M{"m": holder("member")},
				"in":   op("$cond", op("$eq", "$$m", ""), "", rest("$$m", op("$add", op("$indexOfCP", "$$m", "/"), 1))),
			}}},
			{Key: "key", Value: holder("key")},
			{Key: "model", Value: or("$_id.model", "")},
			{Key: "provider", Value: or("$_id.provider", "")},
		})}},
		{{Key: "$merge", Value: bson.M{"into": colDays, "whenMatched": "replace", "whenNotMatched": "insert"}}},
	}
}

func (m *Mongo) Report(ctx context.Context, q Query) (Report, error) {
	q, err := q.normal()
	if err != nil {
		return Report{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, m.opt.ReadWithin)
	defer cancel()
	// Read before the days: they are at least that recent.
	r := Report{By: q.By}
	if r.Counted, err = m.counted(ctx); err != nil {
		return Report{}, err
	}
	match := bson.M{"_id.day": bson.M{"$gte": q.From, "$lte": q.To}}
	for d, only := range map[Dimension]string{ByOrg: q.Org, ByTeam: q.Team, ByMember: q.Member} {
		if only != "" {
			match["_id."+string(d)] = only
		}
	}
	by := bson.D{}
	for _, d := range q.By {
		by = append(by, bson.E{Key: string(d), Value: "$_id." + string(d)})
	}
	c, err := m.days.Aggregate(ctx, mongo.Pipeline{
		{{Key: "$match", Value: match}},
		{{Key: "$group", Value: again(by)}},
		// The parts of _id are in the order of Dimensions, for the lines that cost as
		// much.
		{{Key: "$sort", Value: bson.D{{Key: "amount", Value: -1}, {Key: "_id", Value: 1}}}},
	}, options.Aggregate().SetAllowDiskUse(true))
	if err != nil {
		return Report{}, fmt.Errorf("usage: read the days: %w", err)
	}
	// Every line comes, and the total is theirs: a count that runs meanwhile cannot
	// make them disagree.
	if err := each(ctx, c, func(l Line) {
		r.Total.add(l.Sums)
		if len(r.Lines) < q.Most {
			r.Lines = append(r.Lines, l)
		} else {
			r.More++
		}
	}); err != nil {
		return Report{}, fmt.Errorf("usage: read the days: %w", err)
	}
	return r, nil
}

// each reads c to its end and closes it. A primary that is gone does not answer the
// closing either, which has a time of its own.
func each[T any](ctx context.Context, c *mongo.Cursor, do func(T)) error {
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeWithin)
		defer cancel()
		_ = c.Close(ctx)
	}()
	for c.Next(ctx) {
		var v T
		if err := c.Decode(&v); err != nil {
			return err
		}
		do(v)
	}
	return c.Err()
}

func (m *Mongo) PutTrial(ctx context.Context, t Trial) error {
	ctx, cancel := context.WithTimeout(ctx, m.opt.ReadWithin)
	defer cancel()
	// Trial.after, in the words of the database: a later state matches nothing, and the
	// insert that follows finds it.
	was := bson.M{"_id": t.ID, "over": false, "calls": bson.M{"$lte": t.Calls}}
	if _, err := m.trials.ReplaceOne(ctx, was, t, options.Replace().SetUpsert(true)); err != nil && !mongo.IsDuplicateKeyError(err) {
		return fmt.Errorf("usage: write a certification: %w", err)
	}
	return nil
}

func (m *Mongo) Trials(ctx context.Context, from, to string) ([]Trial, error) {
	ctx, cancel := context.WithTimeout(ctx, m.opt.ReadWithin)
	defer cancel()
	c, err := m.trials.Find(ctx, bson.M{"day": bson.M{"$gte": from, "$lte": to}}, options.Find().SetSort(bson.D{{Key: "day", Value: 1}, {Key: "_id", Value: 1}}))
	if err != nil {
		return nil, fmt.Errorf("usage: read the certifications: %w", err)
	}
	var out []Trial
	if err := each(ctx, c, func(t Trial) { out = append(out, t) }); err != nil {
		return nil, fmt.Errorf("usage: read the certifications: %w", err)
	}
	return out, nil
}
