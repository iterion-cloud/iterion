package mongo

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestUnreadableDeletionMarkWritersReadFirst covers the writes that read
// nothing before their filter, on a record whose deletion mark the server
// cannot read as LoadRun does (a repeated deleted_at: a query reads its first
// entry, LoadRun its last). GrantOwnedToolPermission lands on the run LoadRun
// serves and not on the one it reads as deleted; UpdateRunMergeIf's lost CAS
// is a drift on the served run, a refusal on the deleted one.
func TestUnreadableDeletionMarkWritersReadFirst(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, true)
	tenant, _ := store.TenantFromContext(ctx)
	p := parityRecords{t: t, s: s, tenant: tenant, when: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	e := p.e
	claim := store.ToolApprovalClaim{InteractionID: "interaction", Token: "token"}
	shapes := []struct {
		id     string
		marks  []bson.E
		served bool
	}{
		{"served", []bson.E{e("deleted_at", p.when), e("deleted_at", nil)}, true},
		{"deleted", []bson.E{e("deleted_at", nil), e("deleted_at", p.when)}, false},
	}
	for _, shape := range shapes {
		grant := "grant-" + shape.id
		p.legacy(grant, append([]bson.E{e("v", int32(1)), e("tool_approval_claim", bson.M{"interaction_id": claim.InteractionID, "token": claim.Token})}, shape.marks...)...)
		if err := s.runs.FindOneAndUpdate(ctx, bson.M{"_id": grant}, bson.M{"$set": bson.M{"status": string(store.RunStatusRunning)}}).Err(); err != nil {
			t.Fatal(err)
		}
		ok, err := s.GrantOwnedToolPermission(ctx, grant, claim, map[string][]string{"tool": {"x"}})
		if ok != shape.served || err != nil {
			t.Errorf("GrantOwnedToolPermission on the %s run: %v, %v; want %v, nil", shape.id, ok, err, shape.served)
		}
		merge := "merge-" + shape.id
		p.legacy(merge, append([]bson.E{e("v", int32(1))}, shape.marks...)...)
		changed, err := s.UpdateRunMergeIf(ctx, merge, store.RunMergeUpdate{Status: store.MergeStatusMerged}, []store.MergeStatus{store.MergeStatusMerging})
		switch {
		case shape.served && (changed || err != nil):
			t.Errorf("UpdateRunMergeIf's lost CAS on the served run: %v, %v; want false, nil", changed, err)
		case !shape.served && (changed || err == nil):
			t.Errorf("UpdateRunMergeIf on the deleted run: %v, %v; want a refusal", changed, err)
		}
	}
}

// TestPruneDeletionMarkersKeepsARunLoadRunServes: a record whose first
// deleted_at entry is an old date and whose last entry, another spelling, is
// null is a run LoadRun serves; the pruner keeps it, and reaps a tombstone. A
// record whose later entry LoadRun refuses (an empty string) is no tombstone
// it reads: kept too, without failing the prune.
func TestPruneDeletionMarkersKeepsARunLoadRunServes(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, true)
	tenant, _ := store.TenantFromContext(ctx)
	old := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	p := parityRecords{t: t, s: s, tenant: tenant, when: old}
	p.legacy("served", p.e("v", int32(1)), p.e("deleted_at", old), p.e("Deleted_At", nil))
	p.legacy("tombstone", p.e("v", int32(1)), p.e("deleted_at", old))
	p.legacy("refused", p.e("v", int32(1)), p.e("deleted_at", old), p.e("Deleted_At", ""))
	if _, err := s.LoadRun(ctx, "served"); err != nil {
		t.Fatalf("LoadRun of the served run: %v", err)
	}
	if n, err := s.PruneDeletionMarkers(ctx, time.Now()); err != nil || n != 1 {
		t.Fatalf("prune reaped %d: %v; want the tombstone alone", n, err)
	}
	if _, err := s.LoadRun(ctx, "served"); err != nil {
		t.Errorf("LoadRun of the served run after the prune: %v", err)
	}
	if n, err := s.runs.CountDocuments(ctx, bson.M{"_id": "refused"}); n != 1 || err != nil {
		t.Errorf("the record whose deletion mark LoadRun refuses after the prune: %d, %v; want kept", n, err)
	}
	if _, err := s.LoadRun(ctx, "tombstone"); !errors.Is(err, store.ErrRunNotFound) {
		t.Errorf("LoadRun of the reaped tombstone: %v; want not found", err)
	}
}

// TestUnreadableDeletionMarkListings covers the listings and the count that
// filter in the server, on records whose deletion mark it cannot read as
// LoadRun does (a repeated deleted_at): each lists, or counts, the run LoadRun
// serves (first entry a date, last null) and leaves out the one it reads as
// deleted (first entry null, last a date), as it treats a record whose mark
// the server reads (no mark at all).
func TestUnreadableDeletionMarkListings(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, true)
	tenant, _ := store.TenantFromContext(ctx)
	now := time.Now().UTC().Truncate(time.Millisecond)
	when := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	marks := map[string]bson.D{
		"served":   {{Key: "deleted_at", Value: when}, {Key: "deleted_at", Value: nil}},
		"deleted":  {{Key: "deleted_at", Value: nil}, {Key: "deleted_at", Value: when}},
		"readable": {},
	}
	insert := func(id string, fields bson.D, mark string) {
		t.Helper()
		doc := append(bson.D{{Key: "_id", Value: id}, {Key: "tenant_id", Value: tenant}, {Key: "workflow_name", Value: "wf"}, {Key: "v", Value: int32(1)}, {Key: "created_at", Value: now}, {Key: "updated_at", Value: now}}, fields...)
		if _, err := s.runs.InsertOne(ctx, append(doc, marks[mark]...)); err != nil {
			t.Fatal(err)
		}
	}
	for mark := range marks {
		insert("alive-"+mark, bson.D{{Key: "status", Value: string(store.RunStatusRunning)}, {Key: "cred_fingerprints", Value: bson.A{"fp"}}}, mark)
		insert("warm-"+mark, bson.D{{Key: "status", Value: string(store.RunStatusPausedWaitingHuman)}, {Key: "warm_hold", Value: bson.M{"since": now, "until": now.Add(time.Hour)}}}, mark)
		insert("routable-"+mark, bson.D{{Key: "status", Value: string(store.RunStatusFinished)}, {Key: "routing_policy", Value: bson.M{"on": "finished"}}}, mark)
	}
	want := func(prefix string) []string { return []string{prefix + "readable", prefix + "served"} }
	keep := func(prefix string, ids []string) []string {
		var out []string
		for _, id := range ids {
			if strings.HasPrefix(id, prefix) {
				out = append(out, id)
			}
		}
		slices.Sort(out)
		return out
	}
	check := func(what, prefix string, ids []string, err error) {
		t.Helper()
		if got := keep(prefix, ids); err != nil || !slices.Equal(got, want(prefix)) {
			t.Errorf("%s: %v, %v; want %v", what, got, err, want(prefix))
		}
	}
	ids, err := s.ListRuns(ctx)
	check("ListRuns", "alive-", ids, err)
	ids, err = s.ListRunIDsForPurge(ctx)
	check("ListRunIDsForPurge", "alive-", ids, err)
	ids, err = s.ListAliveRunsForTeam(ctx, tenant)
	check("ListAliveRunsForTeam", "alive-", ids, err)
	runs, err := s.ListAliveRunsForCapacity(ctx)
	ids = nil
	for _, r := range runs {
		ids = append(ids, r.ID)
	}
	check("ListAliveRunsForCapacity", "alive-", ids, err)
	if n, err := s.CountAliveRunsWithCredFingerprint(ctx, "fp", ""); n != 2 || err != nil {
		t.Errorf("CountAliveRunsWithCredFingerprint: %d, %v; want 2 (the readable and the served run)", n, err)
	}
	holds, err := s.ListWarmHolds(ctx, "", now)
	ids = nil
	for _, h := range holds {
		ids = append(ids, h.RunID)
	}
	check("ListWarmHolds", "warm-", ids, err)
	ids, err = s.ListRoutableRuns(ctx, now.Add(-time.Hour), 200)
	check("ListRoutableRuns", "routable-", ids, err)
}
