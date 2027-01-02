package ledger

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

const (
	colHolders = "gateway_holders"
	// ColRecords is the collection of the calls. A closed one is due, to be removed,
	// Kept after its call was admitted, and the index of state and due finds it.
	ColRecords = "gateway_attempts"
	colProbe   = "gateway_probe"

	indexHolding = "holding"
)

// MongoOptions tune the store. A zero duration takes the default beside it.
type MongoOptions struct {
	// Strict refuses calls for as long as no majority acknowledges writes,
	// instead of trusting a primary that stayed one for DegradedAfter.
	Strict bool
	// DegradedAfter is that time: 15 s. It must exceed the replica set's
	// electionTimeoutMillis (10 s by default), or a primary the others already
	// replaced could be trusted. NewMongo refuses less, and a set whose timeout
	// is raised later is not trusted.
	DegradedAfter time.Duration
	// ElectionTimeout is the operator's word for that timeout, when the user may
	// not read it from the set (the clusterMonitor privilege).
	ElectionTimeout time.Duration
	// AckWithin bounds one write or read, its majority included: 3 s. The loss
	// of the majority is seen that much later, and DegradedAfter starts then.
	AckWithin time.Duration
	// MaxInFlight is how many operations one process has in the database at once:
	// 32. The others wait here, where waiting is not taken for a primary that
	// does not answer. The client's maxPoolSize must exceed it, and all the
	// replicas together must stay below what the database does in AckWithin.
	MaxInFlight int
	// ProbeEvery paces the probes while a majority answers: 5 s. They follow
	// each other every second while none does.
	ProbeEvery time.Duration
	// MaxSkew is how far the two clocks may differ: 1 min.
	MaxSkew time.Duration
	// Log receives the changes of mode. Nil discards them.
	Log *iterlog.Logger

	// electionTimeout replaces the reading of the set's own, in tests.
	electionTimeout func(context.Context) (time.Duration, error)
}

// Mongo is the Store of a deployment. It reads the primary without a read
// concern: what a holder decides is decided again by the write itself, and a
// majority read may not answer when the ledger must.
type Mongo struct {
	holders, attempts, probe collection
	db                       *mongo.Database
	opt                      MongoOptions
	mode                     mode
	clock                    clock
	kick                     chan struct{}
	slots                    chan struct{}
}

// collection is one collection under both acknowledgements.
type collection struct{ majority, primary *mongo.Collection }

func acknowledgements(c *mongo.Collection) collection {
	journal := true
	with := func(wc *writeconcern.WriteConcern) *mongo.Collection {
		return c.Clone(options.Collection().
			SetWriteConcern(wc).SetReadConcern(readconcern.Local()).SetReadPreference(readpref.Primary()))
	}
	return collection{
		majority: with(writeconcern.Majority()),
		primary:  with(&writeconcern.WriteConcern{W: 1, Journal: &journal}),
	}
}

// NewMongo opens the ledger in db: it creates the indexes the sweep reads by and
// probes the replica set once. Run keeps probing; without it the ledger stops
// admitting calls.
func NewMongo(ctx context.Context, db *mongo.Database, opt MongoOptions) (*Mongo, error) {
	if err := setDurations(
		duration{"DegradedAfter", &opt.DegradedAfter, 15 * time.Second},
		duration{"ElectionTimeout", &opt.ElectionTimeout, 0},
		duration{"AckWithin", &opt.AckWithin, 3 * time.Second},
		duration{"ProbeEvery", &opt.ProbeEvery, 5 * time.Second},
		duration{"MaxSkew", &opt.MaxSkew, time.Minute},
	); err != nil {
		return nil, err
	}
	if err := setCount("MaxInFlight", &opt.MaxInFlight, 32); err != nil {
		return nil, err
	}
	if most := lastWrite / (patience + 1); opt.AckWithin > most {
		return nil, fmt.Errorf("ledger: AckWithin %s: a write and the wait for its turn would outlast %s; %s at most", opt.AckWithin, lastWrite, most.Truncate(time.Second))
	}
	if opt.Log == nil {
		opt.Log = iterlog.Nop()
	}
	m := &Mongo{
		holders:  acknowledgements(db.Collection(colHolders)),
		attempts: acknowledgements(db.Collection(ColRecords)),
		probe:    acknowledgements(db.Collection(colProbe)),
		db:       db, opt: opt, kick: make(chan struct{}, 1), slots: make(chan struct{}, opt.MaxInFlight),
		clock: clock{maxSkew: opt.MaxSkew, maxAge: 3*opt.ProbeEvery + 3*opt.AckWithin},
	}
	if m.opt.electionTimeout == nil {
		m.opt.electionTimeout = m.readElectionTimeout
	}
	if !opt.Strict {
		if err := m.checkWait(ctx); err != nil {
			return nil, err
		}
	}
	m.mode = mode{strict: opt.Strict, after: opt.DegradedAfter, change: m.announce}
	if _, err := m.attempts.primary.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "state", Value: 1}, {Key: "due", Value: 1}},
		Options: options.Index().SetName("state_due"),
	}); err != nil {
		return nil, fmt.Errorf("ledger: ensure index: %w", err)
	}
	// It holds the holders with a hold, and changes only when one takes its
	// first or loses its last, or on a decision. MongoDB wants a second field
	// beside _id.
	if _, err := m.holders.primary.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "_id", Value: 1}, {Key: "rev", Value: 1}},
		Options: options.Index().SetName(indexHolding).
			SetPartialFilterExpression(bson.M{"holds": bson.M{"$gt": bson.M{}}}),
	}); err != nil {
		return nil, fmt.Errorf("ledger: ensure index: %w", err)
	}
	m.look(ctx)
	return m, nil
}

// checkWait refuses a DegradedAfter an isolated primary could outlast, or that
// nobody can compare.
func (m *Mongo) checkWait(ctx context.Context) error {
	timeout, err := m.opt.electionTimeout(ctx)
	if err != nil {
		if timeout = m.opt.ElectionTimeout; timeout == 0 {
			return fmt.Errorf("ledger: read the replica set's election timeout (let the user read its configuration, or set ElectionTimeout or Strict): %w", err)
		}
	}
	if m.opt.DegradedAfter <= timeout {
		return fmt.Errorf("ledger: a primary cannot be trusted alone after %s: the replica set may take %s to replace it", m.opt.DegradedAfter, timeout)
	}
	return nil
}

func (m *Mongo) readElectionTimeout(ctx context.Context) (time.Duration, error) {
	ctx, cancel := m.bound(ctx)
	defer cancel()
	var set struct {
		Config struct {
			Settings struct {
				ElectionTimeout int64 `bson:"electionTimeoutMillis"`
			} `bson:"settings"`
		} `bson:"config"`
	}
	err := m.db.Client().Database("admin").RunCommand(ctx, bson.D{{Key: "replSetGetConfig", Value: 1}}).Decode(&set)
	return time.Duration(set.Config.Settings.ElectionTimeout) * time.Millisecond, err
}

var _ Store = (*Mongo)(nil)

// Status is the store's mode.
func (m *Mongo) Status() Status { return m.mode.current() }

func (m *Mongo) announce(s Status) {
	switch s.Mode {
	case ModeMajority:
		m.opt.Log.Info("ledger: a majority acknowledges writes")
	case ModeRefusing:
		m.opt.Log.Error("ledger: no majority acknowledges writes; every call is refused")
	case ModeDegraded:
		m.opt.Log.Error("ledger: no majority acknowledges writes; the primary alone counts calls, and an election now can lose amounts")
	}
}

// Run watches the replica set until ctx ends.
func (m *Mongo) Run(ctx context.Context) {
	for {
		wait := m.opt.ProbeEvery
		if m.Status().Mode != ModeMajority {
			wait = min(wait, time.Second)
		}
		select {
		case <-ctx.Done():
			return
		case <-m.kick:
		case <-time.After(wait):
		}
		m.look(ctx)
	}
}

// look probes the replica set once: does a majority acknowledge a write, else
// does the primary, and which one is it.
func (m *Mongo) look(ctx context.Context) {
	touch := func(c *mongo.Collection) error {
		ctx, cancel := m.bound(ctx)
		defer cancel()
		// Without the upsert, a probe document lost in a rollback would leave a
		// write that changes nothing, which every primary acknowledges.
		_, err := c.UpdateOne(ctx, bson.M{"_id": "probe"}, bson.M{"$inc": bson.M{"n": int64(1)}}, options.UpdateOne().SetUpsert(true))
		return err
	}
	majority := touch(m.probe.majority)
	var alone error
	if majority != nil {
		m.mode.failed(time.Now())
		alone = touch(m.probe.primary)
	}
	// Asked last: it names the primary that is one after the writes.
	hctx, cancel := m.bound(ctx)
	defer cancel()
	var hello struct {
		Writable bool          `bson:"isWritablePrimary"`
		Time     time.Time     `bson:"localTime"`
		Election bson.ObjectID `bson:"electionId"`
		Me       string        `bson:"me"`
	}
	asked := time.Now()
	err := m.db.RunCommand(hctx, bson.D{{Key: "hello", Value: 1}},
		options.RunCmd().SetReadPreference(readpref.Primary())).Decode(&hello)
	now := time.Now()
	if err == nil && hello.Writable {
		m.clock.read(hello.Time, asked, now)
	}
	switch {
	case majority == nil:
		m.mode.majority(now)
	case alone == nil && err == nil && hello.Writable:
		if !m.opt.Strict {
			if err := m.checkWait(ctx); err != nil {
				m.opt.Log.Error("%v", err)
				m.mode.gone(now)
				return
			}
		}
		m.mode.alone(now, hello.Me+"/"+hello.Election.Hex())
	default:
		m.mode.gone(now)
	}
}

// bound gives one operation its time. The operation outlives its caller: a
// write abandoned half-way would only be one more unclear answer.
//
// A deadline makes the driver tell the server how long to wait for a majority,
// so no operation is left waiting there, and lets it resend within the
// deadline a write the server recognizes. Only primary reads without a read
// concern go through it: a majority read a primary cannot serve would be
// resent in a tight loop.
func (m *Mongo) bound(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), m.opt.AckWithin)
}

// patience is how many AckWithin a write that lets no call through waits for its
// turn. A cost that is not written is counted later at the most it could be.
const patience = 10

// slot waits for the turn of one operation, whose own time starts after it. A
// caller that must not be abandoned gives a context that does not end.
func (m *Mongo) slot(ctx context.Context, wait time.Duration) (release func(), err error) {
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case m.slots <- struct{}{}:
		if err := ctx.Err(); err != nil { // both came at once
			<-m.slots
			return nil, err
		}
		return func() { <-m.slots }, nil
	case <-t.C:
		return nil, ErrBusy
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// admit runs a write that lets a call through: it needs the acknowledgement of
// the current mode.
func (m *Mongo) admit(ctx context.Context, c collection, write func(context.Context, *mongo.Collection) error) error {
	release, err := m.slot(context.WithoutCancel(ctx), m.opt.AckWithin)
	if err != nil {
		return err
	}
	defer release()
	switch m.Status().Mode {
	case ModeMajority:
		return m.acknowledged(ctx, c.majority, write)
	case ModeDegraded:
		return m.alone(ctx, c.primary, write)
	default:
		return errNoMajority
	}
}

// lasting runs a write that must not be lost: only a majority can promise it.
func (m *Mongo) lasting(ctx context.Context, c collection, write func(context.Context, *mongo.Collection) error) error {
	release, err := m.slot(context.WithoutCancel(ctx), m.opt.AckWithin)
	if err != nil {
		return err
	}
	defer release()
	if m.Status().Mode != ModeMajority {
		return errNoMajority
	}
	return m.acknowledged(ctx, c.majority, write)
}

// count runs a write that lets no call through. While no majority answers, the
// primary alone acknowledges it: if it is lost, the hold it replaced is back,
// and counts more.
func (m *Mongo) count(ctx context.Context, c collection, write func(context.Context, *mongo.Collection) error) error {
	release, err := m.slot(context.WithoutCancel(ctx), patience*m.opt.AckWithin)
	if err != nil {
		return err
	}
	defer release()
	if m.Status().Mode == ModeMajority {
		return m.acknowledged(ctx, c.majority, write)
	}
	return m.alone(ctx, c.primary, write)
}

func (m *Mongo) acknowledged(ctx context.Context, c *mongo.Collection, write func(context.Context, *mongo.Collection) error) error {
	ctx, cancel := m.bound(ctx)
	defer cancel()
	err := write(ctx, c)
	if err != nil && !refusedByServer(err) {
		m.mode.failed(time.Now())
		m.probeNow()
	}
	return err
}

// alone runs a write on the primary's own acknowledgement. One it does not
// answer ends the trust in it: the next may reach another primary.
func (m *Mongo) alone(ctx context.Context, c *mongo.Collection, write func(context.Context, *mongo.Collection) error) error {
	ctx, cancel := m.bound(ctx)
	defer cancel()
	err := write(ctx, c)
	if err != nil && !refusedByServer(err) {
		m.mode.gone(time.Now())
		m.probeNow()
	}
	return err
}

func (m *Mongo) probeNow() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// refusedByServer reports a write the primary judged and refused, which says
// nothing of the majority.
func refusedByServer(err error) bool {
	var one mongo.WriteException
	var many mongo.BulkWriteException
	return errors.As(err, &one) && one.WriteConcernError == nil && len(one.WriteErrors) > 0 ||
		errors.As(err, &many) && many.WriteConcernError == nil && len(many.WriteErrors) > 0
}

func (m *Mongo) Clock() (time.Time, error) { return m.clock.now(time.Now()) }

func (m *Mongo) Insert(ctx context.Context, a Attempt) error {
	return m.admit(ctx, m.attempts, func(ctx context.Context, c *mongo.Collection) error {
		_, err := c.InsertOne(ctx, a)
		return err
	})
}

func (m *Mongo) Hold(ctx context.Context, h HolderID, a Attempt) (bool, error) {
	set := bson.M{"holds." + a.ID: a.hold()}
	inc := bson.M{}
	fits := bson.A{}
	for _, w := range a.Windows {
		at := "w." + w.Key
		inc[at+".h"] = a.Held
		if !w.End.IsZero() {
			set[at+".e"] = w.End
		}
		limit := "$limits." + string(w.Period)
		fits = append(fits, bson.M{"$or": bson.A{
			bson.M{"$eq": bson.A{bson.M{"$type": limit}, "missing"}},
			bson.M{"$lte": bson.A{
				bson.M{"$add": bson.A{orZero("$" + at + ".s"), orZero("$" + at + ".h"), a.Held}},
				bson.M{"$add": bson.A{limit, orZero("$" + at + ".t")}},
			}},
		}})
	}
	filter := bson.M{
		"_id":           h,
		"holds." + a.ID: bson.M{"$exists": false},
		"stops":         bson.M{"$in": bson.A{nil, bson.M{}}},
		"$and": bson.A{
			bson.M{"$or": bson.A{bson.M{"models": bson.M{"$exists": false}}, bson.M{"models": a.Model}}},
			bson.M{"$or": bson.A{bson.M{"cutoff": bson.M{"$exists": false}}, bson.M{"cutoff": bson.M{"$lt": a.firstEnd()}}}},
		},
	}
	// Nothing asks whether a quota was set since: every call writes the platform's
	// holder, and one more condition there costs a tenth of the calls a second.
	for _, t := range a.counts[h] {
		// A quota that is gone sorts below any number.
		fits = append(fits, bson.M{"$lt": bson.A{orZero("$n." + t.key + ".n"), "$quotas." + string(t.quota)}})
		inc["n."+t.key+".n"], set["n."+t.key+".e"] = int64(1), t.end
	}
	filter["$expr"] = bson.M{"$and": fits}
	var held bool
	err := m.admit(ctx, m.holders, func(ctx context.Context, c *mongo.Collection) error {
		r, err := c.UpdateOne(ctx, filter, bson.M{"$set": set, "$inc": inc})
		if err != nil {
			return err
		}
		held = r.MatchedCount == 1
		return nil
	})
	return held, err
}

func orZero(path string) bson.M { return bson.M{"$ifNull": bson.A{path, int64(0)}} }

func (m *Mongo) Move(ctx context.Context, id string, mv Move, from ...State) (bool, error) {
	set := bson.M{"state": mv.To, "due": mv.Due}
	run := m.admit
	if mv.To == Closed {
		set["amount"], set["estimated"] = mv.Amount, mv.Estimated
		if mv.Usage != nil {
			set["usage"] = mv.Usage
		}
		if mv.Status != 0 {
			set["status"] = mv.Status
		}
		run = m.count
	}
	var moved bool
	err := run(ctx, m.attempts, func(ctx context.Context, c *mongo.Collection) error {
		r, err := c.UpdateOne(ctx, bson.M{"_id": id, "state": bson.M{"$in": from}}, bson.M{"$set": set})
		if err != nil {
			return err
		}
		moved = r.MatchedCount == 1
		return nil
	})
	return moved, err
}

func (m *Mongo) Settle(ctx context.Context, h HolderID, id string, hold Hold, amount Micros) (bool, error) {
	inc := bson.M{}
	for _, k := range hold.Windows {
		inc["w."+k+".h"], inc["w."+k+".s"] = -hold.Amount, amount
	}
	var settled bool
	err := m.count(ctx, m.holders, func(ctx context.Context, c *mongo.Collection) error {
		r, err := c.UpdateOne(ctx,
			bson.M{"_id": h, "holds." + id: bson.M{"$exists": true}},
			bson.M{"$inc": inc, "$unset": bson.M{"holds." + id: ""}})
		if err != nil {
			return err
		}
		settled = r.MatchedCount == 1
		return nil
	})
	return settled, err
}

func (m *Mongo) Report(ctx context.Context, id string, amount Micros) (bool, error) {
	kept := false
	err := m.count(ctx, m.attempts, func(ctx context.Context, c *mongo.Collection) error {
		r, err := c.UpdateOne(ctx, bson.M{"_id": id, "state": Closed}, bson.M{"$set": bson.M{"reported": amount}})
		kept = err == nil && r.MatchedCount == 1
		return err
	})
	return kept, err
}

func (m *Mongo) Due(ctx context.Context, state State, now time.Time, limit int) ([]Attempt, error) {
	return find[Attempt](ctx, m, m.attempts, bson.M{"state": state, "due": bson.M{"$lte": now}},
		options.Find().SetSort(bson.D{{Key: "due", Value: 1}}).SetLimit(int64(limit)))
}

func (m *Mongo) Attempts(ctx context.Context, ids []string) (map[string]Attempt, error) {
	out := map[string]Attempt{}
	for chunk := range slices.Chunk(ids, 1000) {
		found, err := find[Attempt](ctx, m, m.attempts, bson.M{"_id": bson.M{"$in": chunk}})
		if err != nil {
			return nil, err
		}
		for _, a := range found {
			out[a.ID] = a
		}
	}
	return out, nil
}

func (m *Mongo) Holding(ctx context.Context, after HolderID, limit int) ([]Holder, error) {
	return find[Holder](ctx, m, m.holders, bson.M{"_id": bson.M{"$gt": after}, "holds": bson.M{"$gt": bson.M{}}},
		options.Find().SetProjection(bson.M{"holds": 1}).
			SetSort(bson.D{{Key: "_id", Value: 1}}).SetLimit(int64(limit)).SetHint(indexHolding))
}

func (m *Mongo) Remove(ctx context.Context, id string) error {
	return m.count(ctx, m.attempts, func(ctx context.Context, c *mongo.Collection) error {
		_, err := c.DeleteOne(ctx, bson.M{"_id": id, "state": Closed})
		return err
	})
}

func (m *Mongo) Prune(ctx context.Context, before, counts time.Time) (int, error) {
	n := 0
	var errs []error
	var after HolderID
	for ctx.Err() == nil {
		page, err := find[Holder](ctx, m, m.holders, bson.M{"_id": bson.M{"$gt": after}},
			options.Find().SetProjection(bson.M{"w": 1, "n": 1}).
				SetSort(bson.D{{Key: "_id", Value: 1}}).SetLimit(holderPage))
		if err != nil {
			return n, errors.Join(append(errs, err)...)
		}
		gone, err := m.prune(ctx, page, before, counts)
		n += gone
		errs = append(errs, err)
		if len(page) < holderPage {
			break
		}
		after = page[len(page)-1].ID
	}
	return n, errors.Join(append(errs, ctx.Err())...)
}

// prune writes a page at once. Each holder is judged again by its own write.
func (m *Mongo) prune(ctx context.Context, page []Holder, before, counts time.Time) (int, error) {
	var writes []mongo.WriteModel
	for _, h := range page {
		keys, cutoff := h.prunable(before)
		past := h.pastCounts(counts)
		if len(keys)+len(past) == 0 {
			continue
		}
		filter, unset := bson.M{"_id": h.ID}, bson.M{}
		for _, k := range keys {
			filter["w."+k+".h"] = bson.M{"$in": bson.A{nil, int64(0)}}
			unset["w."+k] = ""
		}
		for _, k := range past {
			unset["n."+k] = ""
		}
		update := bson.M{"$unset": unset}
		if len(keys) > 0 {
			update["$max"] = bson.M{"cutoff": cutoff}
		}
		writes = append(writes, mongo.NewUpdateOneModel().SetFilter(filter).SetUpdate(update))
	}
	if len(writes) == 0 {
		return 0, nil
	}
	n := 0
	err := m.count(ctx, m.holders, func(ctx context.Context, c *mongo.Collection) error {
		r, err := c.BulkWrite(ctx, writes, options.BulkWrite().SetOrdered(false))
		if r != nil {
			n = int(r.ModifiedCount)
		}
		return err
	})
	return n, err
}

func (m *Mongo) Holders(ctx context.Context, ids []HolderID) (map[HolderID]Holder, error) {
	// The holds of a busy holder are many, and only the sweep reads them.
	found, err := find[Holder](ctx, m, m.holders, bson.M{"_id": bson.M{"$in": ids}},
		options.Find().SetProjection(bson.M{"holds": 0}))
	if err != nil {
		return nil, err
	}
	out := map[HolderID]Holder{}
	for _, h := range found {
		out[h.ID] = h
	}
	return out, nil
}

func (m *Mongo) HoldersFrom(ctx context.Context, prefix string, after HolderID, limit int) ([]Holder, error) {
	if err := page(limit); err != nil {
		return nil, err
	}
	from := bson.M{"$gte": prefix, "$lt": prefix + "\U0010ffff"}
	if string(after) >= prefix {
		from = bson.M{"$gt": after, "$lt": prefix + "\U0010ffff"}
	}
	return find[Holder](ctx, m, m.holders, bson.M{"_id": from},
		options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetLimit(int64(limit)).SetProjection(bson.M{"holds": 0}))
}

func (m *Mongo) Configure(ctx context.Context, h HolderID, rev int64, s Settings) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if rev == 0 {
		return m.create(ctx, h, s)
	}
	set, unset := bson.M{}, bson.M{"stops." + string(StopUnset): ""}
	put := func(field string, value any, present bool) {
		if present {
			set[field] = value
		} else {
			unset[field] = ""
		}
	}
	put("limits", s.Limits, len(s.Limits) > 0)
	put("models", s.Models, len(s.Models) > 0)
	put("member_keys", true, s.MemberKeys)
	put("member_limits", s.MemberLimits, len(s.MemberLimits) > 0)
	put("quotas", s.Quotas, len(s.Quotas) > 0)
	put("member_quotas", s.MemberQuotas, len(s.MemberQuotas) > 0)
	return m.edit(ctx, "configure", h, rev, set, unset)
}

func (m *Mongo) create(ctx context.Context, h HolderID, s Settings) error {
	doc := bson.M{"_id": h, "rev": int64(1), "holds": bson.M{}}
	if len(s.Limits) > 0 {
		doc["limits"] = s.Limits
	}
	if len(s.Models) > 0 {
		doc["models"] = s.Models
	}
	if s.MemberKeys {
		doc["member_keys"] = true
	}
	if len(s.MemberLimits) > 0 {
		doc["member_limits"] = s.MemberLimits
	}
	if len(s.Quotas) > 0 {
		doc["quotas"] = s.Quotas
	}
	if len(s.MemberQuotas) > 0 {
		doc["member_quotas"] = s.MemberQuotas
	}
	exists := false
	err := m.decide(ctx, "create a holder", func(ctx context.Context, c *mongo.Collection) error {
		_, err := c.InsertOne(ctx, doc)
		if exists = err != nil && refusedByServer(err) && mongo.IsDuplicateKeyError(err); exists {
			return nil
		}
		return err
	})
	if err == nil && exists {
		return fmt.Errorf("%w: %s", ErrConflict, h)
	}
	return err
}

// edit changes the holder h if its revision is rev.
func (m *Mongo) edit(ctx context.Context, doing string, h HolderID, rev int64, set, unset bson.M) error {
	if err := existing(h, rev); err != nil {
		return err
	}
	update := bson.M{"$inc": bson.M{"rev": int64(1)}}
	if len(set) > 0 {
		update["$set"] = set
	}
	if len(unset) > 0 {
		update["$unset"] = unset
	}
	found := false
	err := m.decide(ctx, doing, func(ctx context.Context, c *mongo.Collection) error {
		r, err := c.UpdateOne(ctx, bson.M{"_id": h, "rev": rev}, update)
		found = err == nil && r.MatchedCount == 1
		return err
	})
	if err == nil && !found {
		return fmt.Errorf("%w: %s", ErrConflict, h)
	}
	return err
}

func (m *Mongo) Stop(ctx context.Context, h HolderID, s Stop, mark Mark) error {
	return m.stop(ctx, bson.M{"_id": h}, true, s, mark)
}

func (m *Mongo) StopAt(ctx context.Context, h HolderID, rev int64, s Stop, mark Mark) error {
	if rev == 0 {
		// The insertion of one that exists meets its id.
		return m.stop(ctx, bson.M{"_id": h, "rev": bson.M{"$exists": false}}, true, s, mark)
	}
	return m.stop(ctx, bson.M{"_id": h, "rev": rev}, false, s, mark)
}

// stop puts s on the holder that matches filter, or creates one.
func (m *Mongo) stop(ctx context.Context, filter bson.M, create bool, s Stop, mark Mark) error {
	if err := s.validate(); err != nil {
		return err
	}
	conflict := false
	write := func(ctx context.Context, c *mongo.Collection) error {
		r, err := c.UpdateOne(ctx, filter, bson.M{
			"$set":         bson.M{"stops." + string(s): mark},
			"$inc":         bson.M{"rev": int64(1)},
			"$setOnInsert": bson.M{"holds": bson.M{}, "stops." + string(StopUnset): mark},
		}, options.UpdateOne().SetUpsert(create))
		if err != nil && refusedByServer(err) && mongo.IsDuplicateKeyError(err) {
			conflict = true
			return nil
		}
		conflict = err == nil && r.MatchedCount+r.UpsertedCount == 0
		return err
	}
	var err error
	if s.closes() {
		if err = m.lasting(ctx, m.holders, write); err != nil {
			err = unavailable("close a holder", err)
		}
	} else {
		err = m.decide(ctx, "stop a holder", write)
	}
	if err == nil && conflict {
		return fmt.Errorf("%w: %s", ErrConflict, filter["_id"])
	}
	return err
}

func (m *Mongo) Lift(ctx context.Context, h HolderID, rev int64, s Stop) error {
	if err := s.validate(); err != nil {
		return err
	}
	return m.edit(ctx, "lift a stop", h, rev, nil, bson.M{"stops." + string(s): ""})
}

func (m *Mongo) Drop(ctx context.Context, h HolderID) (bool, error) {
	kept := false
	// What a purge reports as gone must not come back with an election. A
	// deletion that finds nothing waits for the majority as well, so a second try
	// does not pass for the first one's acknowledgement.
	err := m.lasting(ctx, m.holders, func(ctx context.Context, c *mongo.Collection) error {
		r, err := c.DeleteOne(ctx, bson.M{"_id": h, "holds": bson.M{}, "stops": bson.M{"$gt": bson.M{}}})
		if err != nil || r.DeletedCount == 1 {
			return err
		}
		n, err := c.CountDocuments(ctx, bson.M{"_id": h})
		kept = n > 0
		return err
	})
	if err != nil {
		return false, unavailable("drop a holder", err)
	}
	return !kept, nil
}

// decide runs a write of an administrator. It lets later calls through or stops
// them, so it must last as long as what admits a call.
func (m *Mongo) decide(ctx context.Context, doing string, write func(context.Context, *mongo.Collection) error) error {
	if err := m.admit(ctx, m.holders, write); err != nil {
		return unavailable(doing, err)
	}
	return nil
}

func (m *Mongo) TopUp(ctx context.Context, h HolderID, rev int64, w Window, amount Micros) error {
	if amount < 0 || amount > MaxLimit {
		return fmt.Errorf("ledger: top-up %d is outside 0..%d", amount, MaxLimit)
	}
	if err := w.validate(); err != nil {
		return err
	}
	set := bson.M{"w." + w.Key + ".t": amount}
	if !w.End.IsZero() {
		set["w."+w.Key+".e"] = w.End
	}
	return m.edit(ctx, "top up", h, rev, set, nil)
}

// find reads what matches filter, on the primary.
func find[T any](ctx context.Context, m *Mongo, c collection, filter bson.M, opt ...options.Lister[options.FindOptions]) ([]T, error) {
	release, err := m.slot(ctx, m.opt.AckWithin)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := m.bound(ctx)
	defer cancel()
	cur, err := c.primary.Find(ctx, filter, opt...)
	if err != nil {
		return nil, err
	}
	// Cursor.All closes the cursor without a deadline, and a primary that is
	// gone does not answer.
	defer func() {
		ctx, cancel := m.bound(ctx)
		defer cancel()
		_ = cur.Close(ctx)
	}()
	var out []T
	for cur.Next(ctx) {
		var v T
		if err := cur.Decode(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, cur.Err()
}
