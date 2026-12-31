package main

import (
	"context"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"time"
)

// hello names arbiters, never hidden delayed voters. Log the count only,
// never topology addresses. Neither case blocks the process at startup.
func warnArbiters(ctx context.Context, db *mongo.Database, warn func(string, ...any)) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var hello struct {
		Arbiters []string `bson:"arbiters"`
	}
	if err := db.RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&hello); err != nil {
		warn("server: MongoDB arbiter count unavailable; check replica set durability for access removals")
		return
	}
	warnArbiterCount(len(hello.Arbiters), warn)
}
func warnArbiterCount(n int, warn func(string, ...any)) {
	if n > 0 {
		warn("server: MongoDB replica set has %d arbiter(s), access removals applied without majority acknowledgement can roll back on failover. Monitor iterion_access_removals_not_durable_total and replay logged removals.", n)
	}
}
