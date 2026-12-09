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

// TestRepeatedDeletionMarkListingsAcrossTenants covers the listings and the
// count that carry no tenant clause, on runs of another team whose deletion
// key repeats (the server reads its first entry, LoadRun its last). Called
// under a context of a third tenant, as a launch counts a shared key, and
// under a context of none, as the gateway observer and the warm evictor run,
// each lists, or counts, the run LoadRun serves (first entry a date, last
// null) and leaves out the one it reads as deleted (first entry null, last a
// date), without an error or a panic.
func TestRepeatedDeletionMarkListingsAcrossTenants(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, true)
	const owner = "owning-team"
	now := time.Now().UTC().Truncate(time.Millisecond)
	when := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	marks := map[string]bson.D{
		"served":  {{Key: "deleted_at", Value: when}, {Key: "deleted_at", Value: nil}},
		"deleted": {{Key: "deleted_at", Value: nil}, {Key: "deleted_at", Value: when}},
	}
	insert := func(id string, fields bson.D, mark string) {
		t.Helper()
		doc := append(bson.D{{Key: "_id", Value: id}, {Key: "tenant_id", Value: owner}, {Key: "workflow_name", Value: "wf"}, {Key: "v", Value: int32(1)}, {Key: "created_at", Value: now}, {Key: "updated_at", Value: now}}, fields...)
		if _, err := s.runs.InsertOne(ctx, append(doc, marks[mark]...)); err != nil {
			t.Fatal(err)
		}
	}
	for mark := range marks {
		insert("alive-"+mark, bson.D{{Key: "status", Value: string(store.RunStatusRunning)}, {Key: "cred_fingerprints", Value: bson.A{"fp-shared"}}}, mark)
		insert("warm-"+mark, bson.D{{Key: "status", Value: string(store.RunStatusPausedWaitingHuman)}, {Key: "warm_hold", Value: bson.M{"since": now, "until": now.Add(time.Hour)}}}, mark)
		insert("routable-"+mark, bson.D{{Key: "status", Value: string(store.RunStatusFinished)}, {Key: "routing_policy", Value: bson.M{"on": "finished"}}}, mark)
	}
	if _, err := s.LoadRun(store.WithIdentity(t.Context(), owner, "tester"), "alive-served"); err != nil {
		t.Fatalf("setup: LoadRun of the served run under its own team: %v", err)
	}
	foreign, _ := store.TenantFromContext(ctx)
	if foreign == owner {
		t.Fatalf("setup: the caller's tenant %q is the runs' own", foreign)
	}
	// call runs one listing and turns a panic into its own failure.
	call := func(f func() ([]string, error)) (ids []string, err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
			}
		}()
		return f()
	}
	for _, scope := range []struct {
		name string
		ctx  context.Context
	}{{"another tenant", ctx}, {"no tenant", context.WithoutCancel(t.Context())}} {
		c := scope.ctx
		check := func(what string, want string, ids []string, err error) {
			t.Helper()
			if err != nil || !slices.Equal(ids, []string{want}) {
				t.Errorf("%s under %s: %v, %v; want [%s]", what, scope.name, ids, err, want)
			}
		}
		ids, err := call(func() ([]string, error) {
			runs, err := s.ListAliveRunsForCapacity(c)
			var ids []string
			for _, r := range runs {
				ids = append(ids, r.ID)
			}
			return ids, err
		})
		check("ListAliveRunsForCapacity", "alive-served", ids, err)
		ids, err = call(func() ([]string, error) {
			n, err := s.CountAliveRunsWithCredFingerprint(c, "fp-shared", "")
			return []string{fmt.Sprint(n)}, err
		})
		check("CountAliveRunsWithCredFingerprint", "1", ids, err)
		ids, err = call(func() ([]string, error) {
			holds, err := s.ListWarmHolds(c, "", now)
			var ids []string
			for _, h := range holds {
				ids = append(ids, h.RunID)
			}
			return ids, err
		})
		check("ListWarmHolds", "warm-served", ids, err)
		ids, err = call(func() ([]string, error) {
			return s.ListRoutableRuns(c, now.Add(-time.Hour), 200)
		})
		check("ListRoutableRuns", "routable-served", ids, err)
		// Each scope reserves on a fresh ledger row: the launching run and
		// the served spender the reservation adopts hold the slot, and the
		// run LoadRun reads as deleted is not adopted.
		if _, err := s.credSlots.DeleteOne(ctx, bson.M{"_id": "fp-shared"}); err != nil {
			t.Fatal(err)
		}
		ids, err = call(func() ([]string, error) {
			adm, err := s.ReserveCredSlot(c, "fp-shared", "launching", 5)
			return []string{fmt.Sprintf("granted=%v held=%d", adm.Granted, adm.Held)}, err
		})
		check("ReserveCredSlot", "granted=true held=2", ids, err)
	}
}
