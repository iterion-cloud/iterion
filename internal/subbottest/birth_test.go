package subbottest

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestOnlyChildOfNamesTheRunBesideItsParent pins the reading every sub-bot
// birth scenario takes its child from: the one run of the store other than
// "parent", whatever order the store lists them in.
func TestOnlyChildOfNamesTheRunBesideItsParent(t *testing.T) {
	for _, order := range [][]string{{"parent", "a-child"}, {"z-child", "parent"}} {
		st, err := store.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range order {
			if _, err := st.CreateRun(t.Context(), id, id, nil); err != nil {
				t.Fatal(err)
			}
		}
		want := order[0]
		if want == "parent" {
			want = order[1]
		}
		if got := OnlyChildOf(t, t.Context(), st); got != want {
			t.Errorf("OnlyChildOf over %v = %q, want %q", order, got, want)
		}
	}
}

// TestBirthRequestNamesTheParentsChildNode pins the subbot node the
// scenarios run: child.bot in the work directory, a child of "parent" under
// its reattach key.
func TestBirthRequestNamesTheParentsChildNode(t *testing.T) {
	req := BirthRequest("/work")
	if req.Source != "child.bot" || req.ParentRunID != "parent" || req.NodeID != "child" || req.ReattachKey != "child" || req.WorkDir != "/work" || req.Vars["target"] != "prod" {
		t.Fatalf("BirthRequest(/work) = %+v", req)
	}
}
