//go:build iterion_exact

package mongo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
)

// The protocol-1 prune of tombstones whose record reads otherwise than its
// query matched (#4464), which only the iterion_exact build stores.

// completedProtocolOneTombstone births id on protocol 1 in format f and
// deletes it bound to that birth: a tombstone whose cleanup completed.
func completedProtocolOneTombstone(t *testing.T, s *Store, ctx context.Context, id string, f store.ValueFormat) *store.Run {
	t.Helper()
	r, err := s.CreateRunWithValueFormat(ctx, store.RunCreateSpec{ID: id, WorkflowName: "wf", Format: f, DataProtocol: store.IncarnationRunData})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRun(bindProtocolOne(t, ctx, r, f), id); err != nil {
		t.Fatalf("the bound delete of %s: %v", id, err)
	}
	return r
}

func runRecordCount(t *testing.T, s *Store, ctx context.Context, id string) int64 {
	t.Helper()
	n, err := s.runs.CountDocuments(store.WithoutTenantFilter(ctx), bson.M{"_id": id})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestPruneNamesAProtocolOneRecordItReadsLive: the prune's query matches a
// protocol-1 record whose canonical deleted_at a later Deleted_At: null
// overrides, beside a completed tombstone, in either order. In value format 1
// LoadRun's decode reads that record as live: the prune keeps it, reaps the
// tombstone, and answers the count with a LiveRecordsSkippedError naming the
// kept run. The exact format refuses the noncanonical key, so LoadRun reads
// no tombstone there: the prune keeps the record and reaps the tombstone
// without naming it, as it keeps every record whose mark LoadRun refuses.
func TestPruneNamesAProtocolOneRecordItReadsLive(t *testing.T) {
	for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
		for _, order := range []string{"odd record first", "tombstone first"} {
			t.Run(fmt.Sprintf("f%d/%s", f, order), func(t *testing.T) {
				s, ctx := protocolOneMongo(t)
				ids := []string{"odd", "reaped"}
				if order == "tombstone first" {
					ids = []string{"reaped", "odd"}
				}
				var odd *store.Run
				for _, id := range ids {
					if id == "odd" {
						odd = completedProtocolOneTombstone(t, s, ctx, id, f)
					} else {
						completedProtocolOneTombstone(t, s, ctx, id, store.ExactValueFormat)
					}
				}
				if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": "odd"}, bson.M{"$set": bson.M{"Deleted_At": nil}}); err != nil {
					t.Fatal(err)
				}
				loaded, err := s.LoadRun(bindProtocolOne(t, ctx, odd, f), "odd")
				if f == store.LegacyValueFormat && (err != nil || loaded.DeletedAt != nil) {
					t.Fatalf("fixture: the bound LoadRun of the odd record = %+v, %v; want the run read as live", loaded, err)
				}
				if f == store.ExactValueFormat && !errors.Is(err, store.ErrRunMetadataUndecodable) {
					t.Fatalf("fixture: the bound LoadRun of the odd exact record = %+v, %v; want its mark refused", loaded, err)
				}
				n, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour))
				if f == store.LegacyValueFormat {
					var skipped *LiveRecordsSkippedError
					if !errors.As(err, &skipped) || !slices.Equal(skipped.SkippedRuns(), []string{"odd"}) || !strings.Contains(err.Error(), "odd") {
						t.Errorf("the prune over the odd record answered %v (%T), want a LiveRecordsSkippedError naming run odd", err, err)
					}
				} else if err != nil {
					t.Errorf("the prune over the odd exact record answered %v, want nil: LoadRun refuses its mark", err)
				}
				if n != 1 {
					t.Errorf("the prune reaped %d tombstone(s), want the completed one beside the odd record", n)
				}
				if got := runRecordCount(t, s, ctx, "reaped"); got != 0 {
					t.Errorf("the completed tombstone stands after the prune (%d record)", got)
				}
				if got := runRecordCount(t, s, ctx, "odd"); got != 1 {
					t.Errorf("the odd record after the prune: %d, want it kept", got)
				}
			})
		}
	}
}

// TestPruneDeleteHoldsTheCleanupStateItRead: between the prune's read of a
// completed protocol-1 tombstone and the DeleteOne that reaps it, another
// writer removes its cleanup state. The write matches nothing and the
// tombstone stands; the next pass reads it without a state and refuses it,
// named (valueCleanupPending).
func TestPruneDeleteHoldsTheCleanupStateItRead(t *testing.T) {
	s, ctx := protocolOneMongo(t)
	r := completedProtocolOneTombstone(t, s, ctx, "fieldless", store.ExactValueFormat)
	var armed atomic.Bool
	armed.Store(true)
	var unset error
	monitor := &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
		if e.CommandName != "delete" || e.Command.Lookup("delete").StringValue() != colRuns || !armed.CompareAndSwap(true, false) {
			return
		}
		// The driver has not sent the prune's write yet: the state goes first.
		_, unset = s.runs.UpdateOne(context.Background(), bson.M{"_id": r.ID}, bson.M{"$unset": bson.M{valueCleanupPendingField: ""}})
	}}
	pruner := valueMonitoredClient(t, s, monitor)
	n, err := pruner.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour))
	if armed.Load() {
		t.Fatalf("fixture: the prune issued no delete on %s (n=%d, err=%v)", colRuns, n, err)
	}
	if unset != nil {
		t.Fatalf("fixture: remove the cleanup state between the read and the write: %v", unset)
	}
	if got := runRecordCount(t, s, ctx, r.ID); got != 1 {
		t.Fatalf("the prune's write removed a protocol-1 tombstone that records no cleanup state (%d record left)", got)
	}
	if n != 0 || err != nil {
		t.Errorf("the prune whose write met no cleanup state = (%d, %v), want (0, nil)", n, err)
	}
	n, err = s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour))
	if n != 0 || err == nil || !strings.Contains(err.Error(), r.ID) || !strings.Contains(err.Error(), valueCleanupPendingField) {
		t.Errorf("the next prune over the tombstone without a cleanup state = (%d, %v), want a refusal naming run %s and %s", n, err, r.ID, valueCleanupPendingField)
	}
	if got := runRecordCount(t, s, ctx, r.ID); got != 1 {
		t.Errorf("the tombstone without a cleanup state after the next prune: %d record, want it kept", got)
	}
}

// TestPruneKeepsATombstoneWhoseCleanupStateItRefusesAndGoesOn: the prune's
// query matches a protocol-1 tombstone whose cleanup state valueCleanupPending
// refuses (no state, or a state that is not a boolean) between two completed
// tombstones, created first or last. The prune keeps it, reaps both completed
// tombstones, and answers the count with a CleanupStateSkippedError holding
// the refusal, which names the kept run and the field.
func TestPruneKeepsATombstoneWhoseCleanupStateItRefusesAndGoesOn(t *testing.T) {
	for _, state := range []struct {
		name   string
		update bson.M
		// cause is what the refusal unwraps to, nil when it names no sentinel.
		cause error
	}{
		{"no state", bson.M{"$unset": bson.M{valueCleanupPendingField: ""}}, nil},
		{"int32 state", bson.M{"$set": bson.M{valueCleanupPendingField: int32(0)}}, store.ErrRunMetadataUndecodable},
	} {
		for _, order := range []string{"odd tombstone created first", "odd tombstone created last"} {
			t.Run(state.name+"/"+order, func(t *testing.T) {
				s, ctx := protocolOneMongo(t)
				const odd = "m-odd-state"
				ids := []string{odd, "a-completed", "z-completed"}
				if order == "odd tombstone created last" {
					ids = []string{"a-completed", "z-completed", odd}
				}
				for _, id := range ids {
					completedProtocolOneTombstone(t, s, ctx, id, store.ExactValueFormat)
				}
				if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": odd}, state.update); err != nil {
					t.Fatal(err)
				}
				before := rawRun(t, s, ctx, odd)
				n, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour))
				for _, id := range []string{"a-completed", "z-completed"} {
					if got := runRecordCount(t, s, ctx, id); got != 0 {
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
				if state.cause != nil && !errors.Is(err, state.cause) {
					t.Errorf("the prune's answer %v does not unwrap to %v", err, state.cause)
				}
			})
		}
	}
}

// TestPruneStopKeepsTheProtocolOneSkipsBeforeIt: the prune meets, in this
// order, a protocol-1 record LoadRun reads as live, a protocol-1 tombstone
// whose cleanup state it refuses, and a protocol-1 tombstone whose decode it
// refuses for its status. The first two are kept and named, and the stop at
// the third answers both, a LiveRecordsSkippedError and a
// CleanupStateSkippedError, beside its own run named.
func TestPruneStopKeepsTheProtocolOneSkipsBeforeIt(t *testing.T) {
	s, ctx := protocolOneMongo(t)
	const fatal, state, live = "f-fatal", "s-state", "l-live"
	var odd *store.Run
	for _, id := range []string{fatal, state, live} {
		f := store.ExactValueFormat
		if id == live {
			f = store.LegacyValueFormat
		}
		r := completedProtocolOneTombstone(t, s, ctx, id, f)
		if id == live {
			odd = r
		}
		// Distinct creation instants: the cursor meets the newest first.
		time.Sleep(5 * time.Millisecond)
	}
	for id, update := range map[string]bson.M{
		live:  {"$set": bson.M{"Deleted_At": nil}},
		state: {"$set": bson.M{valueCleanupPendingField: int32(0)}},
		fatal: {"$set": bson.M{"status": int32(7)}},
	} {
		if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, update); err != nil {
			t.Fatal(err)
		}
	}
	if loaded, err := s.LoadRun(bindProtocolOne(t, ctx, odd, store.LegacyValueFormat), live); err != nil || loaded.DeletedAt != nil {
		t.Fatalf("fixture: the bound LoadRun of %s = %+v, %v; want the run read as live", live, loaded, err)
	}
	n, err := s.PruneDeletionMarkers(ctx, time.Now().Add(time.Hour))
	if err == nil || n != 0 || !strings.Contains(err.Error(), "prune deletion markers: run "+fatal+": ") {
		t.Fatalf("the prune = %d, %v; want it stopped at %s, named, nothing reaped", n, err, fatal)
	}
	var kept *LiveRecordsSkippedError
	if !errors.As(err, &kept) || !slices.Equal(kept.SkippedRuns(), []string{live}) {
		t.Errorf("the prune's stop %v (%T) drops the LiveRecordsSkippedError naming %s it met before", err, err, live)
	}
	var skipped *CleanupStateSkippedError
	if !errors.As(err, &skipped) || len(skipped.Refusals) != 1 || !strings.Contains(skipped.Refusals[0].Error(), "run "+state+":") {
		t.Errorf("the prune's stop %v (%T) drops the CleanupStateSkippedError naming %s it met before", err, err, state)
	}
	for _, id := range []string{fatal, state, live} {
		if got := runRecordCount(t, s, ctx, id); got != 1 {
			t.Errorf("the record %s after the prune: %d, want it kept", id, got)
		}
	}
}

// TestCleanupStateSkippedErrorBoundsItsLine: the answer quotes the first
// unnamedRowsShown refusals and counts the rest in one bounded line, while
// Refusals and Unwrap keep every one.
func TestCleanupStateSkippedErrorBoundsItsLine(t *testing.T) {
	t.Parallel()
	refusals := make([]error, unnamedRowsShown+3)
	for i := range refusals {
		refusals[i] = fmt.Errorf("store/mongo: run refused-run-%03d: invalid cleanup state: %w", i, store.ErrRunMetadataUndecodable)
	}
	err := &CleanupStateSkippedError{Refusals: refusals}
	msg := err.Error()
	for i := range refusals {
		run := fmt.Sprintf("refused-run-%03d", i)
		if quoted := strings.Contains(msg, run); quoted != (i < unnamedRowsShown) {
			t.Fatalf("refusal %d (%s) quoted in the message = %v, want the first %d quoted and no other: %s", i, run, quoted, unnamedRowsShown, msg)
		}
	}
	if want := fmt.Sprintf("the first %d shown, 3 more", unnamedRowsShown); !strings.Contains(msg, want) {
		t.Errorf("the message %q does not count the refusals it leaves out (%q)", msg, want)
	}
	if !slices.Equal(err.Unwrap(), refusals) || !errors.Is(err, store.ErrRunMetadataUndecodable) {
		t.Errorf("Unwrap = %v, want every refusal, each in the chain", err.Unwrap())
	}
	few := (&CleanupStateSkippedError{Refusals: refusals[:unnamedRowsShown]}).Error()
	if strings.Contains(few, "more") || !strings.Contains(few, fmt.Sprintf("refused-run-%03d", unnamedRowsShown-1)) {
		t.Errorf("the message beside %d refusals = %q, want every refusal quoted and none counted", unnamedRowsShown, few)
	}
}

// TestLiveRecordsSkippedErrorBoundsItsLine: the refusal names the first
// unnamedRowsShown runs it skipped and counts the rest in one bounded line,
// while SkippedRuns keeps every one.
func TestLiveRecordsSkippedErrorBoundsItsLine(t *testing.T) {
	t.Parallel()
	runs := make([]string, unnamedRowsShown+3)
	for i := range runs {
		runs[i] = fmt.Sprintf("skipped-run-%03d", i)
	}
	err := &LiveRecordsSkippedError{Runs: runs}
	msg := err.Error()
	for i, run := range runs {
		if named := strings.Contains(msg, run); named != (i < unnamedRowsShown) {
			t.Fatalf("run %d %q named in the message = %v, want the first %d named and no other: %s", i, run, named, unnamedRowsShown, msg)
		}
	}
	if want := fmt.Sprintf("the first %d shown, 3 more", unnamedRowsShown); !strings.Contains(msg, want) {
		t.Errorf("the message %q does not count the runs it leaves out (%q)", msg, want)
	}
	if !slices.Equal(err.SkippedRuns(), runs) {
		t.Errorf("SkippedRuns = %v, want every run", err.SkippedRuns())
	}
	few := (&LiveRecordsSkippedError{Runs: runs[:unnamedRowsShown]}).Error()
	if strings.Contains(few, "more") || !strings.Contains(few, runs[unnamedRowsShown-1]) {
		t.Errorf("the message beside %d runs = %q, want every run named and none counted", unnamedRowsShown, few)
	}
}
