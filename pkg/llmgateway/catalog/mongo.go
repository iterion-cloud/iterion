package catalog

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

	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

const (
	colProviders   = "gateway_providers"
	colModels      = "gateway_models"
	colKeys        = "gateway_keys"
	colSuspensions = "gateway_suspensions"
	// The rate is one record, apart from the ledger's settings: the gateway's user
	// writes those.
	colRate           = "gateway_rate"
	rateID            = "rate"
	colCertifications = "gateway_certifications"

	indexSecrets  = "digests_sum"
	indexRequests = "team_request"
	duplicateKey  = 11000 // the server's code for a unique index that refuses
)

// MongoOptions tune the store.
type MongoOptions struct {
	// AckWithin bounds one read or write, its majority included: 3 s when zero.
	AckWithin time.Duration
	// AllowPrivateHTTP lets PutProvider take http to a private address, or to a
	// name only a private network serves, such as a cluster's. The provider's
	// key then crosses that network in the clear.
	AllowPrivateHTTP bool
}

// Mongo is the Store of a deployment. It reads the primary without a read
// concern, so it answers while no majority does. The administration's writes
// need a majority: an error leaves the entry unknown, and is put again.
type Mongo struct {
	providers, models, keys, suspensions, rate, certifications *mongo.Collection
	// suspensionsAlone takes the primary's own acknowledgement.
	suspensionsAlone *mongo.Collection
	opt              MongoOptions
}

var _ Store = (*Mongo)(nil)

// NewMongo opens the catalog in db and creates the index that keeps two keys
// from having the same secret.
func NewMongo(ctx context.Context, db *mongo.Database, opt MongoOptions) (*Mongo, error) {
	if opt.AckWithin < 0 {
		return nil, fmt.Errorf("catalog: AckWithin %s is negative", opt.AckWithin)
	}
	if opt.AckWithin == 0 {
		opt.AckWithin = 3 * time.Second
	}
	with := func(c *mongo.Collection, wc *writeconcern.WriteConcern) *mongo.Collection {
		return c.Clone(options.Collection().
			SetWriteConcern(wc).SetReadConcern(readconcern.Local()).SetReadPreference(readpref.Primary()))
	}
	journal := true
	alone := &writeconcern.WriteConcern{W: 1, Journal: &journal}
	m := &Mongo{
		providers:        with(db.Collection(colProviders), writeconcern.Majority()),
		models:           with(db.Collection(colModels), writeconcern.Majority()),
		keys:             with(db.Collection(colKeys), writeconcern.Majority()),
		suspensions:      with(db.Collection(colSuspensions), writeconcern.Majority()),
		rate:             with(db.Collection(colRate), writeconcern.Majority()),
		certifications:   with(db.Collection(colCertifications), writeconcern.Majority()),
		suspensionsAlone: with(db.Collection(colSuspensions), alone),
		opt:              opt,
	}
	return m, nil
}

// Prepare creates the indexes of the keys. PutKey and KeyByDigest rely on one of
// them: no two keys share a secret, and no request creates two. The administration calls it before its first PutKey. The gateway
// never does: its user may read the keys, not write them.
func (m *Mongo) Prepare(ctx context.Context) error {
	ctx, cancel := m.bound(ctx)
	defer cancel()
	if _, err := m.keys.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "digests.sum", Value: 1}}, Options: options.Index().SetName(indexSecrets).SetUnique(true)},
		{Keys: bson.D{{Key: "team", Value: 1}, {Key: "request", Value: 1}}, Options: options.Index().SetName(indexRequests).SetUnique(true).
			SetPartialFilterExpression(bson.M{"request": bson.M{"$exists": true}})},
		{Keys: bson.D{{Key: "team", Value: 1}, {Key: "_id", Value: 1}}, Options: options.Index().SetName("team_id")},
		{Keys: bson.D{{Key: "org", Value: 1}, {Key: "_id", Value: 1}}, Options: options.Index().SetName("org_id")},
	}); err != nil {
		return fmt.Errorf("catalog: ensure index: %w", err)
	}
	return nil
}

// bound gives one operation its time, whatever becomes of the caller: a write
// abandoned half-way would be one more unclear answer. The deadline also makes
// the server stop waiting for a majority. The driver resends within it, which
// is safe for these reads because they ask for no majority.
func (m *Mongo) bound(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), m.opt.AckWithin)
}

func findOne[T any](ctx context.Context, m *Mongo, c *mongo.Collection, filter bson.M) (T, error) {
	ctx, cancel := m.bound(ctx)
	defer cancel()
	var v T
	err := c.FindOne(ctx, filter).Decode(&v)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return v, ErrNotFound
	}
	if err != nil {
		return v, fmt.Errorf("catalog: read %s: %w", c.Name(), err)
	}
	return v, nil
}

func (m *Mongo) KeyByDigest(ctx context.Context, sum string) (Key, error) {
	return findOne[Key](ctx, m, m.keys, bson.M{"digests.sum": sum})
}

func (m *Mongo) Model(ctx context.Context, name string) (Model, error) {
	return findOne[Model](ctx, m, m.models, bson.M{"_id": name})
}

func (m *Mongo) Provider(ctx context.Context, id string) (Provider, error) {
	return findOne[Provider](ctx, m, m.providers, bson.M{"_id": id})
}

func (m *Mongo) Suspended(ctx context.Context, digest string) (bool, error) {
	_, err := findOne[Suspension](ctx, m, m.suspensions, bson.M{"_id": digest})
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (m *Mongo) Models(ctx context.Context) ([]Model, error) {
	return findAll[Model](ctx, m, m.models, bson.M{}, 0)
}

func (m *Mongo) Providers(ctx context.Context) ([]Provider, error) {
	return findAll[Provider](ctx, m, m.providers, bson.M{}, 0)
}

func (m *Mongo) Suspensions(ctx context.Context) ([]Suspension, error) {
	return findAll[Suspension](ctx, m, m.suspensions, bson.M{}, 0)
}

func (m *Mongo) Key(ctx context.Context, id string) (Key, error) {
	return findOne[Key](ctx, m, m.keys, bson.M{"_id": id})
}

func (m *Mongo) KeyByRequest(ctx context.Context, team, request string) (Key, error) {
	if request == "" {
		return Key{}, ErrNotFound
	}
	return findOne[Key](ctx, m, m.keys, bson.M{"team": team, "request": request})
}

func (m *Mongo) Keys(ctx context.Context, o Owner, after string, limit int) ([]Key, error) {
	filter := bson.M{"_id": bson.M{"$gt": after}}
	for field, id := range map[string]string{"org": o.Org, "team": o.Team, "member": o.Member, "bot": o.Bot} {
		if id != "" {
			filter[field] = id
		}
	}
	return findAll[Key](ctx, m, m.keys, filter, limit)
}

func (m *Mongo) KeysByID(ctx context.Context, ids []string) (map[string]Key, error) {
	out := map[string]Key{}
	for chunk := range slices.Chunk(ids, 1000) {
		found, err := findAll[Key](ctx, m, m.keys, bson.M{"_id": bson.M{"$in": chunk}}, 0)
		if err != nil {
			return nil, err
		}
		for _, k := range found {
			out[k.ID] = k
		}
	}
	return out, nil
}

// findAll returns what matches filter by id, limit at most, or all for zero.
func findAll[T any](ctx context.Context, m *Mongo, c *mongo.Collection, filter bson.M, limit int) ([]T, error) {
	fail := func(err error) ([]T, error) { return nil, fmt.Errorf("catalog: read %s: %w", c.Name(), err) }
	fctx, cancel := m.bound(ctx)
	defer cancel()
	cur, err := c.Find(fctx, filter, options.Find().SetSort(bson.M{"_id": 1}).SetLimit(int64(limit)))
	if err != nil {
		return fail(err)
	}
	// Cursor.All closes the cursor without a deadline, and a primary that is
	// gone does not answer.
	defer func() {
		ctx, cancel := m.bound(ctx)
		defer cancel()
		_ = cur.Close(ctx)
	}()
	var out []T
	for cur.Next(fctx) {
		var v T
		if err := cur.Decode(&v); err != nil {
			return fail(err)
		}
		out = append(out, v)
	}
	if err := cur.Err(); err != nil {
		return fail(err)
	}
	return out, nil
}

// Suspend asks for a majority, then for the primary alone: a target that used
// more than was held must stop now, majority or not. The caller repeats it
// until a majority has it.
func (m *Mongo) Suspend(ctx context.Context, s Suspension) error {
	if err := checkShape("suspension id", s.ID, digestShape); err != nil {
		return err
	}
	// The first one stays. The count makes each repetition a write of its own,
	// whose acknowledgement covers the entry: a write that changes nothing would
	// say nothing of it.
	write := func(c *mongo.Collection) error {
		ctx, cancel := m.bound(ctx)
		defer cancel()
		_, err := c.UpdateOne(ctx, bson.M{"_id": s.ID}, bson.M{
			"$setOnInsert": bson.M{"model": s.Model, "attempt": s.Attempt, "at": s.At},
			"$inc":         bson.M{"writes": int64(1)},
		}, options.UpdateOne().SetUpsert(true))
		return err
	}
	majority := write(m.suspensions)
	if majority == nil {
		return nil
	}
	if alone := write(m.suspensionsAlone); alone != nil {
		return fmt.Errorf("catalog: suspend: %w", errors.Join(majority, alone))
	}
	return ErrAlone
}

// put replaces the entry id if its revision is rev; zero creates it.
func (m *Mongo) put(ctx context.Context, c *mongo.Collection, id string, rev int64, v any) error {
	ctx, cancel := m.bound(ctx)
	defer cancel()
	found := true
	var err error
	if rev == 0 {
		_, err = c.InsertOne(ctx, v)
	} else {
		var r *mongo.UpdateResult
		if r, err = c.ReplaceOne(ctx, bson.M{"_id": id, "rev": rev, "revoked": bson.M{"$exists": false}}, v); err == nil {
			found = r.MatchedCount == 1
		}
	}
	var refused mongo.ServerError
	switch {
	case errors.As(err, &refused) && refused.HasErrorCodeWithMessage(duplicateKey, indexSecrets):
		return ErrSecretTaken
	case errors.As(err, &refused) && refused.HasErrorCodeWithMessage(duplicateKey, indexRequests):
		return ErrRepeated
	case errors.As(err, &refused) && refused.HasErrorCode(duplicateKey), err == nil && !found:
		return fmt.Errorf("%w: %s", ErrConflict, id)
	case err != nil:
		return fmt.Errorf("catalog: write %s %s: %w", c.Name(), id, err)
	}
	return nil
}

func (m *Mongo) PutProvider(ctx context.Context, p Provider) error {
	if err := p.validate(m.opt.AllowPrivateHTTP); err != nil {
		return invalidError{err}
	}
	rev := p.Rev
	p.Rev++
	return m.put(ctx, m.providers, p.ID, rev, p)
}

func (m *Mongo) PutModel(ctx context.Context, v Model) error {
	if err := v.Validate(); err != nil {
		return invalidError{err}
	}
	rev := v.Rev
	v.Rev++
	return m.put(ctx, m.models, v.Name, rev, v)
}

func (m *Mongo) PutKey(ctx context.Context, k Key) error {
	if err := k.Validate(); err != nil {
		return invalidError{err}
	}
	rev := k.Rev
	k.Rev++
	err := m.put(ctx, m.keys, k.ID, rev, k)
	if errors.Is(err, ErrConflict) {
		// Which of the two it is only matters to whoever reads the answer: the
		// write was refused.
		if now, rerr := m.Key(ctx, k.ID); rerr == nil && now.Revoked != nil {
			return ErrRevoked
		}
	}
	return err
}

func (m *Mongo) StopKey(ctx context.Context, id string, mark ledger.Mark, forGood bool) error {
	field := "disabled"
	if forGood {
		field = "revoked"
	}
	wctx, cancel := m.bound(ctx)
	defer cancel()
	r, err := m.keys.UpdateOne(wctx, bson.M{"_id": id}, bson.M{"$set": bson.M{field: mark}, "$inc": bson.M{"rev": int64(1)}})
	if err != nil {
		return fmt.Errorf("catalog: write %s %s: %w", colKeys, id, err)
	}
	if r.MatchedCount == 0 {
		return ErrNotFound
	}
	return nil
}

func (m *Mongo) DropKeys(ctx context.Context, org string) error {
	if err := checkShape("key org", org, idShape); err != nil {
		return err
	}
	ctx, cancel := m.bound(ctx)
	defer cancel()
	if _, err := m.keys.DeleteMany(ctx, bson.M{"org": org}); err != nil {
		return fmt.Errorf("catalog: write %s: %w", colKeys, err)
	}
	return nil
}

func (m *Mongo) Unsuspend(ctx context.Context, s Suspension) error {
	ctx, cancel := m.bound(ctx)
	defer cancel()
	r, err := m.suspensions.DeleteOne(ctx, bson.M{"_id": s.ID, "attempt": s.Attempt, "writes": s.Writes})
	if err != nil {
		return fmt.Errorf("catalog: write %s: %w", colSuspensions, err)
	}
	if r.DeletedCount == 0 {
		return fmt.Errorf("%w: the suspension of %s", ErrConflict, s.ID)
	}
	return nil
}

func (m *Mongo) Rate(ctx context.Context) (Rate, error) {
	r, err := findOne[Rate](ctx, m, m.rate, bson.M{"_id": rateID})
	if errors.Is(err, ErrNotFound) {
		return Rate{}, nil
	}
	return r, err
}

func (m *Mongo) PutRate(ctx context.Context, r Rate) error {
	if err := r.Validate(); err != nil {
		return invalidError{err}
	}
	rev := r.Rev
	r.Rev++
	return m.put(ctx, m.rate, rateID, rev, struct {
		ID   string `bson:"_id"`
		Rate `bson:",inline"`
	}{rateID, r})
}

func (m *Mongo) Certifications(ctx context.Context) ([]Certification, error) {
	return findAll[Certification](ctx, m, m.certifications, bson.M{}, 0)
}

func (m *Mongo) Certification(ctx context.Context, model string) (Certification, error) {
	return findOne[Certification](ctx, m, m.certifications, bson.M{"_id": model})
}

func (m *Mongo) PutCertification(ctx context.Context, c Certification) error {
	if err := c.Validate(); err != nil {
		return invalidError{err}
	}
	rev := c.Rev
	c.Rev++
	return m.put(ctx, m.certifications, c.Model, rev, c)
}
