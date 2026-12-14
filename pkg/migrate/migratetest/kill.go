package migratetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// The helper process reads its instructions from these variables. They
// carry no iterion prefix: they are test plumbing, never configuration.
const (
	helperRoleEnv    = "MIGRATETEST_HELPER_ROLE"
	helperLocatorEnv = "MIGRATETEST_HELPER_LOCATOR"
	helperMarkerEnv  = "MIGRATETEST_HELPER_MARKER"
	helperRoleApply  = "apply-then-pause"
)

// killStepPause is the number of records the helper changes before it
// pauses to be killed.
const killStepPause = 2

// killWait bounds the wait for the helper to reach its pause.
const killWait = 2 * time.Minute

// StepKill is a step under the kill -9 witness (KillStepMidApply): the
// step, the records it migrates, and what the store holds at the kill and
// once the resume is done.
type StepKill struct {
	// Step builds the step on env. paused, when not nil, is what the step
	// calls at its pause point, part of its records changed: it does not
	// return before the kill.
	Step func(env Env, paused func()) migrate.Step
	// Seed writes the records the step migrates.
	Seed func(t *testing.T, env Env)
	// AtKill checks the records at the kill: changed in part.
	AtKill func(t *testing.T, env Env)
	// Resumed is the number of records the resume changes; 0 asks for
	// some, fewer than the census counted.
	Resumed int64
	// Converged checks the records once the resume is done, and again
	// after the apply that follows it.
	Converged func(t *testing.T, env Env)
}

// recordsKill is the fixture step under the witness: five v1 records, the
// apply paused after killStepPause of them.
func recordsKill() StepKill {
	ids := []string{"r1", "r2", "r3", "r4", "r5"}
	return StepKill{
		Step: func(env Env, paused func()) migrate.Step {
			s := &RecordsStep{StepID: stepID, Records: env.Records}
			if paused != nil {
				s.PauseAfter, s.Paused = killStepPause, paused
			}
			return s
		},
		Seed: func(t *testing.T, env Env) { Seed(t, env, ids...) },
		AtKill: func(t *testing.T, env Env) {
			moved := 0
			for _, v := range Versions(t, env) {
				if v == 2 {
					moved++
				}
			}
			if moved != killStepPause {
				t.Fatalf("%d records migrated before the kill, want %d", moved, killStepPause)
			}
		},
		Resumed: int64(len(ids) - killStepPause),
		Converged: func(t *testing.T, env Env) {
			for id, v := range Versions(t, env) {
				if v != 2 {
					t.Fatalf("record %s at v%d after the resume, want v2", id, v)
				}
			}
		},
	}
}

// KillMidApply is the resumability witness of the fixture step
// (KillStepMidApply): helperTest calls HelperProcess.
func KillMidApply(t *testing.T, b Backend, helperTest string) {
	KillStepMidApply(t, b, helperTest, recordsKill())
}

// HelperProcess is the body of the test KillMidApply re-runs. Outside a
// KillMidApply child it skips.
func HelperProcess(t *testing.T, b Backend) {
	HelperProcessStep(t, b, recordsKill())
}

// KillStepMidApply is the resumability witness: after a census, a helper
// process (this test binary re-run on helperTest, which calls
// HelperProcessStep with the same c) applies the step until its pause
// point and is killed with SIGKILL. The ledger then records an apply
// started and never finished, over records changed in part (c.AtKill); a
// plain apply refuses it, --resume finishes it (c.Converged), and a
// further apply is a recorded no-op that changes nothing.
func KillStepMidApply(t *testing.T, b Backend, helperTest string, c StepKill) {
	env := b.New(t)
	c.Seed(t, env)
	step := c.Step(env, nil)
	id := step.ID()
	ctx := context.Background()
	reps, err := mustRunner(t, env, migrate.NewCapabilities(), step).Census(ctx, nil)
	if err != nil {
		t.Fatalf("census: %v", err)
	}
	expected := reps[0].Count

	killAtPause(t, env, helperTest)

	// The ledger is consistent with the kill: the apply is recorded as
	// started, never finished.
	e := mustEntry(t, env.Ledger, id)
	if e.State != migrate.StateApplying || e.Apply == nil || e.Apply.Expected != expected || !e.Apply.FinishedAt.IsZero() {
		t.Fatalf("ledger after the kill = %s, want applying, %d expected, unfinished", canon(t, e), expected)
	}
	if fmt.Sprint(kinds(e)) != "[census apply-start]" {
		t.Fatalf("history after the kill = %v, want [census apply-start]", kinds(e))
	}
	c.AtKill(t, env)

	r := mustRunner(t, env, migrate.NewCapabilities(), step)
	if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); !errors.Is(err, migrate.ErrInterrupted) {
		t.Fatalf("apply after the kill: err = %v, want ErrInterrupted", err)
	}
	reps, err = r.Apply(ctx, nil, migrate.ApplyOptions{Resume: true})
	if err != nil {
		t.Fatalf("resume after the kill: %v", err)
	}
	changed := reps[0].Count
	if reps[0].Outcome != migrate.OutcomeApplied || (c.Resumed > 0 && changed != c.Resumed) || changed <= 0 || changed >= expected {
		t.Fatalf("resume report = %+v, want applied over what the kill left of %d records (%d, when given)", reps[0], expected, c.Resumed)
	}
	c.Converged(t, env)
	e = mustEntry(t, env.Ledger, id)
	if e.State != migrate.StateApplied || e.Verify == nil || e.Verify.Remaining != 0 || e.Apply.FinishedAt.IsZero() ||
		fmt.Sprint(kinds(e)) != "[census apply-start resume apply-done]" {
		t.Fatalf("ledger after the resume = %s, want applied, verify 0, history [census apply-start resume apply-done]", canon(t, e))
	}
	reps, err = r.Apply(ctx, nil, migrate.ApplyOptions{})
	if err != nil || reps[0].Outcome != migrate.OutcomeNoop {
		t.Fatalf("apply after the resume: %+v %v, want a recorded noop", reps, err)
	}
	c.Converged(t, env)
}

// killAtPause runs the helper test helperTest of this test binary as a
// child process on the store env names, waits until the child writes its
// pause marker, and kills it with SIGKILL.
func killAtPause(t *testing.T, env Env, helperTest string) {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "paused")
	cmd := exec.Command(os.Args[0], "-test.run=^"+helperTest+"$", "-test.count=1", "-test.timeout=5m")
	cmd.Env = append(os.Environ(),
		helperRoleEnv+"="+helperRoleApply,
		helperLocatorEnv+"="+env.Locator,
		helperMarkerEnv+"="+marker,
	)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})

	deadline := time.Now().Add(killWait)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		select {
		case err := <-exited:
			exited <- err
			t.Fatalf("helper exited before pausing (%v):\n%s", err, out.String())
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			err := <-exited
			exited <- err
			t.Fatalf("helper did not pause within %s (%v):\n%s", killWait, err, out.String())
		}
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill helper: %v", err)
	}
	waitErr := <-exited
	exited <- waitErr
	if runtime.GOOS != "windows" && cmd.ProcessState.String() != "signal: killed" {
		t.Fatalf("helper ended %q (%v), want killed by SIGKILL:\n%s", cmd.ProcessState, waitErr, out.String())
	}
}

// HelperProcessStep is the body of the test KillStepMidApply re-runs, with
// the same c. Outside a KillStepMidApply child it skips.
func HelperProcessStep(t *testing.T, b Backend, c StepKill) {
	if os.Getenv(helperRoleEnv) != helperRoleApply {
		t.Skip("runs only as the child of KillStepMidApply")
	}
	ctx := context.Background()
	env, release, err := b.Reopen(ctx, os.Getenv(helperLocatorEnv))
	if err != nil {
		t.Fatalf("reopen the store: %v", err)
	}
	defer release()
	marker := os.Getenv(helperMarkerEnv)
	step := c.Step(env, func() {
		if err := os.WriteFile(marker, []byte("paused\n"), 0o600); err != nil {
			t.Errorf("write the pause marker: %v", err)
		}
		time.Sleep(2 * killWait)
		t.Fatalf("the helper was not killed within %s of its pause", 2*killWait)
	})
	r := mustRunner(t, env, migrate.NewCapabilities(), step)
	_, err = r.Apply(ctx, nil, migrate.ApplyOptions{})
	t.Fatalf("the helper apply returned instead of pausing for the kill: %v", err)
}
