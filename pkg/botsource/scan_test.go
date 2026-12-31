package botsource

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// The migration scans read every tenant's live rows sorted by id, and
// visit every retained snapshot under its row's id — a deleted row's
// included; a snapshot this store did not write fails the scan rather than
// being read under a guessed row.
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

	var got []string
	if err := EachVersion(ctx, st.versions, func(s BotSource) error {
		got = append(got, fmt.Sprintf("%s:%d", s.ID, s.Version))
		return nil
	}); err != nil {
		t.Fatalf("EachVersion: %v", err)
	}
	want := map[string]bool{a.ID + ":1": true, a.ID + ":2": true, b.ID + ":1": true, p.ID + ":1": true, gone.ID + ":1": true}
	if len(got) != len(want) {
		t.Fatalf("EachVersion visited %v, want %v", got, want)
	}
	for _, g := range got {
		if !want[g] {
			t.Fatalf("EachVersion visited %v, want %v", got, want)
		}
	}

	stop := errors.New("stop")
	visits := 0
	if err := EachVersion(ctx, st.versions, func(BotSource) error { visits++; return stop }); !errors.Is(err, stop) || visits != 1 {
		t.Fatalf("a visit that fails: err %v after %d visit(s), want its error after the first", err, visits)
	}

	if _, err := st.versions.InsertOne(ctx, bson.M{"_id": "stray", "tenant_id": "team-1", "version": 3}); err != nil {
		t.Fatal(err)
	}
	if err := EachVersion(ctx, st.versions, func(BotSource) error { return nil }); err == nil {
		t.Fatal("EachVersion visited a snapshot whose _id names no row and version")
	}
}

// A scan of the history holds the snapshot it visits and the cursor's
// batch, never the history whole: a row whose many retained versions each
// carry a large file is visited with the heap grown by far less than
// those versions weigh.
func TestMongoEachVersionHoldsOneSnapshotAtATime(t *testing.T) {
	st, ctx, t1, _ := newMongoStoreForTest(t)
	const versions, fileBytes = 64, 1 << 20
	seedHeavyHistory(t, st, t1, versions, fileBytes)

	heap := func() int64 {
		runtime.GC()
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return int64(ms.HeapAlloc)
	}
	base, peak, visited := heap(), int64(0), 0
	if err := EachVersion(ctx, st.versions, func(BotSource) error {
		visited++
		peak = max(peak, heap())
		return nil
	}); err != nil {
		t.Fatalf("EachVersion: %v", err)
	}
	if visited != versions {
		t.Fatalf("visited %d snapshots, want %d", visited, versions)
	}
	whole := int64(versions * fileBytes)
	grown := peak - base
	t.Logf("history %d MiB, heap grown by %d MiB at most during the scan", whole>>20, grown>>20)
	if grown > whole/2 {
		t.Fatalf("the heap grew by %d MiB during the scan of a %d MiB history: the scan holds the history whole", grown>>20, whole>>20)
	}
}

// A scan of the live rows holds the row it visits and the cursor's batch,
// never the store whole: rows that each carry a large file are visited
// with the heap grown by far less than those rows weigh.
func TestMongoEachRowHoldsOneRowAtATime(t *testing.T) {
	st, ctx, t1, _ := newMongoStoreForTest(t)
	const rows, fileBytes = 64, 1 << 20
	for i := range rows {
		src := validSource("team-1", fmt.Sprintf("heavy-%02d", i))
		src.Files["prompts/big.md"] = randomHex(t, fileBytes)
		if _, err := st.Create(t1, src); err != nil {
			t.Fatal(err)
		}
	}
	heap := func() int64 {
		runtime.GC()
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return int64(ms.HeapAlloc)
	}
	base, peak, visited := heap(), int64(0), 0
	if err := EachRow(ctx, st.coll, func(BotSource) error {
		visited++
		peak = max(peak, heap())
		return nil
	}); err != nil {
		t.Fatalf("EachRow: %v", err)
	}
	if visited != rows {
		t.Fatalf("visited %d rows, want %d", visited, rows)
	}
	whole := int64(rows * fileBytes)
	grown := peak - base
	t.Logf("rows %d MiB, heap grown by %d MiB at most during the scan", whole>>20, grown>>20)
	if grown > whole/2 {
		t.Fatalf("the heap grew by %d MiB during the scan of %d MiB of rows: the scan holds the rows whole", grown>>20, whole>>20)
	}
}

// randomHex is n bytes of random hex text.
func randomHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n/2)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// seedHeavyHistory writes one row versions times, each version carrying
// a distinct random file of fileBytes, so its history holds versions
// snapshots.
func seedHeavyHistory(t *testing.T, st *MongoStore, ctx context.Context, versions, fileBytes int) {
	t.Helper()
	body := func() string {
		b := make([]byte, fileBytes/2)
		if _, err := rand.Read(b); err != nil {
			t.Fatal(err)
		}
		return hex.EncodeToString(b)
	}
	src := validSource("team-1", "heavy")
	src.Files["prompts/big.md"] = body()
	row, err := st.Create(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < versions; i++ {
		row.Files = map[string]string{MainBotFile: src.Files[MainBotFile], "prompts/big.md": body()}
		if row, err = st.Update(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
}
