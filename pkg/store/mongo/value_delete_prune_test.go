package mongo

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestPruneKeepsAHistoricalTombstoneWhoseCleanupStateItRefusesAndGoesOn: the
// prune's query matches a protocol-0 tombstone whose cleanup state is not a
// boolean, between two completed protocol-0 tombstones, created first or
// last. Every build stores protocol 0, so this is the keep-and-go-on branch of
// the prune in the build without iterion_exact too. The prune keeps the
// tombstone unchanged, reaps both completed ones, and answers the count with a
// CleanupStateSkippedError holding valueCleanupPending's refusal, which names
// the kept run and the field and unwraps to store.ErrRunMetadataUndecodable.
func TestPruneKeepsAHistoricalTombstoneWhoseCleanupStateItRefusesAndGoesOn(t *testing.T) {
	t.Parallel()
	for _, state := range []struct {
		name  string
		value any
	}{
		{"int32 state", int32(0)},
		{"array state", bson.A{false}},
	} {
		for _, order := range []string{"odd tombstone created first", "odd tombstone created last"} {
			t.Run(state.name+"/"+order, func(t *testing.T) {
				t.Parallel()
				s, ctx := valueFormatMongo(t, true)
				const odd = "m-odd-state"
				ids := []string{odd, "a-completed", "z-completed"}
				if order == "odd tombstone created last" {
					ids = []string{"a-completed", "z-completed", odd}
				}
				for _, id := range ids {
					if r := finishedMongoRun(t, s, ctx, id); r.DataProtocol != store.HistoricalRunData {
						t.Fatalf("fixture: run %s born on data protocol %d, want %d", id, r.DataProtocol, store.HistoricalRunData)
					}
					if err := s.DeleteRun(ctx, id); err != nil {
						t.Fatalf("fixture: delete %s: %v", id, err)
					}
					// Distinct creation instants keep the creation order the
					// order of the records' created_at.
					time.Sleep(5 * time.Millisecond)
				}
				if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": odd}, bson.M{"$set": bson.M{valueCleanupPendingField: state.value}}); err != nil {
					t.Fatal(err)
				}
				before := rawRun(t, s, ctx, odd)
				n, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour))
				for _, id := range []string{"a-completed", "z-completed"} {
					if got, e := s.runs.CountDocuments(store.WithoutTenantFilter(ctx), bson.M{"_id": id}); e != nil {
						t.Fatal(e)
					} else if got != 0 {
						t.Errorf("the completed tombstone %s stands after the prune (%d record): the tombstone whose cleanup state the prune refuses stopped it", id, got)
					}
				}
				if n != 2 {
					t.Errorf("the prune reaped %d tombstone(s), want both completed ones beside %s", n, odd)
				}
				if after := rawRun(t, s, ctx, odd); !bytes.Equal(after, before) {
					t.Errorf("the prune changed the tombstone whose cleanup state it refuses:\n%v\nwas\n%v", after, before)
				}
				var skipped *CleanupStateSkippedError
				if !errors.As(err, &skipped) || len(skipped.Refusals) != 1 {
					t.Fatalf("the prune over %s answered %v (%T), want a CleanupStateSkippedError holding one refusal", odd, err, err)
				}
				for _, want := range []string{"run " + odd + ":", valueCleanupPendingField} {
					if !strings.Contains(skipped.Refusals[0].Error(), want) || !strings.Contains(err.Error(), want) {
						t.Errorf("the prune's refusal %q (answer %q) does not say %q", skipped.Refusals[0], err, want)
					}
				}
				if !errors.Is(err, store.ErrRunMetadataUndecodable) {
					t.Errorf("the prune's answer %v does not unwrap to %v", err, store.ErrRunMetadataUndecodable)
				}
			})
		}
	}
}
