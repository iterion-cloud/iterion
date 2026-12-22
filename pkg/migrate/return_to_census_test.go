package migrate_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/migratetest"
)

// errReturnRefused is the ledger's refusal of a census-bound step's return
// to censused.
var errReturnRefused = errors.New("the ledger refuses the return to censused")

// refusesReturn is a ledger that refuses every swap from applying back to
// censused, and takes every other one.
type refusesReturn struct{ migrate.Ledger }

func (l refusesReturn) Swap(ctx context.Context, prev, next migrate.Entry) (migrate.Entry, error) {
	if prev.State == migrate.StateApplying && next.State == migrate.StateCensused {
		return migrate.Entry{}, errReturnRefused
	}
	return l.Ledger.Swap(ctx, prev, next)
}

// A census-bound --apply refused as a moved snapshot whose return to
// censused the ledger refuses stays applying: the command answers both the
// moved snapshot and the ledger's refusal, and points at --resume, which
// takes the step over from its claim and finishes it.
func TestAReturnToCensusTheLedgerRefusesLeavesTheStepApplying(t *testing.T) {
	ctx := context.Background()
	env := migratetest.FSBackend{}.New(t)
	migratetest.Seed(t, env, "a", "b")
	runner := func(l migrate.Ledger, s migrate.Step) *migrate.Runner {
		t.Helper()
		reg, err := migrate.NewRegistry(s)
		if err != nil {
			t.Fatal(err)
		}
		return &migrate.Runner{Registry: reg, Ledger: l, Handles: env.Handles, Capabilities: migrate.NewCapabilities(), Actor: "return-test"}
	}
	const id = "bound-records"
	if _, err := runner(env.Ledger, &migratetest.BoundRecordsStep{RecordsStep: migratetest.RecordsStep{StepID: id, Records: env.Records}}).Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	moving := &migratetest.BoundRecordsStep{RecordsStep: migratetest.RecordsStep{StepID: id, Records: env.Records}, BeforeApply: func(ctx context.Context, dst migrate.Target) {
		if err := env.Records.Move(ctx, dst, "a", 1, 2); err != nil {
			t.Errorf("move a under the apply: %v", err)
		}
	}}
	reps, err := runner(refusesReturn{env.Ledger}, moving).Apply(ctx, nil, migrate.ApplyOptions{})
	if !errors.Is(err, migrate.ErrSnapshotMoved) || !errors.Is(err, errReturnRefused) || !strings.Contains(err.Error(), "run --resume") ||
		strings.Contains(err.Error(), "run --census, then --apply") {
		t.Fatalf("apply whose return to censused the ledger refused: err = %v, want the moved snapshot and the refusal, pointing at --resume", err)
	}
	if len(reps) != 1 || reps[0].State != migrate.StateApplying {
		t.Fatalf("reports = %+v, want the step reported applying", reps)
	}
	e, ok, err := env.Ledger.Entry(ctx, id)
	if err != nil || !ok || e.State != migrate.StateApplying || e.Apply == nil {
		t.Fatalf("after the refused return: %+v %v %v, want applying under its claim", e, ok, err)
	}
	reps, err = runner(env.Ledger, &migratetest.BoundRecordsStep{RecordsStep: migratetest.RecordsStep{StepID: id, Records: env.Records}}).Apply(ctx, nil, migrate.ApplyOptions{Resume: true})
	if err != nil || reps[0].Outcome != migrate.OutcomeApplied || reps[0].Count != 1 {
		t.Fatalf("resume: %+v %v, want b applied", reps, err)
	}
	if vs := migratetest.Versions(t, env); fmt.Sprint(vs) != "map[a:2 b:2]" {
		t.Fatalf("records after the resume: %v, want both at v2", vs)
	}
}
