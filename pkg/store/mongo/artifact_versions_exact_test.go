//go:build iterion_exact

package mongo

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// The protocol-1 rows of ListArtifactVersions, a Mongo query path of ADR-181
// P10 that only the iterion_exact build stores: a version is dated from its
// birth's data namespace in run_data_v1_events, never from the events
// collection nor from another birth of the same run ID and tenant. The
// protocol-0 row and the shared helpers live in artifact_versions_test.go.

// birthArtifactBlob keeps one artifact space per incarnation scope, keyed by
// its blob prefix, so the artifacts of two births of one run ID stay apart as
// their S3 keys do.
type birthArtifactBlob struct {
	*valueFormatTestBlob
	mu     sync.Mutex
	scopes map[string]*inMemoryBlob
}

func (b *birthArtifactBlob) ArtifactsForScope(scope store.IncarnationDataScope) (blob.ArtifactObjects, error) {
	prefix, err := scope.BlobPrefix()
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	space, ok := b.scopes[prefix]
	if !ok {
		space = newInMemoryBlob()
		b.scopes[prefix] = space
	}
	return scopeArtifactFixture{space}, nil
}

func (b *birthArtifactBlob) RunObjectsForScope(store.IncarnationDataScope) (blob.RunObjects, error) {
	return newInMemoryBlob(), nil
}

// protocolOneMongo is a Mongo store on a private database whose blob keeps
// each birth's artifacts apart (birthArtifactBlob).
func protocolOneMongo(t *testing.T) (*Store, context.Context) {
	t.Helper()
	storetest.RequireIncarnation(t)
	s, ctx := valueFormatMongo(t, true)
	s.blob = &birthArtifactBlob{valueFormatTestBlob: &valueFormatTestBlob{newInMemoryBlob(), newInMemoryBlob()}, scopes: map[string]*inMemoryBlob{}}
	return s, ctx
}

// artifactWrittenRows copies the artifact_written rows n's events collection
// holds under its data namespace.
func artifactWrittenRows(t *testing.T, ctx context.Context, n streamDataNamespace) []any {
	t.Helper()
	cur, err := n.events.Find(ctx, bson.M{"data_namespace": n.namespace, "type": store.EventArtifactWritten})
	if err != nil {
		t.Fatal(err)
	}
	defer cur.Close(ctx)
	var rows []any
	for cur.Next(ctx) {
		rows = append(rows, slices.Clone(cur.Current))
	}
	if err = cur.Err(); err != nil {
		t.Fatal(err)
	}
	return rows
}

// TestArtifactVersionsDateProtocolOneFromItsBirthNamespace: a protocol-1
// run's artifact_written events live in run_data_v1_events under its birth's
// data namespace, none in the events collection. ListArtifactVersions dates
// each of its two versions with the timestamp of its own event, never a zero
// time.
func TestArtifactVersionsDateProtocolOneFromItsBirthNamespace(t *testing.T) {
	for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
		t.Run(fmt.Sprintf("f%d", f), func(t *testing.T) {
			s, ctx := protocolOneMongo(t)
			r, bound := streamSelectionTestCreate(t, s, ctx, f, store.IncarnationRunData)
			writeArtifactVersions(t, s, bound, r.ID, "n", 1, 2)
			namespace := fmt.Sprintf("run-data-v1/f%d/%s/%s/", f, r.ID, r.BirthID)
			if n, err := s.db.Collection(colIncarnationEvents).CountDocuments(ctx, bson.M{"run_id": r.ID, "tenant_id": "format-tenant", "data_namespace": namespace, "type": store.EventArtifactWritten}); err != nil || n != 2 {
				t.Fatalf("run_data_v1_events holds %d artifact_written rows of the birth, err %v, want 2", n, err)
			}
			if n, err := s.events.CountDocuments(ctx, bson.M{"run_id": r.ID}); err != nil || n != 0 {
				t.Fatalf("the events collection holds %d rows of a protocol-1 run, err %v, want 0", n, err)
			}
			want := artifactWrittenAt(t, s, bound, r.ID, "n")
			if len(want) != 2 {
				t.Fatalf("LoadEvents served artifact_written times %v, want versions 1 and 2", want)
			}
			got, err := s.ListArtifactVersions(bound, r.ID, "n")
			if err != nil {
				t.Fatalf("ListArtifactVersions: %v", err)
			}
			if err := checkArtifactTimes(got, want, 1, 2); err != nil {
				t.Errorf("ListArtifactVersions of the protocol-1 run: %v", err)
			}
		})
	}
}

// TestArtifactVersionsReturnTheirReadErrorProtocolOne: an Exact-format
// artifact_written event in a protocol-1 birth's data namespace that does not
// decode fails the read of the version times, and ListArtifactVersions
// returns that error.
func TestArtifactVersionsReturnTheirReadErrorProtocolOne(t *testing.T) {
	s, ctx := protocolOneMongo(t)
	r, bound := streamSelectionTestCreate(t, s, ctx, store.ExactValueFormat, store.IncarnationRunData)
	writeArtifactVersions(t, s, bound, r.ID, "n", 1)
	requireArtifactVersionsReadError(t, s, bound, r)
}

// TestArtifactVersionsServeOnlyTheirBirth replaces birth A, which published
// versions 1 and 2, by its successor B under the same run ID and tenant. B
// publishes version 1 whole and only the blob of version 2: the PUT
// WriteArtifact makes before its event, the event never published. A's
// artifact_written rows then come back beside B's (the cleanup lag window:
// DeleteRun purges A's namespace before B can be born, so the test puts them
// back as they were). ListArtifactVersions of B lists B's blob versions, dates
// version 1 with B's event, and leaves version 2 undated: A's event for it
// lies in A's namespace, under B's run ID and tenant, and dates nothing of B.
// Version 2 tells a reader that drops the namespace whatever order the rows
// come in.
func TestArtifactVersionsServeOnlyTheirBirth(t *testing.T) {
	for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
		t.Run(fmt.Sprintf("f%d", f), func(t *testing.T) {
			s, ctx := protocolOneMongo(t)
			a, ca := streamSelectionTestCreate(t, s, ctx, f, store.IncarnationRunData)
			writeArtifactVersions(t, s, ca, a.ID, "n", 1, 2)
			timesA := artifactWrittenAt(t, s, ca, a.ID, "n")
			nsA, err := s.streamNamespace(ca, a.ID, a)
			if err != nil {
				t.Fatal(err)
			}
			rowsA := artifactWrittenRows(t, ctx, nsA)
			if len(rowsA) != 2 || len(timesA) != 2 {
				t.Fatalf("A's namespace holds %d artifact_written rows dating %v, want versions 1 and 2", len(rowsA), timesA)
			}
			b, cb := replaceSelectionBirth(t, s, ctx, ca, a, f)
			writeArtifactVersions(t, s, cb, b.ID, "n", 1)
			body, err := store.EncodeValueRecordJSON(cb, f, store.ExactArtifact, &store.Artifact{RunID: b.ID, NodeID: "n", Version: 2, Data: map[string]any{"v": "2"}})
			if err != nil {
				t.Fatal(err)
			}
			if err = s.putValueArtifact(cb, f, b.ID, "n", 2, body); err != nil {
				t.Fatal(err)
			}
			if n, err := nsA.events.CountDocuments(ctx, bson.M{"data_namespace": nsA.namespace}); err != nil || n != 0 {
				t.Fatalf("A's namespace holds %d rows after its deletion, err %v, want 0", n, err)
			}
			if _, err = nsA.events.InsertMany(ctx, rowsA); err != nil {
				t.Fatal(err)
			}
			if n, err := nsA.events.CountDocuments(ctx, bson.M{"run_id": b.ID, "tenant_id": "format-tenant", "node_id": "n", "type": store.EventArtifactWritten}); err != nil || n != 3 {
				t.Fatalf("run_data_v1_events holds %d artifact_written rows under B's run ID and tenant, err %v, want A's 2 and B's 1", n, err)
			}
			timesB := artifactWrittenAt(t, s, cb, b.ID, "n")
			if len(timesB) != 1 || timesB[1].Equal(timesA[1]) {
				t.Fatalf("LoadEvents of B served artifact_written times %v (A's %v), want B's version 1 alone", timesB, timesA)
			}
			got, err := s.ListArtifactVersions(cb, b.ID, "n")
			if err != nil {
				t.Fatalf("ListArtifactVersions of B: %v", err)
			}
			if err := checkArtifactTimes(got, timesB, 1, 2); err != nil {
				t.Errorf("ListArtifactVersions of B beside A's rows: %v (A's times %v)", err, timesA)
			}
		})
	}
}
