package subbottest

import (
	"context"
	"errors"
	"flag"
	"os"
	"reflect"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

var updateLegacyGolden = flag.String("update-subbot-legacy-golden", "", "write the legacy child's normalized files to this path instead of comparing them with the launcher's subbotLegacyChildGolden")

// Launcher is one launch surface's sub-bot runner, as the sub-bot birth
// scenarios of this package drive it. Each of runview, `iterion run` (cli),
// the cloud runner and the dispatcher passes its own, so each scenario is
// witnessed on every surface that births a child.
type Launcher struct {
	// Adapter returns a fresh store, the surface's sub-bot runner over it,
	// and the work directory holding child.bot, a one-node workflow that
	// outputs {"ok": true}.
	Adapter func(t *testing.T) (store.RunStore, runtime.SubbotRunner, string)
	// LineageRefused is runview.ErrSubbotLineageRefused. runview's own tests
	// import this package, so it cannot import runview.
	LineageRefused error
}

// requireLineageRefused stops a scenario whose launcher names no lineage
// refusal: a nil want reads as "the birth succeeds".
func (l Launcher) requireLineageRefused(t *testing.T) {
	t.Helper()
	if l.LineageRefused == nil {
		t.Fatal("the launcher names no LineageRefused sentinel (runview.ErrSubbotLineageRefused)")
	}
}

// BirthRequest is the subbot node the sub-bot birth scenarios run: child.bot
// in dir, recorded under its reattach key, on a var of its own.
func BirthRequest(dir string) runtime.SubbotRequest {
	return runtime.SubbotRequest{Source: "child.bot", ParentRunID: "parent", NodeID: "child", ReattachKey: "child", WorkDir: dir, Vars: map[string]any{"target": "prod"}}
}

// OnlyChildOf is the one run of st other than parent.
func OnlyChildOf(t *testing.T, ctx context.Context, st store.RunStore) string {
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

// ChildKeepsTheLegacyRecord is the legacy-equivalence witness of the sub-bot
// birth's move to the birth port (ADR-181 D3, Exact P7a): on a store whose
// policy births legacy, a child l births from its launch preimage through
// the lease seam leaves the run directory, record, events and record writes
// (cas_version) the reserved creation-spec birth left, and its parent the
// same writes: golden, the launcher's own, generated with
// -update-subbot-legacy-golden on the tree before the move, byte for byte
// once a birth's minted values are masked (storetest.NormalizedRunFiles).
func ChildKeepsTheLegacyRecord(t *testing.T, l Launcher, golden string) {
	st, run, dir := l.Adapter(t)
	if _, err := store.CreateRunWithValueFormat(t.Context(), st, store.RunCreateSpec{ID: "parent", WorkflowName: "parent", Format: store.LegacyValueFormat}); err != nil {
		t.Fatal(err)
	}
	ctx, err := store.WithRunValueFormat(t.Context(), store.RunValueFormat{RunID: "parent", Format: store.LegacyValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := run(ctx, BirthRequest(dir)); err != nil {
		t.Fatalf("the child of a legacy parent: %v", err)
	}
	child := OnlyChildOf(t, t.Context(), st)
	got := storetest.NormalizedRunFiles(t, st.Root(), child, child, "<child>", dir, "<dir>") +
		storetest.NormalizedRunFiles(t, st.Root(), "parent", child, "<child>", dir, "<dir>")
	if *updateLegacyGolden != "" {
		if err := os.WriteFile(*updateLegacyGolden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if got != golden {
		t.Fatalf("the legacy child's files differ from the reserved creation-spec birth's (subbotLegacyChildGolden):\n--- got\n%s\n--- want\n%s", got, golden)
	}
}

// OriginalParentBinding drives l's child birth across the parent's presence,
// its value-format binding (absent, its own, a foreign run's, a format other
// than its record's) and a cancelled context: a refusal creates no child and
// leaves the parent's record as it was; the bound legacy parent's child runs.
func OriginalParentBinding(t *testing.T, l Launcher) {
	l.requireLineageRefused(t)
	for _, tc := range []struct {
		name                   string
		present, bound, cancel bool
		format                 store.ValueFormat
		boundID                string
		want                   error
	}{
		{"present-unbound-legacy", true, false, false, 1, "", store.ErrValueFormatCapability},
		{"present-bound-legacy", true, true, false, 1, "parent", nil},
		{"absent-bound-legacy", false, true, false, 1, "parent", store.ErrChildParentUnreadable},
		{"absent-unbound-legacy", false, false, false, 1, "", store.ErrValueFormatCapability},
		{"present-bound-exact", true, true, false, 2, "parent", l.LineageRefused},
		{"foreign-binding", true, true, false, 1, "foreign", store.ErrValueFormatChanged},
		{"cancelled-bound-legacy", true, true, true, 1, "parent", context.Canceled},
		{"empty-parent-unbound", false, false, false, 1, "", store.ErrValueFormatCapability},
		{"empty-parent-bound", true, true, false, 1, "parent", store.ErrValueFormatChanged},
		{"changed-parent-current-exact", true, true, false, 2, "parent", store.ErrValueFormatChanged},
		{"changed-parent-original-exact", true, true, false, 1, "parent", store.ErrValueFormatChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, run, dir := l.Adapter(t)
			const parentID = "parent"
			var original *store.Run
			if tc.present {
				if _, e := store.CreateRunWithValueFormat(t.Context(), st, store.RunCreateSpec{ID: parentID, WorkflowName: "parent", Format: tc.format}); e != nil {
					t.Fatal(e)
				}
				var e error
				original, e = st.LoadRun(t.Context(), parentID)
				if e != nil {
					t.Fatal(e)
				}
			}
			ctx := t.Context()
			if tc.bound {
				var e error
				boundFormat := tc.format
				if tc.name == "changed-parent-current-exact" {
					boundFormat = 1
				}
				if tc.name == "changed-parent-original-exact" {
					boundFormat = 2
				}
				ctx, e = store.WithRunValueFormat(ctx, store.RunValueFormat{RunID: tc.boundID, Format: boundFormat})
				if e != nil {
					t.Fatal(e)
				}
			}
			if tc.cancel {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			requestParentID := parentID
			if tc.name == "empty-parent-unbound" || tc.name == "empty-parent-bound" {
				requestParentID = ""
			}
			out, e := run(ctx, runtime.SubbotRequest{Source: "child.bot", ParentRunID: requestParentID, NodeID: "child", ReattachKey: "child", WorkDir: dir})
			ids, le := st.ListRuns(t.Context())
			if le != nil {
				t.Fatal(le)
			}
			if tc.want != nil {
				if !errors.Is(e, tc.want) {
					t.Errorf("ORIGINAL_PARENT_ADOPTED error=%v want=%v out=%v rows=%v", e, tc.want, out, ids)
				}
				wantRows := 0
				if tc.present {
					wantRows = 1
				}
				if len(ids) != wantRows {
					t.Errorf("REFUSAL_CREATED_CHILD rows=%v", ids)
				}
				if tc.present {
					got, le := st.LoadRun(t.Context(), parentID)
					if le != nil {
						t.Fatal(le)
					}
					if !reflect.DeepEqual(got, original) {
						t.Errorf("REFUSAL_CHANGED_PARENT original=%v now=%v", original.SubbotChildren, got.SubbotChildren)
					}
				}
			} else {
				wantRows := 1
				if tc.present {
					wantRows = 2
				}
				if e != nil || len(ids) != wantRows || out["ok"] != true {
					t.Fatalf("BOUND_LEGACY_REFUSED err=%v out=%v rows=%v", e, out, ids)
				}
			}
		})
	}
}
