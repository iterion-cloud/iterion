package dispatcher

import (
	"context"
	"flag"
	"os"
	"path/filepath"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

var updateSubbotLegacyGolden = flag.Bool("update-subbot-legacy-golden", false, "rewrite testdata/subbot_legacy_child.golden from this tree")

// subbotBirthRequest is the subbot node the sub-bot birth tests run:
// child.bot of the dispatcher, through its heartbeat store
// (subbotRunnerForDispatch), recorded under its reattach key, on a var of
// its own.
func subbotBirthRequest(dir string) runtime.SubbotRequest {
	return runtime.SubbotRequest{Source: "child.bot", ParentRunID: "parent", NodeID: "child", ReattachKey: "child", WorkDir: dir, Vars: map[string]any{"target": "prod"}}
}

// onlyChildOf is the one run of st other than parent.
func onlyChildOf(t *testing.T, ctx context.Context, st store.RunStore) string {
	t.Helper()
	ids, err := st.ListRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var child []string
	for _, id := range ids {
		if id != "parent" {
			child = append(child, id)
		}
	}
	if len(child) != 1 {
		t.Fatalf("the store holds runs %v, want parent and one child", ids)
	}
	return child[0]
}

// TestSubbotChildKeepsTheLegacyRecord is the legacy-equivalence witness of
// the sub-bot birth's move to the birth port (ADR-181 D3, Exact P7a): on a
// store whose policy births legacy, a child the dispatcher, through its
// heartbeat store (subbotRunnerForDispatch) births from its launch preimage
// through the lease seam leaves the run directory, record, events and record
// writes (cas_version) the reserved creation-spec birth left, and its parent
// the same writes: testdata/subbot_legacy_child.golden, generated with
// -update-subbot-legacy-golden on the tree before the move, byte for byte
// once a birth's minted values are masked (storetest.NormalizedRunFiles).
func TestSubbotChildKeepsTheLegacyRecord(t *testing.T) {
	// Resolved before the adapter moves the working directory.
	golden, err := filepath.Abs(filepath.Join("testdata", "subbot_legacy_child.golden"))
	if err != nil {
		t.Fatal(err)
	}
	st, run, dir := heartbeatParentAdapter(t)
	if _, err := store.CreateRunWithValueFormat(t.Context(), st, store.RunCreateSpec{ID: "parent", WorkflowName: "parent", Format: store.LegacyValueFormat}); err != nil {
		t.Fatal(err)
	}
	ctx, err := store.WithRunValueFormat(t.Context(), store.RunValueFormat{RunID: "parent", Format: store.LegacyValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := run(ctx, subbotBirthRequest(dir)); err != nil {
		t.Fatalf("the child of a legacy parent: %v", err)
	}
	child := onlyChildOf(t, t.Context(), st)
	got := storetest.NormalizedRunFiles(t, st.Root(), child, child, "<child>", dir, "<dir>") +
		storetest.NormalizedRunFiles(t, st.Root(), "parent", child, "<child>", dir, "<dir>")
	if *updateSubbotLegacyGolden {
		if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("the legacy child's files differ from the reserved creation-spec birth's (%s):\n--- got\n%s\n--- want\n%s", golden, got, want)
	}
}

// heartbeatParentAdapter is reviewParentAdapter with the dispatcher's
// heartbeat decorator around the store its subbot runner births through, as
// the engine runner wires it (newHeartbeatStore): the child is born through
// the port of the store the heartbeat decorates.
func heartbeatParentAdapter(t *testing.T) (store.RunStore, runtime.SubbotRunner, string) {
	t.Helper()
	st, _, dir := reviewParentAdapter(t)
	run := subbotRunnerForDispatch(filepath.Join(dir, "parent.bot"), st.Root(), dir, newHeartbeatStore(st, func(string) {}), nil, nil, iterlog.Nop())
	return st, run, dir
}
