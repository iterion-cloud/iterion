package mongo

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

func newIRCopyTestStore(t *testing.T) (*Store, *inMemoryBlob) {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo IR copy ledger")
	}
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	b := newInMemoryBlob()
	s, err := New(ctx, Config{URI: uri, Database: "iterion_ircopies_" + bsonNonce(t), Blob: b})
	if err != nil {
		t.Fatalf("mongo New: %v", err)
	}
	t.Cleanup(func() {
		drop, dcancel := mongotest.TeardownCtx()
		defer dcancel()
		_ = s.db.Drop(drop)
		_ = s.Close(drop)
	})
	return s, b
}

func TestIRCopyLedger_MongoConformance(t *testing.T) {
	storetest.RunIRCopyLedgerConformance(t, func(t *testing.T) store.IRCopyLedger {
		s, _ := newIRCopyTestStore(t)
		return s
	})
}

// A content id is recorded before its object is written. Red when the put
// writes the object first, or writes it although its record failed: a copy
// the reaper never sees would stay in the bucket until its run is deleted.
func TestPutIRBlob_RecordsAContentIDBeforeItsObject(t *testing.T) {
	s, b := newIRCopyTestStore(t)
	ctx := context.Background()
	c := storetest.IRCopyFixture("run-put", 1, time.Now())
	key, err := s.PutIRBlob(ctx, c.ID, []byte(`{"ir":1}`))
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	if key != c.StorageKey {
		t.Fatalf("key %q, want %q", key, c.StorageKey)
	}
	if got, err := s.ReferenceIRCopy(ctx, c.ID, time.Now()); err != nil || got != store.IRCopyReferenced {
		t.Fatalf("the put recorded no copy: %v, %v", got, err)
	}

	// A record that fails leaves no object behind.
	dup := storetest.IRCopyFixture("run-put", 2, time.Now())
	if err := s.RecordIRCopy(ctx, dup); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutIRBlob(ctx, dup.ID, []byte(`{"ir":2}`)); !errors.Is(err, store.ErrIRCopyExists) {
		t.Fatalf("a put whose record failed answered %v, want ErrIRCopyExists", err)
	}
	if _, ok := b.data[dup.StorageKey]; ok {
		t.Fatal("a put whose record failed wrote its object anyway")
	}

	// A bundle snapshot and a frozen program are no copies: not recorded.
	for _, id := range []string{"run-put-bundle-" + strings.Repeat("c", 64), "run-put-bundle-program-" + strings.Repeat("d", 64)} {
		if _, err := s.PutIRBlob(ctx, id, []byte(`{}`)); err != nil {
			t.Fatalf("put %s: %v", id, err)
		}
		if got, err := s.ReferenceIRCopy(ctx, id, time.Now()); err != nil || got != store.IRCopyUnknown {
			t.Fatalf("%s was recorded as an IR copy: %v, %v", id, got, err)
		}
	}
}

// The reaper deletes the object a record names only when the key is that
// content id's own, and a missing object is no error. Red when a record
// naming another object deletes it.
func TestDeleteIRCopyObject_DeletesOnlyTheCopysOwnObject(t *testing.T) {
	s, b := newIRCopyTestStore(t)
	ctx := context.Background()
	c := storetest.IRCopyFixture("run-del", 1, time.Now())
	if _, err := s.PutIRBlob(ctx, c.ID, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	program := "run-del-bundle-program-" + strings.Repeat("e", 64)
	programKey, err := s.PutIRBlob(ctx, program, []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	forged := c
	forged.StorageKey = programKey
	if err := s.DeleteIRCopyObject(ctx, forged); err == nil {
		t.Fatal("a record naming the frozen program's key was accepted")
	}
	if _, ok := b.data[programKey]; !ok {
		t.Fatal("a forged record deleted the frozen program")
	}
	if err := s.DeleteIRCopyObject(ctx, c); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, ok := b.data[c.StorageKey]; ok {
		t.Fatal("the copy's object is still there")
	}
	if err := s.DeleteIRCopyObject(ctx, c); err != nil {
		t.Fatalf("deleting a missing object is not idempotent: %v", err)
	}
}
