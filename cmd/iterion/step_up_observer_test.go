package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/cli"
	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
	"github.com/iterion-cloud/iterion/pkg/pat"
	"github.com/iterion-cloud/iterion/pkg/queue"
)

func stepUpClaims(at time.Time) resetFixture {
	entry := func(id string, claim time.Time) migrate.Entry {
		return migrate.Entry{StepID: id, State: migrate.StateApplying, Apply: &migrate.ApplyRecord{ClaimAcknowledgedAt: claim.Add(time.Second)}, History: []migrate.Event{{Kind: migrate.EventApplyStart, At: claim}}}
	}
	rec := entry(epoch.RecordsStepID, at.Add(-3*time.Hour))
	rec.ClaimSnapshot = "snapshot"
	enf := entry(epoch.EnforcementStepID, at.Add(-2*time.Hour))
	enf.Activation = &migrate.Activation{At: at.Add(-time.Hour)}
	return resetFixture{entries: []migrate.Entry{rec, enf, entry(epoch.StepUpStepID, at)}, servers: []queue.FleetMember{{Role: queue.FleetRoleServer, Capabilities: epoch.CapabilityNames()}}}
}

func stepUpObservers(svc *auth.Service) []migrationArm {
	records := recordsArm(svc, &observerFleet{}, func(_ context.Context, id string) (map[string]bool, error) {
		if id != "snapshot" {
			return nil, errors.New("bad role snapshot")
		}
		return map[string]bool{}, nil
	})
	return mfaObservers(svc, records, time.Minute, nil)
}

// Only the named read fails. The other arms keep hearing from a majority.
type isolatedMiss struct {
	resetFixture
	missing              string
	hide, downAtMajority atomic.Bool
}

func (l *isolatedMiss) CommittedEntry(ctx context.Context, id string) (migrate.Entry, bool, error) {
	if id == epoch.StepUpStepID && l.hide.Load() {
		return migrate.Entry{}, false, nil
	}
	if id == l.missing && l.downAtMajority.Load() {
		return migrate.Entry{}, false, errors.New("majority unavailable")
	}
	return l.resetFixture.CommittedEntry(ctx, id)
}

func TestStepUpObserver(t *testing.T) {
	ctx := t.Context()
	const period = time.Minute
	at := time.Now().UTC().Truncate(time.Millisecond)
	ledger := stepUpClaims(at)
	dormant := splitLedger{committed: &migrate.Entry{}}
	failed := splitLedger{localErr: errors.New("offline")}
	poll := func(t *testing.T, arm migrationArm, l sealingLedger, boot bool) {
		t.Helper()
		if err := arm.poll(ctx, l, iterlog.Nop(), boot); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("W120/Hatch", func(t *testing.T) {
		setHatch(t, serverCmd, "true")
		if err := serverMigrationFloor.enforce(ctx, unreadableFloor{}, iterlog.Nop()); err != nil {
			t.Fatal(err)
		}
		svc, s, _, _, _ := remoteMFAService(t)
		login, err := svc.Register(ctx, "hatch-step@example.test", "synthetic fixture only", "Fixture", "", "test", "ip")
		if err != nil {
			t.Fatal("registration failed")
		}
		arms := stepUpObservers(svc)
		status := func(want int) {
			t.Helper()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/auth/me", nil)
			req.Header.Set("Authorization", "Bearer "+login.AccessToken)
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, req)
			if w.Code != want || want == http.StatusServiceUnavailable && !strings.Contains(w.Body.String(), "mfa_state_unknown") {
				t.Fatalf("hatch admission status %d, want %d with matching availability", w.Code, want)
			}
		}
		status(http.StatusServiceUnavailable)
		poll(t, arms[3], dormant, true)
		poll(t, arms[0], ledger, true)
		poll(t, arms[1], ledger, true)
		poll(t, arms[2], failed, true)
		status(http.StatusServiceUnavailable)
		poll(t, arms[2], dormant, false)
		status(http.StatusOK)
		for i := 1; i <= 3; i++ {
			poll(t, arms[1], ledger, false)
			poll(t, arms[2], failed, false)
			if i < 3 {
				status(http.StatusOK)
			}
		}
		status(http.StatusServiceUnavailable)
		poll(t, arms[2], ledger, false)
		status(http.StatusOK)
	})
	t.Run("W168/Freshness", func(t *testing.T) {
		setHatch(t, serverCmd, "false")
		if err := serverMigrationFloor.enforce(ctx, migrate.NewFSLedger(t.TempDir()), iterlog.Nop()); err != nil {
			t.Fatal(err)
		}
		svc, _, _, _, _ := remoteMFAService(t)
		if !svc.MFAAvailable() {
			t.Fatal("service without cloud observers denied")
		}
		arms := stepUpObservers(svc)
		if len(arms) != 4 || arms[2].stepID != epoch.StepUpStepID || arms[2].capability != epoch.StepUpCapability ||
			arms[3].stepID != epoch.IdPTrustStepID || arms[3].capability != epoch.IdPTrustCapability {
			t.Fatal("step-up or provider trust missing from shared observer list")
		}
		now := at
		for _, arm := range arms {
			arm.state.now = func() time.Time { return now }
		}
		check := func(armed, known bool) {
			t.Helper()
			if svc.StepUpArmed() != armed || svc.MFAAvailable() != known {
				t.Fatalf("wrong step-up state, want armed=%t available=%t", armed, known)
			}
		}
		check(false, false)
		poll(t, arms[0], ledger, true)
		poll(t, arms[1], dormant, true)
		check(false, false)
		poll(t, arms[2], dormant, true)
		check(false, false)
		poll(t, arms[3], dormant, true)
		check(false, true)
		poll(t, arms[1], ledger, false)
		check(false, true)
		bare := ledger.entries[2].Clone()
		bare.Apply.ClaimAcknowledgedAt = time.Time{}
		poll(t, arms[2], splitLedger{local: &bare}, false)
		check(false, true)
		poll(t, arms[2], splitLedger{committed: &bare}, false)
		check(true, true)
		for _, missing := range []int{1, 2} {
			for i := 1; i <= 3; i++ {
				now = now.Add(period)
				for n, arm := range arms {
					if n == missing {
						poll(t, arm, failed, false)
					} else {
						poll(t, arm, ledger, false)
					}
				}
				check(true, i < 3)
			}
			poll(t, arms[missing], ledger, false)
			check(true, true)
		}
		now = now.Add(3 * period)
		poll(t, arms[1], ledger, false)
		check(true, true)
		now = now.Add(time.Nanosecond)
		check(true, false)
		poll(t, arms[2], splitLedger{local: &ledger.entries[2]}, false)
		check(true, false)
		// Every arm owes its own committed read to restore service.
		poll(t, arms[0], ledger, false)
		poll(t, arms[2], dormant, false)
		check(true, false)
		poll(t, arms[3], dormant, false)
		check(true, true)
		var log bytes.Buffer
		for i := 0; i < 2; i++ {
			if err := arms[2].poll(ctx, ledger, iterlog.New(iterlog.LevelError, &log), false); err != nil {
				t.Fatal(err)
			}
		}
		if strings.Count(log.String(), "late-server") != 2 {
			t.Fatal("late member missing from step-up reports")
		}
		if !arms[1].state.activation.Equal(at.Add(-time.Hour)) {
			t.Fatal("step-up restarted policy grace")
		}
		t.Run("Prerequisite", func(t *testing.T) {
			pod, _ := offlineEditor(t, resetPolicy{}, mfa.PolicySpec{})
			ordered := stepUpObservers(pod)
			poll(t, ordered[0], ledger, true)
			poll(t, ordered[1], dormant, true)
			poll(t, ordered[2], ledger, true)
			poll(t, ordered[3], dormant, true)
			if !pod.StepUpArmed() || pod.MFAAvailable() {
				t.Fatal("served step-up without enforcement")
			}
			poll(t, ordered[1], ledger, false)
			if !pod.MFAAvailable() {
				t.Fatal("did not recover after enforcement read")
			}
			pod.SetStepUpObserver(nil)
			if pod.MFAAvailable() {
				t.Fatal("missing explicit step-up observer accepted")
			}
		})
		t.Run("SharedTicker", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				pod, _ := offlineEditor(t, resetPolicy{}, mfa.PolicySpec{})
				l := &isolatedMiss{resetFixture: stepUpClaims(time.Now()), missing: epoch.StepUpStepID}
				l.hide.Store(true)
				state, err := startPasswordSealingArming(ctx, l, &armRecorder{}, period, iterlog.Nop(), nil, stepUpObservers(pod)...)
				if err != nil || !pod.MFAAvailable() || pod.StepUpArmed() {
					t.Fatal("bad shared poller boot")
				}
				synctest.Wait()
				l.hide.Store(false)
				time.Sleep(period)
				synctest.Wait()
				if !pod.StepUpArmed() || !pod.MFAAvailable() || state.isArmed() {
					t.Fatal("shared ticker lost step-up")
				}
				l.downAtMajority.Store(true)
				for i := 1; i <= 3; i++ {
					time.Sleep(period)
					synctest.Wait()
					if !pod.StepUpArmed() || pod.MFAAvailable() != (i < 3) {
						t.Fatal("other arms renewed a stale lease")
					}
				}
				l.downAtMajority.Store(false)
				time.Sleep(period)
				synctest.Wait()
				if !pod.MFAAvailable() || !pod.StepUpArmed() {
					t.Fatal("shared ticker failed to recover")
				}
				cancel()
				synctest.Wait()
			})
		})

		finished := bare.Clone()
		finished.State = migrate.StateApplied
		finished.Apply.FinishedAt = at.Add(time.Minute)
		retained := bare.Clone()
		retained.History = append(retained.History, migrate.Event{Kind: migrate.EventApplyDone, At: at.Add(time.Minute)}, migrate.Event{Kind: migrate.EventApplyStart, At: at.Add(2 * time.Hour)})
		for _, tc := range []struct {
			name  string
			entry migrate.Entry
			arms  bool
		}{
			{"bare", bare, false}, {"acknowledged", ledger.entries[2], true}, {"finished", finished, true}, {"retained", retained, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, read := stepUpArm(&observerFleet{}, period)
				poll(t, a, splitLedger{local: &tc.entry}, true)
				claim, _, known := read()
				if known || a.state.isArmed() != tc.arms || tc.arms != claim.Equal(at) {
					t.Fatal("local read changed freshness or used the wrong claim evidence")
				}
				poll(t, a, ledger, false)
				claim, _, known = read()
				if !known || !a.state.isArmed() || !claim.Equal(at) {
					t.Fatal("committed claim did not arm")
				}
			})
		}
		t.Run("Immutable", func(t *testing.T) {
			a, read := stepUpArm(&observerFleet{}, period)
			incomplete := bare.Clone()
			incomplete.History = nil
			if err := a.poll(ctx, splitLedger{committed: &incomplete}, iterlog.Nop(), true); err == nil {
				t.Fatal("accepted a missing step-up time")
			}
			if _, _, ok := read(); ok {
				t.Fatal("incomplete step-up claim enabled service")
			}
			poll(t, a, ledger, false)
			changed := bare.Clone()
			changed.History[0].At = at.Add(time.Hour)
			if err := a.poll(ctx, splitLedger{committed: &changed}, iterlog.Nop(), false); err == nil {
				t.Fatal("accepted a replacement step-up time")
			}
			if claim, _, ok := read(); ok || !claim.Equal(at) {
				t.Fatal("replacement moved the first claim")
			}
			poll(t, a, ledger, false)
			if claim, _, ok := read(); !ok || !claim.Equal(at) {
				t.Fatal("original claim did not restore service")
			}
		})
	})
	t.Run("W305/PreviousWriter", func(t *testing.T) {
		svc, _, _, users, _ := remoteMFAService(t)
		arms := stepUpObservers(svc)
		poll(t, arms[0], ledger, true)
		poll(t, arms[1], ledger, true)
		poll(t, arms[2], dormant, true)
		poll(t, arms[3], dormant, true)
		const email, password = "writer@example.test", "synthetic fixture only"
		if _, err := svc.Register(ctx, email, password, "Fixture", "", "test", "ip"); err != nil {
			t.Fatal("registration failed")
		}
		u, err := users.GetUserByEmail(ctx, email)
		if err != nil || u.Provenance == nil || u.Provenance.PasswordStamp == nil || !slices.Equal(u.Provenance.PasswordStamp.Steps, []string{epoch.RecordsStepID, epoch.EnforcementStepID, epoch.StepUpStepID, epoch.IdPTrustStepID}) {
			t.Fatal("dormant writer omitted or reordered a step")
		}
		previous := []string{epoch.RecordsStepID, epoch.EnforcementStepID}
		other := append(slices.Clone(previous), "other-step")
		crossing := at.Add(-migrate.ClockSkew)
		check := func(stamp time.Time, steps []string, mail bool) {
			t.Helper()
			p := u.Provenance.Clone()
			p.PasswordStamp.At = stamp
			p.PasswordStamp.Steps = slices.Clone(steps)
			if _, err := users.PatchUser(ctx, u.ID, identity.UserPatch{Provenance: p}); err != nil {
				t.Fatal("writer fixture")
			}
			if _, err := svc.Login(ctx, email, password, "test", "ip"); err != nil {
				t.Fatal("writer sign-in")
			}
			row, err := users.GetUser(ctx, u.ID)
			if err != nil || row.Provenance.Password.Anchors.Contains(mfa.Mail) != mail {
				t.Fatal("incorrect password provenance across step-up claim")
			}
			if !mail && !slices.Equal(row.Provenance.PasswordStamp.Steps, steps) {
				t.Fatal("early writer was restamped")
			}
		}
		check(at.Add(time.Millisecond), previous, false)
		// A later apply cannot grant an earlier incompatible write a reprieve.
		replayed := ledger.entries[2].Clone()
		replayed.History = append(replayed.History, migrate.Event{Kind: migrate.EventApplyDone, At: at.Add(time.Minute)}, migrate.Event{Kind: migrate.EventApplyStart, At: at.Add(time.Hour)})
		poll(t, arms[2], splitLedger{committed: &replayed}, false)
		check(crossing.Add(-time.Millisecond), previous, false)
		check(crossing, previous, true)
		check(crossing.Add(time.Millisecond), previous, true)
		check(at.Add(time.Millisecond), previous, true)
		check(at.Add(time.Millisecond), other, true)
		check(at.Add(time.Millisecond), mfa.WriterSteps(), false)
		p := u.Provenance.Clone()
		p.PasswordStamp.At = at
		p.PasswordStamp.Steps = slices.Clone(other)
		if !p.RebindPassword(u.PasswordHash, "replacement") || !slices.Equal(p.PasswordStamp.Steps, other) || !p.PasswordStamp.At.Equal(at) {
			t.Fatal("rebind silently upgraded a previous writer")
		}
	})
	t.Run("Offline", func(t *testing.T) {
		pre := ledger
		pre.entries = pre.entries[:2]
		before, err := checkResetPolicy(ctx, pre, pre, false, nil)
		if err != nil || !before.stepUpClaim.IsZero() {
			t.Fatal("enforcement alone armed step-up offline")
		}
		if err := before.recheck(ctx, ledger, ledger, nil); err == nil {
			t.Fatal("missed step-up during preparation")
		}
		p, err := checkResetPolicy(ctx, ledger, ledger, false, nil)
		if err != nil || !p.stepUpClaim.Equal(at) || !p.claim.Equal(at.Add(-2*time.Hour)) || !p.activation.Equal(at.Add(-time.Hour)) {
			t.Fatal("offline guard lost distinct dates")
		}
		svc, _ := offlineEditor(t, p, mfa.PolicySpec{})
		if err := svc.ArmRecords(ctx, p.records.FirstApplyAt(), map[string]bool{}); err != nil || !svc.StepUpArmed() || !svc.MFAAvailable() {
			t.Fatal("offline observers lost step-up")
		}
		missing := ledger
		missing.entries = append([]migrate.Entry{ledger.entries[0]}, ledger.entries[2])
		if _, err := checkResetPolicy(ctx, missing, missing, false, nil); err == nil {
			t.Fatal("offline step-up without enforcement")
		}
		invalid := ledger
		invalid.entries = slices.Clone(ledger.entries)
		invalid.entries[2].History = nil
		if _, err := checkResetPolicy(ctx, invalid, invalid, false, nil); err == nil {
			t.Fatal("offline step-up without first claim")
		}
		l := &isolatedMiss{resetFixture: ledger, missing: epoch.StepUpStepID}
		l.downAtMajority.Store(true)
		if _, err := checkResetPolicy(ctx, l, l, false, nil); err != nil {
			t.Fatal("offline acknowledged fallback refused")
		}
		l.entries = slices.Clone(l.entries)
		l.entries[2].Apply = &migrate.ApplyRecord{}
		if _, err := checkResetPolicy(ctx, l, l, false, nil); err == nil {
			t.Fatal("offline bare local claim accepted")
		}
		if _, err := checkResetPolicy(ctx, l, l, true, []string{epoch.StepUpStepID}); err == nil {
			t.Fatal("readable ledger bypassed")
		}
		l.down = true
		if p, err := checkResetPolicy(ctx, l, l, true, []string{epoch.StepUpStepID}); err != nil || !p.assumed || !p.seal {
			t.Fatal("unreadable ledger recovery failed")
		}
	})
	t.Run("W284/IssuanceOnly", testStepUpBootstrap)
}

// The normal boot and the offline command share the real stores. A second
// process reading every arm must preserve the recovery it just issued.
func testStepUpBootstrap(t *testing.T) {
	ctx := t.Context()
	var cfg iterconfig.Config
	var key, signing [32]byte
	rand.Read(key[:])
	rand.Read(signing[:])
	cfg.Auth.SecretsKey = base64.StdEncoding.EncodeToString(key[:])
	cfg.Auth.BootstrapAdminEmail = "bootstrap@example.test"
	ring, err := offlineRing(cfg)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := auth.NewJWTSigner(base64.RawStdEncoding.EncodeToString(signing[:]), 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	users, sessions, store, pats := identity.NewMemoryStore(), auth.NewMemorySessionStore(), mfa.NewMemoryStore(), pat.NewMemoryStore()
	hash := auth.PasswordHashConfig{MemoryKiB: 256, Time: 1, Threads: 1}
	records := func() *auth.Records {
		r, err := auth.NewRecords(store, ring, auth.NewMemoryCredentialActs(nil, ring, 0, 0), auth.Backfill{Sessions: sessions, Evidence: &auth.MemoryEvidence{}}, mfa.Options{})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	boot := func(ledger sealingLedger, event string) identity.User {
		t.Helper()
		svc, err := auth.NewService(auth.Config{Store: users, Sessions: sessions, Signer: signer, Records: records(), BootstrapAdminEmail: cfg.Auth.BootstrapAdminEmail, PasswordHash: hash})
		if err != nil {
			t.Fatal(err)
		}
		svc.SetPATReader(nil, pats)
		for _, arm := range stepUpObservers(svc) {
			if err := arm.poll(ctx, ledger, iterlog.Nop(), true); err != nil {
				t.Fatal(err)
			}
		}
		if !svc.MFAAvailable() || svc.StepUpArmed() != (event == "") {
			t.Fatal("invalid boot observation")
		}
		var log bytes.Buffer
		if err := bootstrapAdmin(ctx, cfg, users, svc, nil, false, iterlog.New(iterlog.LevelWarn, &log)); err != nil {
			t.Fatal("bootstrap failed")
		}
		u, err := users.GetUserByEmail(ctx, cfg.Auth.BootstrapAdminEmail)
		if err != nil || !slices.Equal(u.Provenance.PasswordStamp.Steps, mfa.WriterSteps()) {
			t.Fatal("bootstrap omitted step-up")
		}
		if event == "" {
			if strings.Contains(log.String(), "temporary password") {
				t.Fatal("issued again after step-up")
			}
		} else if !strings.HasSuffix(strings.TrimSpace(log.String()), "BOOTSTRAP temporary password "+event+" account_id="+u.ID) {
			t.Fatal("expected only an issuance event and account id")
		}
		return u
	}
	boot(resetFixture{}, "created")
	before := boot(resetFixture{}, "re-issued")
	l := stepUpClaims(time.Now().UTC())
	marked := boot(l, "")
	if !marked.Provenance.Marked || marked.PasswordHash != before.PasswordHash {
		t.Fatal("arming did not preserve the pending account")
	}
	p, err := checkResetPolicy(ctx, l, l, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	offline, err := auth.NewOfflineRecovery(users, sessions, auth.NewMemoryEmailChangeStore(), records(), hash, ring, pats)
	if err != nil || offline.ArmRecords(ctx, p.records.FirstApplyAt(), map[string]bool{}) != nil {
		t.Fatal("offline setup")
	}
	p.bindObservers(offline)
	act, err := auth.WithActID(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := executeReset(act, cfg.Auth.BootstrapAdminEmail, p, offline, audit.NewMemoryStore(), iterlog.Nop(), &cli.Printer{W: io.Discard}); err != nil {
		t.Fatal("offline reset")
	}
	reset, err := users.GetUser(ctx, marked.ID)
	if err != nil || !reset.Provenance.Password.Designated || reset.PasswordHash == marked.PasswordHash || !slices.Equal(reset.Provenance.PasswordStamp.Steps, mfa.WriterSteps()) {
		t.Fatal("offline recovery not recorded")
	}
	if after := boot(l, ""); after.PasswordHash != reset.PasswordHash {
		t.Fatal("bootstrap replaced offline recovery")
	}
}
