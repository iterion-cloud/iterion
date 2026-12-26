package botsource

import (
	"context"
	"errors"
	"hash/crc32"
	"sort"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Publication is the request writer for one launch name. Raw store writes
// remain available to offline migrations. A publication cannot switch
// tenant, rename a bot or turn an update or a removal into an unpinned one.
type Publication struct {
	ctx          context.Context
	st           Store
	tenant, slug string
}

var ErrPublication = errors.New("bot source publication requires its original target and transaction")

func InPublication(ctx context.Context, st Store, tenant, slug string, fn func(Publication) error) error {
	if !credentialtx.InTransaction(ctx) || tenant == "" || slug == "" {
		return ErrPublication
	}
	ctx = store.WithTenant(ctx, tenant)
	if err := st.FencePublication(ctx, slug); err != nil {
		return err
	}
	return fn(Publication{ctx, st, tenant, slug})
}

func (p Publication) active() bool {
	return p.ctx != nil && credentialtx.InTransaction(p.ctx)
}

func (p Publication) Create(next BotSource) (BotSource, error) {
	if !p.active() || next.TenantID != p.tenant || next.Slug != p.slug || next.Version != 0 {
		return BotSource{}, ErrPublication
	}
	return p.st.Create(p.ctx, next)
}

func (p Publication) check(row BotSource) error {
	if !p.active() || row.TenantID != p.tenant || row.Slug != p.slug || row.ID == "" || row.Version <= 0 {
		return ErrPublication
	}
	current, err := p.st.Get(p.ctx, row.ID)
	if err != nil {
		return err
	}
	if current.Slug != p.slug || current.TenantID != p.tenant || current.Version != row.Version {
		return ErrVersionConflict
	}
	return nil
}

func (p Publication) Update(next BotSource) (BotSource, error) {
	if err := p.check(next); err != nil {
		return BotSource{}, err
	}
	return p.st.Update(p.ctx, next)
}

func (p Publication) Delete(row BotSource) error {
	if err := p.check(row); err != nil {
		return err
	}
	return p.st.Delete(p.ctx, row.ID, row.Version)
}

// SharedMemory already serializes every tier through one lock.
func (*MemoryStore) FencePublication(ctx context.Context, _ string) error {
	if !credentialtx.InTransaction(ctx) || mongo.SessionFromContext(ctx) != nil {
		return ErrPublication
	}
	return nil
}

// A team deletion can expose a platform override inserted after its read.
// The absence of that row cannot take a Mongo write conflict. Serialize
// publications across tiers on a shared counter instead. The bounded set
// of buckets holds only counters. Collisions cause contention, never a
// change in authority or resolution.
func (s *MongoStore) FencePublication(ctx context.Context, slug string) error {
	if !credentialtx.InTransaction(ctx) || mongo.SessionFromContext(ctx) == nil {
		return ErrPublication
	}
	bucket := crc32.ChecksumIEEE([]byte(bundle.NormalizeBotName(slug))) & 0xffff
	_, err := s.coll.Database().Collection("bot_source_publication_fences").UpdateOne(ctx,
		bson.M{"_id": int64(bucket)}, bson.M{"$inc": bson.M{"touch": int64(1)}}, options.UpdateOne().SetUpsert(true))
	if mongo.IsDuplicateKeyError(err) {
		return credentialtx.ErrConflict
	}
	return err
}

func (*MemoryStore) RunLocal(ctx context.Context, fn func(context.Context) error) error {
	return credentialtx.SharedMemory().Run(ctx, fn)
}

func (s *MongoStore) RunLocal(ctx context.Context, fn func(context.Context) error) error {
	return credentialtx.NewMongo(s.coll.Database()).Run(ctx, fn)
}

func (m *MemoryStore) LaunchSpellings(ctx context.Context, slug string) ([]BotSource, error) {
	tenant, ok := store.TenantFromContext(ctx)
	if !ok || tenant == "" {
		return nil, ErrTenantMissing
	}
	if err := ValidSlug(slug); err != nil {
		return nil, err
	}
	m, unlock, err := m.view(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	norm := bundle.NormalizeBotName(slug)
	var rows []BotSource
	for _, row := range m.byID {
		if row.TenantID == tenant && bundle.NormalizeBotName(row.Slug) == norm {
			rows = append(rows, detached(row))
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].CreatedAt.Before(rows[j].CreatedAt) })
	return rows, nil
}

func (s *MongoStore) LaunchSpellings(ctx context.Context, slug string) ([]BotSource, error) {
	if err := ValidSlug(slug); err != nil {
		return nil, err
	}
	// ValidSlug permits only lowercase ASCII letters, digits and two
	// interchangeable separators. Filter at the store to avoid loading
	// every unrelated bundle inside the standing transaction.
	norm := bundle.NormalizeBotName(slug)
	pattern := "^" + strings.ReplaceAll(norm, "-", "[-_]") + "$"
	filter, err := withTenantFilter(ctx, bson.M{"slug": bson.M{"$regex": pattern}})
	if err != nil {
		return nil, err
	}
	cur, err := s.coll.Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer func() { _ = cur.Close(ctx) }()
	var rows []BotSource
	if err := cur.All(ctx, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}
