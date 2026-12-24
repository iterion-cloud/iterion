package mongo

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// writeArtifactVersions publishes, under ctx, each version of node's
// artifact for run id through WriteArtifact: the blob, then its
// artifact_written event.
func writeArtifactVersions(t *testing.T, s *Store, ctx context.Context, id, node string, versions ...int) {
	t.Helper()
	for _, v := range versions {
		if err := s.WriteArtifact(ctx, &store.Artifact{RunID: id, NodeID: node, Version: v, Data: map[string]any{"v": fmt.Sprint(v)}}); err != nil {
			t.Fatalf("WriteArtifact %s/%s/v%d: %v", id, node, v, err)
		}
	}
}

// artifactWrittenAt is the timestamp of each artifact_written event of node
// that LoadEvents serves for run id under ctx, by the version it names: the
// times ListArtifactVersions owes, read through the store's stream reader.
func artifactWrittenAt(t *testing.T, s *Store, ctx context.Context, id, node string) map[int]time.Time {
	t.Helper()
	events, err := s.LoadEvents(ctx, id)
	if err != nil {
		t.Fatalf("LoadEvents %s: %v", id, err)
	}
	out := map[int]time.Time{}
	for _, e := range events {
		if e.Type != store.EventArtifactWritten || e.NodeID != node {
			continue
		}
		var v int
		if _, err := fmt.Sscan(fmt.Sprint(e.Data["version"]), &v); err != nil {
			t.Fatalf("artifact_written event %d names version %#v: %v", e.Seq, e.Data["version"], err)
		}
		if e.Timestamp.IsZero() {
			t.Fatalf("artifact_written event %d of version %d carries no timestamp", e.Seq, v)
		}
		out[v] = e.Timestamp
	}
	return out
}

// checkArtifactTimes reports how got, a ListArtifactVersions answer, differs
// from the versions listed in order, each dated by want (a version want
// omits owes a zero WrittenAt).
func checkArtifactTimes(got []store.ArtifactVersionInfo, want map[int]time.Time, versions ...int) error {
	listed := make([]int, 0, len(got))
	for _, g := range got {
		listed = append(listed, g.Version)
	}
	if !slices.Equal(listed, versions) {
		return fmt.Errorf("listed versions %v, want %v", listed, versions)
	}
	for _, g := range got {
		if !g.WrittenAt.Equal(want[g.Version]) {
			return fmt.Errorf("version %d WrittenAt %s, want %s", g.Version, g.WrittenAt.Format(time.RFC3339Nano), want[g.Version].Format(time.RFC3339Nano))
		}
	}
	return nil
}

// TestArtifactVersionsDateProtocolZeroFromTheEventsCollection holds the
// protocol-0 answer of ListArtifactVersions, for both value formats and for
// a bound and an unbound caller alike: every version the blob lists, each
// dated by the timestamp of its artifact_written event, which the events
// collection holds.
func TestArtifactVersionsDateProtocolZeroFromTheEventsCollection(t *testing.T) {
	t.Parallel()
	for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
		t.Run(fmt.Sprintf("f%d", f), func(t *testing.T) {
			t.Parallel()
			s, ctx := valueFormatMongo(t, true)
			r, bound := streamSelectionTestCreate(t, s, ctx, f, store.HistoricalRunData)
			writeArtifactVersions(t, s, bound, r.ID, "n", 1, 2)
			if n, err := s.events.CountDocuments(ctx, bson.M{"run_id": r.ID, "node_id": "n", "type": store.EventArtifactWritten}); err != nil || n != 2 {
				t.Fatalf("the events collection holds %d artifact_written rows of the protocol-0 run, err %v, want 2", n, err)
			}
			want := artifactWrittenAt(t, s, bound, r.ID, "n")
			if len(want) != 2 {
				t.Fatalf("LoadEvents served artifact_written times %v, want versions 1 and 2", want)
			}
			for _, caller := range []struct {
				name string
				ctx  context.Context
			}{{"unbound", ctx}, {"bound", bound}} {
				got, err := s.ListArtifactVersions(caller.ctx, r.ID, "n")
				if err != nil {
					t.Errorf("%s: ListArtifactVersions: %v", caller.name, err)
					continue
				}
				if err := checkArtifactTimes(got, want, 1, 2); err != nil {
					t.Errorf("%s: ListArtifactVersions of the protocol-0 run: %v", caller.name, err)
				}
			}
		})
	}
}
