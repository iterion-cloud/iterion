package orgsweep

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/log"
)

// unnamedRowsStore is the fake run store whose listing answers, beside the
// tenant's runs, rows no delete can take.
type unnamedRowsStore struct {
	*fakeRunStore
	rows []string
}

type unnamedRowsError struct{ rows []string }

func (e *unnamedRowsError) Error() string            { return "rows name no run: " + strings.Join(e.rows, ", ") }
func (e *unnamedRowsError) UnnamedRunRows() []string { return e.rows }

func (s *unnamedRowsStore) ListRunIDsForPurge(ctx context.Context) ([]string, error) {
	ids, err := s.fakeRunStore.ListRunIDsForPurge(ctx)
	if err != nil {
		return nil, err
	}
	return ids, &unnamedRowsError{rows: s.rows}
}

// TestPurgeRunsCountsRowsNoDeleteCanTakeAsFailures: a team's listing that
// names, beside its runs, rows no delete can take goes on: every listed run
// is deleted with its objects, and the rows withhold the pass as a run whose
// delete failed would, named. ForceSweep sweeps past them, naming them in
// its warning.
func TestPurgeRunsCountsRowsNoDeleteCanTakeAsFailures(t *testing.T) {
	for _, forced := range []bool{false, true} {
		name := "unforced"
		if forced {
			name = "forced"
		}
		t.Run(name, func(t *testing.T) {
			st := identity.NewMemoryStore()
			org := pendingOrg(t, st, "org-unnamed", "team-u")
			fake := newFakeRunStore()
			fake.addRun("r-1", "team-u", 2)
			runs := &unnamedRowsStore{fakeRunStore: fake, rows: []string{`_id {"$numberLong":"7"} (BSON 64-bit integer)`}}
			var logs bytes.Buffer
			p := &Purger{Store: st, Runs: runs, Logger: log.New(log.LevelInfo, &logs), ForceSweep: map[string]bool{org.ID: forced}}
			teams, err := st.ListTeamsByOrg(context.Background(), org.ID)
			if err != nil {
				t.Fatal(err)
			}
			n, err := p.purgeRuns(context.Background(), org, teams)
			if n != 1 || fake.objects() != 0 {
				t.Fatalf("the pass deleted %d run(s), %d object(s) left; want the listed run deleted with its objects", n, fake.objects())
			}
			if !strings.Contains(logs.String(), runs.rows[0]) {
				t.Fatalf("the unnamed row is not named in the log:\n%s", logs.String())
			}
			if forced {
				if err != nil {
					t.Fatalf("the forced pass = %v, want it to sweep past the unnamed rows", err)
				}
				if !strings.Contains(logs.String(), ForceSweepEnv) {
					t.Fatalf("the forced pass does not warn that it sweeps past the rows:\n%s", logs.String())
				}
				return
			}
			var unnamed unnamedRunRows
			if !errors.As(err, &unnamed) || !strings.Contains(err.Error(), "team-u") || !strings.Contains(err.Error(), "withheld") {
				t.Fatalf("the unforced pass = %v, want it withheld on the unnamed rows of team-u", err)
			}
		})
	}
}

// A listing error that names no unnamed rows still stops the pass before any
// delete: the listing it came with is no listing.
func TestPurgeRunsStopsOnAListingError(t *testing.T) {
	st := identity.NewMemoryStore()
	org := pendingOrg(t, st, "org-listfail", "team-l")
	fake := newFakeRunStore()
	fake.addRun("r-1", "team-l", 1)
	runs := &failingListStore{fakeRunStore: fake, err: errors.New("mongo: cursor died")}
	p := &Purger{Store: st, Runs: runs, ForceSweep: map[string]bool{org.ID: true}}
	teams, err := st.ListTeamsByOrg(context.Background(), org.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := p.purgeRuns(context.Background(), org, teams); n != 0 || !errors.Is(err, runs.err) || len(fake.attempts) != 0 {
		t.Fatalf("purgeRuns over a failed listing = (%d, %v) after %v delete(s), want the listing's error and no delete, forced or not", n, err, fake.attempts)
	}
}

type failingListStore struct {
	*fakeRunStore
	err error
}

func (s *failingListStore) ListRunIDsForPurge(context.Context) ([]string, error) {
	return []string{"r-1"}, s.err
}
