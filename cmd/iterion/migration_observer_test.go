package main

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/passwordseal"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
	"github.com/iterion-cloud/iterion/pkg/queue"
)

type observerFleet struct{ reads int }

func (f *observerFleet) FleetMembers(context.Context) ([]queue.FleetMember, error) {
	f.reads++
	return []queue.FleetMember{{Role: queue.FleetRoleServer, Instance: "late-server"}}, nil
}

func TestMigrationObserverOnlyACommittedReadProvesFreshness(t *testing.T) {
	ctx := t.Context()
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	state := newSealingArming(time.Minute)
	state.now = func() time.Time { return clock }
	fleet := &observerFleet{}
	arms := 0
	arm := migrationArm{stepID: "mfa-records-armed", state: state, fleet: fleet, capability: "mfa-records-v1",
		arm: func(context.Context, migrate.Entry) error {
			arms++
			return nil
		},
	}
	var log bytes.Buffer
	logger := iterlog.New(iterlog.LevelError, &log)
	claim, finished := sealingEntries()
	claim.StepID, finished.StepID = arm.stepID, arm.stepID
	for _, tc := range []struct {
		ledger splitLedger
		want   SealingState
		calls  int
	}{
		{splitLedger{local: &claim}, SealingUnknown, 0},
		{splitLedger{local: &finished}, SealingUnknown, 1},
		{splitLedger{committed: &finished}, SealingArmed, 1},
		{splitLedger{localErr: errors.New("offline")}, SealingUnknown, 1},
		{splitLedger{local: &claim}, SealingUnknown, 1},
		{splitLedger{committed: &migrate.Entry{}}, SealingArmed, 1},
	} {
		clock = clock.Add(4 * time.Minute)
		if err := arm.poll(ctx, tc.ledger, logger, false); err != nil {
			t.Fatal(err)
		}
		got, at := state.State()
		if got != tc.want || arms != tc.calls || state.isArmed() != (tc.calls > 0) || at.Equal(clock) != (tc.ledger.committed != nil) {
			t.Fatalf("got state %s, last majority read %v, arms %d; want %s and %d", got, at, arms, tc.want, tc.calls)
		}
	}
	if fleet.reads != 5 || strings.Count(log.String(), "late-server") != 5 {
		t.Fatalf("the armed observer did not report every late member on all five polls (%d reads)", fleet.reads)
	}
}

func TestMigrationObserverRetriesMarkingOnTheSharedTicker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		_, finished := sealingEntries()
		finished.ClaimSnapshot = "held"
		ledger := splitLedger{local: &finished}
		calls := 0
		state := newSealingArming(time.Minute)
		arm := migrationArm{stepID: "mfa-records-armed", state: state, arm: func(_ context.Context, e migrate.Entry) error {
			calls++
			if e.ClaimSnapshot != "held" || calls == 1 {
				return errors.New("marking interrupted")
			}
			return nil
		}}
		recorder := &armRecorder{}
		sealing, err := startPasswordSealingArming(ctx, ledger, recorder, time.Minute, iterlog.Nop(), nil, arm)
		if err != nil || calls != 1 || !sealing.isArmed() || state.isArmed() {
			t.Fatalf("boot with interrupted marking: %v, calls %d", err, calls)
		}
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()
		if calls != 2 || !state.isArmed() || recorder.armed.Load() != 1 {
			t.Fatalf("next tick: marking attempts %d, sealings %d", calls, recorder.armed.Load())
		}
		for _, s := range []*sealingArming{sealing, state} {
			if got, _ := s.State(); got != SealingUnknown {
				t.Fatal("fallback marked the pod known")
			}
		}
		cancel()
		synctest.Wait()
	})
}

// `migrate epoch --abort` removes the entry of a step whose apply writes
// only the ledger. The MFA steps and the password hash sealing write records
// (the records snapshot, the hashes), so none of them declares it, and an
// abort of mfa-records-armed is refused with nothing written.
func TestMFARecordsAbortCannotTouchTheLedger(t *testing.T) {
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{epoch.RecordsStepID, epoch.EnforcementStepID, epoch.StepUpStepID, epoch.IdPTrustStepID, passwordseal.StepID} {
		s, ok := reg.Lookup(id)
		if !ok {
			t.Fatalf("the epoch registers no step %s", id)
		}
		if _, abortable := s.(migrate.Abortable); abortable {
			t.Fatalf("step %s declares that its apply writes only the ledger: an abort would leave what it wrote", id)
		}
	}
	root := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_MODE", "")
	saved, savedJSON := migrateEpochOpts, jsonOutput
	t.Cleanup(func() { migrateEpochOpts, jsonOutput = saved, savedJSON })
	jsonOutput = false
	migrateEpochCmd.SetContext(context.Background())
	migrateEpochOpts.abort, migrateEpochOpts.steps, migrateEpochOpts.storeDir = true, []string{epoch.RecordsStepID}, root
	var runErr error
	captureStdoutAllowingError(t, func() error { runErr = runMigrateEpoch(migrateEpochCmd, nil); return runErr })
	if !errors.Is(runErr, migrate.ErrAbortRefused) {
		t.Fatalf("migrate epoch --abort --step %s: %v, want ErrAbortRefused", epoch.RecordsStepID, runErr)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("an abort touched the store: %v (%v)", entries, err)
	}
}

type recordsArmerFunc func(context.Context, time.Time, map[string]bool) error

func (f recordsArmerFunc) ArmRecords(ctx context.Context, at time.Time, roles map[string]bool) error {
	return f(ctx, at, roles)
}

func TestMigrationObserverReloadsOnlyTheFirstClaimSnapshot(t *testing.T) {
	ctx := t.Context()
	first := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	called := 0
	arm := recordsArm(recordsArmerFunc(func(_ context.Context, at time.Time, roles map[string]bool) error {
		if !at.Equal(first) || len(roles) != 1 || !roles["original"] {
			t.Errorf("got %v roles %v", at, roles)
		}
		called++
		return nil
	}), &observerFleet{}, func(_ context.Context, id string) (map[string]bool, error) {
		if id != "original-snapshot" {
			return nil, errors.New("not found")
		}
		return map[string]bool{"original": true}, nil
	})
	if arm.stepID != "mfa-records-armed" || arm.capability != "mfa-records-v1" {
		t.Fatal("observer not bound to records")
	}
	var e migrate.Entry
	if err := arm.arm(ctx, e); err == nil {
		t.Fatal("armed without the first claim")
	}
	e.History = []migrate.Event{{Kind: migrate.EventApplyStart, At: first}, {Kind: migrate.EventApplyStart, At: first.Add(time.Hour)}}
	e.ClaimSnapshot = "unreadable"
	if err := arm.arm(ctx, e); err == nil || called != 0 {
		t.Fatal("armed through a missing snapshot")
	}
	e.ClaimSnapshot = "original-snapshot"
	if err := arm.arm(ctx, e); err != nil || called != 1 {
		t.Fatalf("calls=%d, error=%v", called, err)
	}
}

func (recordsArmerFunc) NoRecordsClaim() {}

func TestMigrationObserverOnlyProvesNoClaimAtBootFromAMajority(t *testing.T) {
	var calls int
	arm := migrationArm{stepID: "mfa-records-armed", state: newSealingArming(time.Minute), noClaim: func() { calls++ }}
	logger := iterlog.New(iterlog.LevelError, &bytes.Buffer{})
	for _, tc := range []struct {
		ledger splitLedger
		boot   bool
		want   int
	}{
		{splitLedger{local: &migrate.Entry{}}, true, 0},
		{splitLedger{committed: &migrate.Entry{}}, false, 0},
		{splitLedger{committed: &migrate.Entry{ClaimSnapshot: "incomplete"}}, true, 0},
		{splitLedger{committed: &migrate.Entry{}}, true, 1},
	} {
		if err := arm.poll(t.Context(), tc.ledger, logger, tc.boot); err != nil || calls != tc.want {
			t.Fatalf("proved no claim %d times, want %d (error %v)", calls, tc.want, err)
		}
	}
}

// The first claim remains usable through a majority-read failure while a
// new claim waits for its own acknowledgement. Boot must not prove absence.
func TestW400FallbackDuringUnacknowledgedReclaim(t *testing.T) {
	ctx := t.Context()
	first := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := migrate.Entry{StepID: "mfa-records-armed", State: migrate.StateApplying, ClaimSnapshot: "original",
		Apply: &migrate.ApplyRecord{}, History: []migrate.Event{
			{Kind: migrate.EventApplyStart, At: first}, {Kind: migrate.EventApplyDone, At: first.Add(time.Minute)},
			{Kind: migrate.EventApplyStart, At: first.Add(time.Hour)},
		}}
	called := false
	arm := recordsArm(recordsArmerFunc(func(_ context.Context, when time.Time, roles map[string]bool) error {
		if !when.Equal(first) || !roles["admin"] {
			t.Fatal("lost original marking")
		}
		called = true
		return nil
	}), &observerFleet{}, func(_ context.Context, id string) (map[string]bool, error) {
		if id != "original" {
			t.Fatal("wrong role snapshot")
		}
		return map[string]bool{"admin": true}, nil
	})
	arm.noClaim = func() { t.Fatal("unacknowledged reclaim allowed re-issue") }
	arm.state = newSealingArming(time.Minute)
	if err := arm.poll(ctx, splitLedger{local: &e}, iterlog.Nop(), true); err != nil || !called || !arm.state.isArmed() {
		t.Fatalf("boot did not recover acknowledged epoch: %v", err)
	}
}

type unreadableFloor struct{ migrate.Ledger }

func (unreadableFloor) Entries(context.Context) ([]migrate.Entry, error) {
	return nil, errors.New("ledger offline")
}

// W168 covers slice 2's dormant service here. Only slice 3 introduces
// the enforcement floor on an unknown observation.
func TestW168DormantHatch(t *testing.T) {
	ctx := t.Context()
	setHatch(t, serverCmd, "true")
	if err := serverMigrationFloor.enforce(ctx, unreadableFloor{}, iterlog.Nop()); err != nil {
		t.Fatal("the floor hatch must allow boot")
	}
	svc, s, _, _, _ := remoteMFAService(t)
	arm := recordsArm(svc, &observerFleet{}, nil)
	arm.state = newSealingArming(time.Minute)
	if err := arm.poll(ctx, splitLedger{localErr: errors.New("unavailable")}, iterlog.Nop(), true); err != nil {
		t.Fatal(err)
	}
	if state, last := arm.state.State(); state != SealingUnknown || !last.IsZero() || svc.RecordsArmed() {
		t.Fatal("an unreadable ledger established a capability")
	}
	login, err := svc.Register(ctx, "hatch@example.test", "synthetic fixture only", "Fixture", "", "test", "ip")
	if err != nil {
		t.Fatal("slice 2 failed to serve a dormant account")
	}
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/api/auth/me", 200}, {"POST", "/api/me/mfa/totp/begin", 403},
	} {
		r := httptest.NewRequestWithContext(ctx, tc.method, tc.path, nil)
		r.Header.Set("Authorization", "Bearer "+login.AccessToken)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != tc.want || (tc.want == 403 && !strings.Contains(w.Body.String(), "mfa_not_armed")) {
			t.Fatalf("dormant service %s status %d", tc.path, w.Code)
		}
	}
}
