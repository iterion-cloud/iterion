package store_test

import (
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

func TestMemIRCopyLedger_Conformance(t *testing.T) {
	storetest.RunIRCopyLedgerConformance(t, func(*testing.T) store.IRCopyLedger { return store.NewMemIRCopyLedger() })
}

// The reaper deletes the object a record names only when the key is that
// content id's own object. Red when a record naming another object — a
// frozen program, a bundle snapshot, another run's copy, a key outside the
// IR key space — passes the check.
func TestCheckIRCopyKey_RefusesAKeyThatIsNotItsOwnObject(t *testing.T) {
	c := storetest.IRCopyFixture("run-x", 1, time.Now())
	if err := store.CheckIRCopyKey(c); err != nil {
		t.Fatalf("a copy's own key refused: %v", err)
	}
	scoped := c
	scoped.StorageKey = "run-data-v1/t1/run-x/inc-1/ir/" + c.ID + ".json"
	if err := store.CheckIRCopyKey(scoped); err == nil {
		t.Fatal("a scoped key passed the check although the blob delete refuses it: such a record would fail on every pass")
	}
	other := storetest.IRCopyFixture("run-y", 2, time.Now())
	for name, bad := range map[string]store.IRCopy{
		"a frozen program":         {ID: "run-x-bundle-program-" + strings.Repeat("a", 64), RunID: "run-x", StorageKey: "ir/run-x-bundle-program-" + strings.Repeat("a", 64) + ".json"},
		"a bundle snapshot":        {ID: "run-x-bundle-" + strings.Repeat("b", 64), RunID: "run-x", StorageKey: "ir/run-x-bundle-" + strings.Repeat("b", 64) + ".json"},
		"the run's legacy IR":      {ID: c.ID, RunID: "run-x", StorageKey: "ir/run-x.json"},
		"another run's copy":       {ID: c.ID, RunID: "run-x", StorageKey: other.StorageKey},
		"another run named":        {ID: c.ID, RunID: "run-y", StorageKey: c.StorageKey},
		"an artifact":              {ID: c.ID, RunID: "run-x", StorageKey: "artifacts/run-x/" + c.ID + ".json"},
		"a prefix of the key":      {ID: c.ID, RunID: "run-x", StorageKey: "ir/"},
		"a key past its own":       {ID: c.ID, RunID: "run-x", StorageKey: c.StorageKey + ".bak"},
		"a scope that is no scope": {ID: c.ID, RunID: "run-x", StorageKey: "logs/x/ir/" + c.ID + ".json"},
	} {
		if err := store.CheckIRCopyKey(bad); err == nil {
			t.Errorf("%s passed the key check: %+v", name, bad)
		}
	}
}

func TestIRContentRunID(t *testing.T) {
	c := storetest.IRCopyFixture("run-with-dashes-1", 3, time.Now())
	if run, ok := store.IRContentRunID(c.ID); !ok || run != "run-with-dashes-1" {
		t.Fatalf("IRContentRunID(%q) = %q, %v", c.ID, run, ok)
	}
	for _, id := range []string{"run-x", "run-x-bundle-" + strings.Repeat("a", 64), "run-x-bundle-ir-" + strings.Repeat("a", 64), c.ID + "0"} {
		if _, ok := store.IRContentRunID(id); ok {
			t.Errorf("%q read as an IR content id", id)
		}
	}
}
