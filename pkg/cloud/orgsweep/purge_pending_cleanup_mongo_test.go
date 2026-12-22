package orgsweep

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// A run deletion that stopped part-way leaves the run's objects in the bucket
// under a pending tombstone, and only the runs row names their tenant: the
// purge lists that deletion again until a pass finishes its cleanup, and
// never sweeps the org's rows or runs the cascade while it is pending.

// runDocumentCount is the number of runs documents under id, tombstone
// included.
func runDocumentCount(t *testing.T, o *oddRecordOrg, id string) int64 {
	t.Helper()
	n, err := o.runs.DB().Collection("runs").CountDocuments(o.ctx, bson.M{"_id": id})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// requirePurgeListing fails unless the purge's listing of the org's team is
// want, in any order.
func requirePurgeListing(t *testing.T, o *oddRecordOrg, what string, want ...string) {
	t.Helper()
	ids, err := o.runs.ListRunIDsForPurge(store.WithTenant(o.ctx, o.team))
	slices.Sort(ids)
	slices.Sort(want)
	if err != nil || !slices.Equal(ids, want) {
		t.Fatalf("the purge listing %s = %v (%v), want %v", what, ids, err, want)
	}
}

// TestPurgeOrg_Mongo_FinishesAStoppedRunDeleteBeforeTheSweep: the purge's own
// bound DeleteRun stops after its tombstone transaction (the blob backend
// refuses the attachment sweep), and the pass is withheld. The tombstone is
// listed again: the next pass, whose cleanup fails again, is withheld again,
// naming the run and its failure in its error and its log, and sweeps no row.
// The pass after it finishes the cleanup — the run's object spaces dropped —
// and only then sweeps the org's rows and runs the cascade.
func TestPurgeOrg_Mongo_FinishesAStoppedRunDeleteBeforeTheSweep(t *testing.T) {
	o := newOddRecordOrg(t)
	var logs bytes.Buffer
	o.purger.Logger = log.New(log.LevelInfo, &logs)
	tctx := store.WithTenant(o.ctx, o.team)
	const id = "r-stop"
	storetest.FinishedRun(t, o.runs, tctx, id, "wf")
	events := eventCount(t, o, id)
	if events == 0 {
		t.Fatalf("fixture: run %s has no event", id)
	}

	o.blobs.refusing.Store(true)
	if deleted, err := o.purger.PurgeOrg(o.ctx, "org-odd"); err == nil || deleted != 0 || o.cascaded {
		t.Fatalf("fixture: the pass whose run delete stops part-way = (%d, %v), cascaded %v; want it withheld", deleted, err, o.cascaded)
	}
	if !cleanupPending(t, o, id) {
		t.Fatal("fixture: the stopped delete left no pending cleanup")
	}
	requirePurgeListing(t, o, "after the stopped delete", id)

	o.blobs.refusing.Store(true)
	deleted, err := o.purger.PurgeOrg(o.ctx, "org-odd")
	if err == nil || deleted != 0 || o.cascaded || !strings.Contains(err.Error(), id) || !strings.Contains(err.Error(), "the attachment sweep was refused") {
		t.Fatalf("the pass whose pending cleanup fails again = (%d, %v), cascaded %v; want it withheld, naming %s and the refusal", deleted, err, o.cascaded, id)
	}
	if !strings.Contains(logs.String(), "delete run "+id) {
		t.Fatalf("the failed cleanup of %s is not logged; log:\n%s", id, logs.String())
	}
	if n := eventCount(t, o, id); n != events || runDocumentCount(t, o, id) != 1 || !cleanupPending(t, o, id) {
		t.Fatalf("the withheld pass left %d of the run's %d event(s) and %d runs document(s), want every one, the cleanup pending", n, events, runDocumentCount(t, o, id))
	}

	drops := o.blobs.dropCount(id)
	if _, err := o.purger.PurgeOrg(o.ctx, "org-odd"); err != nil || !o.cascaded {
		t.Fatalf("the pass whose cleanup succeeds = %v, cascaded %v; want the org purged", err, o.cascaded)
	}
	if got := o.blobs.dropCount(id); got <= drops {
		t.Fatalf("the pass purged the org without finishing the cleanup of %s: its object spaces dropped %d times, %d before the pass", id, got, drops)
	}
	if n := eventCount(t, o, id); n != 0 || runDocumentCount(t, o, id) != 0 {
		t.Fatalf("the purged org left %d event(s) and %d runs document(s) of %s, want none", n, runDocumentCount(t, o, id), id)
	}
}

// TestPurgeOrg_Mongo_FinishesACleanupItsFailedHolderGaveBack: the pass meets
// the cleanup another call holds and is withheld (ErrRunDeletionHeld); that
// holder then fails and gives its claim back, the cleanup still pending. The
// tombstone is listed again, and the next pass finishes the cleanup through
// the decided-only delete — the run's object spaces dropped — before it
// sweeps the org's rows and runs the cascade.
func TestPurgeOrg_Mongo_FinishesACleanupItsFailedHolderGaveBack(t *testing.T) {
	o := newOddRecordOrg(t)
	tctx := store.WithTenant(o.ctx, o.team)
	const id = "r-held"
	storetest.FinishedRun(t, o.runs, tctx, id, "wf")
	runs := &decidedHookMongoStore{Store: o.runs}
	heldAt := time.Now().UTC().Truncate(time.Millisecond)
	var fixtureErr error
	runs.window.Arm(func() {
		o.blobs.refusing.Store(true)
		if err := o.runs.DeleteRun(tctx, id); err == nil {
			fixtureErr = errors.New("the delete meant to stop part-way completed")
			return
		}
		_, fixtureErr = o.runs.DB().Collection("runs").UpdateOne(tctx, bson.M{"_id": id}, bson.M{"$set": bson.M{"value_cleanup_claimed_at": heldAt, "value_cleanup_renewed_at": heldAt}})
	})
	o.purger.Runs = runs
	if deleted, err := o.purger.PurgeOrg(o.ctx, "org-odd"); fixtureErr != nil || !errors.Is(err, store.ErrRunDeletionHeld) || deleted != 0 || o.cascaded {
		t.Fatalf("fixture: the pass under a held cleanup = (%d, %v), cascaded %v, fixture %v; want it withheld on %v", deleted, err, o.cascaded, fixtureErr, store.ErrRunDeletionHeld)
	}

	// The holder's sweep fails: it gives its claim back, the cleanup pending.
	if _, err := o.runs.DB().Collection("runs").UpdateOne(tctx, bson.M{"_id": id}, bson.M{"$unset": bson.M{"value_cleanup_claimed_at": "", "value_cleanup_renewed_at": ""}}); err != nil {
		t.Fatal(err)
	}
	if !cleanupPending(t, o, id) {
		t.Fatal("fixture: the failed holder left no pending cleanup")
	}
	requirePurgeListing(t, o, "after the holder failed", id)

	drops := o.blobs.dropCount(id)
	if _, err := o.purger.PurgeOrg(o.ctx, "org-odd"); err != nil || !o.cascaded {
		t.Fatalf("the pass after the holder failed = %v, cascaded %v; want the org purged", err, o.cascaded)
	}
	if runs.Decided != 1 {
		t.Fatalf("the pass made %d decided delete(s), want the one that finishes the cleanup", runs.Decided)
	}
	if got := o.blobs.dropCount(id); got <= drops {
		t.Fatalf("the pass purged the org without finishing the cleanup the failed holder left: object spaces of %s dropped %d times, %d before the pass", id, got, drops)
	}
	if n := eventCount(t, o, id); n != 0 || runDocumentCount(t, o, id) != 0 {
		t.Fatalf("the purged org left %d event(s) and %d runs document(s) of %s, want none", n, runDocumentCount(t, o, id), id)
	}
}

// TestPurgeOrg_Mongo_ForceSweepPassesAPendingCleanupLoudly: a stopped
// deletion whose cleanup keeps failing withholds every pass; ForceSweep is
// the operator's way out. The forced pass lists the pending tombstone, fails
// its cleanup, and sweeps past it with the warning that names the escape
// hatch and the run whose objects stay in the bucket.
func TestPurgeOrg_Mongo_ForceSweepPassesAPendingCleanupLoudly(t *testing.T) {
	o := newOddRecordOrg(t)
	var logs bytes.Buffer
	o.purger.Logger = log.New(log.LevelInfo, &logs)
	tctx := store.WithTenant(o.ctx, o.team)
	const id = "r-forced"
	storetest.FinishedRun(t, o.runs, tctx, id, "wf")
	o.blobs.refusing.Store(true)
	if err := o.runs.DeleteRun(tctx, id); err == nil {
		t.Fatal("fixture: the delete meant to stop part-way completed")
	}
	requirePurgeListing(t, o, "after the stopped delete", id)

	o.purger.ForceSweep = map[string]bool{"org-odd": true}
	o.blobs.refusing.Store(true)
	if _, err := o.purger.PurgeOrg(o.ctx, "org-odd"); err != nil || !o.cascaded {
		t.Fatalf("the forced pass over a failing cleanup = %v, cascaded %v; want the sweep forced past it", err, o.cascaded)
	}
	out := logs.String()
	for _, want := range []string{ForceSweepEnv, id, "the attachment sweep was refused"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the forced pass's warning does not name %q; log:\n%s", want, out)
		}
	}
}
