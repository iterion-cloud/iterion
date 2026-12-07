package orgsweep

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The purge reads each run through the read door (store.ObserveRunFrom) and
// deletes it under the binding that read observed.

// orgWithRuns seeds, in a memory identity store, an org past its grace with
// one team whose runs runs holds. It returns the store, the org and its teams.
func orgWithRuns(t *testing.T, runs *fakeRunStore, team string, runIDs ...string) (*identity.MemoryStore, identity.Org, []identity.Team) {
	t.Helper()
	st := identity.NewMemoryStore()
	org := pendingOrg(t, st, "org-door", team)
	for _, id := range runIDs {
		runs.addRun(id, team, 1)
	}
	teams, err := st.ListTeamsByOrg(context.Background(), org.ID)
	if err != nil {
		t.Fatal(err)
	}
	return st, org, teams
}

// TestPurgeReadsAndDeletesEachRunUnderTheObservedBinding: no load the purge
// makes is bare, and every delete is made under the binding of the run's own
// birth.
func TestPurgeReadsAndDeletesEachRunUnderTheObservedBinding(t *testing.T) {
	runs := newFakeRunStore()
	st, org, teams := orgWithRuns(t, runs, "team-door", "r-1", "r-2")
	p := &Purger{Store: st, Runs: runs, Cascade: cascadeMustNotRun(t)}
	n, err := p.purgeRuns(context.Background(), org, teams)
	if err != nil || n != 2 {
		t.Fatalf("purgeRuns = (%d, %v), want 2 deleted", n, err)
	}
	if runs.bareLoads != 0 {
		t.Fatalf("the purge made %d bare load(s): a run is read through the door, under the binding of an observed header", runs.bareLoads)
	}
	if len(runs.deleteBindings) != 2 {
		t.Fatalf("the purge made %d delete(s), want 2", len(runs.deleteBindings))
	}
	for _, birth := range runs.deleteBindings {
		if !strings.HasPrefix(birth, "birth-r-") {
			t.Fatalf("a delete was made under the binding of %q, or bare: each delete carries the binding of the run it read", birth)
		}
	}
}

// TestPurgeDeletesNoRunBornAgainBeforeItsDelete: a run is born again under
// its ID between the purge's judgment of it and its delete. The delete under
// the binding of the run that was judged refuses the successor, which keeps
// its record and its blobs; the pass is withheld on it.
func TestPurgeDeletesNoRunBornAgainBeforeItsDelete(t *testing.T) {
	runs := newFakeRunStore()
	st, org, teams := orgWithRuns(t, runs, "team-door", "r-reborn")
	runs.afterLoad = func(id string) { runs.births[id] = "birth-successor-" + id }
	p := &Purger{Store: st, Runs: runs, Cascade: cascadeMustNotRun(t)}
	n, err := p.purgeRuns(context.Background(), org, teams)
	if n != 0 || err == nil || !strings.Contains(err.Error(), "r-reborn") {
		t.Fatalf("purgeRuns = (%d, %v), want the pass withheld on r-reborn", n, err)
	}
	if !errors.Is(err, store.ErrRunDataIdentityChanged) {
		t.Fatalf("the withheld pass names %v, want the store's refusal of the successor (ErrRunDataIdentityChanged)", err)
	}
	if got := runs.runsOf("team-door"); got != 1 {
		t.Fatalf("the successor's record was deleted: %d run(s) left, want 1", got)
	}
	if got := runs.objects(); got != 1 {
		t.Fatalf("the successor's blobs were deleted: %d object(s) left, want 1", got)
	}
}
