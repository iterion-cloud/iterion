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

// vanishAt is when a run disappears under its ID during the purge's step on
// it: before the purge judged it, or right after.
type vanishAt string

const (
	beforeJudgment vanishAt = "before the judgment"
	afterJudgment  vanishAt = "after the judgment"
)

// vanishingRunStore is the real filesystem store under the purge's RunStore,
// where the run is deleted for real, tombstone and all, at point during the
// purge's step on it. It holds the store as a store.RunStore, so the door
// observes the run's header through the witness's own ObserveRunDataHeader.
type vanishingRunStore struct {
	store.RunStore
	t     *testing.T
	fs    *store.FilesystemRunStore
	id    string
	at    vanishAt
	gone  bool
	loads int
}

func (s *vanishingRunStore) ListRunIDsForPurge(ctx context.Context) ([]string, error) {
	return s.fs.ListRuns(ctx)
}

func (s *vanishingRunStore) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	if id == s.id && s.at == beforeJudgment {
		s.vanish()
	}
	return s.fs.ObserveRunDataHeader(ctx, id)
}

func (s *vanishingRunStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	r, err := s.fs.LoadRun(ctx, id)
	if id == s.id {
		s.loads++
		if err == nil && s.at == afterJudgment {
			s.vanish()
		}
	}
	return r, err
}

// DeleteDecidedRun is the store's decided delete, reached through the
// witness: the purge finishes a deletion the door refused through it.
func (s *vanishingRunStore) DeleteDecidedRun(ctx context.Context, id string) (bool, error) {
	return s.fs.DeleteDecidedRun(ctx, id)
}

// vanish deletes the run for real, once.
func (s *vanishingRunStore) vanish() {
	s.t.Helper()
	if s.gone {
		return
	}
	s.gone = true
	if err := s.fs.DeleteRun(context.Background(), s.id); err != nil {
		s.t.Fatalf("delete %s %s: %v", s.id, s.at, err)
	}
}

// TestPurgeRunGoneDuringItsStepIsNoFailure: a run the listing named is
// deleted by another authority during the purge's step on it, before the
// judgment or right after it. Nothing of it was deleted by the purge and
// nothing failed: the step reports nothing deleted, and the pass goes on.
func TestPurgeRunGoneDuringItsStepIsNoFailure(t *testing.T) {
	for _, at := range []vanishAt{beforeJudgment, afterJudgment} {
		t.Run(string(at), func(t *testing.T) {
			ctx := context.Background()
			fs, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fs.CreateRun(ctx, "r-gone", "wf", nil); err != nil {
				t.Fatal(err)
			}
			if err := fs.UpdateRunStatus(ctx, "r-gone", store.RunStatusFinished, ""); err != nil {
				t.Fatal(err)
			}
			runs := &vanishingRunStore{RunStore: fs, t: t, fs: fs, id: "r-gone", at: at}
			st := identity.NewMemoryStore()
			org := pendingOrg(t, st, "org-door", "team-door")
			teams, err := st.ListTeamsByOrg(ctx, org.ID)
			if err != nil {
				t.Fatal(err)
			}
			p := &Purger{Store: st, Runs: runs, Cascade: cascadeMustNotRun(t)}
			n, err := p.purgeRuns(ctx, org, teams)
			if err != nil || n != 0 {
				t.Fatalf("purgeRuns over a run gone %s = (%d, %v), want (0, nil): a vanished run is no failure and no deletion", at, n, err)
			}
			if !runs.gone {
				t.Fatalf("fixture: the run never vanished %s (loads %d)", at, runs.loads)
			}
			if _, err := fs.LoadRun(ctx, "r-gone"); !errors.Is(err, store.ErrRunDeleted) {
				t.Fatalf("fixture: r-gone reads %v, want the tombstone", err)
			}
		})
	}
}
