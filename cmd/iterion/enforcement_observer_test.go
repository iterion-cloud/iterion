package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
	"github.com/iterion-cloud/iterion/pkg/pat"
)

type activationFunc func(context.Context, migrate.Entry) (time.Time, error)

func (f activationFunc) ObserveActivation(ctx context.Context, e migrate.Entry) (time.Time, error) {
	return f(ctx, e)
}

func TestEnforcementObserver(t *testing.T) {
	ctx := t.Context()
	const period = time.Minute
	claim := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	activation := claim.Add(48 * time.Hour)
	rec := migrate.Entry{StepID: epoch.RecordsStepID, State: migrate.StateApplying, Apply: &migrate.ApplyRecord{ClaimAcknowledgedAt: claim}, ClaimSnapshot: "snapshot", History: []migrate.Event{{Kind: migrate.EventApplyStart, At: claim.Add(-time.Hour)}}}
	enf := migrate.Entry{StepID: epoch.EnforcementStepID, State: migrate.StateApplying, Apply: &migrate.ApplyRecord{ClaimAcknowledgedAt: activation}, Activation: &migrate.Activation{At: activation}, History: []migrate.Event{{Kind: migrate.EventApplyStart, At: claim}}}
	dormant := splitLedger{committed: &migrate.Entry{}}
	failed := splitLedger{localErr: errors.New("offline")}
	load := func(_ context.Context, id string) (map[string]bool, error) {
		if id != "snapshot" {
			return nil, errors.New("snapshot unavailable")
		}
		return map[string]bool{}, nil
	}
	mark := recordsArmerFunc(func(context.Context, time.Time, map[string]bool) error { return nil })
	type observation = func() (time.Time, time.Time, bool)
	pair := func(armer recordsArmer, stamp migrate.ActivationObserver) (migrationArm, migrationArm, observation) {
		r := recordsArm(armer, &observerFleet{}, load)
		e, read := enforcementArm(&r, period, stamp)
		return r, e, read
	}
	poll := func(t *testing.T, arm migrationArm, l splitLedger, boot bool) {
		t.Helper()
		if err := arm.poll(ctx, l, iterlog.Nop(), boot); err != nil {
			t.Fatal(err)
		}
	}
	assert := func(t *testing.T, read observation, armed, known bool) {
		t.Helper()
		got, at, ok := read()
		if ok != known || armed != (got.Equal(claim) && at.Equal(activation)) || (!armed && (!got.IsZero() || !at.IsZero())) {
			t.Fatalf("claim %v activation %v known %t, want armed %t known %t", got, at, ok, armed, known)
		}
	}
	t.Run("W120/HatchUnknown", func(t *testing.T) {
		setHatch(t, serverCmd, "true")
		if err := serverMigrationFloor.enforce(ctx, unreadableFloor{}, iterlog.Nop()); err != nil {
			t.Fatal(err)
		}
		svc, s, _, _, _ := remoteMFAService(t)
		login, err := svc.Register(ctx, "hatch@example.test", "synthetic fixture only", "Fixture", "", "test", "ip")
		if err != nil {
			t.Fatal("failed to create the account before the outage")
		}
		r, e, read := pair(svc, nil)
		svc.SetEnforcementObserver(read)
		status := func(want int) {
			t.Helper()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/auth/me", nil)
			req.Header.Set("Authorization", "Bearer "+login.AccessToken)
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, req)
			if w.Code != want {
				t.Fatalf("status %d want %d", w.Code, want)
			}
		}
		poll(t, r, failed, true)
		poll(t, e, failed, true)
		status(http.StatusServiceUnavailable)
		poll(t, r, splitLedger{local: &rec}, false)
		poll(t, e, splitLedger{local: &enf}, false)
		status(http.StatusServiceUnavailable)
		poll(t, e, splitLedger{committed: &enf}, false)
		// The fallback armed both arms, but a local fallback makes no pod
		// known: the records arm still owes its own committed read.
		assert(t, read, true, false)
		status(http.StatusServiceUnavailable)
		poll(t, r, splitLedger{committed: &rec}, false)
		assert(t, read, true, true)
		status(http.StatusOK)
	})
	t.Run("W168/PollFreshness", func(t *testing.T) {
		for _, hatch := range []string{"true", "false"} {
			t.Run("boot-"+hatch, func(t *testing.T) {
				setHatch(t, serverCmd, hatch)
				if err := serverMigrationFloor.enforce(ctx, migrate.NewFSLedger(t.TempDir()), iterlog.Nop()); err != nil {
					t.Fatal(err)
				}
				r, e, read := pair(mark, nil)
				clock := activation
				r.state.now = func() time.Time { return clock }
				e.state.now = r.state.now
				poll(t, r, failed, true)
				poll(t, e, failed, true)
				assert(t, read, false, false)
				poll(t, e, dormant, false)
				assert(t, read, false, false)
				poll(t, r, dormant, false)
				assert(t, read, false, true)
				for i := 1; i <= 3; i++ {
					clock = clock.Add(period)
					poll(t, r, dormant, false)
					poll(t, e, failed, false)
					assert(t, read, false, i < 3)
				}
				poll(t, e, dormant, false)
				assert(t, read, false, true)
				for i := 1; i <= 3; i++ {
					clock = clock.Add(period)
					poll(t, r, failed, false)
					poll(t, e, dormant, false)
					assert(t, read, false, i < 3)
				}
				poll(t, r, splitLedger{committed: &rec}, false)
				assert(t, read, false, true)
				poll(t, e, splitLedger{committed: &enf}, false)
				assert(t, read, true, true)
				for i := 1; i <= 3; i++ {
					clock = clock.Add(period)
					poll(t, r, failed, false)
					poll(t, e, splitLedger{local: &enf}, false)
					assert(t, read, true, i < 3)
				}
				// Each arm owes its own committed read to recover.
				poll(t, r, dormant, false)
				poll(t, e, dormant, false)
				assert(t, read, true, true)
				clock = clock.Add(3*period + time.Nanosecond)
				assert(t, read, true, false)
				poll(t, r, dormant, false)
				poll(t, e, splitLedger{committed: &enf}, false)
				assert(t, read, true, true)
			})
		}
		bare := enf.Clone()
		bare.Apply.ClaimAcknowledgedAt = time.Time{}
		bare.Activation.At = time.Time{}
		finished := enf.Clone()
		finished.State = migrate.StateApplied
		finished.Apply.ClaimAcknowledgedAt = time.Time{}
		finished.Apply.FinishedAt = activation.Add(time.Minute)
		reclaimed := enf.Clone()
		reclaimed.Apply.ClaimAcknowledgedAt = time.Time{}
		reclaimed.History = append(reclaimed.History, migrate.Event{Kind: migrate.EventApplyDone, At: activation}, migrate.Event{Kind: migrate.EventApplyStart, At: activation.Add(time.Minute)})
		for _, tc := range []struct {
			name  string
			entry migrate.Entry
			arms  bool
		}{
			{"bare", bare, false}, {"acknowledged", enf, true}, {"finished", finished, true}, {"retained", reclaimed, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r, e, read := pair(mark, nil)
				poll(t, r, splitLedger{committed: &rec}, true)
				poll(t, e, splitLedger{local: &tc.entry}, true)
				assert(t, read, tc.arms, false)
				poll(t, e, dormant, false)
				assert(t, read, tc.arms, true)
			})
		}
		t.Run("failover-before-acknowledgement", func(t *testing.T) {
			local := enf.Clone()
			local.Activation.At = activation.Add(-time.Hour)
			var read observation
			calls := 0
			r, e, observe := pair(mark, activationFunc(func(context.Context, migrate.Entry) (time.Time, error) {
				calls++
				if _, _, ok := read(); ok {
					t.Fatal("served during activation repair")
				}
				return activation, nil
			}))
			read = observe
			poll(t, r, splitLedger{committed: &rec}, true)
			poll(t, e, splitLedger{local: &local}, true)
			if _, at, ok := read(); ok || !at.Equal(local.Activation.At) {
				t.Fatal("failed to latch fallback")
			}
			poll(t, e, splitLedger{committed: &bare}, false)
			assert(t, read, true, true)
			if calls != 1 {
				t.Fatal("lost activation after failover")
			}
		})
		t.Run("confirmation-before-acknowledgement", func(t *testing.T) {
			var read observation
			calls := 0
			stamp := activationFunc(func(_ context.Context, got migrate.Entry) (time.Time, error) {
				calls++
				if !got.FirstApplyAt().Equal(claim) {
					t.Fatal("wrong claim")
				}
				assert(t, read, false, false)
				if calls == 1 {
					return time.Time{}, errors.New("unconfirmed")
				}
				return activation, nil
			})
			r, e, observe := pair(mark, stamp)
			read = observe
			poll(t, r, splitLedger{committed: &rec}, true)
			poll(t, e, dormant, true)
			assert(t, read, false, true)
			if err := e.poll(ctx, splitLedger{committed: &bare}, iterlog.Nop(), false); err == nil {
				t.Fatal("ignored failed activation")
			}
			assert(t, read, false, false)
			poll(t, e, splitLedger{committed: &bare}, false)
			assert(t, read, true, true)
			poll(t, e, splitLedger{committed: &enf}, false)
			if calls != 2 {
				t.Fatal("steady poll attempted another write")
			}
			r, e, read = pair(mark, nil)
			poll(t, e, splitLedger{committed: &enf}, true)
			assert(t, read, true, false)
			poll(t, r, splitLedger{committed: &rec}, true)
			assert(t, read, true, true)
		})
	})
	t.Run("W103/InterruptedClaim", func(t *testing.T) {
		r, e, read := pair(mark, nil)
		poll(t, r, splitLedger{committed: &rec}, true)
		var log bytes.Buffer
		for i := 0; i < 2; i++ {
			if err := e.poll(ctx, splitLedger{committed: &enf}, iterlog.New(iterlog.LevelError, &log), i == 0); err != nil {
				t.Fatal(err)
			}
			assert(t, read, true, true)
		}
		if strings.Count(log.String(), "late-server") != 2 {
			t.Fatal("late member was not reported on every poll")
		}
	})
	t.Run("W282/BootstrapWithPolicy", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var read observation
			attempts := 0
			armer := recordsArmerFunc(func(context.Context, time.Time, map[string]bool) error {
				attempts++
				if _, _, ok := read(); ok {
					t.Fatal("publication before bootstrap was marked")
				}
				if attempts == 1 {
					return errors.New("mark interrupted")
				}
				return nil
			})
			r, e, observe := pair(armer, nil)
			read = observe
			ledger := resetFixture{entries: []migrate.Entry{rec, enf}}
			state, err := startPasswordSealingArming(ctx, ledger, &armRecorder{}, period, iterlog.Nop(), nil, r, e)
			if err != nil || state.isArmed() || attempts != 1 {
				t.Fatal("unexpected boot outcome")
			}
			assert(t, read, true, false)
			synctest.Wait()
			time.Sleep(period)
			synctest.Wait()
			assert(t, read, true, true)
			if attempts != 2 || state.isArmed() {
				t.Fatal("shared ticker lost independent state")
			}
			cancel()
			synctest.Wait()
		})
	})
	t.Run("W284/ReissueBoundary", func(t *testing.T) {
		for _, fallback := range []bool{false, true} {
			name := "committed"
			if fallback {
				name = "fallback"
			}
			t.Run(name, func(t *testing.T) {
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
				users, sessions := identity.NewMemoryStore(), auth.NewMemorySessionStore()
				records, err := auth.NewRecords(mfa.NewMemoryStore(), ring, auth.NewMemoryCredentialActs(nil, ring, 0, 0), auth.Backfill{Sessions: sessions, Evidence: &auth.MemoryEvidence{}}, mfa.Options{})
				if err != nil {
					t.Fatal(err)
				}
				svc, err := auth.NewService(auth.Config{Store: users, Sessions: sessions, Signer: signer, Records: records, BootstrapAdminEmail: cfg.Auth.BootstrapAdminEmail, PasswordHash: auth.PasswordHashConfig{MemoryKiB: 256, Time: 1, Threads: 1}})
				if err != nil {
					t.Fatal(err)
				}
				svc.SetPATReader(nil, pat.NewMemoryStore())
				r, e, read := pair(svc, nil)
				svc.SetEnforcementObserver(read)
				poll(t, r, dormant, true)
				poll(t, e, dormant, true)
				check := func(event string) identity.User {
					t.Helper()
					var log bytes.Buffer
					if err := bootstrapAdmin(ctx, cfg, users, svc, nil, false, iterlog.New(iterlog.LevelWarn, &log)); err != nil {
						t.Fatal("bootstrap failed")
					}
					u, err := users.GetUserByEmail(ctx, cfg.Auth.BootstrapAdminEmail)
					if err != nil {
						t.Fatal("missing account")
					}
					if event == "" {
						if strings.Contains(log.String(), "temporary password") {
							t.Fatal("temporary password issued after marking")
						}
					} else if !strings.HasSuffix(strings.TrimSpace(log.String()), "BOOTSTRAP temporary password "+event+" account_id="+u.ID) {
						t.Fatal("missing issuance event or unexpected data")
					}
					return u
				}
				check("created")
				before := check("re-issued")
				l := splitLedger{committed: &rec}
				if fallback {
					l = splitLedger{local: &rec}
				}
				poll(t, r, l, false)
				poll(t, e, splitLedger{committed: &enf}, false)
				assert(t, read, true, true)
				after := check("")
				if !after.Provenance.Marked || after.PasswordHash != before.PasswordHash {
					t.Fatal("record marking failed to preserve the temporary credential")
				}
			})
		}
	})
}
