package migrate_test

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/migratetest"
)

// refusingStep is the fixture step with a PreApply that refuses until it
// is allowed.
type refusingStep struct {
	*migratetest.RecordsStep
	allow bool
	calls int
}

var errNotAgreed = errors.New("fixture: not agreed")

func (s *refusingStep) PreApply(context.Context, migrate.Target) (string, error) {
	s.calls++
	if !s.allow {
		return "", errNotAgreed
	}
	return "", nil
}

// A step's PreApply runs before the runner records anything of the apply:
// a refusal leaves the entry censused with no Apply record — what the boot
// floor and a server's arming read — and the records untouched; once it
// passes, the apply runs as before.
func TestARefusedPreApplyRecordsNothingOfTheApply(t *testing.T) {
	ctx := context.Background()
	env := migratetest.FSBackend{}.New(t)
	migratetest.Seed(t, env, "a", "b")
	step := &refusingStep{RecordsStep: &migratetest.RecordsStep{StepID: "fixture-records", Records: env.Records, Caps: []string{"cap-x"}}}
	reg, err := migrate.NewRegistry(step)
	if err != nil {
		t.Fatal(err)
	}
	r := &migrate.Runner{Registry: reg, Ledger: env.Ledger, Handles: env.Handles, Capabilities: migrate.NewCapabilities("cap-x"), Actor: "test"}
	if _, err := r.Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	before, _, err := env.Ledger.Entry(ctx, "fixture-records")
	if err != nil {
		t.Fatal(err)
	}

	reps, err := r.Apply(ctx, nil, migrate.ApplyOptions{})
	if !errors.Is(err, migrate.ErrPreApplyRefused) || !errors.Is(err, errNotAgreed) || step.calls != 1 {
		t.Fatalf("apply under a refusing PreApply = %v (%d calls), want ErrPreApplyRefused wrapping the step's error", err, step.calls)
	}
	if len(reps) != 1 || reps[0].State != migrate.StateCensused {
		t.Fatalf("report = %+v, want the ledger's state, censused", reps)
	}
	after, _, err := env.Ledger.Entry(ctx, "fixture-records")
	if err != nil {
		t.Fatal(err)
	}
	if after.State != migrate.StateCensused || after.Apply != nil || after.Revision != before.Revision {
		t.Fatalf("ledger after the refusal = state %s, apply %+v, revision %d (was %d): want it untouched, censused with no apply", after.State, after.Apply, after.Revision, before.Revision)
	}
	if vs := migratetest.Versions(t, env); vs["a"] != 1 || vs["b"] != 1 {
		t.Fatalf("records after the refusal = %v, want them at v1", vs)
	}

	step.allow = true
	if reps, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); err != nil || reps[0].Outcome != migrate.OutcomeApplied {
		t.Fatalf("apply once PreApply passes = %+v (%v)", reps, err)
	}
}

// A resume runs PreApply too, before it takes a new apply token: a refusal
// leaves the interrupted apply as it was.
func TestARefusedPreApplyLeavesAnInterruptedApplyAsItWas(t *testing.T) {
	ctx := context.Background()
	env := migratetest.FSBackend{}.New(t)
	migratetest.Seed(t, env, "a", "b", "c")
	step := &refusingStep{RecordsStep: &migratetest.RecordsStep{StepID: "fixture-records", Records: env.Records, FailAfter: 1}, allow: true}
	reg, err := migrate.NewRegistry(step)
	if err != nil {
		t.Fatal(err)
	}
	r := &migrate.Runner{Registry: reg, Ledger: env.Ledger, Handles: env.Handles, Capabilities: migrate.NewCapabilities(), Actor: "test"}
	if _, err := r.Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); err == nil {
		t.Fatal("the fixture apply did not fail midway")
	}
	interrupted, _, err := env.Ledger.Entry(ctx, "fixture-records")
	if err != nil || interrupted.State != migrate.StateApplying {
		t.Fatalf("entry after the failure = %+v (%v), want applying", interrupted, err)
	}
	step.allow, step.FailAfter = false, 0
	reps, err := r.Apply(ctx, nil, migrate.ApplyOptions{Resume: true})
	if !errors.Is(err, migrate.ErrPreApplyRefused) || len(reps) != 1 || reps[0].State != migrate.StateApplying {
		t.Fatalf("resume under a refusing PreApply = %+v (%v), want ErrPreApplyRefused and the applying state reported", reps, err)
	}
	after, _, err := env.Ledger.Entry(ctx, "fixture-records")
	if err != nil {
		t.Fatal(err)
	}
	if after.Revision != interrupted.Revision || after.Apply.Token != interrupted.Apply.Token {
		t.Fatalf("the refused resume moved the entry: revision %d→%d, token %q→%q", interrupted.Revision, after.Revision, interrupted.Apply.Token, after.Apply.Token)
	}
}
