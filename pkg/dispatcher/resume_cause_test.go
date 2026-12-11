package dispatcher

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The dispatcher's retry re-drives the prior run's park, as the platform
// does: an orphan its probe promoted is a recovery, a capacity park a
// capacity retry — the causes a cloud redelivery names for the same parks
// (ADR-184; review round 3, F2b). Any other park is left to the claim path.
// Mutation: resume the prior run without naming the park's cause.
func TestDispatchResumeOfAParkNamesItsCause(t *testing.T) {
	t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
	for _, c := range []struct {
		code store.FailureCode
		want store.AttemptCauseKind
	}{
		{store.FailureProcessOrphaned, store.AttemptRecovered},
		{store.FailureUsageLimitBlocked, store.AttemptCapacityRetry},
		{store.FailureExecutionFailed, store.AttemptResumedAfterFailure},
	} {
		t.Run(string(c.code), func(t *testing.T) {
			ctx := context.Background()
			d := t.TempDir()
			bot := filepath.Join(d, "main.bot")
			if err := os.WriteFile(bot, []byte(`tool cause_marker:
  command: `+"`"+`printf '{}'`+"`"+`
workflow main:
  worktree: none
  sandbox: none
  entry: cause_marker
  cause_marker -> done
`), 0o600); err != nil {
				t.Fatal(err)
			}
			sd := filepath.Join(d, "state")
			s, err := store.New(sd)
			if err != nil {
				t.Fatal(err)
			}
			const runID = "run-dispatch-cause"
			if _, err := s.CreateRun(ctx, runID, "main", nil); err != nil {
				t.Fatal(err)
			}
			if err := s.FailRunResumable(ctx, runID, &store.Checkpoint{NodeID: "cause_marker"}, "parked", c.code); err != nil {
				t.Fatal(err)
			}
			runner, err := NewEngineRunner(bot, iterlog.Nop())
			if err != nil {
				t.Fatal(err)
			}
			defer runner.Close()
			if err := runner.Dispatch(ctx, DispatchSpec{RunID: runID, ResumeFromRunID: runID, WorkspacePath: d, StoreDir: sd, Issue: &IssueRef{ID: "native:cause", Identifier: "cause", Title: "cause"}}); err != nil {
				t.Fatalf("the dispatcher's resume: %v", err)
			}
			r, err := s.LoadRun(ctx, runID)
			if err != nil || len(r.Attempts) == 0 {
				t.Fatalf("run %v with %d attempt(s)", err, len(r.Attempts))
			}
			if got := r.Attempts[len(r.Attempts)-1].Cause; got == nil || got.Kind != c.want {
				t.Fatalf("the dispatcher's resume of a %s park opened with %+v, want %s", c.code, got, c.want)
			}
		})
	}
}
