package dslv8

import (
	"context"
	"fmt"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// runsCollection is the run store's collection of run documents, the name
// pkg/store/mongo writes.
const runsCollection = "runs"

// strandsKind opens the census line naming the runs a rewrite strands.
const strandsKind = "strands"

// botKey names a stored bot as a run of it records it: the tenant of the
// row it launched from (store.Run.BotSourceTenant) and the row's slug
// (store.Run.BotID).
type botKey struct {
	tenant, slug string
}

// strandedRun is a run a rewrite of its bot strands: its status admits a
// resume, under the workflow hash of the source as it stands, and a resume
// compares that hash with the rewritten source's.
type strandedRun struct {
	id     string
	status store.RunStatus
}

// strandingStatuses are the statuses a run is resumed from, the store's
// own predicate (store.RunStatus.IsResumable) over its status vocabulary:
// the engine checks the workflow hash on every resume, whatever the status
// it resumes from.
var strandingStatuses = func() []store.RunStatus {
	var out []store.RunStatus
	for _, st := range store.AllRunStatuses {
		if st.IsResumable() {
			out = append(out, st)
		}
	}
	return out
}()

// strandingStatusList is strandingStatuses as a report says them.
func strandingStatusList() string {
	names := make([]string, len(strandingStatuses))
	for i, st := range strandingStatuses {
		names[i] = string(st)
	}
	return strings.Join(names, ", ")
}

// runDoc is what the census reads of one run document.
type runDoc struct {
	ID     string `bson:"_id"`
	Status string `bson:"status"`
	BotID  string `bson:"bot_id"`
	Tenant string `bson:"bot_source_tenant"`
}

// strandedRuns reads, through the census's read-only handle, the live runs
// of a stored bot whose status admits a resume and that carry a workflow
// hash (a run without one resumes on any source), by the bot they launched
// from, each bot's in id order. A database without a runs collection reads
// as no run.
func (s *Step) strandedRuns(ctx context.Context, src migrate.Source) (map[botKey][]strandedRun, error) {
	if s.runs != nil {
		return s.runs(ctx, src)
	}
	statuses := make(bson.A, len(strandingStatuses))
	for i, st := range strandingStatuses {
		statuses[i] = string(st)
	}
	nonBlank := bson.D{{Key: "$exists", Value: true}, {Key: "$nin", Value: bson.A{nil, ""}}}
	filter := bson.D{
		{Key: "deleted_at", Value: bson.D{{Key: "$exists", Value: false}}},
		{Key: "status", Value: bson.D{{Key: "$in", Value: statuses}}},
		{Key: "bot_source_tenant", Value: nonBlank},
		{Key: "bot_id", Value: nonBlank},
		{Key: "workflow_hash", Value: nonBlank},
	}
	opts := options.Find().
		SetProjection(bson.D{{Key: "_id", Value: 1}, {Key: "status", Value: 1}, {Key: "bot_id", Value: 1}, {Key: "bot_source_tenant", Value: 1}}).
		SetSort(bson.D{{Key: "_id", Value: 1}})
	cur, err := src.Mongo.Collection(runsCollection).Find(ctx, filter, opts)
	if err != nil {
		return nil, fmt.Errorf("dslv8: read the runs a rewrite strands: %w", err)
	}
	defer func() { _ = cur.Close(ctx) }()
	out := map[botKey][]strandedRun{}
	for cur.Next(ctx) {
		var d runDoc
		if err := cur.Decode(&d); err != nil {
			return nil, fmt.Errorf("dslv8: read the runs a rewrite strands: decode: %w", err)
		}
		k := botKey{tenant: d.Tenant, slug: d.BotID}
		out[k] = append(out[k], strandedRun{id: d.ID, status: store.RunStatus(d.Status)})
	}
	if err := cur.Err(); err != nil {
		return nil, fmt.Errorf("dslv8: read the runs a rewrite strands: %w", err)
	}
	return out, nil
}
