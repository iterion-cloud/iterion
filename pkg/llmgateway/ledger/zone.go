package ledger

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const colSettings = "gateway_settings"

// ErrZone means the database already cuts its days in another time zone.
var ErrZone = errors.New("ledger: the budgets of this database are counted in another time zone")

// KeepZone makes zone the one this database cuts its days, weeks and months in,
// the first time, and refuses any other later: a process in another zone would
// open a second window beside the one that holds what was spent. Every process
// that opens the ledger calls it before New.
func (m *Mongo) KeepZone(ctx context.Context, zone *time.Location) error {
	settings := acknowledgements(m.db.Collection(colSettings))
	id := bson.M{"_id": "ledger"}
	var kept struct {
		Zone string `bson:"zone"`
		// Lasting is written after a majority had the zone: whoever reads it knows
		// that no election takes the zone back, and needs no majority to start.
		Lasting bool `bson:"lasting"`
	}
	read := func() error {
		ctx, cancel := m.bound(ctx)
		defer cancel()
		return settings.primary.FindOne(ctx, id).Decode(&kept)
	}
	write := func(c *mongo.Collection, update bson.M) error {
		ctx, cancel := m.bound(ctx)
		defer cancel()
		_, err := c.UpdateOne(ctx, id, update, options.UpdateOne().SetUpsert(true))
		return err
	}
	if err := read(); err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return unavailable("read the time zone", err)
	}
	if !kept.Lasting {
		// The count makes it a write even when another process put the zone: its
		// acknowledgement is then that zone's too.
		put := bson.M{"$setOnInsert": bson.M{"zone": zone.String()}, "$inc": bson.M{"n": int64(1)}}
		err := write(settings.majority, put)
		if mongo.IsDuplicateKeyError(err) { // two processes created it at once
			err = write(settings.majority, put)
		}
		if err == nil {
			err = write(settings.primary, bson.M{"$set": bson.M{"lasting": true}})
		}
		if err == nil {
			err = read()
		}
		if err != nil {
			return unavailable("keep the time zone", err)
		}
	}
	if kept.Zone != zone.String() {
		return fmt.Errorf("%w: %s, not %s", ErrZone, kept.Zone, zone)
	}
	return nil
}
