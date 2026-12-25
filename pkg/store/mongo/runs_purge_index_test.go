package mongo

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// purgeRunFields are the fields of a finished run row of a tenant, as the
// explain below seeds them.
func purgeRunFields(id, tenant string, at time.Time) bson.D {
	return bson.D{{Key: "_id", Value: id}, {Key: "tenant_id", Value: tenant}, {Key: "workflow_name", Value: "wf"}, {Key: "status", Value: "finished"}, {Key: "created_at", Value: at}, {Key: "updated_at", Value: at}}
}

// TestListRunIDsForPurge_MongoReadsATenantOnceAndItsPendingDeletionsByIndex:
// in a tenant of 1000 live runs, 999 complete tombstones and one pending
// tombstone, beside another tenant's 3000 runs, the purge listing reads the
// pending tombstones through their partial index — documents examined about
// their number, never the tenant — and reads the tenant once (the scan that
// also carries the rare unfinished branches), not twice. It lists the live
// runs and the pending tombstone.
func TestListRunIDsForPurge_MongoReadsATenantOnceAndItsPendingDeletionsByIndex(t *testing.T) {
	s := watchersTestStore(t)
	const tenant, other = "purge-t1", "purge-t2"
	ctx := store.WithIdentity(context.Background(), tenant, "tester")
	now := time.Now().UTC().Truncate(time.Millisecond)
	var docs []any
	for i := range 1000 {
		docs = append(docs, purgeRunFields("live-"+itoa(i), tenant, now))
	}
	for i := range 999 {
		doc := purgeRunFields("gone-"+itoa(i), tenant, now)
		doc = append(doc, bson.E{Key: "deleted_at", Value: now}, bson.E{Key: valueCleanupPendingField, Value: false})
		doc[3].Value = "deleted"
		docs = append(docs, doc)
	}
	pending := purgeRunFields("pending-0", tenant, now)
	pending = append(pending, bson.E{Key: "deleted_at", Value: now}, bson.E{Key: valueCleanupPendingField, Value: true})
	pending[3].Value = "deleted"
	docs = append(docs, pending)
	for i := range 3000 {
		docs = append(docs, purgeRunFields("other-"+itoa(i), other, now))
	}
	if _, err := s.runs.InsertMany(ctx, docs); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// The profiler records every operation the listing makes on the runs
	// collection: the documents they examined, all queries and their
	// getMores together, are what a pass costs the server.
	var ids []string
	var err error
	examined := executedDocsExamined(t, s, func() { ids, err = s.ListRunIDsForPurge(ctx) })
	if err != nil {
		t.Fatalf("ListRunIDsForPurge: %v", err)
	}
	if len(ids) != 1001 || !slices.Contains(ids, "pending-0") || !slices.Contains(ids, "live-999") || slices.Contains(ids, "gone-0") || slices.Contains(ids, "other-0") {
		t.Fatalf("ListRunIDsForPurge listed %d id(s), want the 1000 live runs and pending-0 alone", len(ids))
	}
	if examined > 2001 {
		t.Errorf("ListRunIDsForPurge examined %d documents of the runs collection, want the tenant's 2000 once plus its pending tombstone", examined)
	}

	pendingPlan := explainPurgeFind(t, s, ctx, pendingDeletionsFilter(ctx), runFormatMetadataProjection())
	assertBoundedPlan(t, "pending deletions", pendingPlan, valueCleanupPendingIndex, 1)

	filter, projection := purgeScanQuery(ctx)
	scan := explainPurgeFind(t, s, ctx, filter, projection)
	if scan.collectionScan {
		t.Errorf("the tenant scan reads the collection:\n%s", scan.plan)
	}
	if scan.docsExamined > 2000 {
		t.Errorf("the tenant scan examined %d documents, want the tenant's 2000 read once", scan.docsExamined)
	}
	if total := scan.docsExamined + pendingPlan.docsExamined; total > 2001 {
		t.Errorf("the purge listing examined %d documents in all (scan %d, pending %d), want the tenant once plus its pending tombstone", total, scan.docsExamined, pendingPlan.docsExamined)
	}
}

// explainPurgeFind explains, with its execution, the unsorted find the purge
// listing sends (filter, projection) and reads the plan as explainRunsFind
// does.
func explainPurgeFind(t *testing.T, s *Store, ctx context.Context, filter, projection bson.M) planStats {
	t.Helper()
	find := bson.D{{Key: "find", Value: s.runs.Name()}, {Key: "filter", Value: filter}, {Key: "projection", Value: projection}}
	raw, err := s.db.RunCommand(ctx, bson.D{{Key: "explain", Value: find}, {Key: "verbosity", Value: "executionStats"}}).Raw()
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	winning, err := raw.LookupErr("queryPlanner", "winningPlan")
	if err != nil {
		t.Fatalf("explain reply carries no queryPlanner.winningPlan: %v\n%s", err, raw)
	}
	out := planStats{plan: winning.String()}
	for _, field := range []struct {
		name string
		dst  *int64
	}{{"totalKeysExamined", &out.keysExamined}, {"totalDocsExamined", &out.docsExamined}} {
		v, err := raw.LookupErr("executionStats", field.name)
		if err != nil {
			t.Fatalf("explain reply carries no executionStats.%s: %v", field.name, err)
		}
		n, ok := v.AsInt64OK()
		if !ok {
			t.Fatalf("executionStats.%s = %s, not a number", field.name, v)
		}
		*field.dst = n
	}
	for _, part := range strings.Split(out.plan, `"indexName": "`)[1:] {
		out.indexNames = append(out.indexNames, part[:strings.IndexByte(part, '"')])
	}
	out.collectionScan = strings.Contains(out.plan, `"COLLSCAN"`)
	return out
}
