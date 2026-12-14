package botsource

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Finder is the one read a scan of the store's collections takes: a
// *mongo.Collection, or the read-only handle a migration census holds
// (migrate.ReadCollection), which refuses every write.
type Finder interface {
	Find(ctx context.Context, filter any, opts ...options.Lister[options.FindOptions]) (*mongo.Cursor, error)
}

// ScanRows reads every live row the CollectionName collection rows holds,
// across every tenant — the platform's included — sorted by id. It is the
// read of a data migration of the stored sources (`iterion migrate
// epoch`); a request reads one tenant's rows through the Store.
func ScanRows(ctx context.Context, rows Finder) ([]BotSource, error) {
	cur, err := rows.Find(ctx, bson.D{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return nil, fmt.Errorf("botsource: scan rows: %w", err)
	}
	var out []BotSource
	if err := cur.All(ctx, &out); err != nil {
		return nil, fmt.Errorf("botsource: scan rows: decode: %w", err)
	}
	return out, nil
}

// EachVersion visits every snapshot the VersionsCollectionName collection
// versions retains, across every tenant, with the snapshot's row id in ID
// (a deleted row's snapshots included: history outlives the row), in the
// collection's order. It decodes one snapshot at a time and holds none
// once visit returns, so a scan holds the cursor's batch and the snapshot
// it visits, never the history whole. A snapshot whose _id is not
// "<row id>:<version>" for its own version is no snapshot this store
// wrote, and fails the scan; so does an error visit returns.
func EachVersion(ctx context.Context, versions Finder, visit func(BotSource) error) error {
	cur, err := versions.Find(ctx, bson.D{})
	if err != nil {
		return fmt.Errorf("botsource: scan versions: %w", err)
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		var snap BotSource
		if err := cur.Decode(&snap); err != nil {
			return fmt.Errorf("botsource: scan versions: decode: %w", err)
		}
		rowID, ok := strings.CutSuffix(snap.ID, ":"+strconv.Itoa(snap.Version))
		if !ok || rowID == "" || snap.Version <= 0 {
			return fmt.Errorf("botsource: scan versions: snapshot %q is not <row id>:<version> for version %d", snap.ID, snap.Version)
		}
		snap.ID = rowID
		if err := visit(snap); err != nil {
			return err
		}
	}
	if err := cur.Err(); err != nil {
		return fmt.Errorf("botsource: scan versions: %w", err)
	}
	return nil
}
