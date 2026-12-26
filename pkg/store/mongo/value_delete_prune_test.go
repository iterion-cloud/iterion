package mongo

import (
	"bytes"
	"context"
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

// agedProtocolZeroTombstones births each of ids on protocol 0 and deletes
// it, in that order, apart enough that the creation order is the order of
// the records' created_at: the prune's cursor meets the last one first.
func agedProtocolZeroTombstones(t *testing.T, s *Store, ctx context.Context, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if r := finishedMongoRun(t, s, ctx, id); r.DataProtocol != store.HistoricalRunData {
			t.Fatalf("fixture: run %s born on data protocol %d, want %d", id, r.DataProtocol, store.HistoricalRunData)
		}
		if err := s.DeleteRun(ctx, id); err != nil {
			t.Fatalf("fixture: delete %s: %v", id, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestPruneStopNamesTheRunItStoppedAt: the prune's query matches a protocol-0
// tombstone whose decode or value format it refuses for a reason other than
// its deletion mark or its cleanup state, met before two completed
// tombstones. The refusal stops the prune there, nothing reaped and the
// record unchanged, and the answer names the run it stopped at beside the
// refusal, which stays in the chain.
func TestPruneStopNamesTheRunItStoppedAt(t *testing.T) {
	t.Parallel()
	for _, shape := range []struct {
		name  string
		set   bson.M
		cause string
		is    error
	}{
		{"format_version 99", bson.M{"format_version": int32(99)}, "unsupported run value format: 99", store.ErrUnsupportedValueFormat},
		{"data_protocol 7", bson.M{"data_protocol": int32(7)}, "unsupported run data protocol: 7", store.ErrUnsupportedRunDataProtocol},
		{"birth_id int32", bson.M{"birth_id": int32(7)}, "nonstring birth_id", nil},
		{"status int32", bson.M{"status": int32(7)}, "cannot decode 32-bit integer into a string type", nil},
	} {
		t.Run(shape.name, func(t *testing.T) {
			t.Parallel()
			s, ctx := valueFormatMongo(t, true)
			const odd = "m-odd-stop"
			agedProtocolZeroTombstones(t, s, ctx, "a-completed", "z-completed", odd)
			if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": odd}, bson.M{"$set": shape.set}); err != nil {
				t.Fatal(err)
			}
			before := rawRun(t, s, ctx, odd)
			n, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour))
			if err == nil || n != 0 {
				t.Fatalf("the prune over %s = %d, %v; want it stopped there, nothing reaped", odd, n, err)
			}
			for _, want := range []string{"prune deletion markers: run " + odd + ": ", shape.cause} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the prune stopped at %s with %q, which does not say %q", odd, err, want)
				}
			}
			if shape.is != nil && !errors.Is(err, shape.is) {
				t.Errorf("the prune's stop %v does not unwrap to %v", err, shape.is)
			}
			if after := rawRun(t, s, ctx, odd); !bytes.Equal(after, before) {
				t.Errorf("the prune changed the tombstone it stopped at:\n%v\nwas\n%v", after, before)
			}
		})
	}
}

// TestPruneStopKeepsTheSkipsBeforeIt: the prune meets a protocol-0 tombstone
// whose cleanup state it refuses and a tombstone whose value format it
// refuses, a completed tombstone between them, in both orders. Met first,
// the refused state is kept, named, the completed tombstone reaped, and the
// stop at the refused format answers that CleanupStateSkippedError beside
// its own run named. Met first, the refused format stops the prune before
// anything is judged: the answer names that run alone.
func TestPruneStopKeepsTheSkipsBeforeIt(t *testing.T) {
	t.Parallel()
	const state, fatal = "s-state", "f-fatal"
	for _, order := range []string{"state tombstone met first", "fatal tombstone met first"} {
		t.Run(order, func(t *testing.T) {
			t.Parallel()
			s, ctx := valueFormatMongo(t, true)
			ids := []string{fatal, "c-completed", state}
			if order == "fatal tombstone met first" {
				ids = []string{state, "c-completed", fatal}
			}
			agedProtocolZeroTombstones(t, s, ctx, ids...)
			if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": state}, bson.M{"$set": bson.M{valueCleanupPendingField: int32(0)}}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": fatal}, bson.M{"$set": bson.M{"format_version": int32(99)}}); err != nil {
				t.Fatal(err)
			}
			n, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour))
			if err == nil || !strings.Contains(err.Error(), "run "+fatal+": ") || !errors.Is(err, store.ErrUnsupportedValueFormat) {
				t.Fatalf("the prune = %d, %v; want it stopped at %s, named, its refusal in the chain", n, err, fatal)
			}
			var skipped *CleanupStateSkippedError
			if order == "fatal tombstone met first" {
				if n != 0 || errors.As(err, &skipped) || strings.Contains(err.Error(), state) {
					t.Errorf("the prune stopped at %s first = %d, %v; want nothing reaped and nothing else named", fatal, n, err)
				}
				return
			}
			if n != 1 {
				t.Errorf("the prune reaped %d tombstone(s) before its stop, want the completed one", n)
			}
			if !errors.As(err, &skipped) || len(skipped.Refusals) != 1 || !strings.Contains(skipped.Refusals[0].Error(), "run "+state+":") {
				t.Fatalf("the prune's stop %v (%T) drops the CleanupStateSkippedError naming %s it met before", err, err, state)
			}
			if !strings.Contains(err.Error(), "run "+state+":") || !errors.Is(err, store.ErrRunMetadataUndecodable) {
				t.Errorf("the prune's stop %v does not say the refused state of %s, nor unwrap to %v", err, state, store.ErrRunMetadataUndecodable)
			}
		})
	}
}
