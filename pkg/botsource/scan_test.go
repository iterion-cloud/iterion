package botsource

import (
	"fmt"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// The migration scans read every tenant's live rows sorted by id, and
// every retained snapshot under its row's id — a deleted row's included —
// sorted by row id then version; a snapshot this store did not write
// fails the scan rather than being read under a guessed row.
func TestMongoScansReadEveryTenantsRowsAndSnapshots(t *testing.T) {
	st, ctx, t1, t2 := newMongoStoreForTest(t)
	platform := store.WithTenant(ctx, PlatformTenantID)

	a, err := st.Create(t1, validSource("team-1", "alpha"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := st.Create(t2, validSource("team-2", "beta"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := st.Create(platform, validSource(PlatformTenantID, "native"))
	if err != nil {
		t.Fatal(err)
	}
	a.Files = map[string]string{MainBotFile: validSource("team-1", "alpha").Files[MainBotFile] + "\n"}
	if a, err = st.Update(t1, a); err != nil {
		t.Fatal(err)
	}
	gone, err := st.Create(t2, validSource("team-2", "gone"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Delete(t2, gone.ID, gone.Version); err != nil {
		t.Fatal(err)
	}

	rows, err := ScanRows(ctx, st.coll)
	if err != nil {
		t.Fatalf("ScanRows: %v", err)
	}
	live := map[string]BotSource{a.ID: a, b.ID: b, p.ID: p}
	if len(rows) != len(live) {
		t.Fatalf("ScanRows read %d rows, want %d (every tenant, the deleted one gone)", len(rows), len(live))
	}
	for i, r := range rows {
		if i > 0 && rows[i-1].ID >= r.ID {
			t.Fatalf("ScanRows is not sorted by id: %s before %s", rows[i-1].ID, r.ID)
		}
		want, ok := live[r.ID]
		if !ok || r.TenantID != want.TenantID || r.Slug != want.Slug || r.Version != want.Version || Digest(r.Files) != Digest(want.Files) {
			t.Fatalf("ScanRows read %+v, want the stored row %+v", r, want)
		}
	}

	snaps, err := ScanVersions(ctx, st.versions)
	if err != nil {
		t.Fatalf("ScanVersions: %v", err)
	}
	var got []string
	for i, s := range snaps {
		if i > 0 && (snaps[i-1].ID > s.ID || (snaps[i-1].ID == s.ID && snaps[i-1].Version >= s.Version)) {
			t.Fatalf("ScanVersions is not sorted by row id then version: %s:%d before %s:%d", snaps[i-1].ID, snaps[i-1].Version, s.ID, s.Version)
		}
		got = append(got, fmt.Sprintf("%s:%d", s.ID, s.Version))
	}
	want := map[string]bool{a.ID + ":1": true, a.ID + ":2": true, b.ID + ":1": true, p.ID + ":1": true, gone.ID + ":1": true}
	if len(got) != len(want) {
		t.Fatalf("ScanVersions read %v, want %v", got, want)
	}
	for _, g := range got {
		if !want[g] {
			t.Fatalf("ScanVersions read %v, want %v", got, want)
		}
	}

	if _, err := st.versions.InsertOne(ctx, bson.M{"_id": "stray", "tenant_id": "team-1", "version": 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := ScanVersions(ctx, st.versions); err == nil {
		t.Fatal("ScanVersions read a snapshot whose _id names no row and version")
	}
}
